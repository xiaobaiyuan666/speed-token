package review

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
)

// 审核队列改按页批量组装后，结果必须与原来逐行的 buildReview 一致。
// 下面 legacyBuildReview / legacyFillAuto 是改动前的逐行实现（原样保留，只改了函数名），对同一批审核单比较 JSON。
func TestReviewListBatchMatchesLegacy(t *testing.T) {
	k := testkit.New(t)
	ctx := context.Background()
	now := k.Clock.Now()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	k.Model("qwen-max", "阿里云", 2_400_000, 9_600_000)
	s1 := k.Seller(enum.KYCEnterprise)
	s2 := k.Seller(enum.KYCIndividual)
	// 市场：s2 有在售挂牌（s1 的市场最低价参考它）；s1 与 s2 同主机
	k.Listing(s2.ID, "same.example.com", "gpt-4o", enum.ListingListed, 9_000_000, 36_000_000, now.Add(-time.Hour))
	f1 := k.Listing(s1.ID, "same.example.com", "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, now)
	f2 := k.Listing(s1.ID, "b.example.com", "qwen-max", enum.ListingRejected, 2_000_000, 8_000_000, now)
	f3 := k.Listing(s2.ID, "c.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-2*time.Hour))
	f4 := k.Listing(s2.ID, "d.example.com", "qwen-max", enum.ListingPendingReview, 2_200_000, 9_000_000, now)
	k.Exec(`UPDATE listings SET current_price_id = NULL WHERE id = $1`, f4.ListingID) // 没有价格版本：不出价格行
	k.Exec(`UPDATE listings SET delist_violation = true WHERE id = $1`, f3.ListingID)
	// 验真报告：f1 灰区未裁决；f2 失败
	rep1, rep2 := ids.New(), ids.New()
	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, gray_flag, suspicion_score, items, finished_at)
		VALUES ($1, $2, 1, 1, 3, 3, true, 42, '{"a":1}', now())`, rep1, f1.ListingID)
	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, finished_at) VALUES ($1, $2, 1, 1, 3, 2, now())`, rep2, f2.ListingID)
	rv := func(lid int64, typ, st int16, report any, opinion any, at time.Time, tags string) int64 {
		id := ids.New()
		k.Exec(`INSERT INTO listing_reviews (id, listing_id, type, status, verification_report_id, opinion, submitted_at, risk_tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text[])`,
			id, lid, typ, st, report, opinion, at, tags)
		return id
	}
	r1old := rv(f1.ListingID, enum.ReviewNew, enum.ReviewRejected, nil, "名称不合规", now.Add(-48*time.Hour), "{}")
	r1 := rv(f1.ListingID, enum.ReviewNew, enum.ReviewPending, rep1, nil, now.Add(-time.Hour), "{gray}")
	r2 := rv(f2.ListingID, enum.ReviewNew, enum.ReviewRejected, rep2, "价格异常", now.Add(-3*time.Hour), "{}")
	r3 := rv(f3.ListingID, enum.ReviewNew, enum.ReviewApproved, nil, nil, now.Add(-5*time.Hour), "{}")
	r4 := rv(f4.ListingID, enum.ReviewNew, enum.ReviewPending, nil, nil, now.Add(-10*time.Minute), "{}")
	k.Exec(`UPDATE listing_reviews SET decided_at = submitted_at + interval '30 minutes' WHERE id = ANY ($1)`, []int64{r1old, r2, r3})
	k.Exec(`UPDATE listing_reviews SET auto_route = '{"route":"auto","reasons":[]}' WHERE id = $1`, r3)
	k.Exec(`INSERT INTO listing_audits (review_id, listing_id, seller_id, reason, due_at) VALUES ($1, $2, $3, 1, now() + interval '3 days')`, r3, f3.ListingID, s2.ID)

	all := []int64{r1, r2, r3, r4, r1old}
	var rvs []*reviewdb.Review
	for _, id := range all {
		x, err := reviewdb.Get(ctx, k.D.DB, id, false)
		if err != nil {
			t.Fatal(err)
		}
		rvs = append(rvs, x)
	}
	got, err := buildReviews(ctx, k.D, rvs, now)
	if err != nil {
		t.Fatal(err)
	}
	asJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for i, x := range rvs {
		want, err := legacyBuildReview(ctx, k.D, x, now)
		if err != nil {
			t.Fatal(err)
		}
		if w, g := asJSON(want), asJSON(got[i]); w != g {
			t.Fatalf("review %d differs\nlegacy: %s\nbatch:  %s", i+1, w, g)
		}
		one, err := buildReview(ctx, k.D, x, now)
		if err != nil {
			t.Fatal(err)
		}
		if w, g := asJSON(want), asJSON(one); w != g {
			t.Fatalf("single review %d differs\nlegacy: %s\nsingle: %s", i+1, w, g)
		}
	}
	// 抽查几个字段确实被覆盖到（不是两边都空）
	if len(got[0].Pricing) != 4 || got[0].Pricing[0].MarketMin == nil || got[0].Report == nil || len(got[0].Timeline) != 2 || got[0].SameHostOtherSellers != 1 ||
		!got[0].GrayDecidable || got[2].Audit == nil || string(got[2].AutoRoute) == "null" || len(got[3].Pricing) != 0 || got[3].SellerHistory.Pauses != 1 ||
		got[0].SellerHistory.Rejections != 2 {
		t.Fatalf("fixture does not exercise the fields: %s", asJSON(got[0]))
	}
}

func legacyBuildReview(ctx context.Context, d *app.Deps, rv *reviewdb.Review, now time.Time) (ReviewDTO, error) {
	q := d.DB
	o := ReviewDTO{ID: ids.Format(ids.ListingReview, rv.ID), No: "A" + rv.SubmittedAt.In(time.FixedZone("CST", 8*3600)).Format("20060102") + "-" + ids.Encode(rv.ID)[8:],
		Type: enum.ReviewType(rv.Type), Status: enum.ReviewStatus(rv.Status), RiskTags: rv.RiskTags, SubmittedAt: rv.SubmittedAt,
		WaitedMinutes: int64(now.Sub(rv.SubmittedAt) / time.Minute), DecidedAt: rv.DecidedAt, Opinion: rv.Opinion, ReusedReport: rv.ReusedReport,
		Statements: rv.SellerStatements, Timeline: []timelineItem{}, Pricing: []priceRow{}}
	if rv.DecidedAt != nil {
		o.WaitedMinutes = int64(rv.DecidedAt.Sub(rv.SubmittedAt) / time.Minute)
	}
	if rv.ReviewerID != nil {
		s := ids.Format(ids.Staff, *rv.ReviewerID)
		o.ReviewerID = &s
	}
	if rv.AssetVersionID != nil {
		s := ids.Format(ids.AssetVersion, *rv.AssetVersionID)
		o.AssetVersion = &s
	}
	ld, err := asset.ListingView(ctx, d, rv.ListingID)
	if err != nil {
		return o, err
	}
	o.Listing = ld
	l, err := asset.GetListing(ctx, q, rv.ListingID, false)
	if err != nil {
		return o, err
	}
	if o.Asset, err = asset.AdminAssetView(ctx, d, l.AssetID); err != nil {
		return o, err
	}
	o.Seller = asset.SellerBrief(ctx, q, l.SellerID)
	_ = q.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM listings WHERE seller_id = $1 AND status = $2),
		(SELECT count(*) FROM listing_reviews rv JOIN listings x ON x.id = rv.listing_id WHERE x.seller_id = $1),
		(SELECT count(*) FROM listing_reviews rv JOIN listings x ON x.id = rv.listing_id WHERE x.seller_id = $1 AND rv.status = $3),
		(SELECT count(*) FROM listings WHERE seller_id = $1 AND ((status = $5 AND paused_by <> $6) OR delist_violation)),
		(SELECT count(*) FROM listings WHERE seller_id = $1 AND pause_reason = $4)`,
		l.SellerID, enum.ListingListed, enum.ReviewRejected, enum.PauseFingerprint, enum.ListingPaused, enum.PausedBySeller).
		Scan(&o.SellerHistory.Listed, &o.SellerHistory.Submissions, &o.SellerHistory.Rejections, &o.SellerHistory.Pauses, &o.SellerHistory.Fingerprint)
	_ = q.QueryRow(ctx, `SELECT count(DISTINCT seller_id) FROM assets WHERE base_host = (SELECT base_host FROM assets WHERE id = $1) AND seller_id <> $2 AND deleted_at IS NULL`,
		l.AssetID, l.SellerID).Scan(&o.SameHostOtherSellers)
	if l.CurrentPriceID != nil {
		v, err := pricing.GetVersion(ctx, q, *l.CurrentPriceID)
		if err == nil {
			m, err := pricing.LoadModel(ctx, q, l.ModelCode)
			if err == nil {
				b := m.Bounds()
				var mmIn, mmOut *int64
				if mm, err := pricing.MarketMinPrice(ctx, q, d.Settings, now, l.ModelCode, l.SellerID); err == nil && mm != nil {
					a, b := int64(mm.In), int64(mm.Out)
					mmIn, mmOut = &a, &b
				}
				ratio := func(p, ref int64) int64 {
					if ref == 0 {
						return 0
					}
					return p * 1_000_000 / ref
				}
				ci, co, fi, fo := int64(b.CapIn), int64(b.CapOut), int64(b.FloorIn), int64(b.FloorOut)
				o.Pricing = []priceRow{
					{Item: "in", Listing: int64(v.Prices.In), Ref: int64(m.Ref.In), RatioPPM: ratio(int64(v.Prices.In), int64(m.Ref.In)), Cap: &ci, Floor: &fi, MarketMin: mmIn},
					{Item: "out", Listing: int64(v.Prices.Out), Ref: int64(m.Ref.Out), RatioPPM: ratio(int64(v.Prices.Out), int64(m.Ref.Out)), Cap: &co, Floor: &fo, MarketMin: mmOut},
					{Item: "cache_read", Listing: int64(v.Prices.CacheRead), Ref: int64(m.Ref.CacheRead), RatioPPM: ratio(int64(v.Prices.CacheRead), int64(m.Ref.CacheRead))},
					{Item: "cache_write", Listing: int64(v.Prices.CacheWrite), Ref: int64(m.Ref.CacheWrite), RatioPPM: ratio(int64(v.Prices.CacheWrite), int64(m.Ref.CacheWrite))},
				}
			}
		}
	}
	if rv.ReportID != nil {
		var rb reportBrief
		var verdict *int16
		var items []byte
		var gray bool
		err := q.QueryRow(ctx, `SELECT verdict, COALESCE(gray_flag, false), suspicion_score, finished_at, items FROM verification_reports WHERE id = $1`, *rv.ReportID).
			Scan(&verdict, &gray, &rb.SuspicionScore, &rb.FinishedAt, &items)
		if err == nil {
			rb.ID, rb.GrayFlag, rb.Items = ids.Format(ids.VerifyReport, *rv.ReportID), gray, items
			if verdict != nil {
				v := enum.Verdict(*verdict)
				rb.Verdict = &v
			}
			o.Report = &rb
		}
	}
	rows, err := q.Query(ctx, `SELECT `+reviewdb.Cols+` FROM listing_reviews rv WHERE rv.listing_id = $1 ORDER BY rv.submitted_at, rv.id`, rv.ListingID)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		x, err := reviewdb.Scan(rows)
		if err != nil {
			rows.Close()
			return o, err
		}
		o.Timeline = append(o.Timeline, timelineItem{ReviewID: ids.Format(ids.ListingReview, x.ID), Type: enum.ReviewType(x.Type), Status: enum.ReviewStatus(x.Status),
			SubmittedAt: x.SubmittedAt, DecidedAt: x.DecidedAt, Opinion: x.Opinion})
	}
	rows.Close()
	if rv.Status == enum.ReviewPending {
		if msg := approveBlock(ctx, q, rv, l); msg != "" {
			o.ApproveBlock = &msg
			o.GrayDecidable = sellerBlock(ctx, q, l) == "" && grayUndecided(ctx, q, l)
		} else {
			o.CanApprove = true
		}
	}
	if err := legacyFillAuto(ctx, q, rv.ID, &o, now); err != nil {
		return o, err
	}
	return o, nil
}

// legacyFillAuto 给审核单 DTO 带上免审判断与免审抽查。
func legacyFillAuto(ctx context.Context, q db.Querier, reviewID int64, o *ReviewDTO, now time.Time) error {
	var route []byte
	if err := q.QueryRow(ctx, `SELECT auto_route FROM listing_reviews WHERE id = $1`, reviewID).Scan(&route); err != nil {
		return err
	}
	o.AutoRoute = json.RawMessage("null")
	if len(route) > 0 {
		o.AutoRoute = route
	}
	var a AuditDTO
	var reason int16
	var result *int16
	err := q.QueryRow(ctx, `SELECT la.reason, la.created_at, la.due_at, la.result, (SELECT s.username FROM staff s WHERE s.id = la.handled_by), la.handled_at, la.note
		FROM listing_audits la WHERE la.review_id = $1`, reviewID).Scan(&reason, &a.CreatedAt, &a.DueAt, &result, &a.HandledBy, &a.HandledAt, &a.Note)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	a.ReviewID, a.Reason = o.ID, auditReasonCodes[reason]
	if result != nil {
		c := auditResultCodes[*result]
		a.Result = &c
	}
	o.Audit = &a
	return nil
}
