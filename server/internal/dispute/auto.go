package dispute

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
)

// 争议自动化。
//
// 提交即系统初筛（autoTriage，与提交同一事务），逐个请求看元数据：
//
//	status_error     状态码 ≥ 400 却计费
//	duplicate        同一请求 ID 被计费两次以上
//	token_mismatch   计费 token 比平台计数多出容差（usage_tolerance_*、usage_abs_floor，与 同口径）——只有平台计数用的是
//	                 真实分词器（count_method = tokenizer）才算证明；字符估算的（Claude 等）记 token_mismatch_estimate，只能转人工
//
//	① 每个请求都被元数据证明误计费、合计 ≤ dispute_auto_refund_max（50 元）→ 自动全额退款；
//	   超过单笔上限、同一买家 30 天内已自动退款 dispute_auto_refund_count_30d（3）次、同一挂牌 7 天内已自动退款 dispute_auto_refund_listing_7d（5）笔
//	   （后者同时记风控告警）→ 带着已证明的计费异常转卖家回应；
//	   买卖双方同一关联组或疑似关联（含观察名单）、当天争议自动退款合计到熔断额 → 留给运营（系统判断里写明原因；
//	   只差熔断的，北京时间次日由 dispute.reply_deadline 任务自动重新初筛一次，BreakerRecheck）
//	② 元数据完全正常、买家没写说明也没传材料 → 自动驳回，不打扰卖家；7 天内可补证据重提一次
//	③ 其余（含疑似掺假）→ 自动转卖家回应，48 小时期限，疑似掺假加跑指纹抽检
//	④ 平台自营卖家（seller_profiles.is_self_operated）：卖家就是平台，不再「转卖家回应、等 48 小时」——
//	   元数据证明的部分（全部或部分请求）在上限内直接按证明金额退款（规则 dispute.self_operated_refund，熔断照旧）；
//	   证明不了的、超上限或次数的直接进待裁决，由管理员一次裁决
//	⑤ 卖家回应期届满未回应（ReplyDeadline）：元数据已证明的金额在上限内的，按证明金额退款结案（规则 dispute.no_reply_default，
//	   熔断照旧，卖家 7 天内可申请复核、认定不该退的由平台赔付）；证明不了的照旧进待裁决，不因未回应判任何一方胜
//
// 规则全部内置，没有开关；系统判断写进 auto_triage（抽屉顶部一键采纳）。
// 自动退款、自动驳回都是对一方不利的系统结论：复核途径是争议本身的「申请复核」（超管复核）——买家对自动驳回照旧 3 个工作日，
// 卖家对自动退款放宽到 dispute_auto_refund_appeal_days（7）天；超管认定不该退的选 compensate_seller，平台赔付卖家，不向买家追扣。
var (
	ruleAutoRefund = automation.Define(automation.Rule{Name: "dispute.auto_refund", Version: 2, Desc: "用量记录可直接证明计费错误、且金额不超过「争议自动退款单笔上限」的争议，系统自动全额退款（卖家复核推翻时由平台赔付）。",
		Label: "小额误计费自动退款", Fund: true, Breaker: automation.BreakerDisputeRefund})
	ruleAutoReject = automation.Define(automation.Rule{Name: "dispute.auto_reject", Version: 2, Desc: "用量记录完全正常、买家未提供说明与材料的争议，系统自动驳回，买家可申请人工复核。",
		Label: "无异常争议自动驳回"})
	ruleAutoForward = automation.Define(automation.Rule{Name: "dispute.auto_forward", Version: 2, Desc: "争议提交后系统初筛，既不符合自动退款也不符合自动驳回条件的，自动转卖家回应。",
		Label: "争议初筛后自动转卖家回应"})
	ruleSelfRefund = automation.Define(automation.Rule{Name: "dispute.self_operated_refund", Version: 2, Desc: "平台自营卖家的争议，用量记录可直接证明计费错误、且金额不超过「争议自动退款单笔上限」的，系统按证明金额直接退款；证明不了的直接进待裁决。",
		Label: "自营商品争议按调用记录直接退款", Fund: true, Breaker: automation.BreakerDisputeRefund})
	ruleNoReply = automation.Define(automation.Rule{Name: "dispute.no_reply_default", Version: 2, Desc: "卖家在回应期限内未回应、用量记录已证明计费错误且金额不超过「争议自动退款单笔上限」的争议，系统按证明金额退款结案，卖家 7 天内可申请复核。",
		Label: "卖家未回应且调用记录已证明的争议按证明金额退款", Fund: true, Breaker: automation.BreakerDisputeRefund})
	ruleSellerAgree = automation.Define(automation.Rule{Name: "dispute.seller_agree", Version: 1, Desc: "卖家同意退款时按金额冲正并结案。",
		Label: "卖家同意退款即按金额冲正结案"})
	ruleOfferDeemed = automation.Define(automation.Rule{Name: "dispute.offer_deemed_accept", Version: 1, Desc: "卖家同意退款时按金额冲正并结案。",
		Label: "卖家同意部分退款后买家 48 小时未表态视为接受"})
)

// RuleRefundListing7d 是同一挂牌 7 天内自动退款过多的风控告警规则码。
const RuleRefundListing7d = "dispute_auto_refund_listing"

// 熔断转人工的初筛原因：当天的由 BreakerRecheck 在北京时间次日重新初筛一次；重新初筛仍超限的写第二种，不再自动重判。
const (
	breakerReason      = "当天争议自动退款合计已到熔断额，次日系统自动重新初筛"
	breakerReasonTwice = "当天争议自动退款合计已到熔断额（次日重新初筛仍超限），转人工"
)

// refundRules 是会冲减卖家收入、计入次数与熔断的争议自动退款规则（卖家可申请复核，认定不该退的由平台赔付）。
var refundRules = []string{"dispute.auto_refund", "dispute.self_operated_refund", "dispute.no_reply_default"}

// sellerCompensable 判断这笔争议是不是系统自动退款结案、卖家复核推翻后可由平台赔付的（自营卖家就是平台，不赔给自己）。
func sellerCompensable(rule *string) bool {
	return rule != nil && (*rule == ruleAutoRefund.Name || *rule == ruleNoReply.Name)
}

// 异常项。
const (
	AnomStream      = "stream_interrupted"
	AnomDisconnect  = "client_disconnected"
	AnomBlocked     = "output_blocked"
	AnomResponse    = "response_error"
	AnomStatus      = "status_error"
	AnomDuplicate   = "duplicate"
	AnomTokens      = "token_mismatch"
	AnomTokensEstim = "token_mismatch_estimate"
)

// TriageItem 是一个请求的初筛结果。
type TriageItem struct {
	RequestID    string   `json:"request_id"`
	ListingID    *string  `json:"listing_id"`
	AmountMicros int64    `json:"amount_micros"`
	CountMethod  string   `json:"count_method"` // tokenizer / ratio / unknown
	Anomalies    []string `json:"anomalies"`
	Proven       bool     `json:"proven"` // 元数据直接证明误计费
	Detail       string   `json:"detail"`
}

// Triage 是系统初筛判断（disputes.auto_triage）。
type Triage struct {
	Rule          string       `json:"rule"`
	Version       int          `json:"version"`
	At            time.Time    `json:"at"`
	Items         []TriageItem `json:"items"`
	AllProven     bool         `json:"all_proven"`
	ProvenMicros  int64        `json:"proven_amount_micros"`
	Normal        bool         `json:"normal"` // 元数据完全正常
	HasMaterial   bool         `json:"has_material"`
	Suggest       string       `json:"suggest"` // full_refund / partial_refund / reject / forward
	SuggestMicros int64        `json:"suggest_amount_micros"`
	SuggestRefs   []string     `json:"suggest_refs"`
	SuggestBasis  string       `json:"suggest_basis"`
	Action        string       `json:"action"` // 系统做了什么：auto_refund / auto_reject / forward / manual
	ManualReasons []string     `json:"manual_reasons"`
}

type triageResult int

const (
	triageManual triageResult = iota
	triageForward
	triageRefund
	triageReject
	triageArbitrate // 自营卖家：不转卖家回应，直接进待裁决
)

type tol struct{ inPPM, outPPM, floor int64 }

func (s *Service) tolerance(ctx context.Context) tol {
	return tol{inPPM: s.setting(ctx, "usage_tolerance_in_ppm", 50_000), outPPM: s.setting(ctx, "usage_tolerance_out_ppm", 100_000),
		floor: s.setting(ctx, "usage_abs_floor", 50)}
}

func (t tol) exceeds(billed, meter, ppm int64) bool {
	d := billed - meter
	if d <= t.floor {
		return false
	}
	if meter <= 0 {
		return true
	}
	return d*1_000_000 > ppm*meter
}

type usageMeta struct {
	itemID                  int64 // 仅用于把自动冲正定位到初筛证明的那一笔，不对外暴露
	stream                  bool
	errorCode               string
	requestID               string
	amount                  int64
	listing                 *int64
	status                  *int16
	inT, outT, cr, cw       int64
	meterIn, meterOut       *int64
	upIn, upOut             *int64
	countMethod, meterState *int16
	countSkipped            bool
	clientDisconnected      bool // 买家中途断开（网关记 499）：已转发的内容照常计费，状态码不能证明误计费
	ohTokens                int64
	ohBearer                *int16
	dups                    int64
	requestTime             time.Time
	durationMs              *int32
}

func loadUsage(ctx context.Context, q db.Querier, disputeID int64) ([]usageMeta, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(NULLIF(ur.base_request_id,''), ur.litellm_call_id), i.amount, ur.listing_id, ur.status_code, ur.in_tokens, ur.out_tokens, ur.cache_read_tokens,
		ur.cache_write_tokens, ur.meter_in, ur.meter_out, ur.upstream_in_tokens, ur.upstream_out_tokens, ur.count_method, ur.meter_state, ur.count_skipped,
		ur.overhead_tokens, ur.overhead_bearer, ur.request_time, ur.duration_ms, ur.client_disconnected, i.id,ur.is_stream,coalesce(ur.error_code,''),
		(SELECT count(*) FROM usage_records x WHERE x.litellm_call_id = ur.litellm_call_id AND x.billing_state = $2 AND x.buyer_cost > 0)
		FROM dispute_items i JOIN usage_records ur ON ur.id = i.usage_record_id WHERE i.dispute_id = $1 ORDER BY i.id`, disputeID, enum.BillingCharged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []usageMeta
	for rows.Next() {
		var u usageMeta
		if err := rows.Scan(&u.requestID, &u.amount, &u.listing, &u.status, &u.inT, &u.outT, &u.cr, &u.cw, &u.meterIn, &u.meterOut, &u.upIn, &u.upOut,
			&u.countMethod, &u.meterState, &u.countSkipped, &u.ohTokens, &u.ohBearer, &u.requestTime, &u.durationMs, &u.clientDisconnected, &u.itemID, &u.stream, &u.errorCode, &u.dups); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (u usageMeta) disconnected() bool {
	return u.clientDisconnected || u.status != nil && *u.status == 499 || strings.EqualFold(u.errorCode, "client_disconnected")
}

// 只保留固定的异常类别。已写出首个分片后发生的错误仍可能是 HTTP 200。
// 这些信号值得核对，但不能单凭中断证明误计费。
func (u usageMeta) deliverySignal() (string, string) {
	switch {
	case u.disconnected():
		return AnomDisconnect, "客户端在响应完成前断开了连接"
	case strings.EqualFold(u.errorCode, "content_blocked") || strings.EqualFold(u.errorCode, "content_check_unavailable"):
		return AnomBlocked, "输出检查中止了本次交付"
	case u.errorCode != "" && u.stream:
		return AnomStream, "流式响应在完成前异常结束"
	case u.errorCode != "" || u.status != nil && (*u.status < 200 || *u.status >= 300):
		return AnomResponse, "响应未正常结束"
	}
	return "", ""
}

// judgeItem 逐项看一个请求的元数据。
func judgeItem(u usageMeta, t tol) TriageItem {
	it := TriageItem{RequestID: u.requestID, AmountMicros: u.amount, CountMethod: "unknown", Anomalies: []string{}}
	if u.listing != nil {
		l := ids.Format(ids.Listing, *u.listing)
		it.ListingID = &l
	}
	var why []string
	// 输出拦截可能以 400 结束并按已产生的用量计费。保留检查信号，另查独立的计量证据。
	signal, desc := u.deliverySignal()
	if signal == AnomBlocked && strings.EqualFold(u.errorCode, "content_blocked") {
		it.Anomalies = append(it.Anomalies, signal)
		why = append(why, desc)
	} else if u.status != nil && *u.status >= 400 {
		if u.disconnected() {
			// 买家中途断开：已转发给买家的内容按规则照常计费，只记异常、不算证明，转卖家 / 人工看
			it.Anomalies = append(it.Anomalies, AnomStatus)
			why = append(why, fmt.Sprintf("状态码 %d（买家中途断开，已转发的内容按规则照常计费，不能直接证明误计费）", *u.status))
		} else {
			it.Anomalies, it.Proven = append(it.Anomalies, AnomStatus), true
			why = append(why, fmt.Sprintf("状态码 %d 却计费", *u.status))
		}
	} else if signal != "" {
		it.Anomalies = append(it.Anomalies, signal)
		why = append(why, desc)
	}
	if u.dups > 1 {
		it.Anomalies, it.Proven = append(it.Anomalies, AnomDuplicate), true
		why = append(why, fmt.Sprintf("同一请求计费 %d 次", u.dups))
	}
	if u.countMethod != nil {
		if *u.countMethod == enum.CountTokenizer {
			it.CountMethod = "tokenizer"
		} else {
			it.CountMethod = "ratio"
		}
	}
	if u.meterIn != nil && u.meterOut != nil && !u.countSkipped && (u.meterState == nil || *u.meterState != enum.MeterRebilled) {
		billedIn := u.inT + u.cr + u.cw
		if u.ohBearer != nil && *u.ohBearer == enum.OverheadBuyer {
			billedIn -= u.ohTokens // 买家承担的附加量本来就该计费
		}
		over := t.exceeds(billedIn, *u.meterIn, t.inPPM) || t.exceeds(u.outT, *u.meterOut, t.outPPM)
		if over {
			if it.CountMethod == "tokenizer" {
				it.Anomalies, it.Proven = append(it.Anomalies, AnomTokens), true
				why = append(why, fmt.Sprintf("计费 %d / %d token，平台真实分词器计数 %d / %d，超出容差", billedIn, u.outT, *u.meterIn, *u.meterOut))
			} else {
				it.Anomalies = append(it.Anomalies, AnomTokensEstim)
				why = append(why, fmt.Sprintf("计费 %d / %d token，平台字符估算 %d / %d（估算误差大，只能人工判断）", billedIn, u.outT, *u.meterIn, *u.meterOut))
			}
		}
	}
	if len(why) == 0 {
		it.Detail = "调用记录正常"
	} else {
		it.Detail = strings.Join(why, "；")
	}
	return it
}

// computeTriage 汇总初筛判断（不做任何动作）。
func (s *Service) computeTriage(ctx context.Context, q db.Querier, d *row, now time.Time) (*Triage, []usageMeta, error) {
	us, err := loadUsage(ctx, q, d.ID)
	if err != nil {
		return nil, nil, err
	}
	t := s.tolerance(ctx)
	tr := &Triage{Rule: ruleAutoRefund.Name, Version: ruleAutoRefund.Version, At: now, Items: []TriageItem{}, AllProven: len(us) > 0, Normal: true,
		SuggestRefs: []string{}, ManualReasons: []string{}}
	tr.HasMaterial = (d.BuyerStatement != nil && strings.TrimSpace(*d.BuyerStatement) != "") || len(d.BuyerKeys) > 0
	for _, u := range us {
		it := judgeItem(u, t)
		if it.Proven {
			tr.ProvenMicros += it.AmountMicros
		} else {
			tr.AllProven = false
		}
		if len(it.Anomalies) > 0 {
			tr.Normal = false
		}
		tr.Items = append(tr.Items, it)
	}
	switch {
	case tr.AllProven:
		tr.Suggest, tr.SuggestMicros, tr.SuggestRefs = "full_refund", tr.ProvenMicros, []string{"metering_diff", "status_latency"}
		tr.SuggestBasis = "调用记录显示计费异常（" + itemReasons(tr.Items) + "），建议全额退款"
	case tr.ProvenMicros > 0:
		tr.Suggest, tr.SuggestMicros, tr.SuggestRefs = "partial_refund", tr.ProvenMicros, []string{"metering_diff", "status_latency"}
		tr.SuggestBasis = "部分请求调用记录显示计费异常（" + itemReasons(tr.Items) + "），建议退回该部分，其余待卖家回应后裁决"
	case tr.Normal && !tr.HasMaterial:
		tr.Suggest, tr.SuggestBasis = "reject", "调用记录正常且无补充材料，建议驳回"
	default:
		tr.Suggest, tr.SuggestBasis = "forward", "调用记录未直接显示计费异常，转卖家回应后裁决"
		if !tr.Normal {
			tr.SuggestBasis = "有异常但不能直接证明（" + itemReasons(tr.Items) + "），转卖家回应后按证据裁决"
		}
	}
	return tr, us, nil
}

func itemReasons(items []TriageItem) string {
	var out []string
	for _, it := range items {
		if it.Detail != "调用记录正常" {
			out = append(out, it.RequestID+"："+it.Detail)
		}
	}
	if len(out) > 3 {
		out = append(out[:3], fmt.Sprintf("等 %d 个请求", len(out)))
	}
	return strings.Join(out, "；")
}

// relatedParties 判断买卖双方是否同一关联组、疑似关联（含观察名单：待确认的疑似对）或有未排除的关联交易线索。
func relatedParties(ctx context.Context, q db.Querier, buyer, seller int64) (bool, error) {
	var hit bool
	err := q.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM account_group_members a JOIN account_group_members b ON b.group_id = a.group_id JOIN account_groups g ON g.id = a.group_id
		         WHERE g.status = 1 AND a.node_kind = 1 AND a.node_id = $1 AND b.node_kind = 1 AND b.node_id = $2)
		OR EXISTS (SELECT 1 FROM account_suspects WHERE user_a = LEAST($1::bigint, $2::bigint) AND user_b = GREATEST($1::bigint, $2::bigint) AND status IN (1, 2))
		OR EXISTS (SELECT 1 FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2 AND status <> $3)`, buyer, seller, enum.RiskDismissed).Scan(&hit)
	return hit, err
}

// selfOperated 判断卖家是不是平台自营（自营争议不转卖家回应）。
func selfOperated(ctx context.Context, q db.Querier, sellerID int64) (bool, error) {
	return sellerpolicy.IsSelfOperated(ctx, q, sellerID)
}

// autoTriage：提交后在同一事务里初筛并处理（规则内置）。recheck = 熔断次日重新初筛。返回系统做了什么。
func (s *Service) autoTriage(ctx context.Context, tx pgx.Tx, id int64, now time.Time, recheck bool) (triageResult, error) {
	d, err := s.load(ctx, tx, id, true)
	if err != nil {
		return triageManual, err
	}
	tr, us, err := s.computeTriage(ctx, tx, d, now)
	if err != nil {
		return triageManual, err
	}
	if s.manualTriage {
		// 只供测试：算出系统判断、照常写 auto_triage 与「系统初筛」事件，但停在待受理，不自动退款 / 驳回 / 转卖家
		//（生产环境没有开关，这条路径只在关联方、熔断时走到）。
		tr.Action = "manual"
		tr.ManualReasons = append(tr.ManualReasons, "留给运营初筛")
		b, _ := json.Marshal(tr)
		if _, err := tx.Exec(ctx, `UPDATE disputes SET auto_triage = $2 WHERE id = $1`, id, b); err != nil {
			return triageManual, err
		}
		return triageManual, s.addEvent(ctx, tx, id, newEvent{Kind: EvTriageManual, Actor: ActorSystem, AdminOnly: true,
			Note: "系统初筛：" + tr.SuggestBasis + "；没有自动处理：留给运营初筛"})
	}
	self, err := selfOperated(ctx, tx, d.SellerID)
	if err != nil {
		return triageManual, err
	}
	// 没有自动退款时的去向：第三方卖家转卖家回应，自营卖家直接进待裁决
	notAuto := triageForward
	if self {
		notAuto = triageArbitrate
	}
	res := triageManual
	rule := ruleAutoRefund
	switch {
	case tr.Suggest == "full_refund" || (self && tr.Suggest == "partial_refund"):
		if self {
			rule = ruleSelfRefund
		}
		ok, why, hard, err := s.refundAllowed(ctx, tx, d, tr, us, rule, now)
		if err != nil {
			return res, err
		}
		switch {
		case ok:
			res = triageRefund
		case hard: // 关联方、熔断：留给运营
			if recheck && slices.Contains(why, breakerReason) {
				why = []string{breakerReasonTwice}
			}
			tr.ManualReasons = append(tr.ManualReasons, why...)
		default: // 只是超上限或次数：带着已证明的计费异常转卖家回应（自营直接进待裁决）
			res = notAuto
			tr.SuggestBasis += "（未自动退款：" + strings.Join(why, "；") + "）"
		}
	case tr.Suggest == "reject":
		res = triageReject
	default:
		res = notAuto
	}
	tr.Action = map[triageResult]string{triageManual: "manual", triageForward: "forward", triageRefund: "auto_refund", triageReject: "auto_reject",
		triageArbitrate: "arbitrate"}[res]
	b, _ := json.Marshal(tr)
	if _, err := tx.Exec(ctx, `UPDATE disputes SET auto_triage = $2 WHERE id = $1`, id, b); err != nil {
		return res, err
	}
	oid := ids.Format(ids.Dispute, id)
	basis := map[string]any{"items": tr.Items, "proven_amount_micros": tr.ProvenMicros, "has_material": tr.HasMaterial}
	switch res {
	case triageManual: // 转人工的原因只给管理端看
		note := "系统初筛：" + tr.SuggestBasis
		if len(tr.ManualReasons) > 0 {
			note += "；没有自动处理：" + strings.Join(tr.ManualReasons, "；")
		}
		return res, s.addEvent(ctx, tx, id, newEvent{Kind: EvTriageManual, Actor: ActorSystem, AdminOnly: true, Note: note})
	case triageRefund:
		status, err := s.autoRefund(ctx, tx, d, tr, us, basis, rule, now)
		if err != nil {
			return res, err
		}
		return res, s.addEvent(ctx, tx, id, newEvent{Kind: EvAutoRefund, Actor: ActorSystem, Status: status, Note: tr.SuggestBasis})
	case triageArbitrate:
		if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2 WHERE id = $1`, id, enum.DisputeArbitrating); err != nil {
			return res, err
		}
		if err := s.addEvent(ctx, tx, id, newEvent{Kind: EvToArbitrate, Actor: ActorSystem, Status: enum.DisputeArbitrating,
			Note: "平台自营商品，不另等卖家回应，直接由平台裁决"}); err != nil {
			return res, err
		}
		if d.Reason == enum.DisputeAdulterated {
			if err := s.startFingerprint(ctx, tx, d, 0); err != nil {
				return res, err
			}
		}
		return res, audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "dispute.to_arbitrate", ObjectType: "dispute", ObjectID: oid,
			Before: map[string]any{"status": "open"}, After: map[string]any{"status": "arbitrating", "self_operated": true, "triage": tr.SuggestBasis}})
	case triageReject:
		if err := s.finish(ctx, tx, d, enum.DisputeRejected, nil, tr.SuggestBasis, []string{"metering_diff", "status_latency"}, ruleAutoReject.Name, now); err != nil {
			return res, err
		}
		if err := s.addEvent(ctx, tx, id, newEvent{Kind: EvAutoReject, Actor: ActorSystem, Status: enum.DisputeRejected, Note: tr.SuggestBasis}); err != nil {
			return res, err
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAutoReject, ObjectType: "dispute", ObjectID: oid, UserID: d.BuyerID,
			AuditAction: "dispute.auto_reject", Before: map[string]any{"status": "open"}, After: map[string]any{"status": "rejected"}, Basis: basis}, now); err != nil {
			return res, err
		}
		due := now.AddDate(0, 0, ResubmitDays).In(clock.Shanghai).Format("2006-01-02 15:04")
		_, err := notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: "争议初筛未通过（系统自动驳回）",
			Body: fmt.Sprintf("争议 %s 系统初筛：这些请求的状态码、计费 token、计费次数都正常，你也没有提供说明或材料，已驳回（未通知卖家）。"+
				"如有请求与响应样本，可在 %s 前对同一请求补充证据重提一次；也可以在 3 个工作日内申请超管复核。", d.No, due), Target: "/buy/disputes?id=" + oid})
		return res, err
	case triageForward:
		dl := now.Add(time.Duration(s.setting(ctx, keyReplyHours, 48)) * time.Hour)
		if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, seller_reply_deadline = $3 WHERE id = $1`, id, enum.DisputeSellerReply, dl); err != nil {
			return res, err
		}
		if err := s.addEvent(ctx, tx, id, forwardEvent(ActorSystem, 0, dl)); err != nil {
			return res, err
		}
		if d.Reason == enum.DisputeAdulterated {
			if err := s.startFingerprint(ctx, tx, d, 0); err != nil {
				return res, err
			}
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAutoForward, ObjectType: "dispute", ObjectID: oid, UserID: d.SellerID,
			AuditAction: "dispute.forward", Before: map[string]any{"status": "open"}, After: map[string]any{"status": "seller_reply"}, Basis: basis}, now); err != nil {
			return res, err
		}
		return res, s.notifyToReply(ctx, tx, d, dl, tr)
	}
	return res, nil
}

// BreakerRecheck 是 dispute.reply_deadline 的一部分：前一天（北京）初筛时只因当天熔断转人工、仍在待受理的争议，重新初筛一次。
// 熔断按北京自然日恢复，当天转出的不重判；重新初筛仍超限的写「次日重新初筛仍超限」，不再自动重判。
func (s *Service) BreakerRecheck(ctx context.Context) (int, error) {
	now := s.Clock.Now()
	one, _ := json.Marshal([]string{breakerReason})
	rows, err := s.DB.Query(ctx, `SELECT id FROM disputes WHERE status = $1 AND auto_triage->'manual_reasons' = $2::jsonb
		AND (auto_triage->>'at')::timestamptz < $3 ORDER BY id LIMIT 100`, enum.DisputeOpen, string(one), automation.BeijingDayStart(now))
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			d, err := s.load(ctx, tx, id, true)
			if err != nil || d.Status != enum.DisputeOpen {
				return err
			}
			_, err = s.autoTriage(ctx, tx, id, now, true)
			return err
		})
		if err != nil {
			s.Log.Warn("dispute.breaker_recheck", "dispute", ids.Format(ids.Dispute, id), "err", err)
			continue
		}
		n++
	}
	return n, nil
}

// NoReplyDefault 是 dispute.reply_deadline 的一部分（⑤）：卖家回应期届满未回应、已进待裁决的争议，
// 初筛时元数据已证明的金额（全部或部分请求）在 dispute_auto_refund_max 以内、不是关联方、熔断没到的，按证明金额退款结案。
// 每笔只判一次（platform_evidence.no_reply_checked）；证明不了的、超上限的、关联方、熔断的留在待裁决。
func (s *Service) NoReplyDefault(ctx context.Context) (int, error) {
	now := s.Clock.Now()
	rows, err := s.DB.Query(ctx, `SELECT id FROM disputes WHERE status = $1 AND seller_reply IS NULL AND platform_evidence ? 'seller_no_reply'
		AND NOT platform_evidence ? 'no_reply_checked' AND auto_triage->>'suggest' IN ('full_refund', 'partial_refund') ORDER BY id LIMIT 100`,
		enum.DisputeArbitrating)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		var done bool
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			done = false
			d, err := s.load(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if d.Status != enum.DisputeArbitrating || d.SellerReply != nil || d.SellerOffer != nil {
				return nil
			}
			var tr Triage
			if err := json.Unmarshal(d.AutoTriage, &tr); err != nil {
				return err
			}
			why, err := s.noReplyRefund(ctx, tx, d, &tr, now)
			if err != nil {
				return err
			}
			b, _ := json.Marshal(map[string]any{"at": now, "refunded": why == "", "reason": why})
			if _, err := tx.Exec(ctx, `UPDATE disputes SET platform_evidence = platform_evidence || jsonb_build_object('no_reply_checked', $2::jsonb) WHERE id = $1`,
				id, b); err != nil {
				return err
			}
			done = why == ""
			if why != "" {
				return s.addEvent(ctx, tx, id, newEvent{Kind: EvTriageManual, Actor: ActorSystem, AdminOnly: true,
					Note: "卖家未回应，系统没有按调用记录直接退款：" + why + "，由平台裁决"})
			}
			return nil
		})
		if err != nil {
			s.Log.Warn("dispute.no_reply_default", "dispute", ids.Format(ids.Dispute, id), "err", err)
			continue
		}
		if done {
			n++
		}
	}
	return n, nil
}

// 初筛按 dispute_items.id 排序。将归档的证明与原请求逐项核对，绝不能把
// 已证明的退款总额分摊给同一争议内其余未经证明的调用。
func provenTargets(tr *Triage, us []usageMeta) map[int64]int64 {
	if len(tr.Items) != len(us) {
		return nil
	}
	result := make(map[int64]int64)
	var sum int64
	for i, it := range tr.Items {
		u := us[i]
		if it.RequestID != u.requestID || it.AmountMicros != u.amount || u.itemID == 0 {
			return nil
		}
		if !it.Proven {
			continue
		}
		if it.AmountMicros <= 0 || result[u.itemID] != 0 {
			return nil
		}
		result[u.itemID] = it.AmountMicros
		sum += it.AmountMicros
	}
	if sum <= 0 || sum != tr.ProvenMicros {
		return nil
	}
	return result
}

// 在占用自动退款额度前锁住原单。与财务作废使用相同的行锁，拿锁后再读
// 冲正记录；已部分退回的只退余额。证明项已全额冲正时交给人工，不能用零金额结案。
func lockRefundTargets(ctx context.Context, tx pgx.Tx, disputeID int64, targets map[int64]int64) (int64, error) {
	if len(targets) == 0 {
		return 0, nil
	}
	ids := make([]int64, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	rows, err := tx.Query(ctx, `SELECT i.id, e.id FROM dispute_items i
		JOIN settlement_entries e ON e.id=i.entry_id AND e.usage_record_id=i.usage_record_id
		WHERE i.dispute_id=$1 AND i.id=ANY($2) ORDER BY e.id FOR UPDATE OF e`, disputeID, ids)
	if err != nil {
		return 0, err
	}
	refs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemRef, error) {
		var it itemRef
		err := r.Scan(&it.id, &it.entry)
		return it, err
	})
	if err != nil || len(refs) != len(targets) {
		return 0, err
	}
	var planned int64
	for _, it := range refs {
		left, err := settlement.RemainingReversible(ctx, tx, it.entry)
		if err != nil || left <= 0 || left > targets[it.id] {
			return 0, err
		}
		planned += left
	}
	return planned, nil
}

const changedRefund = "原单可退金额已变化，需重新核对"

// noReplyRefund 判一笔并在条件满足时退款结案；不满足返回原因（不退）。
func (s *Service) noReplyRefund(ctx context.Context, tx pgx.Tx, d *row, tr *Triage, now time.Time) (string, error) {
	if tr.ProvenMicros <= 0 {
		return "调用记录没有证明计费异常", nil
	}
	if maxAmt := s.setting(ctx, "dispute_auto_refund_max", 50_000_000); tr.ProvenMicros > maxAmt {
		return fmt.Sprintf("证明金额 ¥%s 超过自动退款上限 ¥%s", disputeYuan(tr.ProvenMicros), disputeYuan(maxAmt)), nil
	}
	rel, err := relatedParties(ctx, tx, d.BuyerID, d.SellerID)
	if err != nil {
		return "", err
	}
	if rel {
		return "买卖双方同一关联组或疑似关联", nil
	}
	us, err := loadUsage(ctx, tx, d.ID)
	if err != nil {
		return "", err
	}
	targets := provenTargets(tr, us)
	if targets == nil {
		return "初筛明细与原请求不一致", nil
	}
	tolerance := s.tolerance(ctx)
	for _, u := range us {
		if targets[u.itemID] > 0 && !judgeItem(u, tolerance).Proven {
			return "原计费异常已变化，需重新核对", nil
		}
	}
	planned, err := lockRefundTargets(ctx, tx, d.ID, targets)
	if planned == 0 || err != nil {
		return changedRefund, err
	}
	oid := ids.Format(ids.Dispute, d.ID)
	ok, err := automation.Reserve(ctx, tx, s.Settings, automation.Action{Rule: ruleNoReply, ObjectType: "dispute", ObjectID: oid, UserID: d.BuyerID,
		Amount: planned}, now)
	if err != nil {
		return "", err
	}
	if !ok {
		return "当天争议自动退款合计已到熔断额", nil
	}
	status, amount, err := s.applyRefund(ctx, tx, d, tr.Suggest, tr.ProvenMicros, targets)
	if err != nil {
		return "", err
	}
	basis := "卖家未在期限内回应，调用记录已证明计费异常（" + itemReasons(tr.Items) + "），按证明金额退款"
	if err := s.finish(ctx, tx, d, status, amount, basis, []string{"metering_diff", "status_latency"}, ruleNoReply.Name, now); err != nil {
		return "", err
	}
	if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvNoReplyRefund, Actor: ActorSystem, Status: status, Note: basis}); err != nil {
		return "", err
	}
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleNoReply, ObjectType: "dispute", ObjectID: oid, UserID: d.BuyerID, Amount: *amount,
		AuditAction: "dispute.no_reply_refund", Before: map[string]any{"status": "arbitrating"},
		After: map[string]any{"status": enum.DisputeStatus(status).Code(), "refund_amount_micros": *amount},
		Basis: map[string]any{"items": tr.Items, "proven_amount_micros": tr.ProvenMicros, "seller_no_reply": true}}, now); err != nil {
		return "", err
	}
	yuan := disputeYuan(*amount)
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: "争议已退款",
		Body: fmt.Sprintf("争议 %s：卖家未在期限内回应，调用记录已证明计费异常，已退款 ¥%s，按原支付来源退回。", d.No, yuan), Target: "/buy/disputes?id=" + oid}); err != nil {
		return "", err
	}
	days := s.setting(ctx, "dispute_auto_refund_appeal_days", 7)
	_, err = notify.Send(ctx, tx, notify.Message{UserID: d.SellerID, Kind: notify.KindDisputeSellerEnd, Title: "争议已按调用记录退款",
		Body: fmt.Sprintf("争议 %s：你未在期限内回应，调用记录已证明计费异常（%s），系统已退款 ¥%s 并冲减对应收入（规则：%s）。如有异议，可在 %d 天内在争议详情里申请人工复核；"+
			"复核认定不该退的，这笔收入由平台赔付补回。", d.No, itemReasons(tr.Items), yuan, ruleNoReply.Label, days), Target: "/buy/disputes?tab=received&id=" + oid})
	return "", err
}

// refundAllowed 检查自动退款的单笔上限、次数、关联与熔断；不允许时返回原因（写进系统判断）。
// hard = 关联方或熔断（留给运营）；否则只是超上限或次数（转卖家回应 / 自营进待裁决）。
func (s *Service) refundAllowed(ctx context.Context, tx pgx.Tx, d *row, tr *Triage, us []usageMeta, rule automation.Rule, now time.Time) (bool, []string, bool, error) {
	var why []string
	maxAmt := s.setting(ctx, "dispute_auto_refund_max", 50_000_000)
	if tr.ProvenMicros > maxAmt {
		why = append(why, fmt.Sprintf("金额 ¥%s 超过自动退款上限 ¥%s", disputeYuan(tr.ProvenMicros), disputeYuan(maxAmt)))
	}
	// 先按买家、再按挂牌（从小到大）取事务级咨询锁，再数次数：并发提交的争议排队数，不会都数到旧值而一起超过上限
	lockKeys := []string{"dispute_auto_refund:buyer:" + strconv.FormatInt(d.BuyerID, 10)}
	var lids []int64
	for _, u := range us {
		if u.listing != nil && !slices.Contains(lids, *u.listing) {
			lids = append(lids, *u.listing)
		}
	}
	slices.Sort(lids)
	for _, l := range lids {
		lockKeys = append(lockKeys, "dispute_auto_refund:listing:"+strconv.FormatInt(l, 10))
	}
	for _, k := range lockKeys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, k); err != nil {
			return false, nil, false, err
		}
	}
	var n30 int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = ANY($1) AND outcome = 1 AND user_id = $2 AND created_at > $3`,
		refundRules, d.BuyerID, now.AddDate(0, 0, -30)).Scan(&n30); err != nil {
		return false, nil, false, err
	}
	if lim := s.setting(ctx, "dispute_auto_refund_count_30d", 3); n30 >= lim {
		why = append(why, fmt.Sprintf("这个买家 30 天内已自动退款 %d 次（上限 %d）", n30, lim))
	}
	limL := s.setting(ctx, "dispute_auto_refund_listing_7d", 5)
	seen := map[int64]bool{}
	for _, u := range us {
		if u.listing == nil || seen[*u.listing] {
			continue
		}
		seen[*u.listing] = true
		lst := ids.Format(ids.Listing, *u.listing)
		var n7 int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = ANY($1) AND outcome = 1 AND created_at > $2 AND basis->'listing_ids' @> to_jsonb($3::text)`,
			refundRules, now.AddDate(0, 0, -7), lst).Scan(&n7); err != nil {
			return false, nil, false, err
		}
		if n7 >= limL {
			why = append(why, fmt.Sprintf("挂牌 %s 7 天内已自动退款 %d 笔（上限 %d），可能有系统性问题", lst, n7, limL))
			if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleRefundListing7d, SubjectType: enum.SubjectListing, SubjectID: *u.listing,
				Action: enum.RiskAlert, DedupeKey: lst + ":" + now.In(clock.Shanghai).Format(time.DateOnly),
				Evidence: map[string]any{"auto_refunds_7d": n7, "limit": limL, "dispute": ids.Format(ids.Dispute, d.ID)}}); err != nil {
				return false, nil, false, err
			}
		}
	}
	rel, err := relatedParties(ctx, tx, d.BuyerID, d.SellerID)
	if err != nil {
		return false, nil, false, err
	}
	if rel {
		return false, []string{"买卖双方同一关联组或疑似关联"}, true, nil
	}
	if len(why) > 0 {
		return false, why, false, nil
	}
	planned, err := lockRefundTargets(ctx, tx, d.ID, provenTargets(tr, us))
	if planned == 0 || err != nil {
		return false, []string{changedRefund}, true, err
	}
	ok, err := automation.Reserve(ctx, tx, s.Settings, automation.Action{Rule: rule, ObjectType: "dispute", ObjectID: ids.Format(ids.Dispute, d.ID),
		UserID: d.BuyerID, Amount: planned}, now)
	if err != nil {
		return false, nil, false, err
	}
	if !ok {
		return false, []string{breakerReason}, true, nil
	}
	return true, nil, false, nil
}

// autoRefund 按初筛证明的金额退款结案：全部请求都证明的全额退，自营卖家只证明了部分的按证明金额部分退。返回终态。
func (s *Service) autoRefund(ctx context.Context, tx pgx.Tx, d *row, tr *Triage, us []usageMeta, basis map[string]any, rule automation.Rule, now time.Time) (int16, error) {
	targets := provenTargets(tr, us)
	if targets == nil {
		return 0, fmt.Errorf("初筛明细与原请求不一致")
	}
	status, amount, err := s.applyRefund(ctx, tx, d, tr.Suggest, tr.ProvenMicros, targets)
	if err != nil {
		return 0, err
	}
	if err := s.finish(ctx, tx, d, status, amount, tr.SuggestBasis, tr.SuggestRefs, rule.Name, now); err != nil {
		return 0, err
	}
	var lst []string
	seen := map[string]bool{}
	for _, u := range us {
		if u.listing != nil && !seen[ids.Format(ids.Listing, *u.listing)] {
			seen[ids.Format(ids.Listing, *u.listing)] = true
			lst = append(lst, ids.Format(ids.Listing, *u.listing))
		}
	}
	basis["listing_ids"], basis["refund_micros"] = lst, *amount
	oid := ids.Format(ids.Dispute, d.ID)
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: rule, ObjectType: "dispute", ObjectID: oid, UserID: d.BuyerID, Amount: *amount,
		AuditAction: "dispute.auto_refund", Before: map[string]any{"status": "open"},
		After: map[string]any{"status": enum.DisputeStatus(status).Code(), "refund_amount_micros": *amount}, Basis: basis}, now); err != nil {
		return 0, err
	}
	yuan := disputeYuan(*amount)
	what := "全额退款"
	if status == enum.DisputePartialRefund {
		what = "按证明的部分退款"
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: "争议已自动退款",
		Body:   fmt.Sprintf("争议 %s 系统初筛：调用记录显示计费异常（%s），已%s ¥%s，按原支付来源退回。", d.No, itemReasons(tr.Items), what, yuan),
		Target: "/buy/disputes?id=" + oid}); err != nil {
		return 0, err
	}
	if rule.Name == ruleSelfRefund.Name {
		return status, nil // 自营卖家就是平台，不另通知、不赔付
	}
	days := s.setting(ctx, "dispute_auto_refund_appeal_days", 7)
	_, err = notify.Send(ctx, tx, notify.Message{UserID: d.SellerID, Kind: notify.KindDisputeSellerEnd, Title: "争议已由系统自动退款",
		Body: fmt.Sprintf("争议 %s：调用记录显示计费异常（%s），系统已全额退款 ¥%s 并冲减对应收入（规则：%s）。如有异议，可在 %d 天内在争议详情里申请人工复核；"+
			"复核认定不该退的，这笔收入由平台赔付补回。", d.No, itemReasons(tr.Items), yuan, ruleAutoRefund.Label, days), Target: "/buy/disputes?tab=received&id=" + oid})
	return status, err
}

// finish 写终态（系统自动结案或卖家同意结案）：状态、依据、证据、退款、裁决时间、规则，并解除暂挂。arbiter 为空。
func (s *Service) finish(ctx context.Context, tx pgx.Tx, d *row, status int16, amount *int64, basis string, refs []string, rule string, now time.Time) error {
	if amount == nil {
		var z int64
		if d.Refund != nil {
			z = *d.Refund
		}
		amount = &z
	}
	var r any
	if rule != "" {
		r = rule
	}
	if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, decision_basis = $3, evidence_refs = $4, refund_amount = $5, arbiter_id = NULL,
		decided_at = $6, auto_rule = $7 WHERE id = $1`, d.ID, status, basis, nonNil(refs), amount, now, r); err != nil {
		return err
	}
	return s.closeItems(ctx, tx, d.ID)
}

// notifyToReply 通知卖家回应；tr 不为空且调用记录已证明计费异常时，把证明附在通知里（超上限或次数转来的也让卖家看到依据）。
func (s *Service) notifyToReply(ctx context.Context, tx pgx.Tx, d *row, dl time.Time, tr *Triage) error {
	body := fmt.Sprintf("争议 %s 需要你在 %s 前回应并提交材料；认可的可以直接选「同意退款」结案。", d.No, dl.In(clock.Shanghai).Format("2006-01-02 15:04"))
	if tr != nil && tr.ProvenMicros > 0 {
		body += fmt.Sprintf("系统初筛：调用记录已证明计费异常 ¥%s（%s）。", disputeYuan(tr.ProvenMicros), itemReasons(tr.Items))
		if tr.ProvenMicros <= s.setting(ctx, "dispute_auto_refund_max", 50_000_000) {
			body += "期限内未回应的，按证明金额退款。"
		} else {
			body += "期限过后进入裁决。"
		}
	} else {
		body += "期限过后进入裁决，不会自动判任何一方胜。"
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: d.SellerID, Kind: notify.KindDisputeToReply, Title: "有一笔争议待你回应", Body: body, Target: "/buy/disputes?tab=received"})
	return err
}

// ---- 自动驳回后补证据重提（②）----

// ResubmitDays 是自动驳回后可以补证据重提的天数。
const ResubmitDays = 7

// resubmitRequests 校验重提：原争议是本人的、被系统自动驳回、在 7 天内、这次带了说明或材料、请求都在原争议里。返回可以不受发起窗口限制的请求 ID。
func (s *Service) resubmitRequests(ctx context.Context, tx pgx.Tx, buyerID int64, in CreateInput) (map[string]bool, error) {
	out := map[string]bool{}
	if in.ResubmitOf == 0 {
		return out, nil
	}
	orig, err := s.load(ctx, tx, in.ResubmitOf, true)
	if err != nil || orig.BuyerID != buyerID {
		return nil, httpx.NotFound("原争议不存在")
	}
	if orig.Status != enum.DisputeRejected || orig.AutoRule == nil || *orig.AutoRule != ruleAutoReject.Name || orig.DecidedAt == nil {
		return nil, httpx.Conflict("只有被系统自动驳回的争议可以补证据重提")
	}
	if s.Clock.Now().After(orig.DecidedAt.AddDate(0, 0, ResubmitDays)) {
		return nil, httpx.Conflict(fmt.Sprintf("已超过 %d 天的重提期限", ResubmitDays))
	}
	if strings.TrimSpace(in.Statement) == "" && len(in.EvidenceKeys) == 0 {
		return nil, httpx.BadRequest("重提需要补充说明或上传请求与响应样本")
	}
	rows, err := tx.Query(ctx, `SELECT COALESCE(NULLIF(ur.base_request_id,''), ur.litellm_call_id) FROM dispute_items i JOIN usage_records ur ON ur.id = i.usage_record_id WHERE i.dispute_id = $1`, orig.ID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		out[r] = true
	}
	for _, r := range in.RequestIDs {
		if !out[r] {
			return nil, httpx.BadRequest("重提只能针对原争议里的请求：" + r)
		}
	}
	return out, nil
}

func (s *Service) fillResubmit(ctx context.Context, q db.Querier, d *row, out *DTO) error {
	if d.Status != enum.DisputeRejected || d.AutoRule == nil || *d.AutoRule != ruleAutoReject.Name || d.DecidedAt == nil {
		return nil
	}
	due := d.DecidedAt.AddDate(0, 0, ResubmitDays)
	out.ResubmitDue = &due
	var used bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM disputes WHERE resubmit_of = $1)`, d.ID).Scan(&used); err != nil {
		return err
	}
	out.CanResubmit = !used && s.Clock.Now().Before(due)
	return nil
}

// appealDeadline：卖家对系统自动退款的复核期限放宽到 dispute_auto_refund_appeal_days 个自然日，其余照旧按工作日。
func (s *Service) appealDeadline(ctx context.Context, d *row, v Viewer) time.Time {
	if v == AsSeller && sellerCompensable(d.AutoRule) {
		return d.DecidedAt.AddDate(0, 0, int(s.setting(ctx, "dispute_auto_refund_appeal_days", 7)))
	}
	return AddWorkdays(*d.DecidedAt, int(s.setting(ctx, keyAppealDays, 3)))
}

// compensateSeller：自动退款被复核认定不该退，平台按被冲掉的卖家收入赔付（type = compensation，营业外支出—赔付），不向买家追扣。
func (s *Service) compensateSeller(ctx context.Context, tx pgx.Tx, d *row) error {
	if !sellerCompensable(d.AutoRule) {
		return httpx.Conflict("只有系统自动退款的争议可以由平台赔付卖家")
	}
	if parseAppeal(d.SellerAppeal) == nil {
		return httpx.Conflict("卖家没有申请复核")
	}
	if d.SellerComp != nil {
		return httpx.Conflict("已经赔付过")
	}
	var lost int64
	// 只算这一笔争议自己冲掉的卖家收入（dispute_items.reversed_income）：同一请求之前别的争议退过的部分是那笔裁决定的，不赔
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(reversed_income), 0)::bigint FROM dispute_items WHERE dispute_id = $1`, d.ID).Scan(&lost); err != nil {
		return err
	}
	if lost <= 0 {
		return httpx.Conflict("这笔争议没有冲减卖家收入，不需要赔付")
	}
	now := s.Clock.Now()
	eid, err := settlement.CreateCompensation(ctx, tx, d.SellerID, lost, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE disputes SET seller_comp_amount = $2, seller_comp_entry_id = $3, seller_comp_at = $4 WHERE id = $1`, d.ID, lost, eid, now)
	return err
}

// escalate：裁决超期升级超管（记 escalated_at、审计；超管待办「争议裁决超期」读 escalated_at）。
// 单管理员模式下裁决人就是超管本人，不再单列「争议裁决超期」待办（report 包按 approval.SingleAdmin 跳过），这里只记超期。
func (s *Service) escalate(ctx context.Context, id int64, now time.Time) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE disputes SET escalated_at = $2 WHERE id = $1 AND escalated_at IS NULL`, id, now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		note := "超过裁决期限未裁决，已升级超管处理（状态不变、不自动判胜）"
		if approval.SingleAdmin(ctx, tx) {
			note = "超过裁决期限未裁决，已标记超期（状态不变、不自动判胜）"
		}
		if err := s.addEvent(ctx, tx, id, newEvent{Kind: EvEscalated, Actor: ActorSystem, AdminOnly: true, Note: note}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "dispute.escalate", ObjectType: "dispute", ObjectID: ids.Format(ids.Dispute, id),
			After: map[string]any{"note": "运营超过 dispute_decide_days 个工作日未裁决，升级超管（进超管待办），状态不变、不自动判胜"}})
	})
}

// ---- 卖家同意退款 ----

// Offer 是卖家同意退款（disputes.seller_offer）。
type Offer struct {
	Kind          string     `json:"kind"` // full / partial
	AmountMicros  int64      `json:"amount_micros"`
	At            time.Time  `json:"at"`
	BuyerDeadline *time.Time `json:"buyer_deadline,omitempty"` // 部分退款：买家表态期限
	BuyerResponse *string    `json:"buyer_response,omitempty"` // accept / contest / deemed
	RespondedAt   *time.Time `json:"responded_at,omitempty"`
	ManualReason  *string    `json:"manual_reason,omitempty"` // 卖家同意但转人工的原因（关联方）
}

func parseOffer(b []byte) *Offer {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var o Offer
	if json.Unmarshal(b, &o) != nil {
		return nil
	}
	return &o
}

func (o *Offer) waitingBuyer() bool {
	return o != nil && o.BuyerDeadline != nil && o.BuyerResponse == nil
}

// ReplyInput 是卖家回应。
type ReplyInput struct {
	Reply        string
	EvidenceKeys []string
	Decision     string // contest（默认）/ agree_full / agree_partial
	RefundAmount int64  // agree_partial 必填
}

// ReplyWith 卖家回应一次（SELLER_REPLY → ARBITRATING）。同意全额退款的直接按金额冲正结案；同意部分退款的先冲正这部分，
// 买家 dispute_offer_hours（48）小时内「接受并结案」或「不接受，请平台裁决」，不表态视为接受。
// 买卖双方同一关联组或疑似关联的，卖家同意也只记录意见、进待裁决（防关联方借争议退款倒腾资金）。规则内置，没有开关。
func (s *Service) ReplyWith(ctx context.Context, sellerID, id int64, in ReplyInput) (*DTO, error) {
	in.Reply = strings.TrimSpace(in.Reply)
	switch in.Decision {
	case "", "contest":
		in.Decision = "contest"
		if in.Reply == "" {
			return nil, httpx.BadRequest("回应内容必填")
		}
	case "agree_full":
		if in.Reply == "" {
			in.Reply = "卖家同意全额退款"
		}
	case "agree_partial":
		if in.RefundAmount <= 0 {
			return nil, httpx.BadRequest("同意部分退款要填退款金额")
		}
		if in.Reply == "" {
			in.Reply = "卖家同意部分退款 ¥" + disputeYuan(in.RefundAmount)
		}
	default:
		return nil, httpx.BadRequest("decision 取 contest（不同意）、agree_full（同意全额退款）或 agree_partial（同意部分退款）")
	}
	if len([]rune(in.Reply)) > maxStatementSize {
		return nil, httpx.BadRequest("回应不超过 2000 字")
	}
	return s.mutate(ctx, id, AsSeller, func(tx pgx.Tx, d *row) (string, error) {
		if d.SellerID != sellerID {
			return "", httpx.NotFound("争议不存在")
		}
		if d.Status != enum.DisputeSellerReply || d.SellerReply != nil {
			return "", httpx.Conflict("当前不在待回应状态（每笔争议只能回应一次）")
		}
		now := s.Clock.Now()
		if d.Deadline != nil && now.After(*d.Deadline) {
			return "", httpx.Conflict("已超过回应期限")
		}
		if err := s.checkFiles(ctx, tx, sellerID, in.EvidenceKeys); err != nil {
			return "", err
		}
		keys := in.EvidenceKeys
		if keys == nil {
			keys = []string{}
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_reply = $2, seller_evidence_keys = $3, status = $4, seller_replied_at = $5 WHERE id = $1`, d.ID, in.Reply, keys,
			enum.DisputeArbitrating, now); err != nil {
			return "", err
		}
		if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvSellerReplied, Actor: ActorSeller, Status: enum.DisputeArbitrating, Note: in.Reply, Files: keys}); err != nil {
			return "", err
		}
		if in.Decision == "contest" {
			return "dispute.reply", nil
		}
		// 部分金额先校验（不能 ≥ 可退金额；全额请选同意全额）
		var remaining int64
		if in.Decision == "agree_partial" {
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount - refunded_amount), 0)::bigint FROM dispute_items WHERE dispute_id = $1`, d.ID).Scan(&remaining); err != nil {
				return "", err
			}
			if in.RefundAmount >= remaining {
				return "", httpx.BadRequest("部分退款金额必须小于可退金额 ¥" + disputeYuan(remaining) + "，全额请选「同意全额退款」")
			}
		}
		offer := Offer{Kind: strings.TrimPrefix(in.Decision, "agree_"), AmountMicros: in.RefundAmount, At: now}
		manual := ""
		if rel, err := relatedParties(ctx, tx, d.BuyerID, d.SellerID); err != nil {
			return "", err
		} else if rel {
			manual = "买卖双方同一关联组或疑似关联，卖家同意也转人工裁决"
		}
		if manual != "" {
			offer.ManualReason = &manual
			b, _ := json.Marshal(offer)
			if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_offer = $2 WHERE id = $1`, d.ID, b); err != nil {
				return "", err
			}
			note := "同意全额退款（" + manual + "）"
			if in.Decision == "agree_partial" {
				note = "同意部分退款 ¥" + disputeYuan(in.RefundAmount) + "（" + manual + "）"
			}
			return "dispute.seller_agree_manual", s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvSellerAgreed, Actor: ActorSeller, Status: enum.DisputeArbitrating, Note: note})
		}
		if in.Decision == "agree_full" {
			status, amount, err := s.applyDecision(ctx, tx, d, "full_refund", 0)
			if err != nil {
				return "", err
			}
			offer.AmountMicros = *amount
			b, _ := json.Marshal(offer)
			if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_offer = $2 WHERE id = $1`, d.ID, b); err != nil {
				return "", err
			}
			if err := s.finish(ctx, tx, d, status, amount, "卖家同意全额退款", []string{"seller_material"}, "", now); err != nil {
				return "", err
			}
			if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvSellerAgreed, Actor: ActorSeller, Status: status,
				Note: "同意全额退款，已退 ¥" + disputeYuan(*amount) + "，争议结案"}); err != nil {
				return "", err
			}
			body := fmt.Sprintf("争议 %s：卖家同意全额退款，已退款 ¥%s（按原支付来源退回），争议结案。", d.No, disputeYuan(*amount))
			return "dispute.seller_agree_full", s.notifyBoth(ctx, tx, d, "争议已结案：卖家同意全额退款", body)
		}
		_, amount, err := s.applyDecision(ctx, tx, d, "partial_refund", in.RefundAmount)
		if err != nil {
			return "", err
		}
		dl := now.Add(time.Duration(s.setting(ctx, "dispute_offer_hours", 48)) * time.Hour)
		offer.BuyerDeadline = &dl
		b, _ := json.Marshal(offer)
		if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_offer = $2, refund_amount = $3, decision_basis = $4 WHERE id = $1`, d.ID, b, amount,
			"卖家同意部分退款，等买家表态"); err != nil {
			return "", err
		}
		if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvSellerAgreed, Actor: ActorSeller, Status: enum.DisputeArbitrating,
			Note: "同意部分退款 ¥" + disputeYuan(in.RefundAmount) + "，已先退回；买家 " +
				dl.In(clock.Shanghai).Format("2006-01-02 15:04") + " 前表态，不表态视为接受"}); err != nil {
			return "", err
		}
		oid := ids.Format(ids.Dispute, d.ID)
		_, err = notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: "卖家同意部分退款，请表态",
			Body: fmt.Sprintf("争议 %s：卖家同意退款 ¥%s，已先退回。请在 %s 前选择「接受并结案」或「不接受，请平台裁决」；不表态视为接受。", d.No,
				disputeYuan(in.RefundAmount), dl.In(clock.Shanghai).Format("2006-01-02 15:04")), Target: "/buy/disputes?id=" + oid})
		return "dispute.seller_agree_partial", err
	})
}

func (s *Service) notifyBoth(ctx context.Context, tx pgx.Tx, d *row, title, body string) error {
	oid := ids.Format(ids.Dispute, d.ID)
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: title, Body: body, Target: "/buy/disputes?id=" + oid}); err != nil {
		return err
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: d.SellerID, Kind: notify.KindDisputeSellerEnd, Title: title, Body: body, Target: "/buy/disputes?tab=received&id=" + oid})
	return err
}

type offerBody struct {
	Accept bool `json:"accept"`
}

func (s *Service) handleOffer(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	var b offerBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.RespondOffer(r.Context(), uid, id, b.Accept)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// RespondOffer 买家对卖家部分退款表态：接受 → 部分退款结案；不接受 → 留在待裁决，由运营裁决（已退的部分算进累计退款）。
func (s *Service) RespondOffer(ctx context.Context, buyerID, id int64, accept bool) (*DTO, error) {
	return s.mutate(ctx, id, AsBuyer, func(tx pgx.Tx, d *row) (string, error) {
		if d.BuyerID != buyerID {
			return "", httpx.NotFound("争议不存在")
		}
		o := parseOffer(d.SellerOffer)
		if !o.waitingBuyer() || d.Status != enum.DisputeArbitrating {
			return "", httpx.Conflict("这笔争议没有等你表态的部分退款")
		}
		now := s.Clock.Now()
		// 与 OfferDeadline 的严格过期条件一致。任务尚未运行时也不能改变表态结果。
		if now.After(*o.BuyerDeadline) {
			return "", httpx.Conflict("部分退款确认期已过，请刷新查看结案进度")
		}
		if accept {
			return "dispute.offer_accept", s.settleOffer(ctx, tx, d, o, "accept", now)
		}
		resp := "contest"
		o.BuyerResponse, o.RespondedAt = &resp, &now
		b, _ := json.Marshal(o)
		if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_offer = $2, decision_basis = NULL WHERE id = $1`, d.ID, b); err != nil {
			return "", err
		}
		return "dispute.offer_contest", s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvOfferContested, Actor: ActorBuyer, Status: enum.DisputeArbitrating,
			Note: "不接受卖家的部分退款，请平台裁决（已退的部分不收回）"})
	})
}

func (s *Service) settleOffer(ctx context.Context, tx pgx.Tx, d *row, o *Offer, resp string, now time.Time) error {
	o.BuyerResponse, o.RespondedAt = &resp, &now
	b, _ := json.Marshal(o)
	if _, err := tx.Exec(ctx, `UPDATE disputes SET seller_offer = $2 WHERE id = $1`, d.ID, b); err != nil {
		return err
	}
	how := "买家接受"
	if resp == "deemed" {
		how = "买家未在期限内表态，视为接受"
	}
	basis := fmt.Sprintf("卖家同意部分退款 ¥%s，%s", disputeYuan(o.AmountMicros), how)
	if err := s.finish(ctx, tx, d, enum.DisputePartialRefund, d.Refund, basis, []string{"seller_material"}, "", now); err != nil {
		return err
	}
	ev := newEvent{Kind: EvOfferAccepted, Actor: ActorBuyer, Status: enum.DisputePartialRefund, Note: basis + "，争议结案"}
	if resp == "deemed" {
		ev.Kind, ev.Actor = EvOfferDeemed, ActorSystem
	}
	if err := s.addEvent(ctx, tx, d.ID, ev); err != nil {
		return err
	}
	return s.notifyBoth(ctx, tx, d, "争议已结案：部分退款", fmt.Sprintf("争议 %s：%s，争议结案。", d.No, basis))
}

// OfferDeadline 是 dispute.reply_deadline 的一部分：卖家同意部分退款后买家过了期限没表态的，视为接受、部分退款结案（系统自动动作）。
func (s *Service) OfferDeadline(ctx context.Context) (int, error) {
	now := s.Clock.Now()
	rows, err := s.DB.Query(ctx, `SELECT id FROM disputes WHERE status = $1 AND seller_offer ? 'buyer_deadline' AND seller_offer->>'buyer_response' IS NULL
		AND (seller_offer->>'buyer_deadline')::timestamptz < $2 LIMIT 200`, enum.DisputeArbitrating, now)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			d, err := s.load(ctx, tx, id, true)
			if err != nil {
				return err
			}
			o := parseOffer(d.SellerOffer)
			if !o.waitingBuyer() || d.Status != enum.DisputeArbitrating || !now.After(*o.BuyerDeadline) {
				return nil
			}
			if err := s.settleOffer(ctx, tx, d, o, "deemed", now); err != nil {
				return err
			}
			_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleOfferDeemed, ObjectType: "dispute", ObjectID: ids.Format(ids.Dispute, id),
				UserID: d.BuyerID, AuditAction: "dispute.offer_deemed_accept", Before: map[string]any{"status": "arbitrating"},
				After: map[string]any{"status": "partial_refund"}, Basis: map[string]any{"offer_amount_micros": o.AmountMicros, "buyer_deadline": o.BuyerDeadline}}, now)
			return err
		})
		if err != nil {
			s.Log.Warn("dispute.offer_deadline", "dispute", ids.Format(ids.Dispute, id), "err", err)
			continue
		}
		n++
	}
	return n, nil
}
