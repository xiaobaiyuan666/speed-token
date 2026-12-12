package review_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

func TestRiskTags(t *testing.T) {
	k := testkit.New(t)
	ctx := context.Background()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	k.Exec(`INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, status) VALUES (1, 'OpenAI', 'api.openai.com', 1, 'https://api.openai.com/v1', 'openai', 2)`)
	s1 := k.Seller(enum.KYCIndividual)
	s2 := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	k.Listing(s2.ID, "market.example.com", "gpt-4o", enum.ListingListed, 10_000_000, 40_000_000, now.Add(-time.Hour))
	// 仿冒官方域名 + 同主机多账号 + 低价 + 低于市场一半 + 个人 + 首次
	bad := k.Listing(s2.ID, "openai-api.example.com", "gpt-4o", enum.ListingDelisted, 10_000_000, 40_000_000, now.Add(-time.Hour))
	k.Exec(`UPDATE listings SET delist_violation = true WHERE id = $1`, bad.ListingID)
	f := k.Listing(s1.ID, "openai-api.example.com", "gpt-4o", enum.ListingPendingReview, 1_000_000, 4_000_000, now)
	tags, err := review.RiskTags(ctx, k.D.DB, k.D.Settings, f.ListingID, true)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(tags, ",")
	for _, want := range []string{review.TagGray, review.TagLowPrice, review.TagBelowMarket, review.TagFirstListing, review.TagIndividual,
		review.TagSameHost, review.TagImpersonation, review.TagViolationHistory} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	// 官方直连：免指纹检测，不判仿冒
	off := k.Listing(s2.ID, "api.openai.com", "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, now)
	k.Exec(`UPDATE assets SET source_tag = 1, endpoint_id = 1 WHERE id = $1`, off.AssetID)
	tags, _ = review.RiskTags(ctx, k.D.DB, k.D.Settings, off.ListingID, false)
	got = strings.Join(tags, ",")
	if !strings.Contains(got, review.TagOfficial) || strings.Contains(got, review.TagImpersonation) || strings.Contains(got, review.TagLowPrice) {
		t.Fatalf("official tags %s", got)
	}
}

// 变更审核：卖家撤回其中一个挂牌的变更 → 同一资产版本的全部审核单撤回，放弃变更。
func TestWithdrawChange(t *testing.T) {
	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	ctx := context.Background()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	k.Model("gpt-4.1", "OpenAI", 14_400_000, 57_600_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(s.ID, "w.example.com", "gpt-4o", enum.ListingListed, 10_000_000, 40_000_000, now.Add(-time.Hour))
	l2 := ids.New()
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, listed_at)
		VALUES ($1, $2, $3, 'gpt-4.1', 'gpt-4.1', 1, 2, 'qq1234', 4, 1, now())`, l2, f.AssetID, s.ID)
	k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES ($1, $2, 1000000, 4000000, 1000000, 1000000, now() - interval '1 hour')`, ids.New(), l2)
	r := s.Do("POST", "/api/console/sell/assets/"+ids.Format(ids.Asset, f.AssetID)+"/rotate-key", map[string]any{"api_key": "sk-rotated"})
	if r.Status != 200 || len(r.M(t)["review_ids"].([]any)) != 2 {
		t.Fatalf("rotate %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID)+"/withdraw-review", nil); r.Status != 200 {
		t.Fatalf("withdraw %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM listing_reviews WHERE status = $1`, enum.ReviewWithdrawn); n != 2 {
		t.Fatalf("both withdrawn: %d", n)
	}
	a, _ := asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if a.PendingKind != nil {
		t.Fatal("pending change discarded")
	}
	if n := k.Count(`SELECT count(*) FROM verification_reports WHERE state = 4`); n != 2 {
		t.Fatalf("change verifications cancelled: %d", n)
	}
	// 两个挂牌都在售且未受影响
	if n := k.Count(`SELECT count(*) FROM listings WHERE asset_id = $1 AND status = 4`, f.AssetID); n != 2 {
		t.Fatal("listings unaffected")
	}
}

// 待审核期间的其他验真（运营重新验真）把审核单关联到最新报告。
func TestAfterVerdictOtherTrigger(t *testing.T) {
	k := testkit.New(t)
	ctx := context.Background()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	s := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "o.example.com", "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, k.Clock.Now())
	rid, err := reviewdb.Create(ctx, k.D.DB, reviewdb.New{ListingID: f.ListingID, Type: enum.ReviewNew, Status: enum.ReviewPending, Now: k.Clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	rep := ids.New()
	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict, finished_at) VALUES ($1, $2, 3, 3, 1, 1, now())`, rep, f.ListingID)
	err = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		return review.NewService(k.D).AfterVerdict(ctx, tx, verification.Outcome{ReportID: rep, ListingID: f.ListingID, Trigger: 3, Verdict: enum.VerdictPass,
			ListingStatus: enum.ListingPendingReview, PrevStatus: enum.ListingPendingReview})
	})
	if err != nil {
		t.Fatal(err)
	}
	rv, _ := reviewdb.Get(ctx, k.D.DB, rid, false)
	if rv.ReportID == nil || *rv.ReportID != rep {
		t.Fatal("report linked")
	}
	// 同一挂牌只能有一张进行中的审核单
	if _, err := reviewdb.Create(ctx, k.D.DB, reviewdb.New{ListingID: f.ListingID, Type: enum.ReviewNew, Status: enum.ReviewAwaitVerify, Now: k.Clock.Now()}); err != reviewdb.ErrActiveExists {
		t.Fatalf("active unique: %v", err)
	}
}

// 审核结论给卖家发站内信：驳回带原因、正文用资产名 / 模型而不是内部 ID，点击跳资产详情（前端走查补）。
func TestDecisionNotifiesSeller(t *testing.T) {
	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	s := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "n.example.com", "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, k.Clock.Now())
	rv := ids.New()
	k.Exec(`INSERT INTO listing_reviews (id, listing_id, type, status) VALUES ($1, $2, $3, $4)`, rv, f.ListingID, enum.ReviewNew, enum.ReviewPending)
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+ids.Format(ids.ListingReview, rv)+"/reject", map[string]any{"opinion": "价格异常"}); r.Status != 200 {
		t.Fatalf("reject %d %s", r.Status, r.Body)
	}
	var body, target string
	if err := k.D.DB.QueryRow(context.Background(), `SELECT body, target FROM messages WHERE user_id = $1 AND kind = 22`, s.ID).Scan(&body, &target); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "gpt-4o") || !strings.Contains(body, "价格异常") || strings.Contains(body, "lst_") {
		t.Fatalf("body %q", body)
	}
	if target != "/sell/assets/"+ids.Format(ids.Asset, f.AssetID) {
		t.Fatalf("target %q", target)
	}
}

// 灰区挂牌「放行灰区并上架 / 驳回」一次填理由，同一事务写灰区裁决与审核结论；不带 decide_gray 仍要求先裁决。
func TestGrayDecideWithReview(t *testing.T) {
	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	ctx := context.Background()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	s := k.Seller(enum.KYCEnterprise)
	ops := k.Staff(enum.RoleOperator)
	mk := func(host string) (rv, rep int64) {
		f := k.Listing(s.ID, host, "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, k.Clock.Now())
		rep = ids.New()
		k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, gray_flag, finished_at)
			VALUES ($1, $2, 1, 1, 3, 3, true, now())`, rep, f.ListingID)
		rv = ids.New()
		k.Exec(`INSERT INTO listing_reviews (id, listing_id, type, status, risk_tags) VALUES ($1, $2, $3, $4, '{gray}')`,
			rv, f.ListingID, enum.ReviewNew, enum.ReviewPending)
		return rv, rep
	}
	decision := func(rep int64) *int16 {
		var d *int16
		if err := k.D.DB.QueryRow(ctx, `SELECT decision FROM verification_reports WHERE id = $1`, rep).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	rv, rep := mk("g1.example.com")
	path := "/api/admin/reviews/" + ids.Format(ids.ListingReview, rv)
	detail := func(p string) map[string]any {
		r := ops.Do("GET", p, nil)
		if r.Status != 200 {
			t.Fatalf("detail %d %s", r.Status, r.Body)
		}
		return r.M(t)
	}
	// 灰区是唯一阻碍时 gray_decidable=true；卖家卖出能力无效时 false，并先报卖家原因、不写灰区裁决
	if m := detail(path); m["gray_decidable"] != true || m["can_approve"] != false {
		t.Fatalf("gray decidable %v %v", m["gray_decidable"], m["can_approve"])
	}
	k.Exec(`UPDATE users SET can_sell = false WHERE id = $1`, s.ID)
	if m := detail(path); m["gray_decidable"] != false || m["approve_block_reason"] == nil {
		t.Fatalf("frozen seller gray decidable %v %v", m["gray_decidable"], m["approve_block_reason"])
	}
	if r := ops.Do("POST", path+"/approve", map[string]any{"opinion": "逐题核对后放行", "decide_gray": true}); r.Status != 409 || !strings.Contains(r.Message(), "卖出能力") {
		t.Fatalf("frozen seller gray approve %d %s", r.Status, r.Body)
	}
	if d := decision(rep); d != nil {
		t.Fatalf("frozen seller should not write gray decision %v", d)
	}
	k.Exec(`UPDATE users SET can_sell = true WHERE id = $1`, s.ID)
	if r := ops.Do("POST", path+"/approve", map[string]any{"opinion": "逐题核对后放行"}); r.Status != 409 {
		t.Fatalf("approve without gray decision %d %s", r.Status, r.Body)
	}
	if r := ops.Do("POST", path+"/approve", map[string]any{"decide_gray": true}); r.Status != 400 {
		t.Fatalf("gray approve needs opinion %d %s", r.Status, r.Body)
	}
	if r := ops.Do("POST", path+"/approve", map[string]any{"opinion": "逐题核对后放行", "decide_gray": true}); r.Status != 200 {
		t.Fatalf("gray approve %d %s", r.Status, r.Body)
	}
	if d := decision(rep); d == nil || *d != enum.ApprovalApproved {
		t.Fatalf("gray decision %v", d)
	}
	var n int64
	_ = k.D.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'verification.decide' AND object_id = $1 AND after->>'reason' = '逐题核对后放行'`,
		ids.Format(ids.VerifyReport, rep)).Scan(&n)
	if n != 1 {
		t.Fatalf("decide audit %d", n)
	}
	rv2, rep2 := mk("g2.example.com")
	// 没选「模型一致性不符」时不能同时登记灰区不予放行
	if r := ops.Do("POST", "/api/admin/reviews/"+ids.Format(ids.ListingReview, rv2)+"/reject", map[string]any{"opinion": "定价高于限价", "reasons": []string{"price"}, "decide_gray": true}); r.Status != 400 {
		t.Fatalf("price reject with decide_gray %d %s", r.Status, r.Body)
	}
	if d := decision(rep2); d != nil {
		t.Fatalf("price reject should leave gray undecided %v", d)
	}
	// 价格原因驳回（不带 decide_gray）：审核单驳回，灰区报告仍待裁决
	rv3, rep3 := mk("g3.example.com")
	if r := ops.Do("POST", "/api/admin/reviews/"+ids.Format(ids.ListingReview, rv3)+"/reject", map[string]any{"opinion": "定价高于限价，请调整", "reasons": []string{"price"}}); r.Status != 200 {
		t.Fatalf("price reject %d %s", r.Status, r.Body)
	}
	if d := decision(rep3); d != nil {
		t.Fatalf("price reject gray decision %v", d)
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+ids.Format(ids.ListingReview, rv2)+"/reject", map[string]any{"opinion": "模型身份存疑", "reasons": []string{"model_identity"}, "decide_gray": true}); r.Status != 200 {
		t.Fatalf("gray reject %d %s", r.Status, r.Body)
	}
	if d := decision(rep2); d == nil || *d != enum.ApprovalRejected {
		t.Fatalf("gray reject decision %v", d)
	}
	st, err := reviewdb.Get(ctx, k.D.DB, rv2, false)
	if err != nil || st.Status != enum.ReviewRejected {
		t.Fatalf("review status %v %v", st, err)
	}
}
