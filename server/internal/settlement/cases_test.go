package settlement

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 卖家认定程序的数据库回归测试。

var (
	caseOps   = Staff{ID: 31, Role: enum.RoleOperator}
	caseOps2  = Staff{ID: 32, Role: enum.RoleOperator}
	caseFin   = Staff{ID: 33, Role: enum.RoleFinance}
	caseSup   = Staff{ID: 34, Role: enum.RoleSuper}
	caseSup2  = Staff{ID: 35, Role: enum.RoleSuper}
	caseFirst = httpx.Page{Page: 1, PageSize: 20}
)

// listingOf 给卖家建一个在售挂牌。
func (k *kit) listingOf(seller int64) int64 {
	k.t.Helper()
	asset, listing := ids.New(), ids.New()
	k.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('case-model', 'c', 'x', 2, 1, 1, 1, 1, 1) ON CONFLICT DO NOTHING`)
	k.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, 'A', 'https://r.example.com', 'r.example.com', '\x00', '\x00', 'v1', $3)`, asset, seller, ids.RandomToken(10))
	k.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status)
		VALUES ($1, $2, $3, 'case-model', 'c', 1, 2, $4, 4)`, listing, asset, seller, ids.ShortCode())
	return listing
}

// dealOn 同 kit.deal，但用量挂在指定挂牌上。
func (k *kit) dealOn(listing, seller, buyer, gross int64, at time.Time) int64 {
	k.t.Helper()
	fee, income, err := money.Split(money.Micros(gross), 80_000)
	if err != nil {
		k.t.Fatal(err)
	}
	usageID, entryID := ids.New(), ids.New()
	k.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		paid_by_cash_refundable, platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id)
		VALUES ($1, $2, $3, $4, 'case-model', 80000, 1, 1, $5, $5, $6, $7, 1, $8, $8, 1, $9)`,
		usageID, ids.NewRequestID(), buyer, seller, gross, int64(fee), int64(income), at, listing)
	k.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, 2, $8)`, entryID, seller, usageID, buyer, gross, int64(fee), int64(income), at.AddDate(0, 0, 8))
	return entryID
}

func (k *kit) caseHeld(entry int64) bool {
	return k.int64(`SELECT hold_flags & $2 FROM settlement_entries WHERE id = $1`, entry, enum.HoldInvestigation) != 0
}

var caseSample = EvidenceInput{Samples: []CaseSample{{RequestSummary: "问：你是哪个模型（脱敏）", ResponseSummary: "答：我是某小模型",
	Baseline: "官方端点：我是声明的模型", Diff: "自报身份与声明不符，指纹 V5、V6 两次灰区"}}, BaselineVersion: "bsl-2026-10", Note: "取自验真报告"}

// openCase 立案（涉事时段 10 月 1 日～20 日）。
func (k *kit) openCase(listing int64, ev *EvidenceInput) *CaseDTO {
	k.t.Helper()
	c, err := k.s.OpenCase(k.ctx, caseOps, OpenCaseInput{ListingID: listing, Kind: enum.CaseAdulteration, PeriodFrom: bj(2026, 10, 1, 0),
		PeriodTo: bj(2026, 10, 20, 0), Summary: "指纹灰区两次，疑似掺假", Evidence: ev})
	if err != nil {
		k.t.Fatal(err)
	}
	return c
}

func caseID(t *testing.T, c *CaseDTO) int64 {
	t.Helper()
	id, err := ids.Parse(ids.SellerCase, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type caseFix struct {
	seller, buyer, listing, other int64
	e1, e2, e3, e4                int64 // e1、e2 在涉事时段内；e3 在时段外；e4 是同一卖家另一个挂牌
}

func newCaseFix(k *kit) caseFix {
	f := caseFix{seller: k.user(enum.KYCEnterprise, "case-s"+ids.Encode(ids.New()), true), buyer: k.user(enum.KYCIndividual, "case-b"+ids.Encode(ids.New()), false)}
	f.listing, f.other = k.listingOf(f.seller), k.listingOf(f.seller)
	f.e1 = k.dealOn(f.listing, f.seller, f.buyer, 10_000_000, bj(2026, 10, 5, 10))
	f.e2 = k.dealOn(f.listing, f.seller, f.buyer, 20_000_000, bj(2026, 10, 15, 10))
	f.e3 = k.dealOn(f.listing, f.seller, f.buyer, 30_000_000, bj(2026, 10, 25, 10))
	f.e4 = k.dealOn(f.other, f.seller, f.buyer, 40_000_000, bj(2026, 10, 10, 10))
	k.post()
	return f
}

// 立案加暂挂（只动该挂牌涉事时段的成交）、披露前卖家不可见、同一挂牌不能重复立案、只有运营能立案、证据包披露后不能改。
func TestCaseOpenHoldsAndDisclosure(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	if _, err := k.s.OpenCase(k.ctx, caseFin, OpenCaseInput{ListingID: f.listing, Kind: enum.CaseAdulteration, PeriodFrom: bj(2026, 10, 1, 0),
		PeriodTo: bj(2026, 10, 20, 0), Summary: "财务不能立案"}); errCode(err) != "forbidden" {
		t.Fatalf("finance open: %v", err)
	}
	if _, err := k.s.OpenCase(k.ctx, caseOps, OpenCaseInput{ListingID: f.listing, Kind: enum.CaseAdulteration, PeriodFrom: bj(2026, 10, 1, 0),
		PeriodTo: bj(2026, 12, 1, 0), Summary: "时段晚于现在"}); errCode(err) != "invalid_request" {
		t.Fatalf("future period: %v", err)
	}
	c := k.openCase(f.listing, nil)
	id := caseID(t, c)
	if c.Status != enum.CaseStatus(enum.CaseDraft) || c.Entries.Count != 2 || c.Entries.HeldCount != 2 || c.Entries.Gross != 30_000_000 {
		t.Fatalf("open %+v", c.Entries)
	}
	if !k.caseHeld(f.e1) || !k.caseHeld(f.e2) || k.caseHeld(f.e3) || k.caseHeld(f.e4) {
		t.Fatal("只有该挂牌涉事时段的成交打 investigation 暂挂")
	}
	if _, err := k.s.OpenCase(k.ctx, caseOps, OpenCaseInput{ListingID: f.listing, Kind: enum.CaseMetering, PeriodFrom: bj(2026, 10, 1, 0),
		PeriodTo: bj(2026, 10, 2, 0), Summary: "同一挂牌第二条"}); errCode(err) != "conflict" {
		t.Fatalf("dup open: %v", err)
	}
	// 披露前卖家看不到
	if _, err := k.s.SellerCase(k.ctx, f.seller, id); errCode(err) != "not_found" {
		t.Fatalf("seller sees draft: %v", err)
	}
	if items, total, err := k.s.SellerCases(k.ctx, f.seller, CaseFilter{}, caseFirst); err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("seller list draft %d %v", total, err)
	}
	// 暂挂期间观察期届满也不转可用
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE id = ANY($1) AND released_at IS NULL`, []int64{f.e1, f.e2}) != 2 ||
		k.int64(`SELECT count(*) FROM settlement_entries WHERE id = ANY($1) AND released_at IS NOT NULL`, []int64{f.e3, f.e4}) != 2 {
		t.Fatal("held entries must not release; others release")
	}
	// 没有样本不能披露；补证据包后披露
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); errCode(err) != "conflict" {
		t.Fatalf("disclose without samples: %v", err)
	}
	fileKey := "case_evidence/2026/11/fil_x.png"
	k.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256, name) VALUES ($1, $2, $3, 2, 31, 'image/png', 10, 'x', '截图.png')`,
		ids.New(), fileKey, enum.FileCaseEvidence)
	ev := caseSample
	ev.FileKeys = []string{fileKey}
	if _, err := k.s.UpdateEvidence(k.ctx, caseOps, id, EvidenceInput{Samples: []CaseSample{{RequestSummary: "x"}}}, nil); errCode(err) != "invalid_request" {
		t.Fatalf("incomplete sample: %v", err)
	}
	if _, err := k.s.UpdateEvidence(k.ctx, caseOps, id, EvidenceInput{Samples: caseSample.Samples, FileKeys: []string{"nope"}}, nil); errCode(err) != "invalid_request" {
		t.Fatalf("unknown file: %v", err)
	}
	if _, err := k.s.UpdateEvidence(k.ctx, caseOps, id, ev, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.sellerCaseFile(k.ctx, f.seller, id, k.int64(`SELECT id FROM files WHERE key = $1`, fileKey)); errCode(err) != "not_found" {
		t.Fatalf("seller file before disclose: %v", err)
	}
	now := k.s.now()
	d, err := k.s.DiscloseCase(k.ctx, caseOps, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != enum.CaseStatus(enum.CaseDisclosed) || d.AppealDeadline == nil || !d.AppealDeadline.Equal(market.AddWorkdays(now, 5)) || !d.AppealOpen {
		t.Fatalf("disclose %+v", d)
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, f.seller, int16(notify.KindCaseDisclosed)) != 1 {
		t.Fatal("披露要通知卖家")
	}
	sc, err := k.s.SellerCase(k.ctx, f.seller, id)
	if err != nil || len(sc.Evidence.Samples) != 1 || len(sc.Evidence.Files) != 1 || sc.OpenedBy != "" || sc.Can != nil || sc.PauseRef != nil {
		t.Fatalf("seller view %+v %v", sc, err)
	}
	if got := sc.Evidence.Files[0].PreviewURL; got != "/api/console/sell/cases/"+sc.ID+"/files/"+sc.Evidence.Files[0].ID {
		t.Fatalf("seller file url %s", got)
	}
	if _, err := k.s.sellerCaseFile(k.ctx, f.seller, id, k.int64(`SELECT id FROM files WHERE key = $1`, fileKey)); err != nil {
		t.Fatalf("seller file after disclose: %v", err)
	}
	if _, err := k.s.UpdateEvidence(k.ctx, caseOps, id, ev, nil); errCode(err) != "conflict" {
		t.Fatalf("evidence after disclose: %v", err)
	}
	if _, total, _ := k.s.SellerCases(k.ctx, f.seller, CaseFilter{Active: true}, caseFirst); total != 1 {
		t.Fatalf("seller active list %d", total)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE object_type = 'seller_case' AND action IN ('case.open', 'case.evidence', 'case.disclose')`) != 3 {
		t.Fatal("每一步写审计")
	}
	k.invariants()
}

// 申诉期内没申诉不能出结论；要求复测的必须先登记复测；出结论后申诉锁定；截止后没申诉可以直接出结论。
func TestCaseAppealWindowAndRetest(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	id := caseID(t, k.openCase(f.listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); err != nil {
		t.Fatal(err)
	}
	dismiss := ConcludeInput{Result: enum.CaseDismissed, Basis: "复测与官方端点一致，原灰区为网络抖动所致"}
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, dismiss); errCode(err) != "conflict" {
		t.Fatalf("conclude within appeal window without appeal: %v", err)
	}
	if c, _ := k.s.AdminCase(k.ctx, caseOps, id); c.ConcludeBlocker == nil || c.Can.Conclude {
		t.Fatal("conclude blocker")
	}
	other := k.user(enum.KYCIndividual, "case-x", true)
	if _, err := k.s.AppealCase(k.ctx, other, id, AppealInput{Text: "不是我的程序"}); errCode(err) != "not_found" {
		t.Fatalf("other seller appeal: %v", err)
	}
	a, err := k.s.AppealCase(k.ctx, f.seller, id, AppealInput{Text: "上游就是声明的模型，请求复测", RequestRetest: true})
	if err != nil || a.Status != enum.CaseStatus(enum.CaseAppealed) || a.Appeal == nil || !a.Appeal.RequestRetest || !a.RetestPending {
		t.Fatalf("appeal %+v %v", a, err)
	}
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, dismiss); errCode(err) != "conflict" {
		t.Fatalf("conclude before retest: %v", err)
	}
	if _, err := k.s.RegisterRetest(k.ctx, caseOps, id, RetestInput{Result: "bad", Note: "x"}); errCode(err) != "invalid_request" {
		t.Fatalf("bad retest result: %v", err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute)) // 出结论要等申诉期满
	performed := k.s.now().Add(-time.Hour)
	if _, err := k.s.RegisterRetest(k.ctx, caseOps, id, RetestInput{Result: "not_confirmed", Note: "双方同时在线，同一批提示对照，结果一致", PerformedAt: &performed}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, ConcludeInput{Result: enum.CaseDismissed, Basis: "短"}); errCode(err) != "invalid_request" {
		t.Fatalf("basis required: %v", err)
	}
	c, err := k.s.ConcludeCase(k.ctx, caseOps, id, dismiss)
	if err != nil || c.Status != enum.CaseStatus(enum.CaseConcluded) {
		t.Fatalf("conclude %+v %v", c, err)
	}
	if _, err := k.s.AppealCase(k.ctx, f.seller, id, AppealInput{Text: "再补充一点说明"}); errCode(err) != "conflict" {
		t.Fatalf("appeal after conclusion: %v", err)
	}
	// 结案前卖家看不到结论
	if sc, _ := k.s.SellerCase(k.ctx, f.seller, id); sc.Conclusion != nil {
		t.Fatal("seller must not see conclusion before closing")
	}

	// 另一个挂牌：截止后卖家没申诉，运营可以直接出结论；截止后也不能再申诉
	id2 := caseID(t, k.openCase(f.other, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id2); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute))
	if _, err := k.s.AppealCase(k.ctx, f.seller, id2, AppealInput{Text: "迟到的申诉内容"}); errCode(err) != "conflict" {
		t.Fatalf("appeal after deadline: %v", err)
	}
	if _, total, _ := k.s.AdminCases(k.ctx, CaseFilter{Queue: "conclude"}, caseFirst); total != 1 {
		t.Fatalf("conclude queue %d", total)
	}
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id2, dismiss); err != nil {
		t.Fatalf("conclude after deadline: %v", err)
	}
	k.invariants()
}

// 复核人不能是出结论的人、只有超管能复核、退回回到出结论前的状态；不成立结案解除暂挂（收入照常转可用），重复复核被拒。
func TestCaseReviewSeparationAndDismiss(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	id := caseID(t, k.openCase(f.listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.AppealCase(k.ctx, f.seller, id, AppealInput{Text: "不认可，证据里的样本是探针误判"}); err != nil {
		t.Fatal(err)
	}
	dismiss := ConcludeInput{Result: enum.CaseDismissed, Basis: "卖家说明成立，样本不足以证明掺假"}
	// 卖家已申诉但没到截止：卖家还能补充，不能出结论
	if _, err := k.s.ConcludeCase(k.ctx, caseSup, id, dismiss); errCode(err) != "conflict" {
		t.Fatalf("conclude before deadline after appeal: %v", err)
	}
	if _, err := k.s.AppealCase(k.ctx, f.seller, id, AppealInput{Text: "补充：附上同时段官方端点对照"}); err != nil {
		t.Fatalf("amend appeal before deadline: %v", err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute)) // 出结论要等申诉期满
	// 多人模式（单管理员模式关）下运营出的结论等超管复核；超管出结论即结案（见 TestCaseOneStepConclude）
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, dismiss); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ReviewCase(k.ctx, caseOps2, id, Decision{Decision: "approve"}); errCode(err) != "forbidden" {
		t.Fatalf("ops reviews: %v", err)
	}
	if _, err := k.s.ReviewCase(k.ctx, caseSup2, id, Decision{Decision: "return"}); errCode(err) != "invalid_request" {
		t.Fatalf("return without note: %v", err)
	}
	r, err := k.s.ReviewCase(k.ctx, caseSup2, id, Decision{Decision: "return", Note: "依据写得不够具体，补上复测记录"})
	if err != nil || r.Case.Status != enum.CaseStatus(enum.CaseAppealed) || len(r.Case.Reviews) != 1 || r.Case.Reviews[0].Decision != "return" {
		t.Fatalf("return %+v %v", r, err)
	}
	if !k.caseHeld(f.e1) || !k.caseHeld(f.e2) {
		t.Fatal("退回不动暂挂")
	}
	// 认定程序打的暂挂，财务不能单独解除
	if _, err := k.s.RequestEntryAction(k.ctx, caseFin, f.e1, ActionReleaseHold, enum.HoldInvestigation, "想单独解除"); errCode(err) != "conflict" {
		t.Fatalf("finance release case hold: %v", err)
	}
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, dismiss); err != nil {
		t.Fatal(err)
	}
	r, err = k.s.ReviewCase(k.ctx, caseSup, id, Decision{Decision: "approve", Note: "同意"})
	if err != nil || r.Case.Status != enum.CaseStatus(enum.CaseClosed) || r.Case.Outcome == nil || r.Case.Outcome.ReleasedHolds != 2 ||
		r.Case.Outcome.ReversedEntries != 0 || len(r.Buyers) != 0 {
		t.Fatalf("approve %+v %v", r, err)
	}
	if k.caseHeld(f.e1) || k.caseHeld(f.e2) {
		t.Fatal("不成立解除暂挂")
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reversal_reason = $1`, enum.ReverseInvestigation) != 0 {
		t.Fatal("不成立不冲正")
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if b := k.bal(f.seller); b.Payable != k.income(f.e1)+k.income(f.e2)+k.income(f.e3)+k.income(f.e4) || b.Pending != 0 {
		t.Fatalf("after dismiss all release %+v", b)
	}
	if _, err := k.s.ReviewCase(k.ctx, caseSup2, id, Decision{Decision: "approve"}); errCode(err) != "conflict" {
		t.Fatalf("second review: %v", err)
	}
	sc, err := k.s.SellerCase(k.ctx, f.seller, id)
	if err != nil || sc.Conclusion == nil || sc.Conclusion.Result != enum.CaseResult(enum.CaseDismissed) || sc.Conclusion.ConcludedBy != nil || sc.Reviews != nil {
		t.Fatalf("seller closed view %+v %v", sc, err)
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, f.seller, int16(notify.KindCaseConcluded)) != 1 {
		t.Fatal("结案通知卖家")
	}
	k.invariants()
}

// 成立：按收窄后的时段全额冲正（reversal_reason = investigation）、买家按原来源退回；收窄时段外的明细只解除暂挂。
func TestCaseUpheldNarrowedReversal(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	id := caseID(t, k.openCase(f.listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.AppealCase(k.ctx, f.seller, id, AppealInput{Text: "只认 10 月 10 日前的问题"}); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute)) // 出结论要等申诉期满
	wide := bj(2026, 9, 1, 0)
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, ConcludeInput{Result: enum.CaseUpheld, Basis: "样本覆盖 10 月 1 日至 12 日，复核一致", PeriodFrom: &wide}); errCode(err) != "invalid_request" {
		t.Fatalf("widen period: %v", err)
	}
	to := bj(2026, 10, 12, 0)
	c, err := k.s.ConcludeCase(k.ctx, caseOps, id, ConcludeInput{Result: enum.CaseUpheld, Basis: "样本覆盖 10 月 1 日至 12 日，复核一致", PeriodTo: &to})
	if err != nil || c.ConcludedStats == nil || c.ConcludedStats.Count != 1 {
		t.Fatalf("conclude upheld %+v %v", c, err)
	}
	r, err := k.s.ReviewCase(k.ctx, caseSup, id, Decision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	o := r.Case.Outcome
	if o == nil || o.ReversedEntries != 1 || o.ReversedGross != 10_000_000 || o.Refunded != 10_000_000 || o.ReleasedHolds != 2 || len(r.Buyers) != 1 {
		t.Fatalf("outcome %+v buyers %v", o, r.Buyers)
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reversal_reason = $1 AND reverses_entry_id = $2`, enum.ReverseInvestigation, f.e1) != 1 ||
		k.int64(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reverses_entry_id = ANY($1)`, []int64{f.e2, f.e3, f.e4}) != 0 {
		t.Fatal("只冲正收窄时段内的明细")
	}
	if v := k.int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, f.buyer); v != 10_000_000 {
		t.Fatalf("buyer refund %d", v)
	}
	if k.caseHeld(f.e1) || k.caseHeld(f.e2) {
		t.Fatal("结案后暂挂全部解除")
	}
	if _, err := k.s.ReviewCase(k.ctx, caseSup2, id, Decision{Decision: "approve"}); errCode(err) != "conflict" {
		t.Fatalf("second approve: %v", err)
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reversal_reason = $1`, enum.ReverseInvestigation) != 1 {
		t.Fatal("复核通过只冲正一次")
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if b := k.bal(f.seller); b.Payable != k.income(f.e2)+k.income(f.e3)+k.income(f.e4) || b.Pending != 0 {
		t.Fatalf("after upheld %+v", b)
	}
	k.invariants()
}

// 超管出结论即结案（同一事务里冲正、解除暂挂、通知卖家，记 approval.one_step），不进「待复核」；
// 单管理员模式下运营出结论同样即结案。
func TestCaseOneStepConclude(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	id := caseID(t, k.openCase(f.listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute)) // 申诉期满、卖家没申诉
	to := bj(2026, 10, 12, 0)
	c, err := k.s.ConcludeCase(k.ctx, caseSup, id, ConcludeInput{Result: enum.CaseUpheld, Basis: "样本覆盖 10 月 1 日至 12 日，复核一致", PeriodTo: &to})
	if err != nil || c.Status != enum.CaseStatus(enum.CaseClosed) || c.Outcome == nil || c.Outcome.ReversedEntries != 1 || c.Outcome.ReleasedHolds != 2 {
		t.Fatalf("super one step %+v %v", c, err)
	}
	if k.caseHeld(f.e1) || k.caseHeld(f.e2) {
		t.Fatal("结案后暂挂全部解除")
	}
	if v := k.int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, f.buyer); v != 10_000_000 {
		t.Fatalf("buyer refund %d", v)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = $1`, ids.Format(ids.SellerCase, id)) != 1 {
		t.Fatal("one_step audit")
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, f.seller, int16(notify.KindCaseConcluded)) != 1 {
		t.Fatal("结案通知卖家")
	}
	if _, err := k.s.ReviewCase(k.ctx, caseSup2, id, Decision{Decision: "approve"}); errCode(err) != "conflict" {
		t.Fatalf("nothing to review: %v", err)
	}
	k.invariants()

	// 单管理员模式：运营出结论（不成立）即结案
	k.singleAdmin(true)
	g := newCaseFix(k)
	id2 := caseID(t, k.openCase(g.listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id2); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute))
	c, err = k.s.ConcludeCase(k.ctx, caseOps, id2, ConcludeInput{Result: enum.CaseDismissed, Basis: "证据不足以认定掺假，予以撤销"})
	if err != nil || c.Status != enum.CaseStatus(enum.CaseClosed) || c.Outcome == nil || c.Outcome.ReversedEntries != 0 {
		t.Fatalf("single admin one step %+v %v", c, err)
	}
	if k.caseHeld(g.e1) || k.caseHeld(g.e2) {
		t.Fatal("不成立解除暂挂")
	}
	k.invariants()
}

// 成立时已转入余额的明细照 10.6 不追回、记欠款（从后续应结抵扣）；已进入已锁定对账单的明细不暂挂，但成立时照样冲正。
func TestCaseUpheldTransferredBecomesDebt(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "case-debt-s", true)
	buyer := k.user(enum.KYCIndividual, "case-debt-b", false)
	listing := k.listingOf(seller)
	e := k.dealOn(listing, seller, buyer, 50_000_000, bj(2026, 10, 5, 10))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	inc := k.income(e)
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := (Ledger{}).Move(k.ctx, tx, seller, enum.SAPayable, enum.SATransferred, inc, enum.SLTransfer, enum.RefIncomeTransfer, ids.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	id := caseID(t, k.openCase(listing, &caseSample))
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute))
	if _, err := k.s.ConcludeCase(k.ctx, caseOps, id, ConcludeInput{Result: enum.CaseUpheld, Basis: "掺假证据充分，卖家未申诉"}); err != nil {
		t.Fatal(err)
	}
	r, err := k.s.ReviewCase(k.ctx, caseSup, id, Decision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if o := r.Case.Outcome; o.ReversedEntries != 1 || o.DebtAdded != inc || o.Refunded != 50_000_000 {
		t.Fatalf("outcome %+v inc %d", o, inc)
	}
	if b := k.bal(seller); b.Debt != inc || b.Transferred != inc {
		t.Fatalf("debt %+v", b)
	}
	k.invariants()
}

// 已进入已锁定对账单的明细不打暂挂（金额已锁定）。
func TestCaseSkipsLockedStatementEntries(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(f.seller, Period{2026, 10})
	k.exec(`UPDATE statements SET status = $2 WHERE id = $1`, st.ID, enum.StatementLocked)
	c := k.openCase(f.listing, nil)
	if c.Entries.Count != 2 || c.Entries.HeldCount != 0 || k.caseHeld(f.e1) {
		t.Fatalf("locked entries must not be held %+v", c.Entries)
	}
	k.invariants()
}

// 草稿撤销：必填原因、解除暂挂、之后同一挂牌可以重新立案。
func TestCaseCancelReleasesHolds(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	id := caseID(t, k.openCase(f.listing, &caseSample))
	if _, err := k.s.CancelCase(k.ctx, caseOps, id, ""); errCode(err) != "invalid_request" {
		t.Fatalf("cancel without reason: %v", err)
	}
	c, err := k.s.CancelCase(k.ctx, caseOps, id, "证据不足，撤销重立")
	if err != nil || c.Status != enum.CaseStatus(enum.CaseCancelled) || c.Cancel == nil {
		t.Fatalf("cancel %+v %v", c, err)
	}
	if k.caseHeld(f.e1) || k.caseHeld(f.e2) {
		t.Fatal("撤销解除暂挂")
	}
	if _, err := k.s.DiscloseCase(k.ctx, caseOps, id); errCode(err) != "conflict" {
		t.Fatalf("disclose cancelled: %v", err)
	}
	if _, err := k.s.SellerCase(k.ctx, f.seller, id); errCode(err) != "not_found" {
		t.Fatal("撤销的卖家看不到")
	}
	// 财务原本就打着的 investigation 暂挂（不是本程序打的）不替它解除
	k.exec(`UPDATE settlement_entries SET hold_flags = hold_flags | $2 WHERE id = $1`, f.e2, enum.HoldInvestigation)
	id2 := caseID(t, k.openCase(f.listing, nil))
	if _, err := k.s.CancelCase(k.ctx, caseOps, id2, "再次撤销"); err != nil {
		t.Fatal(err)
	}
	if !k.caseHeld(f.e2) || k.caseHeld(f.e1) {
		t.Fatal("只解除本程序打的暂挂")
	}
	k.exec(`UPDATE settlement_entries SET hold_flags = hold_flags & ~$2::smallint WHERE id = $1`, f.e2, enum.HoldInvestigation)
	k.invariants()
}

// 接口层：请求体字段名、枚举英文码、列表外形；复核通过的冲正经接口返回结案详情。
func TestCaseHTTPFlow(t *testing.T) {
	k := newKit(t)
	f := newCaseFix(k)
	ops, sup := &caseOps, &caseSup
	lid := ids.Format(ids.Listing, f.listing)
	rec := k.call(httpx.Handle(k.s.handleOpenCase), "POST", "/api/admin/cases", `{"listing_id":"`+lid+`","kind":"adulteration",
		"period_from":"2026-09-30T16:00:00Z","period_to":"2026-10-19T16:00:00Z","summary":"指纹灰区两次，疑似掺假",
		"evidence":{"samples":[{"request_summary":"q","response_summary":"a","baseline":"b","diff":"d","at":"2026-10-05T02:00:00Z"}],"baseline_version":"v1","note":"","file_keys":[]}}`, 0, ops, nil)
	if rec.Code != 201 {
		t.Fatalf("open %d %s", rec.Code, rec.Body)
	}
	var c map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	cid := c["id"].(string)
	if c["status"] != "draft" || c["kind"] != "adulteration" || num(c["entries"].(map[string]any)["held_count"]) != 2 || c["can"].(map[string]any)["disclose"] != true {
		t.Fatalf("open body %s", rec.Body)
	}
	pv := map[string]string{"id": cid}
	if rec := k.call(k.s.handleCaseAction("disclose"), "POST", "/", "", 0, ops, pv); rec.Code != 200 {
		t.Fatalf("disclose %d %s", rec.Code, rec.Body)
	}
	rec = k.call(httpx.Handle(k.s.handleSellerCases), "GET", "/api/console/sell/cases?active=1", "", f.seller, nil, nil)
	var list struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.Total != 1 || list.Items[0]["status"] != "disclosed" || list.Items[0]["appeal_open"] != true {
		t.Fatalf("seller list %s", rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleSellerAppeal), "POST", "/", `{"text":"不认可，申请复测","file_keys":[],"request_retest":true}`, f.seller, nil, pv); rec.Code != 200 {
		t.Fatalf("appeal %d %s", rec.Code, rec.Body)
	}
	if rec := k.call(k.s.handleCaseAction("retest"), "POST", "/", `{"result":"confirmed","note":"双方在线复测，仍自报为小模型","performed_at":"2026-11-01T03:00:00Z"}`, 0, ops, pv); rec.Code != 200 {
		t.Fatalf("retest %d %s", rec.Code, rec.Body)
	}
	k.clk.Set(market.AddWorkdays(k.s.now(), 5).Add(time.Minute)) // 出结论要等申诉期满
	if rec := k.call(k.s.handleCaseAction("conclude"), "POST", "/", `{"result":"upheld","basis":"复测证实掺假，样本覆盖整个涉事时段"}`, 0, ops, pv); rec.Code != 200 {
		t.Fatalf("conclude %d %s", rec.Code, rec.Body)
	}
	rec = k.call(httpx.Handle(k.s.handleAdminCases), "GET", "/api/admin/cases?queue=review", "", 0, sup, nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.Total != 1 || list.Items[0]["result"] != "upheld" {
		t.Fatalf("review queue %s", rec.Body)
	}
	rec = k.call(k.s.handleCaseAction("review"), "POST", "/", `{"decision":"approve","note":"同意"}`, 0, sup, pv)
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	if rec.Code != 200 || c["status"] != "closed" || num(c["outcome"].(map[string]any)["reversed_entries"]) != 2 {
		t.Fatalf("review %d %s", rec.Code, rec.Body)
	}
	rec = k.call(httpx.Handle(k.s.handleSellerCase), "GET", "/", "", f.seller, nil, pv)
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	if c["conclusion"].(map[string]any)["result"] != "upheld" || c["retest"].(map[string]any)["result"] != "confirmed" {
		t.Fatalf("seller detail %s", rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleAdminCases), "GET", "/api/admin/cases?queue=x", "", 0, sup, nil); rec.Code != 400 {
		t.Fatalf("bad queue %d", rec.Code)
	}
	k.invariants()
}

func num(v any) int64 { f, _ := v.(float64); return int64(f) }
