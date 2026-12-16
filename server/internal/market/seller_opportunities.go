package market

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 每个模型只推荐一个自己的接入点。仅返回需求是否存在，不暴露买家、次数、金额或其他卖家信息。
type sellerOpportunity struct {
	ModelCode string `json:"model_code"`
	AssetID   string `json:"asset_id"`
	AssetName string `json:"asset_name"`
	ListingID string `json:"listing_id,omitempty"`
	Sellers   int    `json:"sellers"`
	Watched   bool   `json:"watched"`
	Charged   bool   `json:"charged"`
	Action    string `json:"action"`
}

func (h *handlers) sellerOpportunities(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	frozen, err := h.demandSeller(ctx, uid)
	if err != nil {
		return err
	}
	now := h.now().In(clock.Shanghai)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, clock.Shanghai)
	yesterday := today.AddDate(0, 0, -1)
	const limit = 100
	rows, err := h.d.DB.Query(ctx, opportunityQuery,
		uid, now, enum.ListingListed, enum.VerifyVerified, enum.UserActive,
		today.AddDate(0, 0, -6).Format(time.DateOnly), yesterday.Format(time.DateOnly), yesterday, now.Truncate(time.Hour).Add(time.Hour),
		enum.ListingPaused, enum.ListingDraft, enum.ListingRejected, enum.ListingDelisted, enum.ListingVerifying,
		enum.CatalogEnabled, enum.ModelChat, enum.ProtocolAnthropic, limit+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []sellerOpportunity{}
	for rows.Next() {
		var op sellerOpportunity
		var asset, listing int64
		if err := rows.Scan(&op.ModelCode, &asset, &op.AssetName, &listing, &op.Sellers, &op.Watched, &op.Charged, &op.Action); err != nil {
			return err
		}
		op.AssetID = ids.Format(ids.Asset, asset)
		if listing != 0 {
			op.ListingID = ids.Format(ids.Listing, listing)
		}
		items = append(items, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var ready, stale int
	if !frozen {
		args := h.demandArgs(ctx, now, uid)
		args["sellers"] = []int64{uid}
		if err := h.d.DB.QueryRow(ctx, sellerDemandStatus+`
            SELECT count(*) FILTER (WHERE ready),count(*) FILTER (WHERE stale) FROM matches`, args).Scan(&ready, &stale); err != nil {
			return err
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, map[string]any{"ready_demands": ready, "stale_demands": stale,
		"items": items[:min(len(items), limit)], "truncated": len(items) > limit, "frozen": frozen, "as_of": now})
	return nil
}

// 只读现有检测结果，不探测上游。新增模型只取当前编辑页可带入的最近一次成功检测，
// 忽略手工改映射的行。已建挂牌优先，用挂牌自己的状态决定入口，平台采购挂牌由采购端维护。
// 供给复用自选提醒的验真及生效时间条件，按挂牌卖家去重。本人或本人供货的代售已在供时不推荐。
// 需求与运营供需同取近 7 个北京日的正扣费汇总（昨天起读小时表，含赠金），以及当前自选。
// 仅计其他正常账号，避免卖家用自己的自选或历史消费触发推荐。
const opportunityQuery = `
WITH mine AS (
    SELECT id, name, protocol, import_model_map,
        NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id=a.id AND l.po_item_id IS NULL AND l.status=$14) editable
    FROM assets a WHERE seller_id=$1 AND deleted_at IS NULL AND key_destroyed_at IS NULL AND pending_kind IS NULL
), inventory AS (
    SELECT l.model_code, a.id asset, a.name, l.id listing, a.protocol,
        CASE
          WHEN l.status=$10 AND l.pause_reason IN ('seller','seller_frozen','account_disabled') THEN 'resume'
          WHEN l.status=$10 AND l.pause_reason IN ('price_cap','upstream_cost') THEN 'reprice'
          WHEN l.status=$10 AND l.pause_reason IN ('unavailable','upstream_auth','low_success','idle','address') THEN 'reverify'
          WHEN l.status=$3 AND p.id IS NULL THEN 'check_price'
          WHEN l.status=$11 AND a.editable THEN 'draft'
          WHEN l.status=$12 AND a.editable THEN 'revise'
          WHEN l.status=$13 AND a.editable THEN 'relist'
        END AS action
    FROM mine a JOIN listings l ON l.asset_id=a.id AND l.seller_id=$1 AND l.po_item_id IS NULL
    LEFT JOIN listing_prices p ON p.listing_id=l.id AND p.canceled_at IS NULL AND p.effective_from<=$2
        AND (p.effective_to IS NULL OR p.effective_to>$2)
    WHERE NOT l.delist_violation
    UNION ALL
    SELECT model->>'model_code',a.id,a.name,0,a.protocol,'add'
    FROM mine a
    JOIN LATERAL (
        SELECT status,result FROM asset_probe_tasks WHERE asset_id=a.id AND seller_id=$1
        ORDER BY created_at DESC,id DESC LIMIT 1
    ) t ON t.status=3 AND t.result->>'connectivity'='pass' AND t.result->>'models_listed'='true'
    CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(t.result->'models')='array' THEN t.result->'models' ELSE '[]' END) model
    WHERE a.editable AND model->>'listable'='true' AND model->>'upstream_model'<>''
      AND COALESCE(a.import_model_map->>(model->>'upstream_model'),model->>'model_code')=model->>'model_code'
      AND NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id=a.id AND l.model_code=model->>'model_code' AND l.po_item_id IS NULL)
), candidate AS (
    SELECT DISTINCT ON (i.model_code) i.*
    FROM inventory i JOIN models_catalog m USING (model_code)
    WHERE i.action IS NOT NULL AND m.status=$15 AND (m.kind=$16 OR COALESCE(m.baseline_version,'')<>'')
      AND (i.protocol<>$17 OR lower(m.vendor)='anthropic' OR m.model_code LIKE 'claude%')
    ORDER BY i.model_code, CASE i.action WHEN 'resume' THEN 1 WHEN 'draft' THEN 2 WHEN 'reprice' THEN 3
        WHEN 'reverify' THEN 4 WHEN 'revise' THEN 5 WHEN 'relist' THEN 6 WHEN 'add' THEN 7 ELSE 8 END, i.asset
), scarce AS (
    SELECT c.*,s.sellers
    FROM candidate c
    JOIN LATERAL (
        SELECT count(DISTINCT l.seller_id) sellers, bool_or(l.seller_id=$1 OR a.seller_id=$1) own
        FROM listings l JOIN assets a ON a.id=l.asset_id
        JOIN listing_prices p ON p.listing_id=l.id AND p.canceled_at IS NULL AND p.effective_from<=$2
            AND (p.effective_to IS NULL OR p.effective_to>$2)
        WHERE l.model_code=c.model_code AND l.status=$3 AND l.verify_status=$4
    ) s ON s.sellers<=1 AND NOT COALESCE(s.own,false)
), watched AS (
    SELECT DISTINCT x.model_code FROM user_watchlists w JOIN users u ON u.id=w.user_id
    CROSS JOIN LATERAL unnest(w.model_codes) x(model_code)
    JOIN scarce c ON c.model_code=x.model_code
    WHERE u.status=$5 AND u.id<>$1
), charged AS (
    SELECT DISTINCT b.model_code FROM (
        SELECT user_id,model_code FROM usage_daily WHERE day>=$6::date AND day<$7::date AND buyer_cost>0
        UNION ALL
        SELECT user_id,model_code FROM usage_hourly WHERE bucket_start>=$8 AND bucket_start<$9 AND buyer_cost>0
    ) b JOIN scarce c ON c.model_code=b.model_code JOIN users u ON u.id=b.user_id
    WHERE u.status=$5 AND u.id<>$1
)
SELECT s.model_code,s.asset,s.name,s.listing,s.sellers,w.model_code IS NOT NULL,b.model_code IS NOT NULL,s.action
FROM scarce s LEFT JOIN watched w USING(model_code) LEFT JOIN charged b USING(model_code)
WHERE w.model_code IS NOT NULL OR b.model_code IS NOT NULL
ORDER BY s.sellers,b.model_code IS NULL,w.model_code IS NULL,s.model_code LIMIT $18`
