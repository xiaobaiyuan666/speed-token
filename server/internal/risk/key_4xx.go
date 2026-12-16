package risk

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/risk/riskcore"
)

// KeyClientErrors 按 02 §12.4 的 90% 严格边界筛查，只产生运营告警。
// 鉴权阶段与鉴权后记录在两张不同的表。前者按重复次数还原，后者只计算网关最后一次尝试。
// 499 代表买家已断开连接，没有给买家的 4xx 响应，不进入分子或分母。
func (s *Service) KeyClientErrors(ctx context.Context) (int, error) {
	minRequests, err := s.Settings.Int64(ctx, "key_4xx_min_requests")
	if err != nil || minRequests <= 0 {
		return 0, err
	}
	const window = 10 * time.Minute
	end := s.Clock.Now().UTC().Truncate(time.Minute)
	start := end.Add(-window)
	rows, err := s.DB.Query(ctx, `WITH last_attempt AS (
		SELECT DISTINCT ON (api_key_id, COALESCE(base_request_id, request_id))
			api_key_id, status_code, client_disconnected
		FROM request_meters
		WHERE created_at >= $1 AND created_at < $2 AND api_key_id IS NOT NULL
		ORDER BY api_key_id, COALESCE(base_request_id, request_id), attempt DESC, created_at DESC, request_id DESC
	), calls AS (
		SELECT api_key_id, status_code, 1::bigint AS n FROM last_attempt WHERE NOT client_disconnected
		UNION ALL
		SELECT api_key_id, status_code, 1::bigint + repeat_count FROM gateway_rejections
		WHERE created_at >= $1 AND created_at < $2
	), totals AS (
		SELECT api_key_id, sum(n)::bigint AS total,
			(sum(n) FILTER (WHERE status_code BETWEEN 400 AND 499))::bigint AS errors
		FROM calls WHERE status_code BETWEEN 100 AND 599 AND status_code <> 499
		GROUP BY api_key_id
	)
	SELECT api_key_id, total, errors FROM totals JOIN api_keys k ON k.id = api_key_id
	WHERE k.status = $3 AND total >= $4 AND errors * 10 > total * 9`,
		start, end, enum.KeyEnabled, minRequests)
	if err != nil {
		return 0, err
	}
	type hit struct{ Key, Total, Errors int64 }
	hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hit])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range hits {
		_, created, err := riskcore.RecordEvent(ctx, s.DB, riskcore.Event{
			RuleCode: "key_4xx_ratio", SubjectType: enum.SubjectKey, SubjectID: h.Key, Action: enum.RiskAlert,
			DedupeKey: fmt.Sprintf("%d:%s", h.Key, end.Format("2006010215")),
			Evidence: map[string]any{
				"window_start": start, "window_end": end, "min_requests": minRequests,
				"requests": h.Total, "responses_4xx": h.Errors, "threshold_percent": 90,
			},
		})
		if err != nil {
			return n, err
		}
		if created {
			n++
		}
	}
	return n, nil
}
