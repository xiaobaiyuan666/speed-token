package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 按 listing 的「网关成功记录 − SpendLogs 行」缺行监控。
// 上游返回重复响应 ID 时 SpendLogs 以响应 ID 为主键静默丢行，入账以网关为准不受影响，
// 但核对与兜底失效，所以缺行持续为正的挂牌暂停，pause_reason = reconcile，转运营复核。
//
//	每次日对账（有 SpendLogs 连接时）对当日 [dayStart, dayEnd) 的网关成功记录（request_meters：未补录、无错误码、状态码 < 400），
//	按 call id 查 SpendLogs 扫描范围 [dayStart, dayEnd + 增量窗口) 里是否有对应行；缺行数写 reconcile_listing_gaps（重跑覆盖）。
//	连续 reconcile_gap_pause_days（默认 2）个自然日缺行数 ≥ reconcile_gap_min（默认 1）→ asset.AutoPause(reconcile)。

const (
	settingGapPauseDays = "reconcile_gap_pause_days"
	settingGapMin       = "reconcile_gap_min"
)

// ListingGap 是一个挂牌一日的缺行统计。
type ListingGap struct {
	ListingID  int64
	GatewayN   int64
	SpendLogsN int64 // 网关成功记录里在 SpendLogs 找到对应行的条数
	MissingN   int64
}

func (s *Service) settingInt(ctx context.Context, key string, def int64) int64 {
	if s.Settings == nil {
		return def
	}
	if v, err := s.Settings.Int64(ctx, key); err == nil {
		return v
	}
	return def
}

// listingGaps 统计并落库当日各挂牌的缺行数，然后对连续为正的挂牌做暂停。
func (s *Service) listingGaps(ctx context.Context, runID int64, dayStart, dayEnd, scanEnd time.Time) ([]ListingGap, error) {
	matched := map[int64]int64{}
	cursor := ""
	for {
		evs, next, err := s.Spend.PullUsage(ctx, dayStart, scanEnd, cursor, 2000)
		if err != nil {
			return nil, err
		}
		var callIDs []string
		for _, ev := range evs {
			if ev.CallID != "" {
				callIDs = append(callIDs, ev.CallID)
			}
		}
		if len(callIDs) > 0 {
			rows, err := s.DB.Query(ctx, `SELECT listing_id, count(DISTINCT request_id) FROM request_meters
				WHERE request_id = ANY($1) AND created_at >= $2 AND created_at < $3 AND `+gatewaySuccess+` GROUP BY listing_id`,
				callIDs, dayStart, dayEnd)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var lid, n int64
				if err := rows.Scan(&lid, &n); err != nil {
					rows.Close()
					return nil, err
				}
				matched[lid] += n
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	rows, err := s.DB.Query(ctx, `SELECT listing_id, count(DISTINCT request_id) FROM request_meters
		WHERE created_at >= $1 AND created_at < $2 AND `+gatewaySuccess+` GROUP BY listing_id ORDER BY listing_id`, dayStart, dayEnd)
	if err != nil {
		return nil, err
	}
	var gaps []ListingGap
	for rows.Next() {
		var g ListingGap
		if err := rows.Scan(&g.ListingID, &g.GatewayN); err != nil {
			rows.Close()
			return nil, err
		}
		g.SpendLogsN = min(matched[g.ListingID], g.GatewayN)
		g.MissingN = g.GatewayN - g.SpendLogsN
		gaps = append(gaps, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	day := dayOf(dayStart).Format("2006-01-02")
	for _, g := range gaps {
		if _, err := s.DB.Exec(ctx, `INSERT INTO reconcile_listing_gaps (listing_id, day, run_id, gateway_n, spendlogs_n, missing_n)
			VALUES ($1, $2::date, $3, $4, $5, $6)
			ON CONFLICT (listing_id, day) DO UPDATE SET run_id = EXCLUDED.run_id, gateway_n = EXCLUDED.gateway_n,
			       spendlogs_n = EXCLUDED.spendlogs_n, missing_n = EXCLUDED.missing_n, updated_at = now()`,
			g.ListingID, day, runID, g.GatewayN, g.SpendLogsN, g.MissingN); err != nil {
			return nil, err
		}
	}
	return gaps, s.pauseOnGaps(ctx, gaps, dayStart)
}

// gatewaySuccess 是「网关成功记录」的条件：有挂牌、不是回调或 SpendLogs 补录出来的（count_skipped）、没有平台错误码、状态码 < 400。
const gatewaySuccess = `listing_id IS NOT NULL AND NOT count_skipped AND error_code IS NULL AND COALESCE(status_code, 200) < 400`

// pauseOnGaps 对当日缺行数达到下限、且此前连续 N−1 日也达到的挂牌暂停（reconcile）。
func (s *Service) pauseOnGaps(ctx context.Context, gaps []ListingGap, dayStart time.Time) error {
	days := max(s.settingInt(ctx, settingGapPauseDays, 2), 1)
	minN := max(s.settingInt(ctx, settingGapMin, 1), 1)
	d0 := dayOf(dayStart)
	first := d0.AddDate(0, 0, -int(days-1)).Format("2006-01-02")
	var models []string
	for _, g := range gaps {
		if g.MissingN < minN {
			continue
		}
		var n int64
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM reconcile_listing_gaps
			WHERE listing_id = $1 AND day >= $2::date AND day <= $3::date AND missing_n >= $4`,
			g.ListingID, first, d0.Format("2006-01-02"), minN).Scan(&n); err != nil {
			return err
		}
		if n < days {
			continue
		}
		var code string
		var paused bool
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			ev := map[string]any{"day": d0.Format("2006-01-02"), "consecutive_days": days, "gateway_n": g.GatewayN,
				"spendlogs_n": g.SpendLogsN, "missing_n": g.MissingN, "min_missing": minN}
			ok, err := asset.AutoPause(ctx, tx, g.ListingID, enum.PauseReconcile,
				fmt.Sprintf("连续 %d 日网关记录多于 SpendLogs（缺行 %d 条）", days, g.MissingN), asset.RuleReconcileGap, ev, s.now())
			if err != nil || !ok {
				return err
			}
			paused = true
			return tx.QueryRow(ctx, `SELECT model_code FROM listings WHERE id = $1`, g.ListingID).Scan(&code)
		})
		if err != nil {
			s.log().Error("billing: 对账缺行暂停失败", "listing", ids.Format(ids.Listing, g.ListingID), "err", err)
			continue
		}
		if paused {
			s.log().Warn("billing: 对账缺行持续为正，已暂停挂牌", "listing", ids.Format(ids.Listing, g.ListingID), "missing", g.MissingN)
			models = append(models, code)
		}
	}
	if len(models) > 0 && s.Redis != nil {
		listingsync.RefreshMarket(ctx, &app.Deps{DB: s.DB, Redis: s.Redis, Settings: s.Settings, Clock: s.clock(), Log: s.log()}, models...)
	}
	return nil
}
