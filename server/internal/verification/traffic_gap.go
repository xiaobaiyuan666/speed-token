package verification

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/risk/riskcore"
)

// 只比同一挂牌、同一小时都有样本的时段。成功率用行情样本下限，
// 首字只比较成功、短输入的流式请求。排除同组买卖、自测和主动构造的能力边界题。
const trafficGapQuery = `
WITH probes AS (
    SELECT p.listing_id, date_trunc('hour',p.created_at) AS h,
        p.success AS ok,
        CASE WHEN p.success AND p.stream AND p.ttft_ms>0
        AND p.in_tokens+p.cache_read_tokens+p.cache_write_tokens <= $5 THEN p.ttft_ms END AS ttft
    FROM verification_probe_calls p JOIN listings l ON l.id=p.listing_id
    WHERE p.created_at >= $1 AND p.created_at < $2 AND p.self_test_id IS NULL
      AND p.purpose IN (2,3) AND p.check_code IN ('liveness','V1','V2','V3')
      AND l.status=$3 AND l.source_tag=$4
), buyers AS (
    SELECT u.listing_id,date_trunc('hour',u.request_time) AS h, u.billing_state=1 AS ok,
        CASE WHEN u.is_stream AND u.billing_state=1 AND u.ttft_ms>0
        AND u.in_tokens+u.cache_read_tokens+u.cache_write_tokens <= $5 THEN u.ttft_ms END AS ttft
    FROM usage_records u JOIN (SELECT DISTINCT listing_id, h FROM probes) periods
      ON u.listing_id=periods.listing_id AND date_trunc('hour',u.request_time)=periods.h
    WHERE u.request_time >= $1 AND u.request_time < $2 AND u.billing_state IN (1,2)
      AND u.call_type IN (1,2,5)
      AND NOT EXISTS (SELECT 1 FROM account_group_trades gt WHERE gt.usage_record_id=u.id)
), probe_stats AS (
    SELECT p.listing_id, count(*) AS n, sum(p.ok::int) AS good, count(p.ttft) AS streams,
           percentile_cont(0.5) WITHIN GROUP (ORDER BY p.ttft) AS mid
      FROM probes p JOIN (SELECT DISTINCT listing_id,h FROM buyers) b USING(listing_id,h)
     GROUP BY p.listing_id
), buyer_stats AS (
    SELECT listing_id, count(*) AS n, sum(ok::int) AS good, count(ttft) AS streams,
           percentile_cont(0.5) WITHIN GROUP (ORDER BY ttft) AS mid
    FROM buyers GROUP BY listing_id
)
SELECT p.listing_id,p.n,p.good,p.streams,p.mid,b.n,b.good,b.streams,b.mid
FROM probe_stats p JOIN buyer_stats b USING(listing_id)
WHERE (p.n >= $6 AND b.n >= $6 AND 10*(p.good::numeric*b.n-b.good::numeric*p.n)>p.n::numeric*b.n)
   OR (p.streams >= 10 AND b.streams >= 10 AND b.mid > 2*p.mid)`

type gapStats struct {
	Samples int64    `json:"samples"`
	Success int64    `json:"success"`
	Streams int64    `json:"streams"`
	Median  *float64 `json:"ttft_p50_ms"`
}

type trafficGap struct {
	listing      int64
	probe, buyer gapStats
}

// CheckTrafficGap 不直接处置挂牌。只记一次告警，并在有预算且没有进行中任务时
// 以常规全量抽检复测。抽检仍走原有的验真、预算及人工复核规则。
func (s *Service) CheckTrafficGap(ctx context.Context) (int, error) {
	s.init()
	now := s.now()
	from := now.Add(-24 * time.Hour)
	minN := int64(50)
	maxInput := int64(2000)
	if s.Settings != nil {
		if n, err := s.Settings.Int64(ctx, "market_min_samples"); err == nil && n > 0 {
			minN = n
		}
		var trust struct {
			Limit int64 `json:"ttft_compare_max_input"`
		}
		if err := s.Settings.Get(ctx, "trust_report_params", &trust); err == nil && trust.Limit > 0 {
			maxInput = trust.Limit
		}
	}
	rows, err := s.DB.Query(ctx, trafficGapQuery, from, now, enum.ListingListed, enum.SourceRelay, maxInput, minN)
	if err != nil {
		return 0, err
	}
	hits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (trafficGap, error) {
		var v trafficGap
		err := r.Scan(&v.listing, &v.probe.Samples, &v.probe.Success, &v.probe.Streams, &v.probe.Median, &v.buyer.Samples, &v.buyer.Success, &v.buyer.Streams, &v.buyer.Median)
		return v, err
	})
	if err != nil {
		return 0, err
	}
	p := s.params(ctx)
	n := 0
	for _, v := range hits {
		err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var status int16
			err := tx.QueryRow(ctx, `SELECT status FROM listings WHERE id=$1 FOR UPDATE`, v.listing).Scan(&status)
			if db.IsNoRows(err) || err == nil && status != enum.ListingListed {
				return nil
			}
			if err != nil {
				return err
			}
			id, created, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{
				RuleCode: "probe_traffic_gap", SubjectType: enum.SubjectListing, SubjectID: v.listing, Action: enum.RiskAlert,
				DedupeKey: fmt.Sprintf("%d:%s", v.listing, beijingDayStart(now).Format("20060102")),
				Evidence:  map[string]any{"from": from, "until": now, "probe": v.probe, "buyer": v.buyer, "min_samples": minN, "ttft_max_input": maxInput},
			})
			if err != nil || !created {
				return err
			}
			spent, err := routineSpendToday(ctx, tx, v.listing, now)
			if err != nil {
				return err
			}
			result := "budget_exhausted"
			var report any
			if int64(spent) < p.ProbeDailyBudget {
				rid, e := Start(ctx, tx, StartInput{ListingID: v.listing, Trigger: enum.TriggerSample, Scope: ScopeFull, NotBefore: now.Add(jitter(10 * time.Minute)), Note: "探测与买家调用表现偏差，复测"})
				switch {
				case errors.Is(e, ErrActive):
					result = "already_active"
				case e != nil:
					return e
				default:
					result = "queued"
					report = rid
				}
			}
			_, err = tx.Exec(ctx, `UPDATE risk_events SET evidence=evidence || jsonb_build_object('retest',$2::text,'report_id',$3::bigint) WHERE id=$1`, id, result, report)
			if err == nil {
				n++
			}
			return err
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
