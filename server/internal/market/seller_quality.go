package market

import (
	"context"
	"slices"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// QualityPeriod 沿用挂牌聚合的 5 分钟桶，另排除可确认的未计费客户端断开。
// 失败数不含 429；低样本仍给出实际次数，隐藏比率和延迟。
type QualityPeriod struct {
	Requests       int64  `json:"requests"`
	Failed         int64  `json:"failed"`
	Limited        int64  `json:"limited"`
	Interrupted    int64  `json:"interrupted"`
	Streams        int64  `json:"streams"`
	Disconnected   int64  `json:"disconnected"`
	SuccessRatePPM *int64 `json:"success_rate_ppm"`
	TTFTMS         *int64 `json:"ttft_ms"`
}

// OngoingIssue 仅比较相邻两小时都触发且样本充足的同一个指标。
type OngoingIssue struct {
	Issue string `json:"issue"`
	Trend string `json:"trend"` // worse / easing / steady
}

// RecentQuality 仅用于卖家排查，既不改变路由档位，也不自动触发重测。
type RecentQuality struct {
	Until          time.Time      `json:"until"`
	Current        QualityPeriod  `json:"current"`
	Previous       QualityPeriod  `json:"previous"`
	Baseline       QualityPeriod  `json:"baseline"`
	Issues         []string       `json:"issues"`
	PreviousIssues []string       `json:"previous_issues"`
	Ongoing        []OngoingIssue `json:"ongoing,omitempty"`
	Status         string         `json:"status"`
}

// LoadRecentQuality 对已经过卖家归属筛选的挂牌批量读取最近两个完整小时。
// 两段共用其前 24 小时基准，均不含正在写入的 5 分钟桶，边界为左闭右开。
func LoadRecentQuality(ctx context.Context, q db.Querier, listingIDs []int64, now time.Time, minSamples int64) (map[int64]*RecentQuality, error) {
	out := make(map[int64]*RecentQuality, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	until := now.UTC().Truncate(5 * time.Minute)
	minSamples = max(minSamples, 1)
	for _, id := range listingIDs {
		out[id] = &RecentQuality{Until: until}
	}
	rows, err := q.Query(ctx, `WITH buckets AS (SELECT listing_id,
            CASE WHEN bucket_start >= $3 THEN 0 WHEN bucket_start >= $4 THEN 1 ELSE 2 END AS period,
            greatest(sum(req_n) - sum(reversed_related_n), 0)::bigint AS requests,
            greatest(sum(success_n) - sum(reversed_related_n), 0)::bigint AS successes,
            sum(err_429_n)::bigint AS limited,
            round(sum(ttft_p50_ms::bigint * req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0)
              / nullif(sum(req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0), 0))::bigint AS ttft,
            sum(greatest(success_n - reversed_related_n,0)) FILTER (WHERE ttft_p50_ms IS NOT NULL)::bigint AS timed
          FROM listing_stats_5m
         WHERE listing_id = ANY($1::bigint[]) AND bucket_start >= $5 AND bucket_start < $2
         GROUP BY listing_id, period
         ), events AS (
            SELECT listing_id, CASE WHEN request_time >= $3 THEN 0 WHEN request_time >= $4 THEN 1 ELSE 2 END AS period,
                   count(*) FILTER (WHERE billing_state=$6 AND COALESCE(error_code,'')<>'') AS interrupted,
                   count(*) FILTER (WHERE billing_state=$6) AS streams,
                   count(*) FILTER (WHERE billing_state=$7) AS disconnected
              FROM usage_records
             WHERE listing_id=ANY($1::bigint[]) AND request_time >= $5 AND request_time < $2
               AND ( (billing_state=$6 AND is_stream AND status_code=200 AND NOT client_disconnected
                      AND COALESCE(lower(error_code),'') NOT IN ('client_disconnected','content_blocked','content_check_unavailable'))
                  OR (billing_state=$7 AND COALESCE(status_code,0) NOT IN (400,403,413,429)
                      AND (client_disconnected OR status_code=499 OR lower(error_code)='client_disconnected')
                      AND COALESCE(lower(error_code),'') NOT IN ('content_blocked','content_check_unavailable')) )
             GROUP BY listing_id, period
         )
         SELECT listing_id, period, COALESCE(requests,0), COALESCE(successes,0), COALESCE(limited,0), ttft,
                COALESCE(timed,0), COALESCE(interrupted,0), COALESCE(streams,0), COALESCE(disconnected,0)
           FROM buckets FULL JOIN events USING (listing_id,period)`,
		listingIDs, until, until.Add(-time.Hour), until.Add(-2*time.Hour), until.Add(-26*time.Hour), enum.BillingCharged, enum.BillingFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, success, timed int64
		var period int
		var p QualityPeriod
		if err := rows.Scan(&id, &period, &p.Requests, &success, &p.Limited, &p.TTFTMS, &timed, &p.Interrupted, &p.Streams, &p.Disconnected); err != nil {
			return nil, err
		}
		// 聚合可能漏桶，最多剔除已计入失败的次数，不能倒扣成功或 429。
		p.Requests -= min(p.Disconnected, max(0, p.Requests-p.Limited-success))
		eligible := p.Requests - p.Limited
		p.Failed = max(0, eligible-success)
		if p.Requests < minSamples || timed < minSamples {
			p.TTFTMS = nil
		}
		if eligible >= minSamples {
			ppm := min(success*1_000_000/eligible, 1_000_000)
			p.SuccessRatePPM = &ppm
		}
		r := out[id]
		switch period {
		case 0:
			r.Current = p
		case 1:
			r.Previous = p
		case 2:
			r.Baseline = p
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range out {
		r.classify(minSamples)
	}
	return out, nil
}

func (p QualityPeriod) issues(baseline QualityPeriod, minSamples int64) []string {
	issues := []string{}
	// 已计费的断流单列，不回写挂牌质量桶或自动降权。即使缺少足量样本，也能复核具体记录。
	if p.Interrupted > 0 {
		issues = append(issues, "interrupted")
	}
	if p.Requests < minSamples {
		return issues
	}
	if p.SuccessRatePPM != nil && *p.SuccessRatePPM < normalSuccessPPM {
		issues = append(issues, "failure")
	}
	// 429 不影响成功率，达到两次且占比至少 5% 时单独提醒。
	if p.Limited >= 2 && p.Limited*20 >= p.Requests {
		issues = append(issues, "throttle")
	}
	// 比自己的 24 小时基准慢至少 50% 且增加至少半秒。
	if t, base := p.TTFTMS, baseline.TTFTMS; t != nil && base != nil && *t >= *base+500 && *t*2 >= *base*3 {
		issues = append(issues, "latency")
	}
	return issues
}

func (r *RecentQuality) classify(minSamples int64) {
	r.Issues = r.Current.issues(r.Baseline, minSamples)
	r.PreviousIssues = r.Previous.issues(r.Baseline, minSamples)
	r.Ongoing = nil
	for _, issue := range r.Issues {
		if !slices.Contains(r.PreviousIssues, issue) {
			continue
		}
		// 断流逐笔展示，不因流量增加或样本不足就判定正在恶化。
		if issue == "interrupted" && (r.Current.Streams < minSamples || r.Previous.Streams < minSamples) {
			continue
		}
		delta := r.Current.severity(issue) - r.Previous.severity(issue)
		trend := "steady"
		if delta > 0 {
			trend = "worse"
		} else if delta < 0 {
			trend = "easing"
		}
		r.Ongoing = append(r.Ongoing, OngoingIssue{Issue: issue, Trend: trend})
	}
	// 暂停后无流量、样本不足或缺少可比指标都不能作为恢复证据。
	switch {
	case len(r.Issues) > 0:
		r.Status = "attention"
	case len(r.PreviousIssues) == 0:
		r.Status = "quiet"
	case r.Current.Requests < minSamples || r.Current.SuccessRatePPM == nil,
		slices.Contains(r.PreviousIssues, "interrupted") && r.Current.Streams < minSamples,
		slices.Contains(r.PreviousIssues, "latency") && r.Current.TTFTMS == nil:
		r.Status = "watch"
	default:
		r.Status = "improved"
	}
}

// 仅对已满足触发条件的指标调用，以相对比例比较两个时段，避免把流量放大误判为恶化。
func (p QualityPeriod) severity(issue string) int64 {
	switch issue {
	case "failure":
		return 1_000_000 - *p.SuccessRatePPM
	case "throttle":
		return p.Limited * 1_000_000 / p.Requests
	case "latency":
		return *p.TTFTMS
	case "interrupted":
		return p.Interrupted * 1_000_000 / p.Streams
	default:
		return 0
	}
}
