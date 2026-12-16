package riskcore

import "time"

const RuleStreamDelivery = "stream_delivery_risk"

// 同一条告警先观察，持续异常后转运营复核。人工接管后即使新样本正常也不替运营下结论。
const StreamReviewSQL = "(rule_code='stream_delivery_risk' AND (evidence->'recheck'->>'escalated_at' IS NOT NULL OR auto_repeat_at IS NOT NULL))"

type StreamWindow struct {
	From           time.Time `json:"from"`
	Until          time.Time `json:"until"`
	Previous       int64     `json:"previous_streams"`
	PreviousErrors int64     `json:"previous_interruptions"`
	Recent         int64     `json:"recent_streams"`
	RecentErrors   int64     `json:"recent_interruptions"`
}

type StreamRecheck struct {
	StreamWindow
	Phase       string     `json:"phase"`
	EscalatedAt *time.Time `json:"escalated_at,omitempty"`
}

// StreamEvidence 只含挂牌和小时汇总，卖家读取时按此白名单解码，不透传风控原始证据。
type StreamEvidence struct {
	StreamWindow
	ListingID string         `json:"listing_id"`
	Threshold int64          `json:"threshold_ppm"`
	Minimum   int64          `json:"min_samples"`
	Recheck   *StreamRecheck `json:"recheck,omitempty"`
}

func (w StreamWindow) Phase(minimum, threshold int64) string {
	if minimum < 1 || threshold < 1 || threshold > 1_000_000 || w.Previous < minimum || w.Recent < minimum {
		return "insufficient"
	}
	badBefore := (w.Previous-w.PreviousErrors)*1_000_000 < threshold*w.Previous
	badNow := (w.Recent-w.RecentErrors)*1_000_000 < threshold*w.Recent
	if badBefore && badNow {
		return "persistent"
	}
	if !badBefore && !badNow {
		return "recovered"
	}
	return "mixed"
}
