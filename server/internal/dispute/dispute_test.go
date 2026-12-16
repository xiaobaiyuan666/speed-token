package dispute

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement/settletest"
)

func code(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return string(he.Code)
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestAllocate(t *testing.T) {
	got := Allocate(100, []int64{50, 30, 21})
	var sum int64
	for i, v := range got {
		sum += v
		if v > []int64{50, 30, 21}[i] {
			t.Fatal(got)
		}
	}
	if sum != 100 {
		t.Fatalf("%v", got)
	}
	if v := Allocate(1_000_000_000_000_000, []int64{9_000_000_000_000_000, 1}); v[0]+v[1] != 1_000_000_000_000_000 {
		t.Fatalf("large values %v", v)
	}
}

func TestAddWorkdays(t *testing.T) {
	fri := time.Date(2026, 11, 13, 10, 0, 0, 0, clock.Shanghai) // 周五
	if got := AddWorkdays(fri.UTC(), 3).In(clock.Shanghai); got.Day() != 18 || got.Weekday() != time.Wednesday {
		t.Fatal(got)
	}
}

type env struct {
	*settletest.Kit
	d                    *Service
	seller, buyer, other int64
	e1, e2               int64
	r1, r2               string
}

func setup(t *testing.T) *env {
	k := settletest.New(t)
	e := &env{Kit: k, d: New(k.S, nil)}
	e.seller = k.User(enum.KYCEnterprise, "seller", true)
	e.buyer = k.User(enum.KYCIndividual, "buyer", false)
	e.other = k.User(enum.KYCIndividual, "other", false)
	e.e1, _, e.r1 = k.Deal(e.seller, e.buyer, 10_000_000, settletest.BJ(2026, 10, 30, 10))
	e.e2, _, e.r2 = k.Deal(e.seller, e.buyer, 5_000_000, settletest.BJ(2026, 10, 30, 11))
	k.Post()
	// 下面这些老用例走「运营初筛」路径（生产里只在关联方、熔断时出现）：跳过系统初筛；自动化用例见 auto_test.go，用 e.auto() 打开
	e.d.manualTriage = true
	return e
}

func (e *env) hold(entry int64) int64 {
	return e.Int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, entry)
}

func TestCreateValidation(t *testing.T) {
	e := setup(t)
	ctx := e.Ctx
	// 不是本人的请求
	if _, err := e.d.Create(ctx, e.other, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge}); code(err) != "not_found" {
		t.Fatalf("other buyer: %v", err)
	}
	// 跨卖家
	seller2 := e.User(enum.KYCEnterprise, "seller2", true)
	_, _, r3 := e.Deal(seller2, e.buyer, 1_000_000, settletest.BJ(2026, 10, 30, 12))
	e.Post()
	if _, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, r3}, Reason: enum.DisputeOvercharge}); code(err) != "invalid_request" {
		t.Fatalf("cross seller: %v", err)
	}
	// 超过争议期限
	_, _, old := e.Deal(e.seller, e.buyer, 1_000_000, settletest.BJ(2026, 10, 20, 12))
	e.Post()
	if _, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{old}, Reason: enum.DisputeOvercharge}); code(err) != "conflict" {
		t.Fatalf("window: %v", err)
	}
	d, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeAbnormal, Statement: "截断"})
	if err != nil {
		t.Fatal(err)
	}
	if d.AmountMicros != 15_000_000 || len(d.Items) != 2 || d.Status != enum.DisputeStatus(enum.DisputeOpen) {
		t.Fatalf("%+v", d)
	}
	if e.hold(e.e1)&int64(enum.HoldDispute) == 0 || e.hold(e.e2)&int64(enum.HoldDispute) == 0 {
		t.Fatal("entries should be held")
	}
	// 同一请求不能有两笔进行中的争议
	if _, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge}); code(err) != "conflict" {
		t.Fatalf("duplicate: %v", err)
	}
	// 争议中的明细不转可用
	e.Clk.Set(settletest.BJ(2026, 11, 10, 3))
	e.Release()
	if e.Int64(`SELECT count(*) FROM settlement_entries WHERE id IN ($1, $2) AND released_at IS NULL`, e.e1, e.e2) != 2 {
		t.Fatal("disputed entries must not release")
	}
	// 撤回：解除暂挂，随后转可用
	id, _ := ids.Parse(ids.Dispute, d.ID)
	w, err := e.d.Withdraw(ctx, e.buyer, id)
	if err != nil || w.Status != enum.DisputeStatus(enum.DisputeWithdrawn) {
		t.Fatal(err)
	}
	if e.hold(e.e1) != 0 {
		t.Fatal("hold not released on withdraw")
	}
	if e.Int64(`SELECT count(*) FROM settlement_entries WHERE id IN ($1, $2) AND released_at IS NOT NULL`, e.e1, e.e2) != 2 {
		t.Fatal("released after withdraw")
	}
	if _, err := e.d.Withdraw(ctx, e.buyer, id); code(err) != "conflict" {
		t.Fatal("withdraw twice")
	}
	e.Invariants()
}

func TestFullFlowPartialRefundAndAppeal(t *testing.T) {
	e := setup(t)
	ctx := e.Ctx
	d, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeQuality})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	// 无证据不能退款
	if _, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "full_refund", Basis: "x"}); code(err) != "invalid_request" {
		t.Fatal("refund requires evidence")
	}
	// 初筛通过 → 待卖家回应
	d, err = e.d.Decide(ctx, 5, id, DecideInput{Decision: "forward", Basis: "需卖家说明"})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) || d.SellerReplyDue == nil {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "reject", Basis: "x"}); code(err) != "conflict" {
		t.Fatal("cannot decide while waiting for seller")
	}
	// 卖家看不到买家身份
	sv, err := e.d.dto(ctx, e.DB, mustLoad(t, e, id), AsSeller)
	if err != nil || sv.BuyerID != nil || sv.SellerName != nil || sv.BuyerName != nil {
		t.Fatal("seller view must hide buyer")
	}
	// 买家看卖家展示名；管理端看双方名称（无实名、无展示名时为脱敏手机号）
	if _, err := e.DB.Exec(ctx, `UPDATE users SET nickname = '启明云' WHERE id = $1`, e.seller); err != nil {
		t.Fatal(err)
	}
	if bv, err := e.d.dto(ctx, e.DB, mustLoad(t, e, id), AsBuyer); err != nil || bv.SellerName == nil || *bv.SellerName != "启明云" || bv.BuyerName != nil {
		t.Fatalf("buyer view names %+v %v", bv, err)
	}
	if av, err := e.d.dto(ctx, e.DB, mustLoad(t, e, id), AsAdmin); err != nil || av.BuyerName == nil || av.SellerAdminName == nil {
		t.Fatalf("admin view names %+v %v", av, err)
	}
	if _, err := e.d.Reply(ctx, e.other, id, "x", nil); code(err) != "not_found" {
		t.Fatal("only the seller can reply")
	}
	d, err = e.d.Reply(ctx, e.seller, id, "上游正常", nil)
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeArbitrating) {
		t.Fatal(err)
	}
	if _, err := e.d.Reply(ctx, e.seller, id, "again", nil); code(err) != "conflict" {
		t.Fatal("reply only once")
	}
	var repliedAt *time.Time // 记下回应时间，买家待办据此判断回应后有没有补过材料
	if err := e.DB.QueryRow(ctx, `SELECT seller_replied_at FROM disputes WHERE id = $1`, id).Scan(&repliedAt); err != nil || repliedAt == nil {
		t.Fatalf("seller_replied_at %v %v", repliedAt, err)
	}
	// 部分退款 6 元：按两项可退比例分配
	d, err = e.d.Decide(ctx, 5, id, DecideInput{Decision: "partial_refund", Basis: "截断部分", EvidenceRefs: []string{"status_latency"}, RefundAmount: 6_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != enum.DisputeStatus(enum.DisputePartialRefund) || *d.RefundMicros != 6_000_000 {
		t.Fatalf("%+v", d)
	}
	if v := e.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, e.buyer); v != 6_000_000 {
		t.Fatalf("buyer refund %d", v)
	}
	if e.Int64(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reversal_reason = $1`, enum.ReverseDispute) != 2 {
		t.Fatal("two reversals expected")
	}
	if e.hold(e.e1) != 0 || e.hold(e.e2) != 0 {
		t.Fatal("holds released at terminal state")
	}
	// 复核：买家申请一次；超管把部分退款改为全额
	if _, err := e.d.RequestAppeal(ctx, e.buyer, id, AsBuyer, ""); code(err) != "invalid_request" {
		t.Fatal("reason required")
	}
	if _, err := e.d.RequestAppeal(ctx, e.buyer, id, AsBuyer, "应全额"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.RequestAppeal(ctx, e.buyer, id, AsBuyer, "again"); code(err) != "conflict" {
		t.Fatal("appeal once per side")
	}
	d, err = e.d.AppealDecide(ctx, 9, id, AppealDecideInput{Conclusion: "证据充分", Decision: "full_refund"})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeFullRefund) || *d.RefundMicros != 15_000_000 {
		t.Fatalf("%+v %v", d, err)
	}
	if v := e.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, e.buyer); v != 15_000_000 {
		t.Fatalf("buyer total refund %d", v)
	}
	if _, err := e.d.AppealDecide(ctx, 9, id, AppealDecideInput{Conclusion: "again", Decision: "maintain"}); code(err) != "conflict" {
		t.Fatal("appeal decided only once")
	}
	if _, err := e.d.RequestAppeal(ctx, e.seller, id, AsSeller, "不服"); code(err) != "conflict" {
		t.Fatal("no appeal after super review")
	}
	// 卖家应结 = 原收入 − 冲正收入（全额退款后为 0）
	e.Clk.Set(settletest.BJ(2026, 11, 10, 3))
	e.Release()
	if b := e.Balances(e.seller); b.Payable != 0 || b.Pending != 0 {
		t.Fatalf("full refund leaves nothing: %+v", b)
	}
	e.Invariants()
}

func mustLoad(t *testing.T, e *env, id int64) *row {
	r, err := e.d.load(e.Ctx, e.DB, id, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReplyDeadlineDoesNotAutoDecide(t *testing.T) {
	e := setup(t)
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAdulterated})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	// 疑似掺假：受理时加跑指纹抽检；listing 不存在时只记日志，不影响受理
	if _, err := e.d.Decide(e.Ctx, 5, id, DecideInput{Decision: "forward", Basis: "转卖家"}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(49 * time.Hour)
	moved, _, err := e.d.ReplyDeadline(e.Ctx)
	if err != nil || moved != 1 {
		t.Fatalf("moved %d %v", moved, err)
	}
	r := mustLoad(t, e, id)
	if r.Status != enum.DisputeArbitrating || r.Refund != nil || !strings.Contains(string(r.Evidence), "seller_no_reply") {
		t.Fatalf("%+v", r)
	}
	if e.hold(e.e1)&int64(enum.HoldDispute) == 0 {
		t.Fatal("still held until decided")
	}
	if _, err := e.d.Reply(e.Ctx, e.seller, id, "late", nil); code(err) != "conflict" {
		t.Fatal("late reply rejected")
	}
	// 初筛直接全额退款路径（另一笔）
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeOvercharge})
	if err == nil {
		id2, _ := ids.Parse(ids.Dispute, d2.ID)
		if _, err := e.d.Decide(e.Ctx, 5, id2, DecideInput{Decision: "full_refund", Basis: "重复计费", EvidenceRefs: []string{"metering_diff"}}); err != nil {
			t.Fatal(err)
		}
	} else if code(err) != "conflict" { // 时钟已推进，超过争议期限时也是 409
		t.Fatal(err)
	}
	// 裁决超期升级
	e.Clk.Advance(10 * 24 * time.Hour)
	if _, esc, err := e.d.ReplyDeadline(e.Ctx); err != nil || esc == 0 {
		t.Fatalf("escalate %d %v", esc, err)
	}
	e.Invariants()
}

// 发起争议与观察期届满用同一把行锁互斥：并发时要么先暂挂（不转可用），要么先转可用再被暂挂退回 pending；不会两边都生效。
func TestDisputeVsReleaseRace(t *testing.T) {
	for i := 0; i < 3; i++ {
		e := setup(t)
		e.Clk.Set(settletest.BJ(2026, 11, 6, 9)) // 仍在争议期内；release_at 早于 cutoff 以制造竞争
		e.Exec(`UPDATE settlement_entries SET release_at = $1`, settletest.BJ(2026, 11, 5, 0))
		var wg sync.WaitGroup
		var cerr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, cerr = e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
		}()
		go func() { defer wg.Done(); _, _ = e.S.ReleaseDue(e.Ctx, 0) }()
		wg.Wait()
		if cerr != nil {
			t.Fatal(cerr)
		}
		var released *time.Time
		if err := e.DB.QueryRow(e.Ctx, `SELECT released_at FROM settlement_entries WHERE id = $1`, e.e1).Scan(&released); err != nil {
			t.Fatal(err)
		}
		if released != nil {
			t.Fatal("disputed entry must not stay released")
		}
		inc1 := e.Int64(`SELECT seller_income FROM settlement_entries WHERE id = $1`, e.e1)
		if b := e.Balances(e.seller); b.Pending != inc1 {
			t.Fatalf("disputed income should be in pending: %+v", b)
		}
		e.Invariants()
	}
}

func TestHTTPCreateAndList(t *testing.T) {
	e := setup(t)
	body := `{"request_ids":["` + e.r1 + `"],"reason":"overcharge","statement":"多扣了"}`
	req := httptest.NewRequest("POST", "/api/console/buy/disputes", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: e.buyer}))
	rec := httptest.NewRecorder()
	httpx.Handle(e.d.handleCreate).ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["status"] != "open" || out["reason"] != "overcharge" {
		t.Fatalf("%v", out)
	}
	// 卖家列表：不返回 buyer_id
	req = httptest.NewRequest("GET", "/api/console/sell/disputes", nil)
	req = req.WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: e.seller}))
	rec = httptest.NewRecorder()
	httpx.Handle(e.d.handleList(AsSeller)).ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "buyer_id") || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// 管理端空筛选
	req = httptest.NewRequest("GET", "/api/admin/disputes?status=full_refund", nil)
	req = req.WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 5, Role: enum.RoleOperator}))
	rec = httptest.NewRecorder()
	httpx.Handle(e.d.handleList(AsAdmin)).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// 两笔同秒、同模型、同价的成交，只对其中一笔裁决部分退款。
func TestSellerDisputeTradeLink(t *testing.T) {
	e := setup(t)
	_, uid, rid := e.Deal(e.seller, e.buyer, 10_000_000, settletest.BJ(2026, 10, 30, 10))
	e.Exec(`UPDATE usage_records SET base_request_id=$1, litellm_call_id=$2 WHERE id=$3`, rid, rid+".2", uid)
	e.Post()
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{rid, rid + ".2"}, Reason: enum.DisputeOvercharge}); code(err) != "invalid_request" {
		t.Fatalf("retry alias should not duplicate the dispute item: %v", err)
	}
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{rid}, Reason: enum.DisputeOvercharge})
	if err != nil {
		t.Fatal(err)
	}
	get := func(v Viewer, user int64, want int) DTO {
		t.Helper()
		req := httptest.NewRequest("GET", "/disputes/"+d.ID, nil)
		req.SetPathValue("id", d.ID)
		req = req.WithContext(auth.WithUser(e.Ctx, &auth.Session{SubjectID: user}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleGet(v)).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("get %d: %s", rec.Code, rec.Body)
		}
		var res DTO
		if want == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if len(res.Items) != 1 || res.Items[0].RequestID != rid {
				t.Fatalf("wrong call %+v", res.Items)
			}
		}
		return res
	}
	get(AsSeller, e.other, 404)
	if get(AsBuyer, e.buyer, 200).Items[0].SellerTrade != nil {
		t.Fatal("buyer received seller breakdown")
	}
	sale := get(AsSeller, e.seller, 200)
	tr := sale.Items[0].SellerTrade
	if tr == nil || tr.UsageID != ids.Format(ids.UsageRecord, uid) || int16(tr.Holds)&enum.HoldDispute == 0 || tr.Income != 9_200_000 || tr.Fee != 800_000 || tr.Reversals != 0 || sale.BuyerID != nil || sale.Items[0].EntryID != nil {
		t.Fatalf("bad seller trade %+v", tr)
	}
	if _, err = e.d.Decide(e.Ctx, 5, e.did(d), DecideInput{Decision: "forward", Basis: "核对计费"}); err != nil {
		t.Fatal(err)
	}
	if _, err = e.d.Reply(e.Ctx, e.seller, e.did(d), "已核对", nil); err != nil {
		t.Fatal(err)
	}
	_, err = e.d.Decide(e.Ctx, 5, e.did(d), DecideInput{Decision: "partial_refund", Basis: "核对成交", EvidenceRefs: []string{"metering_diff"}, RefundAmount: 2_000_000})
	if err != nil {
		t.Fatal(err)
	}
	item := get(AsSeller, e.seller, 200).Items[0]
	tr = item.SellerTrade
	if item.RefundedMicros != 2_000_000 || tr == nil || tr.Reversals != -1_840_000 || tr.Holds != 0 {
		t.Fatalf("refund=%d, trade=%+v", item.RefundedMicros, tr)
	}
	if e.Int64(`SELECT count(*) FROM settlement_entries WHERE reverses_entry_id=$1`, e.e1) != 0 {
		t.Fatal("other call reversed")
	}
	e.Invariants()
}

func TestDisputeYuan(t *testing.T) {
	for micros, want := range map[int64]string{0: "0.00", 1: "0.000001", 4160: "0.00416", 20000: "0.02", 72000: "0.072", 1234567: "1.234567"} {
		if got := disputeYuan(micros); got != want {
			t.Errorf("disputeYuan(%d) = %q, want %q", micros, got, want)
		}
	}
}
