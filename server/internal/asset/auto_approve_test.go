package asset_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/review"
	"speedtoken/server/internal/verification"
)

// 上架审核内置，只把例外转人工；新卖家先上架、100% 抽查，抽查由系统按抽检结果出结论；
// 名称不合规系统退回补充；第三方身份灰区系统驳回（可申请人工复核）。
func submitOne(t *testing.T, k *testkit.Kit, s *testkit.Client, base, key string) int64 {
	t.Helper()
	id := submitDraft(t, k, s, base, key)
	simulateVerdictAuto(t, k, id, enum.VerdictPass, false)
	return id
}

func submitDraft(t *testing.T, k *testkit.Kit, s *testkit.Client, base, key string) int64 {
	t.Helper()
	p := quickAsset(t, k, s, base, key)
	_ = s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}})
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	return lid(t, r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string))
}

func TestAutoApproveRouteAndAudit(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-z")
	base := devHost(t, srv)
	// 新卖家（开通 2 天）、新的中转主机名：都不再转人工，先上架、100% 抽查，抽查期 = 上架后 14 天
	s := k.Seller(enum.KYCEnterprise)
	k.Exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES (1, 2, 'v1', 'k', now() - interval '60 days')`)
	k.Exec(`UPDATE users SET kyc_verified_at = now() - interval '2 days' WHERE id = $1`, s.ID)
	k.Exec(`INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at) VALUES (1, 1, $1, now() - interval '2 days')`, s.ID)
	ops := k.Staff(enum.RoleOperator)
	ctx := context.Background()
	svc := review.NewService(k.D)

	l1 := submitOne(t, k, s, base, "sk-z1")
	got, _ := asset.GetListing(ctx, k.D.DB, l1, false)
	if got.ActivationRequestedAt == nil || !got.AutoApproved {
		t.Fatalf("new seller on a new relay host is listed by the system %+v", got)
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'review.auto_approve' AND auto_rule = 'listing.auto_approve' AND actor_type = 3`) != 1 {
		t.Fatal("audit with rule")
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND reason = 1 AND result IS NULL
		AND due_at BETWEEN now() + interval '13 days' AND now() + interval '15 days'`, l1) != 1 {
		t.Fatal("new seller audit for the 14-day window")
	}
	finishActivation(t, k, l1)
	sum := ops.Do("GET", "/api/admin/reviews/auto-summary", nil).M(t)
	if sum["auto_approved"].(float64) != 1 || sum["to_manual"].(float64) != 0 || sum["open_audits"].(float64) != 1 {
		t.Fatalf("summary %v", sum)
	}

	// 抽查到期：没有抽检样本 → 顺延 1 天（最多 3 次），不出结论（测试时钟是假的，期限按它写）
	dueNow := func(l int64) {
		k.Exec(`UPDATE listing_audits SET due_at = $2 WHERE listing_id = $1`, l, k.Clock.Now().Add(-time.Minute))
	}
	dueNow(l1)
	if _, err := svc.AutoCloseAudits(ctx); err != nil {
		t.Fatal(err)
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND result IS NULL AND auto_extends = 1 AND due_at > $2`, l1, k.Clock.Now()) != 1 {
		t.Fatal("audit extended when samples are missing")
	}
	// 3 次身份抽检通过 → 系统记「无问题」，处理人为空，记规则
	for i := 0; i < 3; i++ {
		k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, requested_by_type, created_at, finished_at)
			SELECT COALESCE(max(id), 0) + 1, $1, 2, 4, 3, 1, 3, $2, $2 FROM verification_reports`, l1, k.Clock.Now().Add(time.Duration(i+1)*time.Minute))
	}
	k.Clock.Advance(10 * time.Minute)
	dueNow(l1)
	if _, err := svc.AutoCloseAudits(ctx); err != nil {
		t.Fatal(err)
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND result = 1 AND handled_by IS NULL AND handled_at IS NOT NULL`, l1) != 1 {
		t.Fatal("audit closed by the system")
	}
	if k.Count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing.audit_autoclose'`) != 1 {
		t.Fatal("audit autoclose recorded")
	}
	list := ops.Do("GET", "/api/admin/listing-audits?status=done", nil)
	if list.Status != 200 || !strings.Contains(string(list.Body), `"reason":"new_seller"`) || !strings.Contains(string(list.Body), `"handled_by":null`) {
		t.Fatalf("list %d %s", list.Status, list.Body)
	}

	// 抽查期内挂牌被暂停 → 系统结论「强制暂停」，交给暂停的处理流程
	l2 := submitOne(t, k, s, base, "sk-z2")
	finishActivation(t, k, l2)
	rv2, _ := activeReview(t, k, l2)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv2+"/audit", map[string]any{"result": "pause"}); r.Status != 400 {
		t.Fatalf("pause needs reason %d", r.Status)
	}
	k.Exec(`UPDATE listings SET status = $2, pause_reason = 'fingerprint', paused_by = 4, paused_at = now() WHERE id = $1`, l2, enum.ListingPaused)
	dueNow(l2)
	if _, err := svc.AutoCloseAudits(ctx); err != nil {
		t.Fatal(err)
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND result = 2 AND handled_by IS NULL`, l2) != 1 {
		t.Fatal("paused listing audit concluded as pause")
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rv2+"/audit", map[string]any{"result": "pause", "note": "抽查发现名称与实际不符"}); r.Status != 409 {
		t.Fatalf("already concluded %d", r.Status)
	}

	// 名称不合规（存量数据）→ 系统退回「待补充」，不进员工队列
	l3 := submitDraft(t, k, s, base, "sk-z3")
	k.Exec(`UPDATE assets SET name = '官方直供' WHERE id = (SELECT asset_id FROM listings WHERE id = $1)`, l3)
	simulateVerdictAuto(t, k, l3, enum.VerdictPass, false)
	if _, st := activeReview(t, k, l3); st != enum.ReviewNeedMore {
		t.Fatalf("name check → need_more, got %d", st)
	}
	if got, _ := asset.GetListing(ctx, k.D.DB, l3, false); got.Status != enum.ListingDraft {
		t.Fatalf("listing back to draft %+v", got)
	}

	// 第三方挂牌身份灰区 → 系统驳回，灰区报告登记「不予放行」，卖家可申请人工复核
	l4 := submitDraft(t, k, s, base, "sk-z4")
	simulateVerdictReason(t, k, l4, enum.VerdictGray, true, verification.ReasonIdentity)
	if _, st := activeReview(t, k, l4); st != enum.ReviewRejected {
		t.Fatalf("identity gray → rejected, got %d", st)
	}
	if got, _ := asset.GetListing(ctx, k.D.DB, l4, false); got.Status != enum.ListingRejected {
		t.Fatalf("listing rejected %+v", got)
	}
	if k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND decision = 3 AND decided_by = 0`, l4) != 1 {
		t.Fatal("gray decided by the system")
	}
	if k.Count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing.gray_auto_reject' AND user_id = $1`, s.ID) != 1 {
		t.Fatal("adverse auto action for review request")
	}
	if k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND target LIKE '/account?tab=auto-reviews%'`, s.ID) != 1 {
		t.Fatal("seller notified with review entry")
	}

	// 例外：卖家有违规下架记录 → 转人工，记原因
	k.Exec(`UPDATE listings SET delist_violation = true WHERE id = $1`, l4)
	l5 := submitOne(t, k, s, base, "sk-z5")
	if got, _ := asset.GetListing(ctx, k.D.DB, l5, false); got.ActivationRequestedAt != nil {
		t.Fatal("violation history goes manual")
	}
	if k.Count(`SELECT count(*) FROM listing_reviews WHERE listing_id = $1 AND auto_route->'reasons' ? 'violation_history' AND auto_route->>'outcome' = 'manual'`, l5) != 1 {
		t.Fatal("route reason violation_history")
	}
	// 新卖家的抽查按身份内置，人工审核通过也建抽查单（抽查期内不结算、2 小时指纹抽检）
	rv5, _ := activeReview(t, k, l5)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv5+"/approve", map[string]any{"opinion": "违规记录已核实，允许上架"}); r.Status != 200 {
		t.Fatalf("approve manual new seller %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND reason = 1 AND result IS NULL`, l5) != 1 {
		t.Fatal("manual approval of a new seller opens the post audit")
	}
	sum = ops.Do("GET", "/api/admin/reviews/auto-summary", nil).M(t)
	if sum["auto_approved"].(float64) != 2 || sum["auto_returned"].(float64) != 2 || sum["to_manual"].(float64) != 1 {
		t.Fatalf("summary %v", sum)
	}
}

// 新卖家 100% 事后抽查是内置的——即使把 listing_audit_ratio_new_seller_ppm 调成 0，新卖家的挂牌照样建抽查单
// （抽查单是「抽查期内不结算」的依据，不能被配置调低）；抽查期未到前系统不会提前出结论（钱不出平台）。
func TestNewSellerAuditAlwaysCreated(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-n")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	k.Exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES (1, 2, 'v1', 'k', now() - interval '60 days')`)
	k.Exec(`UPDATE users SET kyc_verified_at = now() - interval '2 days' WHERE id = $1`, s.ID)
	k.Exec(`INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at) VALUES (1, 1, $1, now() - interval '2 days')`, s.ID)
	k.Setting("listing_audit_ratio_new_seller_ppm", "0")
	ctx := context.Background()
	svc := review.NewService(k.D)
	l := submitOne(t, k, s, base, "sk-n1")
	if got, _ := asset.GetListing(ctx, k.D.DB, l, false); got.ActivationRequestedAt == nil {
		t.Fatal("new seller still lists first (D84)")
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND reason = 1 AND result IS NULL`, l) != 1 {
		t.Fatal("new seller audit is built in (ratio setting must not lower it)")
	}
	// 期限没到：系统不提前出结论（抽查期内对账单不自动锁定的依据还在）
	if n, err := svc.AutoCloseAudits(ctx); err != nil || n != 0 {
		t.Fatalf("closed before due: %d %v", n, err)
	}
	if k.Count(`SELECT count(*) FROM listing_audits WHERE listing_id = $1 AND result IS NULL`, l) != 1 {
		t.Fatal("audit still open before its due date")
	}
}
