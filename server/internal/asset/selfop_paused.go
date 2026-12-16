package asset

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 自营挂牌值守：平台自营 / 托管账号的挂牌暂停后，管理端「上游平台」页列出来、可一键重新验真或解除暂停，
// 暂停满 SelfOpPausedGrace 进超管待办「自营挂牌暂停」（report.adminTodos）。卖家自己暂停的不算（那是平台主动停的）。
// 起因：2026-11 线上 13 个自营挂牌被系统暂停数天没人发现——系统停止自动重测的挂牌不进任何待办，平台自己又不看卖家中心。

// SelfOpPausedGrace 是暂停多久才进待办（给自动重测第一档 30 分钟留出余量）。
const SelfOpPausedGrace = 2 * time.Hour

// SelfOpPausedItem 是一条暂停中的平台自有挂牌。
type SelfOpPausedItem struct {
	ListingID    string    `json:"listing_id"`
	ModelCode    string    `json:"model_code"`
	PlatformName string    `json:"platform_name"`
	GroupName    string    `json:"group_name"`
	PauseReason  string    `json:"pause_reason"`
	PausedBy     int16     `json:"paused_by"`
	PausedAt     time.Time `json:"paused_at"`
	PauseNote    *string   `json:"pause_note"`
	// 自动重测：Attempts 已排次数；NextAt 下次时间（null = 没有在自动重测）；HumanReason 转人工的原因
	Attempts    int        `json:"retest_attempts"`
	NextAt      *time.Time `json:"retest_next_at"`
	HumanReason *string    `json:"retest_human_reason"`
	// 最近一次验真（暂停之后发起的）
	LastVerdict  *int16     `json:"last_verdict"`
	LastError    *string    `json:"last_error"`
	LastFinished *time.Time `json:"last_finished_at"`
	LastRunning  bool       `json:"last_running"` // 有进行中的验真
}

// LoadSelfOpPaused 读平台自有货源里暂停中的挂牌（卖家自己暂停的除外），按暂停时间从早到晚。
func LoadSelfOpPaused(ctx context.Context, q db.Querier) ([]SelfOpPausedItem, error) {
	rows, err := q.Query(ctx, `SELECT l.id, l.model_code, COALESCE(p.name, ''), COALESCE(a.group_name, a.name), l.pause_reason, COALESCE(l.paused_by, 0),
		COALESCE(l.paused_at, l.status_changed_at), l.pause_note,
		COALESCE(t.attempts, 0), t.next_at, t.human_reason,
		r.verdict, r.error_code, r.finished_at, r.id IS NOT NULL AND r.finished_at IS NULL
		FROM listings l JOIN assets a ON a.id = l.asset_id
		LEFT JOIN supplier_platforms p ON p.id = a.platform_id
		LEFT JOIN listing_auto_retests t ON t.listing_id = l.id AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason
		LEFT JOIN LATERAL (SELECT vr.id, vr.verdict, vr.error_code, vr.finished_at FROM verification_reports vr
			WHERE vr.listing_id = l.id AND vr.created_at >= COALESCE(l.paused_at, l.status_changed_at) ORDER BY vr.created_at DESC LIMIT 1) r ON true
		WHERE l.status = $1 AND COALESCE(l.pause_reason, '') <> $2 AND `+sellerpolicy.PlatformOwnedSQL("l.seller_id")+`
		ORDER BY COALESCE(l.paused_at, l.status_changed_at), l.id`, enum.ListingPaused, enum.PauseSeller)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SelfOpPausedItem{}
	for rows.Next() {
		var it SelfOpPausedItem
		var lid int64
		var reason *string
		if err := rows.Scan(&lid, &it.ModelCode, &it.PlatformName, &it.GroupName, &reason, &it.PausedBy, &it.PausedAt, &it.PauseNote,
			&it.Attempts, &it.NextAt, &it.HumanReason, &it.LastVerdict, &it.LastError, &it.LastFinished, &it.LastRunning); err != nil {
			return nil, err
		}
		it.ListingID = ids.Format(ids.Listing, lid)
		if reason != nil {
			it.PauseReason = *reason
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// realizedDTO 是挂牌近 7 天的实际经营（自营盈亏，只在管理端「上游平台」页给）。
// 成本是估算：按挂牌当前的上游成本单价（cost，微元 / 百万 token）乘近 7 天用量；附加提示词按输入成本单价计。
type realizedDTO struct {
	Requests       int64  `json:"requests"`
	RevenueMicros  int64  `json:"revenue_micros"`       // 买家支付（自营时全归平台）
	CostMicros     *int64 `json:"cost_micros"`          // 估算上游成本（含附加提示词）；成本单价取不到时为 null
	OverheadMicros *int64 `json:"overhead_cost_micros"` // 其中附加提示词成本
	OverheadTokens int64  `json:"overhead_tokens"`      // 近 7 天扣除的附加提示词 token 总量
	MarginMicros   *int64 `json:"margin_micros"`        // 毛利 = 收入 − 估算成本
	MarginPPM      *int64 `json:"margin_ppm"`           // 毛利率（收入为 0 时为 null）
}

type usage7d struct {
	req, revenue, in, out, cr, cw, overhead int64
}

// realizedWindow 是自营盈亏的统计窗口。
const realizedWindow = 7 * 24 * time.Hour

// loadUsage7d 读一批挂牌近 7 天的用量与买家支付（只算已计费的调用）。
func loadUsage7d(ctx context.Context, q db.Querier, listingIDs []int64, now time.Time) (map[int64]usage7d, error) {
	out := map[int64]usage7d{}
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT listing_id, count(*), COALESCE(sum(buyer_cost), 0)::bigint, COALESCE(sum(in_tokens), 0)::bigint, COALESCE(sum(out_tokens), 0)::bigint,
		COALESCE(sum(cache_read_tokens), 0)::bigint, COALESCE(sum(cache_write_tokens), 0)::bigint, COALESCE(sum(overhead_tokens), 0)::bigint
		FROM usage_records WHERE listing_id = ANY($1) AND request_time >= $2 AND billing_state = $3 GROUP BY listing_id`,
		listingIDs, now.Add(-realizedWindow), enum.BillingCharged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var u usage7d
		if err := rows.Scan(&id, &u.req, &u.revenue, &u.in, &u.out, &u.cr, &u.cw, &u.overhead); err != nil {
			return nil, err
		}
		out[id] = u
	}
	return out, rows.Err()
}

// tokCost 是 tokens × 单价（微元 / 百万 token）→ 微元，四舍五入。
func tokCost(tokens int64, perM *int64) float64 {
	if perM == nil || tokens == 0 {
		return 0
	}
	return float64(tokens) * float64(*perM) / 1e6
}

// realizedOf 按用量与成本单价算近 7 天经营；没有调用返回 nil。
func realizedOf(u usage7d, ok bool, cost *cost4DTO) *realizedDTO {
	if !ok || u.req == 0 {
		return nil
	}
	r := &realizedDTO{Requests: u.req, RevenueMicros: u.revenue, OverheadTokens: u.overhead}
	if cost == nil || cost.In == nil || cost.Out == nil {
		return r
	}
	cr, cw := cost.CacheRead, cost.CacheWrite
	if cr == nil {
		cr = cost.In
	}
	if cw == nil {
		cw = cost.In
	}
	ov := int64(tokCost(u.overhead, cost.In) + 0.5)
	total := int64(tokCost(u.in+u.overhead, cost.In) + tokCost(u.out, cost.Out) + tokCost(u.cr, cr) + tokCost(u.cw, cw) + 0.5)
	m := u.revenue - total
	r.CostMicros, r.OverheadMicros, r.MarginMicros = &total, &ov, &m
	if u.revenue > 0 {
		ppm := m * 1_000_000 / u.revenue
		r.MarginPPM = &ppm
	}
	return r
}
