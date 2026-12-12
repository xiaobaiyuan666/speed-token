package review

import (
	"errors"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/review/reviewdb"
)

// SellerReview 是卖家看到的一条审核记录（「审核记录」时间线）：不含审核人、风险标签。
type SellerReview struct {
	ID             string            `json:"id"`
	ListingID      string            `json:"listing_id"`
	ModelCode      string            `json:"model_code"`
	Type           enum.ReviewType   `json:"type"`
	Status         enum.ReviewStatus `json:"status"`
	Opinion        *string           `json:"opinion"`                // 审核意见（驳回、要求补充时的原因）
	DecidedBy      *string           `json:"decided_by"`             // operator 人工 / system 系统（免审、撤回）；未出结论为 null
	ReportID       *string           `json:"verification_report_id"` // 本次审核用的验真报告
	ReportVerdict  *enum.Verdict     `json:"verification_verdict"`
	ReusedReport   bool              `json:"reused_report"`
	AssetVersionID *string           `json:"asset_version_id"`
	SubmittedAt    time.Time         `json:"submitted_at"`
	DecidedAt      *time.Time        `json:"decided_at"`
}

// GET /api/console/sell/assets/{id}/reviews：该资产全部挂牌的审核单，按提交时间倒序（最多 200 条）。
func sellerAssetReviews(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid, ok := auth.UserID(ctx)
		if !ok {
			return httpx.E(httpx.CodeUnauthorized, "请先登录")
		}
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		a, err := asset.GetAsset(ctx, d.DB, aid, false)
		if errors.Is(err, asset.ErrNotFound) || (err == nil && a.SellerID != uid) {
			return httpx.NotFound("资产不存在")
		}
		if err != nil {
			return err
		}
		rows, err := d.DB.Query(ctx, `SELECT `+reviewdb.Cols+`, l.model_code, rep.verdict
			FROM listing_reviews rv JOIN listings l ON l.id = rv.listing_id
			LEFT JOIN verification_reports rep ON rep.id = rv.verification_report_id
			WHERE l.asset_id = $1 ORDER BY rv.submitted_at DESC, rv.id DESC LIMIT 200`, aid)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []SellerReview{}
		for rows.Next() {
			var model string
			var verdict *int16
			x, err := reviewdb.Scan(scanExtra{rows, []any{&model, &verdict}})
			if err != nil {
				return err
			}
			it := SellerReview{ID: ids.Format(ids.ListingReview, x.ID), ListingID: ids.Format(ids.Listing, x.ListingID), ModelCode: model,
				Type: enum.ReviewType(x.Type), Status: enum.ReviewStatus(x.Status), Opinion: x.Opinion, ReusedReport: x.ReusedReport,
				SubmittedAt: x.SubmittedAt, DecidedAt: x.DecidedAt}
			if x.DecidedAt != nil {
				by := "system"
				if x.ReviewerID != nil {
					by = "operator"
				}
				it.DecidedBy = &by
			}
			if x.ReportID != nil {
				s := ids.Format(ids.VerifyReport, *x.ReportID)
				it.ReportID = &s
			}
			if verdict != nil {
				v := enum.Verdict(*verdict)
				it.ReportVerdict = &v
			}
			if x.AssetVersionID != nil {
				s := ids.Format(ids.AssetVersion, *x.AssetVersionID)
				it.AssetVersionID = &s
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"items": items})
		return nil
	})
}

// scanExtra 让 reviewdb.Scan 读完审核单的列后接着读附加列。
type scanExtra struct {
	row   interface{ Scan(...any) error }
	extra []any
}

func (s scanExtra) Scan(dest ...any) error { return s.row.Scan(append(dest, s.extra...)...) }

// GET /api/admin/reviews/{id}：单条审核单（与列表同一结构；抽屉刷新用）。
func getReview(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		id, err := httpx.PathID(r, "id", ids.ListingReview)
		if err != nil {
			return err
		}
		rv, err := reviewdb.Get(ctx, d.DB, id, false)
		if errors.Is(err, reviewdb.ErrNotFound) {
			return httpx.NotFound("审核单不存在")
		}
		if err != nil {
			return err
		}
		dto, err := buildReview(ctx, d, rv, nowOf(d))
		if err != nil {
			return err
		}
		httpx.OK(w, dto)
		return nil
	})
}
