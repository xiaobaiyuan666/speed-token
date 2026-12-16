package asset_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/dispute"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 网关首次失败、重试计费。买家按原请求号提争议，卖家先退一部分，买家申请裁决后平台补退余款。
// 同时段另有一笔相同模型、同价的正常成交。用真实入账和三端 HTTP 接口核对每一步，避免串单。
func TestChargeDisputeToReceipt(t *testing.T) {
	k := testkit.New(t, billing.Register, dispute.Register)
	buyer, seller, ops := k.User(), k.Seller(enum.KYCEnterprise), k.Staff(enum.RoleOperator)
	const model = "gpt-4o"
	const cost, partial = 72_000, 18_000
	now := k.Clock.Now()
	from := now.Add(-time.Hour)
	k.Model(model, "OpenAI", 2_000_000, 8_000_000)
	k.Exec(`UPDATE models_catalog SET count_method=$1, meter_rebill=false WHERE model_code=$2`, enum.CountRatio, model)
	k.PlatformFee(80_000, 30_000, from)
	l := k.Listing(seller.ID, "seller.example.com", model, enum.ListingListed, 1_800_000, 7_200_000, from)
	k.Exec(`INSERT INTO wallets(user_id,cash_refundable,cash_transferred) VALUES($1,1000000,12000)`, buyer.ID)

	base, other := ids.NewRequestID(), ids.NewRequestID()
	first := billing.Meter{RequestID: base, BaseRequestID: base, UserID: buyer.ID, ListingID: l.ListingID, CallType: enum.CallChat,
		StartedAt: now.Add(-time.Second), EndedAt: now, StatusCode: 502}
	in, out, estimate := int64(20_000), int64(5_000), int64(5_000)
	retry := billing.Meter{RequestID: base + ".1", BaseRequestID: base, Attempt: 1, UserID: buyer.ID, ListingID: l.ListingID, CallType: enum.CallChat,
		StartedAt: now, EndedAt: now.Add(time.Second), StatusCode: 200, UsageSeen: true, ContentForwarded: true,
		Usage: engine.Usage{InputTokens: in, OutputTokens: out}, MeterIn: &estimate, MeterOut: &out, CountMethod: enum.CountRatio}
	normal := retry
	normal.RequestID, normal.BaseRequestID, normal.Attempt, normal.MeterIn = other, other, 0, &in
	k.Clock.Advance(2 * time.Second)
	svc := billing.New(k.D)
	for _, m := range []billing.Meter{first, retry, normal} {
		if err := svc.SubmitMeters(k.Ctx(), []billing.Meter{m}); err != nil {
			t.Fatal(err)
		}
	}

	request := func(c *testkit.Client, method, path string, body any, want int) testkit.Resp {
		t.Helper()
		r := c.Do(method, path, body)
		if r.Status != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, r.Status, want, r.Body)
		}
		return r
	}
	readCase := func(c *testkit.Client, path string) dispute.DTO {
		t.Helper()
		var d dispute.DTO
		request(c, "GET", path, nil, 200).Decode(t, &d)
		if len(d.Items) != 1 || d.Items[0].RequestID != base || d.AmountMicros != cost {
			t.Fatalf("unexpected charge on %s: %+v", path, d.Items)
		}
		if c != ops && (d.ArbiterID != nil || len(d.AutoTriage) > 0 || d.Items[0].EntryID != nil || d.EvidenceCard != nil || d.DecisionReminder != nil) ||
			c == seller && (d.BuyerID != nil || d.BuyerName != nil) || c == buyer && d.Items[0].SellerTrade != nil {
			t.Fatalf("unexpected private data on %s", path)
		}
		return d
	}
	const logs = "/api/console/buy/logs/"
	const create = "/api/console/buy/disputes"
	const checks = "/api/console/buy/charge-checks"
	var opened dispute.DTO
	receipt := func(rid, status string, refunded int64) {
		t.Helper()
		var log struct {
			ID     string `json:"request_id"`
			Cost   int64  `json:"cost_micros"`
			Can    bool   `json:"can_dispute"`
			Latest *struct {
				ID     string
				No     string `json:"dispute_no"`
				Status string
				Active bool
			} `json:"latest_dispute"`
			Refund *struct {
				Amount   int64 `json:"amount_micros"`
				Recharge int64 `json:"cash_refundable_micros"`
				Transfer int64 `json:"cash_transferred_micros"`
			}
		}
		r := request(buyer, "GET", logs+rid, nil, 200)
		r.Decode(t, &log)
		if log.ID != rid || log.Cost != cost || log.Can != (status == "") || (log.Refund == nil) != (refunded == 0) ||
			log.Refund != nil && (log.Refund.Amount != refunded || log.Refund.Recharge+log.Refund.Transfer != refunded) {
			t.Fatalf("receipt: %s", r.Body)
		}
		if link := log.Latest; (link == nil) != (status == "") || link != nil &&
			(link.ID != opened.ID || link.No != opened.DisputeNo || link.Status != status || link.Active != (status != "full_refund")) {
			t.Fatalf("receipt linked to wrong dispute: %+v, want %s %s", link, opened.ID, status)
		}
	}
	// 仅实际扣费的重试命中，核对页和账单都使用原请求号。
	var flagged struct {
		Items []struct {
			ID     string `json:"request_id"`
			Cost   int64  `json:"cost_micros"`
			Issues []string
		}
	}
	request(buyer, "GET", checks, nil, 200).Decode(t, &flagged)
	if len(flagged.Items) != 1 || flagged.Items[0].ID != base || flagged.Items[0].Cost != cost ||
		!slices.Equal(flagged.Items[0].Issues, []string{dispute.AnomTokensEstim}) {
		t.Fatalf("charge checks: %+v", flagged)
	}
	receipt(base, "", 0)
	body := map[string]any{"request_ids": []string{flagged.Items[0].ID}, "reason": "overcharge", "statement": "重试后实际扣费与平台估算不符"}
	request(buyer, "POST", create, body, 201).Decode(t, &opened)
	if opened.Status.Code() != "seller_reply" || opened.SellerReplyDue == nil || opened.ID == "" || opened.DisputeNo == "" {
		t.Fatalf("missing seller reply deadline: %+v", opened)
	}
	buy, sell, admin := create+"/"+opened.ID, "/api/console/sell/disputes/"+opened.ID, "/api/admin/disputes/"+opened.ID
	body["request_ids"] = []string{retry.RequestID}
	request(buyer, "POST", create, body, 409)
	request(buyer, "GET", checks, nil, 200).Decode(t, &flagged)
	if len(flagged.Items) != 0 {
		t.Fatalf("already disputed charge: %+v", flagged)
	}
	receipt(base, "seller_reply", 0)
	s := readCase(seller, sell).Items[0].SellerTrade
	if s == nil || int16(s.Holds)&enum.HoldDispute == 0 || s.Income != 66_240 || s.Fee != 5_760 {
		t.Fatalf("seller hold: %+v", s)
	}
	// 字符估算存在偏差，不能直接证明误计费。
	a := readCase(ops, admin)
	var triage dispute.Triage
	if err := json.Unmarshal(a.AutoTriage, &triage); err != nil || triage.Action != "forward" || len(triage.Items) != 1 ||
		triage.Items[0].Proven || !slices.Contains(triage.Items[0].Anomalies, dispute.AnomTokensEstim) {
		t.Fatalf("triage: %s", a.AutoTriage)
	}
	reply := map[string]any{"decision": "agree_partial", "refund_amount_micros": partial, "reply": "先退部分费用"}
	request(seller, "POST", sell+"/reply", reply, 200)
	request(seller, "POST", sell+"/reply", reply, 409)
	b := readCase(buyer, buy)
	if b.Status.Code() != "arbitrating" || b.SellerOffer == nil || b.SellerOffer.BuyerDeadline == nil || b.SellerOffer.BuyerResponse != nil || b.Items[0].RefundedMicros != partial {
		t.Fatalf("partial refund: %+v", b)
	}
	receipt(base, "arbitrating", partial)
	decision := map[string]any{"decision": "full_refund", "basis": "双方确认重试计量有误", "evidence_refs": []string{"metering_diff", "seller_material"}}
	request(ops, "POST", admin+"/decide", decision, 409)
	request(buyer, "POST", buy+"/offer", map[string]bool{"accept": false}, 200)
	if pending := readCase(ops, admin); pending.DecisionReminder == nil || pending.Items[0].RefundedMicros != partial {
		t.Fatalf("waiting for operator: %+v", pending)
	}
	request(ops, "POST", admin+"/decide", decision, 200)
	request(ops, "POST", admin+"/decide", decision, 409)

	b = readCase(buyer, buy)
	if b.Status.Code() != "full_refund" || b.RefundMicros == nil || *b.RefundMicros != cost || b.Items[0].Active || b.Items[0].RefundedMicros != cost {
		t.Fatalf("final decision: %+v", b)
	}
	var events []string
	for _, ev := range b.Events {
		if ev.ActorID != nil || ev.ActorName != nil {
			t.Fatal("internal staff identity on buyer timeline")
		}
		events = append(events, ev.Kind)
	}
	if !slices.Equal(events, []string{dispute.EvCreated, dispute.EvForwarded, dispute.EvSellerReplied, dispute.EvSellerAgreed, dispute.EvOfferContested, dispute.EvDecided}) {
		t.Fatalf("buyer timeline: %v", events)
	}
	s = readCase(seller, sell).Items[0].SellerTrade
	if s == nil || int16(s.Holds)&enum.HoldDispute != 0 || s.Reversals != -66_240 {
		t.Fatalf("seller reversal: %+v", s)
	}
	request(buyer, "POST", create, body, 409)
	receipt(base, "full_refund", cost)
	receipt(other, "", 0)
	if k.Count(`SELECT count(*) FROM wallets WHERE user_id=$1 AND cash_refundable=928000 AND cash_transferred=12000`, buyer.ID) != 1 ||
		k.Count(`SELECT count(*) FROM settlement_entries WHERE type=$1`, enum.EntryReversal) != 2 {
		t.Fatal("expected only the original charge to be reversed in two steps")
	}
}
