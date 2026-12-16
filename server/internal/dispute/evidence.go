package dispute

import (
	"context"
	"encoding/json"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 裁决证据卡：运营打开争议详情时系统现算——元数据对比、同时段巡检与指纹、争议复测、卖家是否回应，
// 并预填建议结论与金额。「质量不符」「疑似掺假」需由运营复测并下结论，超时不自动判胜。

// EvidenceCard 是裁决证据卡。
type EvidenceCard struct {
	Items         []CardItem    `json:"items"`
	Patrol        []ReportLine  `json:"patrol"`  // 请求前后 24 小时内这些挂牌的验真与抽检
	Retests       []ReportLine  `json:"retests"` // 争议受理后加跑的指纹抽检（疑似掺假）
	Success       []SuccessLine `json:"success"` // 请求前后 1 小时这些挂牌的真实流量成功率
	SellerNoReply bool          `json:"seller_no_reply"`
	Suggest       string        `json:"suggest"` // full_refund / partial_refund / reject / review（需复测判断）
	SuggestMicros int64         `json:"suggest_amount_micros"`
	SuggestRefs   []string      `json:"suggest_refs"`
	SuggestBasis  string        `json:"suggest_basis"`
}

// CardItem 是一个请求的元数据对比。
type CardItem struct {
	TriageItem
	BilledIn    int64  `json:"billed_in_tokens"`
	BilledOut   int64  `json:"billed_out_tokens"`
	UpstreamIn  *int64 `json:"upstream_in_tokens"`
	UpstreamOut *int64 `json:"upstream_out_tokens"`
	MeterIn     *int64 `json:"meter_in"`
	MeterOut    *int64 `json:"meter_out"`
	Status      *int16 `json:"status_code"`
	DurationMs  *int32 `json:"duration_ms"`
}

// ReportLine 是一份验真报告的结论。
type ReportLine struct {
	ReportID   string     `json:"report_id"`
	ListingID  string     `json:"listing_id"`
	Trigger    string     `json:"trigger"` // listing / sample / manual / dispute / change
	Scope      int16      `json:"scope"`
	Verdict    *string    `json:"verdict"`
	FinishedAt *time.Time `json:"finished_at"`
}

// SuccessLine 是一个挂牌在请求前后的成功率。
type SuccessLine struct {
	ListingID  string `json:"listing_id"`
	Requests   int64  `json:"requests"`
	SuccessPPM *int64 `json:"success_rate_ppm"`
}

var triggerCodes = map[int16]string{enum.TriggerListing: "listing", enum.TriggerSample: "sample", enum.TriggerManual: "manual",
	enum.TriggerDispute: "dispute", enum.TriggerChange: "change"}

func (s *Service) evidenceCard(ctx context.Context, q db.Querier, d *row) (*EvidenceCard, error) {
	now := s.Clock.Now()
	tr, us, err := s.computeTriage(ctx, q, d, now)
	if err != nil {
		return nil, err
	}
	c := &EvidenceCard{Items: []CardItem{}, Patrol: []ReportLine{}, Retests: []ReportLine{}, Success: []SuccessLine{}, SuggestRefs: []string{}}
	listings := map[int64]bool{}
	var first, last time.Time
	for i, u := range us {
		c.Items = append(c.Items, CardItem{TriageItem: tr.Items[i], BilledIn: u.inT + u.cr + u.cw, BilledOut: u.outT, UpstreamIn: u.upIn, UpstreamOut: u.upOut,
			MeterIn: u.meterIn, MeterOut: u.meterOut, Status: u.status, DurationMs: u.durationMs})
		if u.listing != nil {
			listings[*u.listing] = true
		}
		if first.IsZero() || u.requestTime.Before(first) {
			first = u.requestTime
		}
		if u.requestTime.After(last) {
			last = u.requestTime
		}
	}
	var lids []int64
	for id := range listings {
		lids = append(lids, id)
	}
	if len(lids) > 0 {
		rows, err := q.Query(ctx, `SELECT id, listing_id, trigger, scope, verdict, finished_at FROM verification_reports
			WHERE listing_id = ANY($1) AND state = 3 AND ((finished_at BETWEEN $2 AND $3) OR (trigger = $4 AND created_at >= $5))
			ORDER BY finished_at DESC LIMIT 30`, lids, first.Add(-24*time.Hour), last.Add(24*time.Hour), enum.TriggerDispute, d.CreatedAt)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rl ReportLine
			var id, lid int64
			var trig int16
			var verdict *int16
			if err := rows.Scan(&id, &lid, &trig, &rl.Scope, &verdict, &rl.FinishedAt); err != nil {
				rows.Close()
				return nil, err
			}
			rl.ReportID, rl.ListingID, rl.Trigger = ids.Format(ids.VerifyReport, id), ids.Format(ids.Listing, lid), triggerCodes[trig]
			if verdict != nil {
				v := enum.Verdict(*verdict).Code()
				rl.Verdict = &v
			}
			if trig == enum.TriggerDispute && !rl.FinishedAt.Before(d.CreatedAt) {
				c.Retests = append(c.Retests, rl)
			} else {
				c.Patrol = append(c.Patrol, rl)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, lid := range lids {
			var req, ok int64
			if err := q.QueryRow(ctx, `SELECT COALESCE(sum(req_n), 0)::bigint, COALESCE(sum(success_n), 0)::bigint FROM listing_stats_5m
				WHERE listing_id = $1 AND bucket_start BETWEEN $2 AND $3`, lid, first.Add(-time.Hour), last.Add(time.Hour)).Scan(&req, &ok); err != nil {
				return nil, err
			}
			sl := SuccessLine{ListingID: ids.Format(ids.Listing, lid), Requests: req}
			if req > 0 {
				ppm := ok * 1_000_000 / req
				sl.SuccessPPM = &ppm
			}
			c.Success = append(c.Success, sl)
		}
	}
	var ev map[string]any
	_ = json.Unmarshal(d.Evidence, &ev)
	c.SellerNoReply, _ = ev["seller_no_reply"].(bool)
	// 建议：元数据能证明的按证明的金额；疑似掺假复测失败或灰区的支持买家；只有主观陈述的驳回；其余要运营复测判断
	badRetest := false
	for _, r := range c.Retests {
		if r.Verdict != nil && (*r.Verdict == "fail" || *r.Verdict == "gray") {
			badRetest = true
		}
	}
	c.Suggest, c.SuggestMicros, c.SuggestRefs, c.SuggestBasis = tr.Suggest, tr.SuggestMicros, tr.SuggestRefs, tr.SuggestBasis
	switch {
	case tr.Suggest == "full_refund" || tr.Suggest == "partial_refund":
	case d.Reason == enum.DisputeAdulterated && badRetest:
		var total int64
		for _, it := range c.Items {
			total += it.AmountMicros
		}
		c.Suggest, c.SuggestMicros, c.SuggestRefs = "full_refund", total, []string{"verification_report", "buyer_material"}
		c.SuggestBasis = "争议受理后的模型一致性抽检未通过或结论存疑，与买家反映的问题一致"
	case !tr.HasMaterial:
		c.Suggest, c.SuggestRefs = "reject", []string{"metering_diff", "status_latency"}
		c.SuggestBasis = "调用记录未显示计费异常，买家未提供可核对样本，建议驳回"
		if c.SellerNoReply {
			c.SuggestBasis += "；卖家未在期限内回应"
		}
	default:
		c.Suggest, c.SuggestRefs = "review", []string{"buyer_material"}
		c.SuggestBasis = "买家已提供材料，建议复测后裁决"
	}
	if o := parseOffer(d.SellerOffer); o != nil && o.BuyerResponse != nil && *o.BuyerResponse == "contest" {
		c.SuggestBasis += "；卖家曾同意部分退款 ¥" + disputeYuan(o.AmountMicros) + "（已退回），买家不接受"
	}
	// 这笔争议里已经退过的（卖家同意部分退款等）要从建议金额里扣掉：裁决是在已退金额之上再退
	if c.Suggest == "full_refund" || c.Suggest == "partial_refund" {
		var refunded int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(refunded_amount), 0)::bigint FROM dispute_items WHERE dispute_id = $1`, d.ID).Scan(&refunded); err != nil {
			return nil, err
		}
		if refunded > 0 {
			if left := c.SuggestMicros - refunded; left > 0 {
				c.SuggestMicros = left
				c.SuggestBasis += "；已退 ¥" + disputeYuan(refunded) + "，建议再退 ¥" + disputeYuan(left)
			} else {
				c.Suggest, c.SuggestMicros = "reject", 0
				c.SuggestBasis += "；已退 ¥" + disputeYuan(refunded) + "，已覆盖能证明的金额，建议驳回剩余部分"
			}
		}
	}
	return c, nil
}

// 退款按微元记账。时间线、通知和裁决建议保留有效小数，最少显示到分。
func disputeYuan(m int64) string {
	digits := 6
	for v := m; digits > 2 && v%10 == 0; v /= 10 {
		digits--
	}
	return money.FormatYuan(money.Micros(m), digits)
}
