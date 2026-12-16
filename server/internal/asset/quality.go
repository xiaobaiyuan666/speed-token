package asset

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

// 质量与计量自动暂停。
//
//	low_success：24 小时成功率 < low_success_pause_ppm（80%）且样本 ≥ market_min_samples（50）→ 暂停，重新验真通过自动恢复
//	metering   ：24 小时超容差请求占比 > metering_mismatch_pause_ppm（10%）且成功样本 ≥ market_min_samples，
//	             或 24 小时汇总的上游 token 总数高于平台计数总数超过 metering_sum_pause_ppm（5%）且计数样本 ≥ market_min_samples
//	             → 暂停，转运营复核（不自动追溯冲正）
//	reconcile  ：billing 日对账发现「网关成功记录 − SpendLogs 行」连续为正时调 AutoPause（billing/gap.go）
//
// 成功率、超容差占比的口径与 market 写 listing_metrics 的一致（listing_stats_5m 按 5 分钟桶汇总，扣除关联冲正条数，429 不计入分母），
// 这里直接从 listing_stats_5m 现算，不依赖 listing_metrics 行是否刚刷新。上游与平台 token 汇总读网关的 request_meters（只读）。
//
// token_sum 口径：上游输入取总量（非缓存 + 缓存读 + 缓存写，与 billing.CrossCheck 的 InputTotal 一致；原来只取非缓存部分），
// 逐行先减附加量扣减 adj = min(快照 overhead_in, max(0, 上游输入总量 − in_count))（与 overhead.Adj 同式，两种承担方式都扣）再汇总。
// 超容差占比 meter_dev_n 由 billing 入账时按扣减后的口径写，这里不用再扣。

// 风控事件规则码（risk_events.rule_code；riskcore 里没有的由本包定义）。
const (
	RuleLowSuccess    = "low_success"
	RuleMeteringPause = "metering_mismatch" // 与 billing 单笔超容差同一规则码，action = 暂停 listing、dedupe 键不同
	RuleReconcileGap  = "reconcile_gap"
)

// 系统设置键（迁移 20261112400001_asset_quality_pause_settings.sql 写默认值）。
const (
	SettingLowSuccessPausePPM  = "low_success_pause_ppm"
	SettingMeteringPausePPM    = "metering_mismatch_pause_ppm"
	SettingMeteringSumPausePPM = "metering_sum_pause_ppm"
)

// QualityParams 是质量暂停的阈值。
type QualityParams struct {
	MinSamples    int64
	LowSuccessPPM int64 // 成功率低于它暂停
	MeterPausePPM int64 // 超容差占比高于它暂停
	MeterSumPPM   int64 // 上游 token 汇总高出平台计数的比例高于它暂停
}

// QualityStats 是一个挂牌近 24 小时的统计。
type QualityStats struct {
	ListingID int64
	// 恢复前后的成功率样本分开，计量仍取完整 24 小时。
	RecoveredAt                           *time.Time
	ChangedAt                             time.Time
	FreshRequests, FreshSuccess, Fresh429 int64
	Requests                              int64 // 有效请求（扣除关联冲正）
	Success                               int64
	Err429                                int64
	MeterDev                              int64 // 超容差条数
	MeterN                                int64 // request_meters 里两路 token 都有的条数
	UpstreamT                             int64 // Σ 上游（输入总量含缓存读写 − 附加量扣减 adj）+ 上游输出
	PlatformT                             int64 // Σ 平台计数 in+out
	OverheadT                             int64 // Σ 附加量扣减 adj（逐行 overhead.Adj 口径；证据展示用）
}

// QualityVerdict 是判定结果；Reason 为空表示不暂停。
type QualityVerdict struct {
	Reason   string
	Note     string
	Evidence map[string]any
}

// JudgeQuality 按 5.3 判定是否需要暂停（纯函数）。计量问题优先于成功率（计量需运营复核，更严格）。
func JudgeQuality(s QualityStats, p QualityParams) QualityVerdict {
	if p.MinSamples <= 0 {
		p.MinSamples = 50
	}
	ev := map[string]any{"listing_id": ids.Format(ids.Listing, s.ListingID), "window": "24h", "min_samples": p.MinSamples}
	// 计量：超容差占比（分母为成功条数，与 listing_metrics.meter_dev_ratio_ppm 一致）
	if p.MeterPausePPM > 0 && s.Success >= p.MinSamples {
		ratio := s.MeterDev * 1_000_000 / s.Success
		if ratio > p.MeterPausePPM {
			ev["rule"], ev["meter_dev_n"], ev["success_n"], ev["meter_dev_ratio_ppm"], ev["threshold_ppm"] = "meter_dev_ratio", s.MeterDev, s.Success, ratio, p.MeterPausePPM
			return QualityVerdict{Reason: enum.PauseMetering, Note: "近 24 小时计量超容差请求占比超过阈值", Evidence: ev}
		}
	}
	// 计量：24 小时上游 token 汇总高于平台计数
	if p.MeterSumPPM > 0 && s.MeterN >= p.MinSamples && s.PlatformT > 0 {
		if (s.UpstreamT-s.PlatformT)*1_000_000 > p.MeterSumPPM*s.PlatformT {
			ev["rule"], ev["meter_n"], ev["upstream_tokens"], ev["platform_tokens"], ev["threshold_ppm"] = "token_sum", s.MeterN, s.UpstreamT, s.PlatformT, p.MeterSumPPM
			ev["overhead_deducted"] = s.OverheadT
			return QualityVerdict{Reason: enum.PauseMetering, Note: "近 24 小时上游 token 汇总高于平台计数超过阈值", Evidence: ev}
		}
	}
	// 已暂停过的坏样本不能在恢复后反复触发。跨越恢复时间的 5 分钟桶不参与。
	if s.RecoveredAt != nil {
		s.Requests, s.Success, s.Err429 = s.FreshRequests, s.FreshSuccess, s.Fresh429
		ev["recovered_at"] = s.RecoveredAt
	}
	// 限流既不计入分母，也不能用来凑足最低样本。

	if p.LowSuccessPPM > 0 && s.Requests-s.Err429 >= p.MinSamples {
		rate := min(s.Success*1_000_000/(s.Requests-s.Err429), 1_000_000)
		if rate < p.LowSuccessPPM {
			ev["rule"], ev["sample_n"], ev["success_n"], ev["err_429_n"], ev["success_rate_ppm"], ev["threshold_ppm"] = "success_rate", s.Requests, s.Success, s.Err429, rate, p.LowSuccessPPM
			return QualityVerdict{Reason: enum.PauseLowSuccess, Note: "本次观察期内成功率低于阈值", Evidence: ev}
		}
	}
	return QualityVerdict{}
}

func qualityParams(ctx context.Context, st *settings.Store) QualityParams {
	return QualityParams{
		MinSamples:    settingInt(ctx, st, settings.MarketMinSamples, 50),
		LowSuccessPPM: settingInt(ctx, st, SettingLowSuccessPausePPM, 800_000),
		MeterPausePPM: settingInt(ctx, st, SettingMeteringPausePPM, 100_000),
		MeterSumPPM:   settingInt(ctx, st, SettingMeteringSumPausePPM, 50_000),
	}
}

// qualityStats 读在售挂牌近 24 小时的统计（只返回样本数达到下限的）。
func qualityStats(ctx context.Context, q db.Querier, now time.Time, minSamples int64) ([]QualityStats, error) {
	from := now.Truncate(5 * time.Minute).Add(-24*time.Hour + 5*time.Minute)
	mfrom := now.Add(-24 * time.Hour)
	rows, err := q.Query(ctx, `
		WITH s AS (
		  SELECT listing_id, sum(req_n)::bigint req, sum(success_n)::bigint succ, sum(err_429_n)::bigint e429,
		         sum(meter_dev_n)::bigint dev, sum(reversed_related_n)::bigint rev,
		         sum(req_n-reversed_related_n) FILTER (WHERE bucket_start>=x.quality_recovered_at)::bigint fresh,
		         sum(success_n-reversed_related_n) FILTER (WHERE bucket_start>=x.quality_recovered_at)::bigint fresh_success,
		         sum(err_429_n) FILTER (WHERE bucket_start>=x.quality_recovered_at)::bigint fresh_429
		    FROM listing_stats_5m b JOIN listings x ON x.id=b.listing_id
		    WHERE x.status=$4 AND bucket_start >= $2 AND bucket_start <= $1 GROUP BY listing_id),
		r AS (
		  -- 输出口径与 billing.CrossCheckCal 相同（00 A63（10））：有可见推理时比总量；没有时上游扣掉 reasoning_tokens（推理不可见）
		  SELECT listing_id, in_count, out_count,
		         upstream_out - CASE WHEN COALESCE(out_reasoning, 0) > 0 THEN 0 ELSE LEAST(COALESCE(upstream_reasoning, 0), upstream_out) END upstream_out,
		         COALESCE(overhead_in, 0) oh,
		         upstream_in + COALESCE(upstream_cache_read, 0) + COALESCE(upstream_cache_write, 0) ui
		    FROM request_meters
		   WHERE created_at >= $3 AND created_at <= $1 AND listing_id IS NOT NULL AND NOT count_skipped
		     AND NOT in_uncalibrated AND NOT out_uncalibrated -- 计数没校准的请求只记录、不计入（00 A55）
		     AND upstream_in IS NOT NULL AND upstream_out IS NOT NULL AND in_count IS NOT NULL AND out_count IS NOT NULL),
		m AS (
		  SELECT listing_id, count(*)::bigint n,
		         sum(ui - LEAST(GREATEST(oh, 0), GREATEST(0, ui - in_count)) + upstream_out)::bigint up,
		         sum(in_count + out_count)::bigint plat,
		         sum(LEAST(GREATEST(oh, 0), GREATEST(0, ui - in_count)))::bigint ded
		    FROM r GROUP BY listing_id)
		SELECT l.id,l.status_changed_at,l.quality_recovered_at, greatest(coalesce(s.fresh,0),0),greatest(coalesce(s.fresh_success,0),0),coalesce(s.fresh_429,0),
		       greatest(COALESCE(s.req, 0) - COALESCE(s.rev, 0), 0), greatest(COALESCE(s.succ, 0) - COALESCE(s.rev, 0), 0),
		       COALESCE(s.e429, 0), COALESCE(s.dev, 0), COALESCE(m.n, 0), COALESCE(m.up, 0), COALESCE(m.plat, 0), COALESCE(m.ded, 0)
		  FROM listings l LEFT JOIN s ON s.listing_id = l.id LEFT JOIN m ON m.listing_id = l.id
		 WHERE l.status = $4 AND (COALESCE(s.req, 0) >= $5 OR COALESCE(m.n, 0) >= $5)
		 ORDER BY l.id`, now, from, mfrom, enum.ListingListed, minSamples)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QualityStats
	for rows.Next() {
		var s QualityStats
		if err := rows.Scan(&s.ListingID, &s.ChangedAt, &s.RecoveredAt, &s.FreshRequests, &s.FreshSuccess, &s.Fresh429, &s.Requests, &s.Success, &s.Err429, &s.MeterDev, &s.MeterN, &s.UpstreamT, &s.PlatformT, &s.OverheadT); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RunQualityPause 是 asset.quality_pause（每 5 分钟）：按 5.3 判定低成功率、计量偏差，命中的在售挂牌暂停（paused_by=系统），
// 同一事务记风控事件（action=暂停 listing，待复核）并给卖家发站内信。
func RunQualityPause(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	p := qualityParams(ctx, d.Settings)
	stats, err := qualityStats(ctx, d.DB, now, p.MinSamples)
	if err != nil {
		return err
	}
	var lids []int64
	verdicts := map[int64]QualityVerdict{}
	checked := map[int64]time.Time{}
	for _, s := range stats {
		if v := JudgeQuality(s, p); v.Reason != "" {
			lids = append(lids, s.ListingID)
			verdicts[s.ListingID] = v
			checked[s.ListingID] = s.ChangedAt
		}
	}
	eachListing(ctx, d, lids, func(tx pgx.Tx, l *Listing) error {
		// 统计与拿行锁之间如果发生了恢复，交给下一轮按新观察期判断。
		if !l.StatusChangedAt.Equal(checked[l.ID]) {
			return nil
		}
		v := verdicts[l.ID]
		rule := RuleLowSuccess
		if v.Reason == enum.PauseMetering {
			rule = RuleMeteringPause
		}
		_, err := autoPause(ctx, tx, l, v.Reason, v.Note, rule, v.Evidence, now)
		return err
	})
	return warnInterruptedStreams(ctx, d, now, p)
}

// AutoPause 由系统按质量、计量或对账规则暂停一个在售挂牌（paused_by=系统），同一事务记风控事件（action=暂停 listing）
// 并给卖家发站内信。不在售时不做任何事，返回 false。reason 取 enum.PauseLowSuccess / PauseMetering / PauseReconcile。
// 调用方提交事务后宜调 listingsync.RefreshMarket 让行情即时重算。
func AutoPause(ctx context.Context, tx db.Querier, listingID int64, reason, note, rule string, evidence map[string]any, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	return autoPause(ctx, tx, l, reason, note, rule, evidence, now)
}

func autoPause(ctx context.Context, tx db.Querier, l *Listing, reason, note, rule string, evidence map[string]any, now time.Time) (bool, error) {
	switch reason {
	case enum.PauseLowSuccess, enum.PauseMetering, enum.PauseReconcile:
	default:
		return false, fmt.Errorf("asset.AutoPause: 不支持的暂停原因 %q", reason)
	}
	if l.Status != enum.ListingListed {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem, PauseReason: reason,
		Note: note, Now: now, Action: "listing.system_pause"}); err != nil {
		return false, err
	}
	lst := ids.Format(ids.Listing, l.ID)
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidence["listing_id"], evidence["pause_reason"] = lst, reason
	if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: rule, SubjectType: enum.SubjectListing, SubjectID: l.ID,
		Action: enum.RiskPauseListing, Evidence: evidence, DedupeKey: fmt.Sprintf("pause:%s:%d", lst, now.UnixNano())}); err != nil {
		return false, err
	}
	title, body := pauseNotice(reason, l)
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindListingPaused, Title: title, Body: body,
		Target: "/sell/assets/" + ids.Format(ids.Asset, l.AssetID)}); err != nil {
		return false, err
	}
	return true, nil
}

// pauseNotice 是给卖家的站内信（不含上游原文、内部地址、阈值以外的内部信息）。
func pauseNotice(reason string, l *Listing) (string, string) {
	name := l.ModelCode + "（" + l.ShortCode + "）"
	switch reason {
	case enum.PauseLowSuccess:
		return "挂牌已自动暂停：成功率过低", "你的挂牌 " + name + " 在本次观察期内成功率低于平台阈值，已暂停接单。请在「我的挂牌」查看自动重测进度，修复后也可申请重新验真。"
	case enum.PauseOverhead:
		// 附加量变大的暂停由 verification 执行并发信（含前后数值）；这里的文案供其他调用方复用
		return "挂牌已暂停：附加提示词明显变大", "平台复测发现你的挂牌 " + name + " 每次附加提示词明显变大，已暂停，等待运营复核。如属正常调整，请提交说明材料。"
	case enum.PauseMetering:
		return "挂牌已自动暂停：计量偏差复核中", "你的挂牌 " + name + " 近 24 小时上游返回的 token 用量与平台计数偏差超过阈值，已被系统自动暂停并转人工复核。复核结论会通过站内信告知。"
	default:
		return "挂牌已自动暂停：对账异常", "你的挂牌 " + name + " 的调用记录在平台对账中持续缺失（可能是上游返回了重复的响应 ID），已被系统自动暂停并转人工复核。复核结论会通过站内信告知。"
	}
}
