package procurement

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// Candidate 是采购工作台的一行：现有卖家的开放挂牌（在售、验真通过、企业卖家）与平台数据（方案 2.2、10.1）。
type Candidate struct {
	ListingID         string         `json:"listing_id"`
	ShortCode         string         `json:"short_code"`
	ModelCode         string         `json:"model_code"`
	AssetID           string         `json:"asset_id"`
	AssetName         string         `json:"asset_name"`
	Seller            SupplierBrief  `json:"seller"`
	SourceTag         enum.SourceTag `json:"source_tag"`
	Price             Prices4        `json:"price"`                     // 开放挂牌当前价
	RefPriceIn        int64          `json:"ref_price_in_micros_per_m"` // 模型官方参考价
	RefPriceOut       int64          `json:"ref_price_out_micros_per_m"`
	RefDiscountPPM    *int64         `json:"ref_discount_ppm"` // 综合（3 × 输入 + 输出）相对参考价的比例；参考价为 0 时 null
	MarketMinIn       *int64         `json:"market_min_in_micros_per_m"`
	RPM               int            `json:"rpm_limit"`
	TPM               int            `json:"tpm_limit"`
	Gross30d          int64          `json:"gross_30d_micros"` // 近 30 天成交额（usage_daily）
	Requests30d       int64          `json:"requests_30d"`
	SuccessRate30dPPM *int32         `json:"success_rate_30d_ppm"`
	MeterDev30dPPM    *int32         `json:"meter_dev_ratio_30d_ppm"` // 计量偏差比例（越低越好，计量一致率 = 1 − 它）
	Sample30d         int32          `json:"sample_n_30d"`
	Disputes30d       int64          `json:"disputes_30d"`        // 卖家近 30 天收到的争议
	DisputesUpheld30d int64          `json:"disputes_upheld_30d"` // 其中成立（部分 / 全额退款）
	LastVerifiedAt    *time.Time     `json:"last_verified_at"`
	HasPayoutAccount  bool           `json:"has_payout_account"` // 有已验证的对公收款账户
	LivePOID          *string        `json:"live_po_id"`         // 已挂在生效中的采购单上（不能再发起）
	SellerGrade       SupplierGrade  `json:"seller_grade"`       // 卖家等级；观察的发起采购要写复核意见
	SuggestNote       string         `json:"suggest_note"`       // 「建议采购」的理由（sort=suggest 的排序依据，写成一句话）
}

// GET /api/admin/procurement/candidates?model_code=&q=&sort=gross|price|success|suggest&page=&page_size=
func (s *Service) handleCandidates(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds := []string{"l.status = $1", "l.verify_status = $2", "l.po_item_id IS NULL", "u.kyc_type = $3", "u.status = $4", "u.can_sell",
		"sp.status = $5", "NOT sp.is_self_operated", "a.deleted_at IS NULL"}
	args := []any{enum.ListingListed, enum.VerifyVerified, enum.KYCEnterprise, enum.UserActive, enum.SellerApproved}
	if v := strings.TrimSpace(q.Get("model_code")); v != "" {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf("l.model_code = $%d", len(args)))
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		args = append(args, "%"+v+"%")
		conds = append(conds, fmt.Sprintf("(a.name ILIKE $%d OR u.nickname ILIKE $%d OR l.short_code ILIKE $%d)", len(args), len(args), len(args)))
	}
	order := "gross DESC, l.id"
	switch q.Get("sort") {
	case "", "gross":
	case "price":
		order = "(3 * p.price_in + p.price_out) ASC, l.id"
	case "success":
		order = "m30.success_rate_ppm DESC NULLS LAST, l.id"
	case "suggest":
		// 「建议采购」：还没挂在生效中的采购单上的在前；卖家等级（优选 → 正常 → 观察 → 暂停，没算过按正常）；
		// 近 30 天成交额高的在前；综合价（3 × 输入 + 输出）相对参考价低的在前。只是排序，发起与审批照旧人工
		order = `EXISTS (SELECT 1 FROM purchase_order_items i WHERE i.asset_id = l.asset_id AND i.model_code = l.model_code AND i.live),
			COALESCE((SELECT sg.grade FROM seller_grades sg WHERE sg.seller_id = l.seller_id), 2), gross DESC,
			(3 * p.price_in + p.price_out)::numeric / NULLIF(3 * mc.ref_price_in + mc.ref_price_out, 0) ASC NULLS LAST, l.id`
	default:
		return httpx.BadRequest("sort 取 gross、price、success、suggest")
	}
	now := s.now()
	day30 := now.AddDate(0, 0, -30).Format("2006-01-02")
	args = append(args, day30, now, enum.Window30d)
	nDay, nNow, nWin := len(args)-2, len(args)-1, len(args)
	where := strings.Join(conds, " AND ")
	from := fmt.Sprintf(` FROM listings l
		JOIN assets a ON a.id = l.asset_id
		JOIN users u ON u.id = l.seller_id
		JOIN seller_profiles sp ON sp.user_id = l.seller_id
		JOIN models_catalog mc ON mc.model_code = l.model_code
		JOIN LATERAL (SELECT lp.price_in, lp.price_out, lp.price_cache_read, lp.price_cache_write FROM listing_prices lp
		     WHERE lp.listing_id = l.id AND lp.canceled_at IS NULL AND lp.effective_from <= $%d AND (lp.effective_to IS NULL OR lp.effective_to > $%d)
		     ORDER BY lp.effective_from DESC LIMIT 1) p ON true
		LEFT JOIN listing_metrics m30 ON m30.listing_id = l.id AND m30.time_window = $%d
		LEFT JOIN LATERAL (SELECT COALESCE(sum(buyer_cost), 0) AS gross, COALESCE(sum(req_n), 0) AS req FROM usage_daily ud
		     WHERE ud.listing_id = l.id AND ud.day >= $%d::date) g ON true
		WHERE `, nNow, nNow, nWin, nDay) + where
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, now.Add(-30*24*time.Hour), enum.DisputePartialRefund, enum.DisputeFullRefund)
	nSince, nP, nF := len(args)-2, len(args)-1, len(args)
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT l.id, l.short_code, l.model_code, a.id, a.name, l.seller_id, l.source_tag,
		p.price_in, p.price_out, p.price_cache_read, p.price_cache_write, mc.ref_price_in, mc.ref_price_out, l.rpm_limit, l.tpm_limit,
		g.gross, g.req, m30.success_rate_ppm, m30.meter_dev_ratio_ppm, COALESCE(m30.sample_n, 0), l.last_verified_at,
		(SELECT count(*) FROM disputes d WHERE d.seller_id = l.seller_id AND d.created_at >= $`+fmt.Sprint(nSince)+`),
		(SELECT count(*) FROM disputes d WHERE d.seller_id = l.seller_id AND d.created_at >= $`+fmt.Sprint(nSince)+` AND d.status IN ($`+fmt.Sprint(nP)+`, $`+fmt.Sprint(nF)+`)),
		EXISTS (SELECT 1 FROM payout_accounts pa WHERE pa.user_id = l.seller_id AND pa.account_kind = 1 AND pa.status = 2),
		(SELECT i.po_id FROM purchase_order_items i WHERE i.asset_id = l.asset_id AND i.model_code = l.model_code AND i.live LIMIT 1),
		(SELECT min(x.price_in) FROM listings xl JOIN listing_prices x ON x.id = xl.current_price_id WHERE xl.model_code = l.model_code AND xl.status = $1)`+
		from+fmt.Sprintf(` ORDER BY %s LIMIT $%d OFFSET $%d`, order, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type raw struct {
		c      Candidate
		seller int64
		livePO *int64
	}
	var list []raw
	for rows.Next() {
		var x raw
		var lid, aid int64
		var tag int16
		if err := rows.Scan(&lid, &x.c.ShortCode, &x.c.ModelCode, &aid, &x.c.AssetName, &x.seller, &tag,
			&x.c.Price.In, &x.c.Price.Out, &x.c.Price.CacheRead, &x.c.Price.CacheWrite, &x.c.RefPriceIn, &x.c.RefPriceOut, &x.c.RPM, &x.c.TPM,
			&x.c.Gross30d, &x.c.Requests30d, &x.c.SuccessRate30dPPM, &x.c.MeterDev30dPPM, &x.c.Sample30d, &x.c.LastVerifiedAt,
			&x.c.Disputes30d, &x.c.DisputesUpheld30d, &x.c.HasPayoutAccount, &x.livePO, &x.c.MarketMinIn); err != nil {
			return err
		}
		x.c.ListingID, x.c.AssetID, x.c.SourceTag = ids.Format(ids.Listing, lid), ids.Format(ids.Asset, aid), enum.SourceTag(tag)
		if ref := 3*x.c.RefPriceIn + x.c.RefPriceOut; ref > 0 {
			v := (3*x.c.Price.In + x.c.Price.Out) * 1_000_000 / ref
			x.c.RefDiscountPPM = &v
		}
		if x.livePO != nil {
			v := ids.Format(ids.PurchaseOrder, *x.livePO)
			x.c.LivePOID = &v
		}
		list = append(list, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	out := make([]Candidate, 0, len(list))
	for _, x := range list {
		x.c.Seller = supplierBrief(ctx, s.d.DB, x.seller)
		g, err := supplierGrade(ctx, s.d.DB, x.seller)
		if err != nil {
			return err
		}
		x.c.SellerGrade = g
		x.c.SuggestNote = suggestNote(x.c)
		out = append(out, x.c)
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

var gradeLabel = map[string]string{"preferred": "优选", "normal": "正常", "watch": "观察", "suspended": "暂停"}

// suggestNote 把「建议采购」的排序依据写成一句话（近 30 天成交、等级、价格相对参考价）。
func suggestNote(c Candidate) string {
	parts := []string{}
	if c.LivePOID != nil {
		parts = append(parts, "已在生效中的采购单上")
	}
	parts = append(parts, "等级"+gradeLabel[c.SellerGrade.Grade])
	parts = append(parts, fmt.Sprintf("近 30 天成交 %.2f 元", float64(c.Gross30d)/1e6))
	if c.RefDiscountPPM != nil {
		parts = append(parts, fmt.Sprintf("价格为参考价的 %.0f%%", float64(*c.RefDiscountPPM)/1e4))
	}
	return strings.Join(parts, "，")
}
