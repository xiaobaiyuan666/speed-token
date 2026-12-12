package asset

import (
	"context"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/verification"
)

// 管理端挂牌列表补「7 天成功率」与「最近抽检结论」——运营判断挂牌质量要看 7 天，不止 1 小时 / 24 小时。
// metrics_7d 与 metrics_1h / metrics_24h 同一结构（成功率、首字延迟、429 比例、请求数 sample_n），样本不足 market_min_samples 时成功率等为 null。
// last_sample 是最近一次已出结论的抽检报告（trigger = sample）：时间、结论、计量偏差（V4，已扣除附加提示词的口径）；没有抽检过为 null。

type lastSampleDTO struct {
	ReportID        string       `json:"report_id"`
	At              time.Time    `json:"at"` // 报告完成时间
	Verdict         enum.Verdict `json:"verdict"`
	InDeviationPPM  *int64       `json:"in_deviation_ppm"`  // 输入 token 计量偏差；本次没测计量组为 null
	OutDeviationPPM *int64       `json:"out_deviation_ppm"` // 输出 token 计量偏差
}

// adminQuality 给管理端挂牌 DTO 填 metrics_7d 与 last_sample。
func adminQuality(ctx context.Context, d *app.Deps, lid int64, minN int64) (metricsDTO, *lastSampleDTO) {
	m := loadMetrics(ctx, d.DB, lid, enum.Window7d, minN)
	return m, loadLastSample(ctx, d.DB, lid)
}

func loadLastSample(ctx context.Context, q db.Querier, lid int64) *lastSampleDTO {
	var s lastSampleDTO
	var id int64
	var verdict int16
	err := q.QueryRow(ctx, `SELECT r.id, COALESCE(r.finished_at, r.started_at), r.verdict,
			(c->'metrics'->>'in_deviation_ppm')::numeric::bigint, (c->'metrics'->>'out_deviation_ppm')::numeric::bigint
		FROM verification_reports r
		LEFT JOIN LATERAL (SELECT c FROM jsonb_array_elements(COALESCE(r.items->'groups'->$3->'checks', '[]'::jsonb)) c
			WHERE c->>'code' = $4 LIMIT 1) mc ON true
		WHERE r.listing_id = $1 AND r.trigger = $2 AND r.verdict IS NOT NULL
		ORDER BY r.started_at DESC LIMIT 1`,
		lid, enum.TriggerSample, string(verification.GroupMetering), verification.CheckMeter).
		Scan(&id, &s.At, &verdict, &s.InDeviationPPM, &s.OutDeviationPPM)
	if err != nil {
		return nil // 没有抽检过（或查询失败）：列表照常返回，界面显示「—」
	}
	s.ReportID, s.At, s.Verdict = ids.Format(ids.VerifyReport, id), s.At.UTC(), enum.Verdict(verdict)
	return &s
}
