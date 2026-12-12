package verification

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// SellerReportRow 是卖家级验真与抽检时间线的一行（「验真与抽检」）：卖家视图报告 + 所属挂牌摘要。
type SellerReportRow struct {
	ReportView
	ModelCode string  `json:"model_code"`
	ShortCode *string `json:"short_code"` // 上架过才有
	AssetID   string  `json:"asset_id"`
	AssetName string  `json:"asset_name"`
}

// listAllForSeller 是 GET /api/console/sell/verifications：本人全部挂牌的验真与抽检报告，按创建时间倒序分页。
// 筛选：listing_id、asset_id、trigger（listing / sample / manual / dispute / change，可逗号分隔多个）、verdict（pass / fail / gray）、
// from、to（RFC3339，按创建时间）。
func (a *API) listAllForSeller(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds := []string{"l.seller_id = $1"}
	args := []any{uid}
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if s := strings.TrimSpace(q.Get("listing_id")); s != "" {
		id, err := ids.Parse(ids.Listing, s)
		if err != nil {
			return httpx.BadRequest("listing_id 格式不对")
		}
		add("r.listing_id = ?", id)
	}
	if s := strings.TrimSpace(q.Get("asset_id")); s != "" {
		id, err := ids.Parse(ids.Asset, s)
		if err != nil {
			return httpx.BadRequest("asset_id 格式不对")
		}
		add("l.asset_id = ?", id)
	}
	if s := strings.TrimSpace(q.Get("trigger")); s != "" {
		var ts []int16
		for _, c := range strings.Split(s, ",") {
			t, err := enum.ParseVerifyTrigger(strings.TrimSpace(c))
			if err != nil {
				return httpx.BadRequest("trigger 取 listing、sample、manual、dispute、change")
			}
			ts = append(ts, t)
		}
		add("r.trigger = ANY(?)", ts)
	}
	if s := strings.TrimSpace(q.Get("verdict")); s != "" {
		v, err := enum.ParseVerdict(s)
		if err != nil {
			return httpx.BadRequest("verdict 取 pass、fail、gray")
		}
		add("r.verdict = ?", v)
	}
	for _, f := range []struct{ name, op string }{{"from", ">="}, {"to", "<"}} {
		if s := strings.TrimSpace(q.Get(f.name)); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return httpx.BadRequest(f.name + " 需为 RFC3339 时间")
			}
			add("r.created_at "+f.op+" ?", t)
		}
	}
	ctx := r.Context()
	from := ` FROM verification_reports r JOIN listings l ON l.id = r.listing_id JOIN assets a ON a.id = l.asset_id WHERE ` + strings.Join(conds, " AND ")
	var total int64
	if err := a.S.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	n := len(args)
	rows, err := a.S.DB.Query(ctx, `SELECT `+reportCols+`, l.model_code, CASE WHEN l.listed_at IS NOT NULL THEN l.short_code END, a.id, a.name`+from+
		` ORDER BY r.created_at DESC, r.id DESC LIMIT $`+strconv.Itoa(n-1)+` OFFSET $`+strconv.Itoa(n), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []SellerReportRow{}
	for rows.Next() {
		var row SellerReportRow
		var aid int64
		rep, err := scanReport(scanWith{rows, []any{&row.ModelCode, &row.ShortCode, &aid, &row.AssetName}})
		if err != nil {
			return err
		}
		row.ReportView, row.AssetID = sellerView(rep), ids.Format(ids.Asset, aid)
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

// scanWith 让 scanReport 读完报告列后接着读附加列。
type scanWith struct {
	row   interface{ Scan(...any) error }
	extra []any
}

func (s scanWith) Scan(dest ...any) error { return s.row.Scan(append(dest, s.extra...)...) }
