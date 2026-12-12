// Package keyquota 是 API Key 周期额度的共用口径。
//
// 由 K2 组（Key 管理与预算告警）先建；K1 组（网关执行周期额度 / RPM / TPM）复用这里的 PeriodBounds、PeriodUsage，
// 两边按同一个周期起止和同一个「已用」口径判断，避免页面显示「没用满」而网关已拒绝（或反过来）。修改前请先重读本文件。
//
// 口径：
//   - 周期（api_keys.quota_period）：0 不设、1 按天、2 按周、3 按月；按北京时间自然日 / 周一 00:00 起的自然周 / 自然月切分，
//     起点含、终点不含；终点即「下次重置时间」。
//   - 已用 = 本周期内这把 Key 已入账的调用费用：usage_records 的 buyer_cost 之和（billing_state = 1 已计费，
//     request_time 落在 [起点, now]）。走 usage_records_key_idx (api_key_id, request_time)。
//     还没入账的在途请求不在里面（网关侧如需更紧的实时判断，自己叠加在途预估）。
//     自买兜底已全额退回的记录不算：入账时这类记录 billing_state 仍是 1、buyer_cost 照记，
//     但随即全额冲正并 AddQuotaUsed(-buyer_cost)，总额度已扣回；周期口径按同一谓词排除，两者一致（见 notSelfRefunded）。
package keyquota

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
)

// 周期（api_keys.quota_period）。
const (
	PeriodNone  int16 = 0
	PeriodDay   int16 = 1
	PeriodWeek  int16 = 2
	PeriodMonth int16 = 3
)

// PeriodCode 返回周期的英文码（接口 JSON 用）：none / day / week / month。
func PeriodCode(p int16) string {
	switch p {
	case PeriodDay:
		return "day"
	case PeriodWeek:
		return "week"
	case PeriodMonth:
		return "month"
	}
	return "none"
}

// ParsePeriod 解析英文码；未知返回 false。
func ParsePeriod(s string) (int16, bool) {
	switch s {
	case "", "none":
		return PeriodNone, true
	case "day":
		return PeriodDay, true
	case "week":
		return PeriodWeek, true
	case "month":
		return PeriodMonth, true
	}
	return 0, false
}

// PeriodBounds 返回 now 所在周期的起点（含）与终点（不含，即下次重置时间），按北京时间切分。PeriodNone 返回零值。
func PeriodBounds(period int16, now time.Time) (start, end time.Time) {
	t := now.In(clock.Shanghai)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, clock.Shanghai)
	switch period {
	case PeriodDay:
		return day.UTC(), day.AddDate(0, 0, 1).UTC()
	case PeriodWeek:
		off := (int(t.Weekday()) + 6) % 7 // 周一 = 0
		s := day.AddDate(0, 0, -off)
		return s.UTC(), s.AddDate(0, 0, 7).UTC()
	case PeriodMonth:
		s := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, clock.Shanghai)
		return s.UTC(), s.AddDate(0, 1, 0).UTC()
	}
	return time.Time{}, time.Time{}
}

// Usage 是一把 Key 当前周期的用量。
type Usage struct {
	Period      int16
	Start, End  time.Time // Period = 0 时为零值
	UsedMicros  int64     // 本周期已入账费用（微元）；Period = 0 时为 0
	LimitMicros *int64    // period_limit_micros；nil 不限
}

// notSelfRefunded 是「不是已全额退回的自买兜底记录」的 SQL 谓词（r 为 usage_records 别名）。
// 自买 = 买家就是卖家（seller_id = user_id），先用这个廉价条件短路，绝大多数记录不会去查结算明细；
// 再看该记录的成交明细（type 1）是否有 self_purchase（reason 2）的冲正（走 settlement_entries_usage_uq 与 reverses_idx）。
const notSelfRefunded = ` AND NOT (r.seller_id IS NOT NULL AND r.seller_id = r.user_id AND EXISTS (
	SELECT 1 FROM settlement_entries d JOIN settlement_entries x ON x.reverses_entry_id = d.id AND x.type = 3 AND x.reversal_reason = 2
	 WHERE d.usage_record_id = r.id AND d.type = 1))`

// UsedBetween 返回 Key 在 [start, now] 内已入账的费用（微元）。
func UsedBetween(ctx context.Context, q db.Querier, keyID int64, start, now time.Time) (int64, error) {
	var used int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(r.buyer_cost), 0)::bigint FROM usage_records r
		WHERE r.api_key_id = $1 AND r.request_time >= $2 AND r.request_time <= $3 AND r.billing_state = 1`+notSelfRefunded, keyID, start, now).Scan(&used)
	return used, err
}

// PeriodUsage 读 Key 的周期设置并算出当前周期的已用费用。Key 不存在返回 db 的 no rows 错误。
func PeriodUsage(ctx context.Context, q db.Querier, keyID int64, now time.Time) (Usage, error) {
	var u Usage
	if err := q.QueryRow(ctx, `SELECT quota_period, period_limit_micros FROM api_keys WHERE id = $1`, keyID).Scan(&u.Period, &u.LimitMicros); err != nil {
		return u, err
	}
	if u.Period == PeriodNone {
		return u, nil
	}
	u.Start, u.End = PeriodBounds(u.Period, now)
	used, err := UsedBetween(ctx, q, keyID, u.Start, now)
	u.UsedMicros = used
	return u, err
}

// PeriodUsageMany 一次算多把 Key 的周期用量（Key 列表页用；只返回设了周期的 Key）。
func PeriodUsageMany(ctx context.Context, q db.Querier, keyIDs []int64, now time.Time) (map[int64]Usage, error) {
	out := map[int64]Usage{}
	if len(keyIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, quota_period, period_limit_micros FROM api_keys WHERE id = ANY($1) AND quota_period > 0`, keyIDs)
	if err != nil {
		return nil, err
	}
	var ids []int64
	var starts []time.Time
	for rows.Next() {
		var id int64
		var u Usage
		if err := rows.Scan(&id, &u.Period, &u.LimitMicros); err != nil {
			rows.Close()
			return nil, err
		}
		u.Start, u.End = PeriodBounds(u.Period, now)
		out[id] = u
		ids = append(ids, id)
		starts = append(starts, u.Start)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err = q.Query(ctx, `SELECT k.id, COALESCE((SELECT sum(r.buyer_cost) FROM usage_records r
			WHERE r.api_key_id = k.id AND r.request_time >= k.st AND r.request_time <= $3 AND r.billing_state = 1`+notSelfRefunded+`), 0)::bigint
		FROM unnest($1::bigint[], $2::timestamptz[]) AS k(id, st)`, ids, starts, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, used int64
		if err := rows.Scan(&id, &used); err != nil {
			return nil, err
		}
		u := out[id]
		u.UsedMicros = used
		out[id] = u
	}
	return out, rows.Err()
}
