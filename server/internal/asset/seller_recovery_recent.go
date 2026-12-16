package asset

import (
	"context"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/billing/deliverysql"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 只向本人返回挂牌身份、暂停原因枚举和交易结果汇总，不带原始拦截说明、买家或探针详情。
type recoveryFollowup struct {
	ID             string     `json:"id"`
	AssetID        string     `json:"asset_id"`
	AssetName      string     `json:"asset_name"`
	Model          string     `json:"model_code"`
	Short          *string    `json:"short_code"`
	Restored       time.Time  `json:"restored_at"`
	Recoveries     int64      `json:"recoveries"`
	PreviousReason string     `json:"previous_reason"`
	PausedAt       *time.Time `json:"paused_at,omitempty"`
	Reason         string     `json:"pause_reason,omitempty"`
	Last           *time.Time `json:"last_request_at,omitempty"`
	Delivered      int64      `json:"delivered"`
	Interrupted    int64      `json:"interrupted"`
	Failed         int64      `json:"failed"`
	Limited        int64      `json:"limited"`
	Disconnected   int64      `json:"disconnected"`
	Other          int64      `json:"other"`
}

// recentRecoveries 通过状态机同事务解除的挂牌拦截确定恢复时间。保留七天内最近一次
// 恢复及重复恢复次数；下架后重新上架从新周期开始，不能把上架动作当成故障恢复。
func recentRecoveries(ctx context.Context, d *app.Deps, r *http.Request, seller int64) (httpx.List[recoveryFollowup], error) {
	var empty httpx.List[recoveryFollowup]
	q := r.URL.Query()
	if seller <= 0 || q.Get("recovery") != "recent" || q.Get("tab") != "" || (q.Get("status") != "" && q.Get("status") != "paused" && q.Get("status") != "listed") {
		return empty, httpx.BadRequest("请选择最近恢复、在售或再次暂停的挂牌")
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return empty, err
	}
	now := nowOf(d)
	clauses, args, err := listingFilter(r, []any{now.Add(-7 * 24 * time.Hour), now, seller, enum.ListingListed, enum.ListingPaused, p.PageSize, p.Offset()})
	if err != nil {
		return empty, err
	}
	from := ` FROM listings l JOIN assets a ON a.id=l.asset_id
    JOIN LATERAL (
        SELECT b.lifted_at,split_part(b.reason,':',1) AS reason,
               count(*) FILTER (WHERE split_part(b.reason,':',1)<>'delisted') OVER () AS recoveries
        FROM gateway_blocklist b
        WHERE b.scope=1 AND b.scope_id=l.id AND b.lifted_at >= $1 AND b.lifted_at <= $2
          AND b.lifted_at>=b.created_at AND (l.delisted_at IS NULL OR b.lifted_at>l.delisted_at)
        ORDER BY b.lifted_at DESC,b.id DESC LIMIT 1
    ) h ON h.reason<>'delisted'
    WHERE l.seller_id=$3 AND a.deleted_at IS NULL
        AND ((l.status=$4 AND l.status_changed_at=h.lifted_at)
          OR (l.status=$5 AND l.paused_at>=h.lifted_at))`
	if len(clauses) > 0 {
		from += " AND " + strings.Join(clauses, " AND ")
	}
	// 先按挂牌分页，再取本页恢复后的请求。再次暂停时截到暂停时刻。排除探针、平台
	// 拦截、中间重试和自用流量；与交付明细共享最终尝试和流式中断的判定。
	rows, err := d.DB.Query(ctx, `WITH tracked AS MATERIALIZED (
      SELECT l.id,l.asset_id,l.model_code,l.short_code,a.name,a.seller_id AS owner_id,
             h.lifted_at,h.reason,h.recoveries,l.paused_at,l.pause_reason`+from+`
    ), page AS (
      SELECT * FROM tracked ORDER BY paused_at DESC NULLS LAST,lifted_at DESC,id LIMIT $6 OFFSET $7
    ), results AS (
      SELECT p.id,u.request_time,`+deliverysql.DeliveryOutcomeSQL+` AS outcome
      FROM page p JOIN usage_records u ON u.listing_id=p.id AND u.seller_id=$3 AND u.model_code=p.model_code
      WHERE u.request_time >= $1 AND u.request_time < $2
        AND u.request_time >= p.lifted_at AND (p.paused_at IS NULL OR u.request_time<p.paused_at)
        AND u.user_id<>$3 AND u.user_id<>p.owner_id AND `+deliverysql.FinalDeliverySQL+`
    ), stats AS (
      SELECT id,max(request_time) AS last_at,
        count(*) FILTER(WHERE outcome='delivered') AS delivered,
        count(*) FILTER(WHERE outcome='stream_errors') AS interrupted,
        count(*) FILTER(WHERE outcome='service_errors') AS failed,
        count(*) FILTER(WHERE outcome='limited') AS limited,
        count(*) FILTER(WHERE outcome='disconnected') AS disconnected,
        count(*) FILTER(WHERE outcome='other') AS other
      FROM results WHERE outcome<>'blocked' GROUP BY id
    )
    SELECT t.total,p.id,p.asset_id,p.model_code,p.short_code,p.name,p.lifted_at,p.reason,p.recoveries,
        p.paused_at,coalesce(p.pause_reason,''),s.last_at,
        coalesce(s.delivered,0),coalesce(s.interrupted,0),coalesce(s.failed,0),coalesce(s.limited,0),
        coalesce(s.disconnected,0),coalesce(s.other,0)
    FROM (SELECT count(*) AS total FROM tracked) t LEFT JOIN page p ON true LEFT JOIN stats s ON s.id=p.id
    ORDER BY p.paused_at DESC NULLS LAST,p.lifted_at DESC,p.id`, args...)
	if err != nil {
		return empty, err
	}
	defer rows.Close()
	var items []recoveryFollowup
	var total int64
	for rows.Next() {
		var f recoveryFollowup
		var id, assetID *int64
		var model, name, reason *string
		var restored *time.Time
		var count *int64
		if err := rows.Scan(&total, &id, &assetID, &model, &f.Short, &name, &restored, &reason, &count, &f.PausedAt, &f.Reason,
			&f.Last, &f.Delivered, &f.Interrupted, &f.Failed, &f.Limited, &f.Disconnected, &f.Other); err != nil {
			return empty, err
		}
		if id == nil {
			continue
		}
		f.ID, f.AssetID = ids.Format(ids.Listing, *id), ids.Format(ids.Asset, *assetID)
		f.AssetName, f.Model, f.Restored, f.Recoveries = *name, *model, restored.UTC(), *count
		if validPauseReason(*reason) {
			f.PreviousReason = *reason
		}
		if !validPauseReason(f.Reason) {
			f.Reason = ""
		}
		items = append(items, f)
	}
	return httpx.NewList(items, total, p), rows.Err()
}
