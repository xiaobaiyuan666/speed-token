package verification

import (
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 接口的响应结构（README「API 的 JSON 约定」）。卖家视图不含题目、题目编号、逐题结果和原始样本。

// GroupView 是一个检测组的展示数据（「验真报告」页签）。
type GroupView struct {
	Code       Group          `json:"code"`
	Name       string         `json:"name"`
	Status     Status         `json:"status"`
	Reason     *string        `json:"reason"`
	ReasonText *string        `json:"reason_text"`
	Suggestion *string        `json:"suggestion"`
	Summary    string         `json:"summary"`
	DurationMs int64          `json:"duration_ms"`
	Retested   bool           `json:"retested"`
	Metrics    map[string]any `json:"metrics"`
	// 以下只在管理端视图出现
	Checks []CheckResult `json:"checks,omitempty"`
	Round1 []CheckResult `json:"round1,omitempty"`
}

// Progress 是进度（已出结果的组数 / 本次检测的组数）。
type Progress struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

// ReportView 是卖家看到的验真报告。
type ReportView struct {
	ID           string             `json:"id"`
	ListingID    string             `json:"listing_id"`
	Trigger      enum.VerifyTrigger `json:"trigger"`
	Scope        Scope              `json:"scope"`
	RequestedBy  string             `json:"requested_by"` // seller / operator / system
	State        State              `json:"state"`
	Verdict      *enum.Verdict      `json:"verdict"`
	GrayFlag     bool               `json:"gray_flag"`
	Conclusion   string             `json:"conclusion"`
	ErrorCode    *string            `json:"error_code"`
	Official     bool               `json:"official"`
	Notes        []string           `json:"notes"`
	Progress     Progress           `json:"progress"`
	Groups       []GroupView        `json:"groups"`
	TTFTMs       *int32             `json:"ttft_ms"`
	TokensPerSec *int32             `json:"tokens_per_sec"`
	DurationMs   *int32             `json:"duration_ms"`
	Decision     *string            `json:"decision"` // 灰区复核结论：approved / rejected；对卖家可见
	DecisionNote *string            `json:"decision_note"`
	DecidedAt    *time.Time         `json:"decided_at"`
	CreatedAt    time.Time          `json:"created_at"`
	StartedAt    *time.Time         `json:"started_at"`
	FinishedAt   *time.Time         `json:"finished_at"`
}

// AdminReportView 是管理端看到的验真报告（含原始数据 审核抽屉）。
type AdminReportView struct {
	ReportView
	SuspicionScore     *int32      `json:"suspicion_score"`
	QuestionSetVersion *string     `json:"question_set_version"`
	BaselineVersion    *string     `json:"baseline_version"`
	EvidenceKey        *string     `json:"evidence_key"`
	ProbeCalls         int32       `json:"probe_calls"`
	TokensUsed         int64       `json:"tokens_used"`
	CostMicros         int64       `json:"cost_micros"`
	Note               *string     `json:"note"`
	RetestOf           *string     `json:"retest_of"`
	RequestedByID      *string     `json:"requested_by_id"`
	DecidedBy          *string     `json:"decided_by"`
	Attempts           int32       `json:"attempts"`
	NotBefore          time.Time   `json:"not_before"`
	Listing            *ListingRef `json:"listing,omitempty"`
}

// ListingRef 是管理端列表里的挂牌摘要。
type ListingRef struct {
	ID            string             `json:"id"`
	ModelCode     string             `json:"model_code"`
	ShortCode     string             `json:"short_code"`
	Status        enum.ListingStatus `json:"status"`
	PauseReason   *string            `json:"pause_reason"`
	VerifyStatus  enum.VerifyStatus  `json:"verify_status"`
	SourceTag     enum.SourceTag     `json:"source_tag"`
	SellerID      string             `json:"seller_id"`
	AssetID       string             `json:"asset_id"`
	AssetName     string             `json:"asset_name"`
	BaseHost      string             `json:"base_host"`
	UpstreamModel string             `json:"upstream_model"`
}

// 卖家可见的指标白名单（按检测项）。模型身份组不给任何指标，只给结论。
var sellerMetrics = map[string][]string{
	CheckAddress:   {"https", "resolved_ip_count", "redirect_followed"},
	CheckNonStream: {"status_code", "latency_ms", "has_usage"},
	CheckRateLimit: {"declared_rpm", "target_rpm", "sent", "rate_429_ppm"},
	CheckStream:    {"ttft_ms", "tokens_per_sec", "chunks", "has_usage", "ttft_max_ms"},
	CheckLatency:   {"non_stream_p50_ms", "non_stream_p95_ms", "ttft_p50_ms", "ttft_p95_ms", "tokens_per_sec_p50"},
	CheckFeatures:  {"tools", "json", "vision"},
	CheckLongCtx:   {"declared_context", "target_tokens"},
	CheckMeter:     {"samples", "in_deviation_ppm", "out_deviation_ppm", "tolerance_in_ppm", "tolerance_out_ppm", "overhead_deducted"},
	CheckOverhead: {"overhead_input_tokens", "overhead_min", "overhead_median", "overhead_max", "overhead_samples", "overhead_prompts",
		"overhead_unstable", "overhead_cache_hit_ppm", "overhead_bearer_effective"},
	CheckEngineCost: {"checked", "mismatched"},
	CheckRespID:     {"calls", "duplicates", "empty"},
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func conclusion(r *reportRow) string {
	switch r.State {
	case StateQueued:
		return "排队中"
	case StateRunning:
		return "验真中"
	case StateCancelled:
		return "已取消"
	case StateError:
		return "平台验真服务暂不可用，未出结论"
	}
	if r.Verdict == nil {
		return ""
	}
	switch *r.Verdict {
	case enum.VerdictPass:
		return "通过"
	case enum.VerdictGray:
		return "模型一致性存疑，已转人工复核"
	default:
		return "未通过：" + ReasonText(derefStr(r.ErrorCode))
	}
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func decisionCode(d *int16) *string {
	if d == nil {
		return nil
	}
	c := enum.ApprovalStatus(*d).Code()
	return &c
}

func groupViews(r *reportRow, admin bool) ([]GroupView, Progress) {
	var out []GroupView
	prog := Progress{Total: len(r.Items.Planned)}
	for _, g := range Groups {
		gr := r.Items.Groups[g]
		if gr == nil {
			gr = &GroupResult{Status: StSkipped}
		}
		gv := GroupView{Code: g, Name: GroupName(g), Status: gr.Status, Summary: gr.Summary, DurationMs: gr.DurationMs, Retested: gr.Retested,
			Metrics: map[string]any{}}
		if gr.Summary == "" {
			switch gr.Status {
			case StPending:
				gv.Summary = "等待中"
			case StRunning:
				gv.Summary = "检测中"
			default:
				gv.Summary = summarize(g, gr)
			}
		}
		if gr.Reason != "" {
			gv.Reason = strp(gr.Reason)
			gv.ReasonText = strp(ReasonText(gr.Reason))
			if gr.Status == StFail {
				gv.Suggestion = strp(suggestions[gr.Reason])
			}
		}
		if g == GroupIdentity && r.Items.Official {
			gv.Summary = gv.Summary + "（官方直连，免模型身份检测）"
		}
		for _, c := range gr.Checks {
			for _, k := range sellerMetrics[c.Code] {
				if v, ok := c.Metrics[k]; ok {
					gv.Metrics[k] = v
				}
			}
		}
		if admin {
			gv.Checks = gr.Checks
			gv.Round1 = gr.Round1
		}
		for _, p := range r.Items.Planned {
			if p == g && gr.Status != StPending && gr.Status != StRunning {
				prog.Done++
			}
		}
		out = append(out, gv)
	}
	return out, prog
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func sellerView(r *reportRow) ReportView {
	groups, prog := groupViews(r, false)
	v := ReportView{
		ID: ids.Format(ids.VerifyReport, r.ID), ListingID: ids.Format(ids.Listing, r.ListingID), Trigger: enum.VerifyTrigger(r.Trigger),
		Scope: r.Scope, RequestedBy: requester(r.RequestedByType), State: r.State, GrayFlag: r.GrayFlag, Conclusion: conclusion(r),
		ErrorCode: r.ErrorCode, Official: r.Items.Official, Notes: r.Items.Notes, Progress: prog, Groups: groups,
		TTFTMs: r.TTFTMs, TokensPerSec: r.TPS, DurationMs: r.DurationMs, Decision: decisionCode(r.Decision), DecisionNote: r.DecisionNote,
		DecidedAt: utc(r.DecidedAt), CreatedAt: r.CreatedAt.UTC(), FinishedAt: utc(r.FinishedAt),
	}
	if v.Notes == nil {
		v.Notes = []string{}
	}
	if r.Verdict != nil {
		vd := enum.Verdict(*r.Verdict)
		v.Verdict = &vd
	}
	if r.State != StateQueued {
		v.StartedAt = utc(&r.StartedAt)
	}
	return v
}

func adminView(r *reportRow, l *ListingRef) AdminReportView {
	v := AdminReportView{ReportView: sellerView(r)}
	v.Groups, v.Progress = groupViews(r, true)
	v.SuspicionScore, v.QuestionSetVersion, v.BaselineVersion, v.EvidenceKey = r.Suspicion, r.QuestionSet, r.BaselineVersion, r.EvidenceKey
	v.ProbeCalls, v.TokensUsed, v.CostMicros, v.Note, v.Attempts, v.NotBefore = r.ProbeCalls, r.TokensUsed, r.CostMicros, r.Note, r.Attempts, r.NotBefore.UTC()
	if r.RetestOf != nil {
		v.RetestOf = strp(ids.Format(ids.VerifyReport, *r.RetestOf))
	}
	if r.RequestedBy != nil {
		k := ids.User
		if r.RequestedByType == enum.ActorStaff {
			k = ids.Staff
		}
		v.RequestedByID = strp(ids.Format(k, *r.RequestedBy))
	}
	if r.DecidedBy != nil {
		v.DecidedBy = strp(ids.Format(ids.Staff, *r.DecidedBy))
	}
	v.Listing = l
	return v
}
