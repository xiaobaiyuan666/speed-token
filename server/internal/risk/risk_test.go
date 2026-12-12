package risk

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/settlement/settletest"
	"speedtoken/server/internal/verification"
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

var (
	fin = settlement.Staff{ID: 41, Role: enum.RoleFinance}
	sup = settlement.Staff{ID: 42, Role: enum.RoleSuper}
)

func payout(k *settletest.Kit, user int64, hash string) {
	k.Exec(`INSERT INTO payout_accounts (id, user_id, holder_name, account_no_enc, account_no_tail, account_no_hash, bank_name, account_kind, status)
		VALUES ($1, $2, 'x', '\x00', '1234', $3, '招商银行', 2, 2)`, ids.New(), user, hash)
}

func TestMatchPairFourSignals(t *testing.T) {
	k := settletest.New(t)
	s := k.User(enum.KYCEnterprise, "S", true)
	b := k.User(enum.KYCIndividual, "B", false)
	ms, err := riskcore.MatchPair(k.Ctx, k.DB, b, s)
	if err != nil || len(ms) != 0 {
		t.Fatalf("no relation expected: %v %v", ms, err)
	}
	payout(k, s, "acct-1")
	payout(k, b, "acct-1")
	k.Exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 3, 'pay-9'), ($3, $4, 3, 'pay-9')`, ids.New(), s, ids.New(), b)
	ms, _ = riskcore.MatchPair(k.Ctx, k.DB, b, s)
	got := map[int16]bool{}
	for _, m := range ms {
		got[m.Signal] = true
	}
	if !got[enum.RelPayoutAcct] || !got[enum.RelPayerAcct] || got[enum.RelIdentity] {
		t.Fatalf("%v", ms)
	}
	// 设备指纹只进抽查清单
	k.Exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 1, 'dev'), ($3, $4, 1, 'dev')`, ids.New(), s, ids.New(), b)
	soft, _ := riskcore.SoftMatches(k.Ctx, k.DB, b, s)
	if len(soft) != 1 || soft[0].Signal != enum.RelDevice {
		t.Fatalf("%v", soft)
	}
}

func TestScanHoldConfirmReverse(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	seller := k.User(enum.KYCEnterprise, "S", true)
	buyer := k.User(enum.KYCIndividual, "B", false)
	clean := k.User(enum.KYCIndividual, "C", false)
	payout(k, seller, "same")
	payout(k, buyer, "same")
	e1, _, _ := k.Deal(seller, buyer, 20_000_000, settletest.BJ(2026, 10, 25, 1))
	e2, _, _ := k.Deal(seller, clean, 10_000_000, settletest.BJ(2026, 10, 25, 2))
	k.Post()
	held, rev, err := r.ScanRelated(k.Ctx, 60)
	if err != nil || held != 1 || rev != 0 {
		t.Fatalf("scan held=%d rev=%d err=%v", held, rev, err)
	}
	if k.Int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e1)&int64(enum.HoldRelatedParty) == 0 ||
		k.Int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e2) != 0 {
		t.Fatal("only related pair should be held")
	}
	// 重复扫描幂等
	if held, _, _ := r.ScanRelated(k.Ctx, 60); held != 0 {
		t.Fatal("rescan should not re-hold")
	}
	k.Clk.Set(settletest.BJ(2026, 11, 10, 3))
	k.Release()
	if b := k.Balances(seller); b.Pending == 0 || b.Payable == 0 {
		t.Fatalf("held entry stays pending, clean one releases: %+v", b)
	}
	var linkID int64
	if err := k.DB.QueryRow(k.Ctx, `SELECT id FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2`, buyer, seller).Scan(&linkID); err != nil {
		t.Fatal(err)
	}
	// 单管理员模式下财务发起确认即生效（不再有「关联交易复核」那一步），同一事务关闭对应的风控事件
	k.Exec(`UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`)
	if n := k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code = 'related_party' AND status = 1 AND dedupe_key = $1`, "link:"+ids.Format(ids.RelatedParty, linkID)); n != 1 {
		t.Fatalf("related_party event before decision %d", n)
	}
	l, err := r.RequestLinkAction(k.Ctx, fin, linkID, linkConfirm, "同一收款账户，确认关联")
	if err != nil || l.Status != enum.RiskStatus(enum.RiskConfirmed) || l.ReversedN != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := r.RequestLinkAction(k.Ctx, fin, linkID, linkDismiss, "x"); code(err) != "conflict" {
		t.Fatal("decided link cannot be requested again")
	}
	if n := k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code = 'related_party' AND status = 2 AND dedupe_key = $1`, "link:"+ids.Format(ids.RelatedParty, linkID)); n != 1 {
		t.Fatalf("related_party event should be confirmed with the link, got %d", n)
	}
	if n := k.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = $1`, ids.Format(ids.RelatedParty, linkID)); n != 1 {
		t.Fatalf("one-step audit %d", n)
	}
	// 全额冲正：卖家不结算，买家按原来源退回
	if k.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, buyer) != 20_000_000 {
		t.Fatal("buyer refund")
	}
	if b := k.Balances(seller); b.Pending != 0 {
		t.Fatalf("related income clawed back: %+v", b)
	}
	// 已确认的对子：之后的新成交扫描时直接冲正
	k.Deal(seller, buyer, 5_000_000, settletest.BJ(2026, 11, 9, 2))
	k.Post()
	if _, rev, err := r.ScanRelated(k.Ctx, 60); err != nil || rev != 1 {
		t.Fatalf("new deal of confirmed pair should be reversed: %d %v", rev, err)
	}
	k.Invariants()
}

func TestDismissReleasesHold(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	seller := k.User(enum.KYCEnterprise, "S", true)
	buyer := k.User(enum.KYCIndividual, "B", false)
	payout(k, seller, "same")
	payout(k, buyer, "same")
	e, _, _ := k.Deal(seller, buyer, 20_000_000, settletest.BJ(2026, 10, 25, 1))
	k.Post()
	if _, _, err := r.ScanRelated(k.Ctx, 60); err != nil {
		t.Fatal(err)
	}
	var linkID int64
	_ = k.DB.QueryRow(k.Ctx, `SELECT id FROM related_party_links`).Scan(&linkID)
	// 单管理员模式关着（测试默认）：仍是发起 → 另一位超管复核两步（代码路径保留）
	if _, err := r.RequestLinkAction(k.Ctx, fin, linkID, linkDismiss, "兄弟公司共用账户已核实为正常采购"); err != nil {
		t.Fatal(err)
	}
	if k.Int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e) == 0 {
		t.Fatal("two-step: request alone must not release hold")
	}
	if _, err := r.ReviewLinkAction(k.Ctx, settlement.Staff{ID: 41, Role: enum.RoleSuper}, linkID, linkDismiss, "approve", ""); code(err) != "forbidden" {
		t.Fatal("applicant cannot review when single-admin is off")
	}
	if _, err := r.ReviewLinkAction(k.Ctx, sup, linkID, linkConfirm, "approve", ""); code(err) != "conflict" {
		t.Fatal("review must match pending action")
	}
	if _, err := r.ReviewLinkAction(k.Ctx, sup, linkID, linkDismiss, "approve", ""); err != nil {
		t.Fatal(err)
	}
	if n := k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code = 'related_party' AND status = 1`); n != 0 {
		t.Fatalf("related_party event should close with the dismissed link, %d pending", n)
	}
	if k.Int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e) != 0 {
		t.Fatal("dismiss should release hold")
	}
	// 已排除的线索：再扫描不再暂挂
	if held, _, _ := r.ScanRelated(k.Ctx, 60); held != 0 {
		t.Fatal("dismissed link must not re-hold")
	}
	k.Invariants()
}

func TestCheckTransfer(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	k.Exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.User(enum.KYCIndividual, "S", true)
	related := k.User(enum.KYCIndividual, "R", false)
	big := k.User(enum.KYCIndividual, "B", false)
	small := k.User(enum.KYCIndividual, "M", false)
	payout(k, seller, "same")
	payout(k, related, "same")
	k.Deal(seller, related, 10_000_000, settletest.BJ(2026, 10, 20, 1))
	k.Deal(seller, big, 90_000_000, settletest.BJ(2026, 10, 20, 2))
	k.Deal(seller, small, 10_000_000, settletest.BJ(2026, 10, 20, 3))
	k.Post()
	k.Clk.Set(settletest.BJ(2026, 10, 30, 3))
	k.Release()
	var res *TransferCheck
	if err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		var err error
		res, err = r.CheckTransfer(k.Ctx, tx, seller, 1_000_000_000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if res.HeldEntries != 1 || !res.NeedReview || res.MaxBuyerPPM < 800_000 {
		t.Fatalf("%+v", res)
	}
	free, _ := settlement.FreePayable(k.Ctx, k.DB, seller)
	if free != k.Int64(`SELECT sum(seller_income) FROM settlement_entries WHERE seller_id = $1 AND buyer_id <> $2`, seller, related) {
		t.Fatalf("related income excluded from transferable: %d", free)
	}
	k.Invariants()
}

func TestSuspectListAndKeySpike(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(enum.KYCEnterprise, "A", true)
	b := k.User(enum.KYCEnterprise, "B", true)
	k.Exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 2, 'ip1'), ($3, $4, 2, 'ip1')`, ids.New(), a, ids.New(), b)
	k.Deal(a, b, 1_000_000, settletest.BJ(2026, 10, 30, 1))
	k.Deal(b, a, 1_000_000, settletest.BJ(2026, 10, 30, 2))
	k.Post()
	links, wash, err := r.SuspectList(k.Ctx, 35)
	if err != nil || links != 2 || wash != 1 {
		t.Fatalf("links=%d wash=%d err=%v", links, wash, err)
	}
	if k.Int64(`SELECT count(*) FROM settlement_entries WHERE hold_flags <> 0`) != 0 {
		t.Fatal("soft signals must not hold")
	}
	// Key 用量突增：近 10 分钟 30 元，过去 7 天没有用量
	now := k.Clk.Now()
	for i := 0; i < 3; i++ {
		k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, usage_source, call_type, buyer_cost, paid_by_cash_refundable,
			billing_state, request_time, source, api_key_id) VALUES ($1, $2, $3, $4, 'gpt-4o', 1, 1, 10000000, 10000000, 1, $5, 1, 99)`,
			ids.New(), ids.NewRequestID(), a, b, now.Add(-time.Duration(i+1)*time.Minute))
	}
	n, err := r.KeySpike(k.Ctx)
	if err != nil || n != 1 {
		t.Fatalf("spike %d %v", n, err)
	}
	if n, _ := r.KeySpike(k.Ctx); n != 0 {
		t.Fatal("deduped within the hour")
	}
	var evID int64
	_ = k.DB.QueryRow(k.Ctx, `SELECT id FROM risk_events WHERE rule_code = 'key_usage_spike'`).Scan(&evID)
	if _, err := r.ReviewEvent(k.Ctx, 5, evID, "confirmed", ""); code(err) != "invalid_request" {
		t.Fatal("note required")
	}
	ev, err := r.ReviewEvent(k.Ctx, 5, evID, "dismissed", "买家确认是批量任务")
	if err != nil || ev.Status != enum.RiskStatus(enum.RiskDismissed) {
		t.Fatal(err)
	}
	if _, err := r.ReviewEvent(k.Ctx, 5, evID, "confirmed", "x"); code(err) != "conflict" {
		t.Fatal("review once")
	}
}

func TestSellerEventsHideEvidence(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	seller := k.User(enum.KYCEnterprise, "S", true)
	if _, _, err := riskcore.RecordEvent(k.Ctx, k.DB, riskcore.Event{RuleCode: riskcore.RuleConcentration, SubjectType: enum.SubjectUser,
		SubjectID: seller, Action: enum.RiskPauseSettlement, Evidence: map[string]any{"hit_buyers": []string{"usr_secret"}}}); err != nil {
		t.Fatal(err)
	}
	k.Exec(`INSERT INTO egress_denied_logs (id, host, port, ip, reason) VALUES ($1, 'evil.example', 443, '10.0.0.1', 'private_ip')`, ids.New())
	req := httptest.NewRequest("GET", "/api/console/sell/risk-events", nil).WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: seller}))
	rec := httptest.NewRecorder()
	httpx.Handle(r.handleSellerEvents).ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "usr_secret") || !strings.Contains(rec.Body.String(), `"rule_code":"buyer_concentration"`) ||
		!strings.Contains(rec.Body.String(), `"action":"pause_settlement"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	req = httptest.NewRequest("GET", "/api/admin/egress/denied?host=EVIL.example", nil).WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 1, Role: enum.RoleOperator}))
	rec = httptest.NewRecorder()
	httpx.Handle(r.handleEgressDenied).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ip":"10.0.0.1"`) || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestRelatedReversalExcludedFromMarketStats(t *testing.T) {
	k := settletest.New(t)
	seller := k.User(enum.KYCEnterprise, "S", true)
	buyer := k.User(enum.KYCIndividual, "B", false)
	e, _, _ := k.Deal(seller, buyer, 3_000_000, settletest.BJ(2026, 11, 12, 10)) // listing 42，in 100 + out 200 token
	// 固定日期的行情样本不依赖数据库当天的分区窗口。
	k.Exec(`CREATE TABLE IF NOT EXISTS listing_stats_5m_20261112 PARTITION OF listing_stats_5m
		FOR VALUES FROM ('2026-11-12 00:00:00+00') TO ('2026-11-13 00:00:00+00')`)
	k.Exec(`INSERT INTO listing_stats_5m (listing_id, bucket_start, req_n, success_n, in_tokens, out_tokens)
		VALUES (42, date_bin('5 minutes', $1::timestamptz, TIMESTAMPTZ '2000-01-01 00:00:00+00'), 1, 1, 100, 200)`, settletest.BJ(2026, 11, 12, 10))
	k.Post()
	if err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		_, err := k.S.CreateReversal(k.Ctx, tx, settlement.ReversalInput{EntryID: e, Reason: enum.ReverseRelatedParty, RefundBuyer: true})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := k.Int64(`SELECT reversed_related_n * 1000 + reversed_related_tokens FROM listing_stats_5m WHERE listing_id = 42`); n != 1300 {
		t.Fatalf("stats %d", n)
	}
	// kyc 记的双向关联
	if err := RecordIdentityRelation(k.Ctx, k.DB, seller, buyer, enum.RelIdentity, "实名主体相同"); err != nil {
		t.Fatal(err)
	}
	if k.Int64(`SELECT count(*) FROM related_party_links WHERE signal = 1`) != 2 {
		t.Fatal("two directions")
	}
	// verification 的 RaiseRisk 钩子
	if err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		return raiseFromVerification(k.Ctx, tx, verification.RiskEvent{RuleCode: "fingerprint_gray", ListingID: 42, Action: enum.RiskPauseListing})
	}); err != nil {
		t.Fatal(err)
	}
	if k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code = 'fingerprint_gray' AND subject_type = 3`) != 1 {
		t.Fatal("hook event")
	}
}
