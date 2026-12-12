package verification

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 首个上架采集：目录里还没有验真基线的模型，第一次有卖家上架时，
// 上架验真改为「采集模式」：V5 不比对，改为把全部分词题各发一次，记录上游计数（扣掉 V17 测得的附加提示词），
// 登记为候选基线 first-listing-<日期>-<挂牌 id>（不设为当前）。这一单判灰区、转人工审核（不免审）；
// 运营人工通过时把候选设为模型当前基线（ActivateFirstListingBaseline），之后的卖家按它比对。
// 驳回则候选不生效。候选在设为当前之前不参与任何比对（LoadBaseline 排除）。

// FirstListingPrefix 是首个上架采集候选基线的版本名前缀。
const FirstListingPrefix = "first-listing-"

// ReasonFirstListing 是采集模式下 V5 的结论原因（灰区、转人工）。
const ReasonFirstListing = "first_listing_collect"

// firstListingMinSamples 是登记候选基线所需的最少分词样本数（少于它不登记，审核时拦住）。
const firstListingMinSamples = 5

func firstListingVersion(listingID int64, now time.Time) string {
	return FirstListingPrefix + now.UTC().Format("20060102") + "-" + strconv.FormatInt(listingID, 10)
}

// collectMode：上架验真、对话模型、目录里没有可比对的基线。
func (r *run) collectMode() bool {
	if r.rep.Trigger != enum.TriggerListing || embedKind(r.l.ModelKind) {
		return false
	}
	return r.base == nil || len(r.base.Tokenizer) == 0
}

// collectTokenizer 是采集模式下的 V5：全部分词题各发一次，记录上游输入计数（取各轮最小值），结论为灰区。
func (r *run) collectTokenizer(ctx context.Context) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckTokenizer}
	qs := r.bank.pick(enum.QuestionTokenizer, 100, nil)
	got := 0
	var detail []map[string]any
	for _, q := range qs {
		r.markUsed(q.Ref)
		mt := q.MaxTokens
		if mt == 0 {
			mt = 8
		}
		res, ok := r.call(ctx, CheckTokenizer, q.Ref, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}, MaxTokens: mt, Temperature: ptr(0.0)})
		if !ok {
			break
		}
		if !res.OK || !res.HasUsage {
			continue
		}
		raw := res.Usage.InputTotal()
		if raw <= 0 {
			continue
		}
		r.mu.Lock()
		if r.collected == nil {
			r.collected = map[string]int64{}
		}
		if prev, ok := r.collected[q.Ref]; !ok || raw < prev {
			r.collected[q.Ref] = raw
		}
		r.mu.Unlock()
		got++
		detail = append(detail, map[string]any{"ref": q.Ref, "kind": "tokenizer", "upstream_in_raw": raw, "collect": true})
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	cr.Metrics = map[string]any{"collected": got, "asked": len(qs), "mode": "first_listing_collect"}
	if got == 0 {
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
		return cr
	}
	cr.Status, cr.Reason = StGray, ReasonFirstListing
	return cr
}

// collectOnlyGray 报告身份组最终一轮里灰区的只有 V5 采集项（其他身份检查全部不是灰区）。
func collectOnlyGray(final []CheckResult) bool {
	for _, c := range final {
		if c.Status == StGray && c.Code != CheckTokenizer {
			return false
		}
	}
	return true
}

// FirstListingAuto 是首个上架采集基线能否由系统自动启用的判断：
//   - official：接入的是官方直连主机（官方就是基线的来源），候选够 5 个样本即可；
//   - 否则看候选基线的拟合结论：选中了真实分词器（o200k / cl100k / deepseek_v3）且在输入容差内（fit.status = ok）才算对得上；
//     拟合还没跑（pending）返回 Pending，等 baseline_fit 任务跑完由审核的定时任务再判；拟合不合格（degraded / insufficient / error）转人工。
type FirstListingAuto struct {
	Version   string // 候选基线版本；空 = 没有候选（样本不足 5 个）
	Pending   bool   // 拟合还没出结论
	OK        bool   // 可以自动启用
	Tokenizer string // 拟合选中的分词器
	FitStatus string
}

// realTokenizers 是接入的真实分词器（拟合选中它们之一才算「对得上公开分词器」）。
var realTokenizers = map[string]bool{"o200k_base": true, "cl100k_base": true, "deepseek_v3": true}

// CheckFirstListingAuto 读挂牌的候选基线与拟合结论，判断能否自动启用（official = 官方直连主机）。
func CheckFirstListingAuto(ctx context.Context, q db.Querier, modelCode string, listingID int64, official bool) (FirstListingAuto, error) {
	var out FirstListingAuto
	v, err := FirstListingCandidate(ctx, q, modelCode, listingID)
	if err != nil || v == "" {
		return out, err
	}
	out.Version = v
	var status, tk *string
	if err := q.QueryRow(ctx, `SELECT meter_coef->'fit'->>'status', meter_coef->'tokenizer'->>'name' FROM verification_baselines WHERE model_code = $1 AND version = $2`,
		modelCode, v).Scan(&status, &tk); err != nil {
		return out, err
	}
	if status != nil {
		out.FitStatus = *status
	}
	if tk != nil {
		out.Tokenizer = *tk
	}
	switch {
	case official:
		out.OK = true
	case out.FitStatus == "" || out.FitStatus == "pending":
		out.Pending = true
	case out.FitStatus == "ok" && realTokenizers[out.Tokenizer]:
		out.OK = true
	}
	return out, nil
}

// writeFirstListingBaseline 在 finalize 的事务里登记候选基线（不设为当前）。各样本扣掉本次测得的附加提示词（V17 分布最小值）。
func (s *Service) writeFirstListingBaseline(ctx context.Context, tx pgx.Tx, r *run) error {
	if !r.collectMode() {
		return nil
	}
	r.mu.Lock()
	col := make(map[string]int64, len(r.collected))
	for k, v := range r.collected {
		col[k] = v
	}
	r.mu.Unlock()
	if len(col) < firstListingMinSamples {
		return nil
	}
	// 附加量按 V17 实测分布的最小值扣（保守：宁可样本略大，也不把真实计数扣掉）；V17 没测出时按 0
	r.mu.Lock()
	res := r.ovResult
	r.mu.Unlock()
	var oh int64
	if res.Measured {
		oh = res.Min
	}
	samples := make(map[string]SampleCount, len(col))
	for ref, raw := range col {
		in := raw
		if oh > 0 && raw-oh > 0 {
			in = raw - oh
		}
		samples[ref] = SampleCount{In: in}
	}
	now := s.now().UTC()
	version := firstListingVersion(r.l.ID, now)
	tk, _ := json.Marshal(samples)
	mc, _ := pendingFit([]byte(`{}`))
	id := ids.New()
	tag, err := tx.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, answer_profile, perf_range, collected_at)
		VALUES ($1, $2, $3, $4, $5, '{}', '{}', $6) ON CONFLICT DO NOTHING`, id, r.l.ModelCode, version, tk, mc, now)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "verification.baseline_first_listing", ObjectType: "verification_baseline",
		ObjectID: ids.Format(ids.Baseline, id), After: map[string]any{"model_code": r.l.ModelCode, "version": version, "tokenizer_samples": len(samples),
			"overhead_deducted": oh, "listing_id": ids.Format(ids.Listing, r.l.ID), "report_id": ids.Format(ids.VerifyReport, r.rep.ID)}})
}

// ModelHasBaseline 返回模型是否已设当前验真基线（models_catalog.baseline_version）。
func ModelHasBaseline(ctx context.Context, q db.Querier, modelCode string) (bool, error) {
	var has bool
	err := q.QueryRow(ctx, `SELECT COALESCE(baseline_version, '') <> '' FROM models_catalog WHERE model_code = $1`, modelCode).Scan(&has)
	if db.IsNoRows(err) {
		return false, nil
	}
	return has, err
}

// FirstListingCandidate 返回该挂牌采集到的最新候选基线版本；没有返回空串。
func FirstListingCandidate(ctx context.Context, q db.Querier, modelCode string, listingID int64) (string, error) {
	var v string
	err := q.QueryRow(ctx, `SELECT version FROM verification_baselines WHERE model_code = $1 AND version LIKE $2 || '%-' || $3
		ORDER BY collected_at DESC, id DESC LIMIT 1`, modelCode, FirstListingPrefix, strconv.FormatInt(listingID, 10)).Scan(&v)
	if db.IsNoRows(err) {
		return "", nil
	}
	return v, err
}

// ActivateFirstListingBaseline 在运营人工通过首个上架采集的挂牌时，把它的候选基线设为模型当前基线（模型已有当前基线时不动）。
// 返回设为当前的版本（没设返回空串）。审计的操作人取请求上下文里的运营。
func ActivateFirstListingBaseline(ctx context.Context, tx db.Querier, modelCode string, listingID int64) (string, error) {
	has, err := ModelHasBaseline(ctx, tx, modelCode)
	if err != nil || has {
		return "", err
	}
	v, err := FirstListingCandidate(ctx, tx, modelCode, listingID)
	if err != nil || v == "" {
		return "", err
	}
	if err := catalog.SetBaselineVersion(ctx, tx, modelCode, v); err != nil {
		return "", err
	}
	return v, audit.Write(ctx, tx, audit.Entry{Action: "verification.baseline_first_listing_activate", ObjectType: "model", ObjectID: modelCode,
		After: map[string]any{"model_code": modelCode, "version": v, "listing_id": ids.Format(ids.Listing, listingID)}})
}
