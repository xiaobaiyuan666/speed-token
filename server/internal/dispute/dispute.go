package dispute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/verification"
	"speedtoken/server/internal/wallet"
)

// 争议。
//
//	OPEN →（初筛无证据）REJECTED | （元数据直接证明误计费）FULL_REFUND | （初筛通过）SELLER_REPLY
//	SELLER_REPLY →（卖家回应或回应期届满）ARBITRATING → REJECTED | PARTIAL_REFUND | FULL_REFUND
//	OPEN / SELLER_REPLY / ARBITRATING →（买家撤回）WITHDRAWN
//
// 发起时对应结算明细打 dispute 暂挂（与观察期届满同一把行锁）；终态解除暂挂，退款类终态经 settlement 生成冲正（reversal_reason = 争议）
// 并按原支付来源退回买家。回应期届满先进入待裁决，符合 NoReplyDefault 的按证据退款。裁决超期只升级提醒。
// 裁决后 dispute_appeal_workdays 个工作日内买卖双方各可申请一次超管复核；超管每笔只复核一次，复核只能维持或提高退款（已退的不追回）。

const (
	keyReplyHours    = "dispute_reply_hours"
	keyDecideDays    = "dispute_decide_days"
	keyRejectAlert   = "dispute_reject_alert_ppm"
	keyAppealDays    = "dispute_appeal_workdays"
	maxRequestIDs    = 50
	maxStatementSize = 2000
)

// EvidenceRefs 是裁决可勾选的证据项。
var EvidenceRefs = []string{"metering_diff", "status_latency", "verification_report", "seller_material", "buyer_material"}

// Service 是争议模块的业务实现。
type Service struct {
	*settlement.Service
	Redis *redis.Client
	// manualTriage 只供测试：系统判断照常算、照常写 auto_triage 与「系统初筛」事件，但停在待受理，
	// 用来测运营手工处理的路径（生产里这条路径只在关联方、熔断时出现，系统初筛没有开关）。
	manualTriage bool
}

// New 构造。
func New(s *settlement.Service, rdb *redis.Client) *Service { return &Service{Service: s, Redis: rdb} }

func (s *Service) setting(ctx context.Context, key string, def int64) int64 {
	v, err := s.Settings.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// AddWorkdays 返回 t（北京时间）之后第 n 个工作日的同一时刻（只跳过周六、周日；法定节假日 不处理）。
func AddWorkdays(t time.Time, n int) time.Time {
	d := t.In(clock.Shanghai)
	for n > 0 {
		d = d.AddDate(0, 0, 1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return d.UTC()
}

// ---- DTO ----

// Item 是争议包含的一个请求。
type Item struct {
	SellerTrade    *SellerTrade `json:"seller_trade,omitempty"`
	RequestID      string       `json:"request_id"`
	EntryID        *string      `json:"entry_id,omitempty"`
	ListingID      *string      `json:"listing_id"`
	ListingShort   *string      `json:"listing_short_code"`
	ModelCode      string       `json:"model_code"`
	AmountMicros   int64        `json:"amount_micros"`
	RefundedMicros int64        `json:"refunded_micros"`
	RequestTime    time.Time    `json:"request_time"`
	EndedAt        *time.Time   `json:"ended_at"`
	Active         bool         `json:"active"`
}

// Supplement 是买家的一次补充材料（POST /buy/disputes/{id}/evidence）。
type Supplement struct {
	At           time.Time `json:"at"`
	Note         string    `json:"note"`
	EvidenceKeys []string  `json:"evidence_keys"`
}

// Appeal 是一方的复核申请。
type Appeal struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// DTO 是对外的争议。
type DTO struct {
	ID                 string             `json:"id"`
	DisputeNo          string             `json:"dispute_no"`
	BuyerID            *string            `json:"buyer_id,omitempty"`
	SellerID           string             `json:"seller_id"`
	SellerName         *string            `json:"seller_name"`                 // 卖家展示名（nickname，未设置时为第一笔请求的资产名称）；卖家本人查看为 null
	BuyerName          *string            `json:"buyer_name,omitempty"`        // 只给管理端：买方企业名称 / 脱敏姓名 / 展示名
	SellerAdminName    *string            `json:"seller_admin_name,omitempty"` // 只给管理端：卖方企业名称 / 脱敏姓名 / 展示名
	Reason             enum.DisputeReason `json:"reason"`
	BuyerStatement     *string            `json:"buyer_statement"`
	BuyerEvidenceKeys  []string           `json:"buyer_evidence_keys"`
	BuyerSupplements   []Supplement       `json:"buyer_supplements"` // 买家发起后补充的材料（时间线用），按时间先后
	SellerReply        *string            `json:"seller_reply"`
	SellerEvidenceKeys []string           `json:"seller_evidence_keys"`
	SellerReplyDue     *time.Time         `json:"seller_reply_deadline"`
	DecisionReminder   *time.Time         `json:"decision_reminder_at,omitempty"` // 只给管理端，超期提醒时间，不是承诺结案时间
	PlatformEvidence   json.RawMessage    `json:"platform_evidence"`
	Status             enum.DisputeStatus `json:"status"`
	DecisionBasis      *string            `json:"decision_basis"`
	EvidenceRefs       []string           `json:"evidence_refs"`
	RefundMicros       *int64             `json:"refund_amount_micros"`
	ArbiterID          *string            `json:"arbiter_id,omitempty"`
	ArbiterName        *string            `json:"arbiter_name,omitempty"` // 只给管理端：裁决人后台账号显示名
	DecidedAt          *time.Time         `json:"decided_at"`
	BuyerAppeal        *Appeal            `json:"buyer_appeal"`
	SellerAppeal       *Appeal            `json:"seller_appeal"`
	AppealDecision     *string            `json:"appeal_decision"`
	AppealDecidedAt    *time.Time         `json:"appeal_decided_at"`
	AppealDeadline     *time.Time         `json:"appeal_deadline"`
	CanAppeal          bool               `json:"can_appeal"`
	AmountMicros       int64              `json:"amount_micros"`
	Items              []Item             `json:"items"`
	EscalatedAt        *time.Time         `json:"escalated_at"`
	WithdrawnAt        *time.Time         `json:"withdrawn_at"`
	CreatedAt          time.Time          `json:"created_at"`
	UpdatedAt          time.Time          `json:"updated_at"`
	AutoRule           *string            `json:"auto_rule"`                  // 系统自动结案的规则（dispute.auto_refund / dispute.auto_reject）；人工或卖家同意为 null
	AutoDecided        bool               `json:"auto_decided"`               // 「系统自动」标签
	AutoTriage         json.RawMessage    `json:"auto_triage,omitempty"`      // 只给管理端：系统初筛判断（抽屉顶部「系统判断」）
	SellerOffer        *Offer             `json:"seller_offer"`               // 卖家同意退款
	ResubmitOf         *string            `json:"resubmit_of"`                // 自动驳回后补证据重提的原争议
	CanResubmit        bool               `json:"can_resubmit"`               // 买家：被系统自动驳回、7 天内可补证据重提一次
	ResubmitDue        *time.Time         `json:"resubmit_deadline"`          // 重提期限
	SellerComp         *int64             `json:"seller_compensation_micros"` // 自动退款被复核推翻、平台赔付卖家的金额
	EvidenceCard       *EvidenceCard      `json:"evidence_card,omitempty"`    // 只给管理端单条详情：裁决证据卡
	// 双方材料（文件名、大小、预览地址，双方互相可见）与时间线事件（events.go）
	BuyerMaterials  []Material `json:"buyer_materials"`
	SellerMaterials []Material `json:"seller_materials"`
	Events          []Event    `json:"events"`
}

type row struct {
	ID, BuyerID, SellerID     int64
	No                        string
	Reason, Status            int16
	BuyerStatement            *string
	BuyerKeys, SellerKeys     []string
	SellerReply               *string
	Deadline                  *time.Time
	Evidence                  []byte
	Basis                     *string
	Refund                    *int64
	Arbiter                   *int64
	DecidedAt                 *time.Time
	BuyerAppeal, SellerAppeal []byte
	AppealDecision            *string
	AppealArbiter             *int64
	AppealAt                  *time.Time
	Refs                      []string
	Escalated, Withdrawn      *time.Time
	CreatedAt, UpdatedAt      time.Time
	Supplements               []byte
	AutoTriage                []byte
	AutoRule                  *string
	SellerOffer               []byte
	ResubmitOf                *int64
	SellerComp                *int64
}

const cols = `id, buyer_id, seller_id, dispute_no, reason, status, buyer_statement, buyer_evidence_keys, seller_evidence_keys, seller_reply,
	seller_reply_deadline, platform_evidence, decision_basis, refund_amount, arbiter_id, decided_at, buyer_appeal, seller_appeal, appeal_decision,
	appeal_arbiter_id, appeal_decided_at, evidence_refs, escalated_at, buyer_withdrawn_at, created_at, updated_at, buyer_supplements,
	auto_triage, auto_rule, seller_offer, resubmit_of, seller_comp_amount`

func scanRow(r pgx.Row) (*row, error) {
	var d row
	err := r.Scan(&d.ID, &d.BuyerID, &d.SellerID, &d.No, &d.Reason, &d.Status, &d.BuyerStatement, &d.BuyerKeys, &d.SellerKeys, &d.SellerReply,
		&d.Deadline, &d.Evidence, &d.Basis, &d.Refund, &d.Arbiter, &d.DecidedAt, &d.BuyerAppeal, &d.SellerAppeal, &d.AppealDecision,
		&d.AppealArbiter, &d.AppealAt, &d.Refs, &d.Escalated, &d.Withdrawn, &d.CreatedAt, &d.UpdatedAt, &d.Supplements,
		&d.AutoTriage, &d.AutoRule, &d.SellerOffer, &d.ResubmitOf, &d.SellerComp)
	return &d, err
}

func (s *Service) load(ctx context.Context, q db.Querier, id int64, lock bool) (*row, error) {
	sql := `SELECT ` + cols + ` FROM disputes WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	d, err := scanRow(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("争议不存在")
	}
	return d, err
}

// Viewer 是查看者的身份，决定返回哪些字段。
type Viewer int

const (
	AsBuyer Viewer = iota + 1
	AsSeller
	AsAdmin
)

func terminal(st int16) bool {
	return st == enum.DisputeRejected || st == enum.DisputePartialRefund || st == enum.DisputeFullRefund || st == enum.DisputeWithdrawn
}

func decided(st int16) bool {
	return st == enum.DisputeRejected || st == enum.DisputePartialRefund || st == enum.DisputeFullRefund
}

func (s *Service) dto(ctx context.Context, q db.Querier, d *row, v Viewer) (*DTO, error) {
	out := &DTO{ID: ids.Format(ids.Dispute, d.ID), DisputeNo: d.No, SellerID: ids.Format(ids.User, d.SellerID), Reason: enum.DisputeReason(d.Reason),
		BuyerStatement: d.BuyerStatement, BuyerEvidenceKeys: nonNil(d.BuyerKeys), SellerReply: d.SellerReply, SellerEvidenceKeys: nonNil(d.SellerKeys),
		SellerReplyDue: d.Deadline, PlatformEvidence: d.Evidence, Status: enum.DisputeStatus(d.Status), DecisionBasis: d.Basis,
		EvidenceRefs: nonNil(d.Refs), RefundMicros: d.Refund, DecidedAt: d.DecidedAt, AppealDecision: d.AppealDecision, AppealDecidedAt: d.AppealAt,
		EscalatedAt: d.Escalated, WithdrawnAt: d.Withdrawn, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
		AutoRule: d.AutoRule, AutoDecided: d.AutoRule != nil, SellerOffer: parseOffer(d.SellerOffer), SellerComp: d.SellerComp}
	if d.ResubmitOf != nil {
		x := ids.Format(ids.Dispute, *d.ResubmitOf)
		out.ResubmitOf = &x
	}
	if v == AsAdmin {
		if len(d.AutoTriage) > 0 {
			out.AutoTriage = d.AutoTriage
		}
		// 与 ReplyDeadline 同口径，从提交时间起算。卖家部分退款等买家表态时无需平台裁决。
		if d.Status == enum.DisputeOpen || (d.Status == enum.DisputeArbitrating && !out.SellerOffer.waitingBuyer()) {
			at := AddWorkdays(d.CreatedAt, int(s.setting(ctx, keyDecideDays, 5)))
			out.DecisionReminder = &at
		}
	}
	if len(out.PlatformEvidence) == 0 {
		out.PlatformEvidence = json.RawMessage(`{}`)
	}
	if v != AsSeller {
		b := ids.Format(ids.User, d.BuyerID)
		out.BuyerID = &b
	}
	if v == AsAdmin && d.Arbiter != nil {
		a := ids.Format(ids.Staff, *d.Arbiter)
		out.ArbiterID = &a
		if err := q.QueryRow(ctx, `SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = $1`, *d.Arbiter).
			Scan(&out.ArbiterName); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
	}
	if v != AsSeller {
		if err := q.QueryRow(ctx, `SELECT COALESCE(NULLIF(u.nickname, ''), (SELECT a.name FROM dispute_items i JOIN usage_records ur ON ur.id = i.usage_record_id
			JOIN assets a ON a.id = ur.asset_id WHERE i.dispute_id = $2 ORDER BY i.id LIMIT 1)) FROM users u WHERE u.id = $1`, d.SellerID, d.ID).
			Scan(&out.SellerName); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
	}
	if v == AsAdmin {
		if err := q.QueryRow(ctx, `SELECT `+market.AdminSellerNameSQL("$1::bigint")+`, `+market.AdminSellerNameSQL("$2::bigint"), d.BuyerID, d.SellerID).
			Scan(&out.BuyerName, &out.SellerAdminName); err != nil {
			return nil, err
		}
	}
	out.BuyerAppeal, out.SellerAppeal = parseAppeal(d.BuyerAppeal), parseAppeal(d.SellerAppeal)
	out.BuyerSupplements = parseSupplements(d.Supplements)
	if decided(d.Status) && d.DecidedAt != nil {
		dl := s.appealDeadline(ctx, d, v)
		out.AppealDeadline = &dl
		mine := out.BuyerAppeal
		if v == AsSeller {
			mine = out.SellerAppeal
		}
		out.CanAppeal = v != AsAdmin && mine == nil && d.AppealAt == nil && s.Clock.Now().Before(dl)
	}
	if v == AsBuyer {
		if err := s.fillResubmit(ctx, q, d, out); err != nil {
			return nil, err
		}
	}
	var err error
	if out.BuyerMaterials, out.SellerMaterials, err = s.materials(ctx, q, d, v); err != nil {
		return nil, err
	}
	if out.Events, err = s.events(ctx, q, d.ID, v); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT COALESCE(NULLIF(ur.base_request_id,''), ur.litellm_call_id), i.entry_id, ur.listing_id, ur.model_code, i.amount, i.refunded_amount, ur.request_time,
		ur.ended_at, i.active, (SELECT l.short_code FROM listings l WHERE l.id = ur.listing_id) FROM dispute_items i JOIN usage_records ur ON ur.id = i.usage_record_id WHERE i.dispute_id = $1 ORDER BY i.id`, d.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out.Items = []Item{}
	for rows.Next() {
		var it Item
		var entry, listing *int64
		if err := rows.Scan(&it.RequestID, &entry, &listing, &it.ModelCode, &it.AmountMicros, &it.RefundedMicros, &it.RequestTime, &it.EndedAt,
			&it.Active, &it.ListingShort); err != nil {
			return nil, err
		}
		if entry != nil && v == AsAdmin {
			e := ids.Format(ids.SettlementEntry, *entry)
			it.EntryID = &e
		}
		if listing != nil {
			l := ids.Format(ids.Listing, *listing)
			it.ListingID = &l
		}
		out.AmountMicros += it.AmountMicros
		out.Items = append(out.Items, it)
	}
	return out, rows.Err()
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func parseSupplements(b []byte) []Supplement {
	out := []Supplement{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	for i := range out {
		out[i].At = out[i].At.UTC()
		if out[i].EvidenceKeys == nil {
			out[i].EvidenceKeys = []string{}
		}
	}
	return out
}

func parseAppeal(b []byte) *Appeal {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var a Appeal
	if json.Unmarshal(b, &a) != nil {
		return nil
	}
	return &a
}

// ---- 发起 ----

// CreateInput 是买家发起争议。
type CreateInput struct {
	RequestIDs   []string
	Reason       int16
	Statement    string
	EvidenceKeys []string
	// ResubmitOf：被系统自动驳回后 7 天内补证据重提，填原争议；不受原 7 天发起窗口限制，每笔只能重提一次
	ResubmitOf int64
}

func (s *Service) checkFiles(ctx context.Context, q db.Querier, ownerID int64, keys []string) error {
	if len(keys) > 20 {
		return httpx.BadRequest("证据文件最多 20 个")
	}
	for _, k := range keys {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE key = $1 AND owner_type = $2 AND owner_id = $3)`, k, enum.FileOwnerUser,
			ownerID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return httpx.BadRequest("证据文件不存在：" + k)
		}
	}
	return nil
}

// Create 买家按请求 ID 发起争议（11.1）：请求必须属于本人、已计费、在 dispute_window_days 内结束、属于同一卖家、已入账且未全额冲正。
func (s *Service) Create(ctx context.Context, buyerID int64, in CreateInput) (*DTO, error) {
	if len(in.RequestIDs) == 0 || len(in.RequestIDs) > maxRequestIDs {
		return nil, httpx.BadRequest(fmt.Sprintf("request_ids 需要 1–%d 个", maxRequestIDs))
	}
	if !enum.DisputeReason(in.Reason).Valid() {
		return nil, httpx.BadRequest("reason 取 " + strings.Join(enum.DisputeReasonCodes(), "、"))
	}
	in.Statement = strings.TrimSpace(in.Statement)
	if len([]rune(in.Statement)) > maxStatementSize {
		return nil, httpx.BadRequest("说明不超过 2000 字")
	}
	seen := map[string]bool{}
	for _, r := range in.RequestIDs {
		if strings.TrimSpace(r) == "" {
			return nil, httpx.BadRequest("请求号不能为空")
		}
		if seen[r] {
			return nil, httpx.BadRequest("request_ids 重复")
		}
		seen[r] = true
	}
	now := s.Clock.Now()
	window := time.Duration(s.setting(ctx, settings.DisputeWindowDays, 7)) * 24 * time.Hour
	var out *DTO
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.checkFiles(ctx, tx, buyerID, in.EvidenceKeys); err != nil {
			return err
		}
		resubmit, err := s.resubmitRequests(ctx, tx, buyerID, in)
		if err != nil {
			return err
		}
		// 滥用控制：30 天内裁决 ≥ 10 笔且驳回率超过阈值的，必须先上传证据
		var decidedN, rejectedN int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN (4, 5, 6)), count(*) FILTER (WHERE status = 4)
			FROM disputes WHERE buyer_id = $1 AND decided_at > $2`, buyerID, now.AddDate(0, 0, -30)).Scan(&decidedN, &rejectedN); err != nil {
			return err
		}
		if decidedN >= 10 && rejectedN*1_000_000/decidedN > s.setting(ctx, keyRejectAlert, 800_000) && len(in.EvidenceKeys) == 0 {
			return httpx.BadRequest("近 30 天争议驳回率较高，请先上传请求与响应样本作为证据")
		}
		type usage struct {
			id, user  int64
			seller    *int64
			cost      int64
			billing   int16
			ended     *time.Time
			evidence  map[string]any
			entryID   int64
			requestID string
		}
		var items []usage
		var sellerID int64
		matched := make(map[int64]bool)
		for _, rid := range in.RequestIDs {
			var u usage
			var inT, outT, cr, cw int64
			var usrc, mstate, status, ohBearer *int16
			var upIn, upOut, mIn, mOut *int64
			var ohTokens int64
			var dur, ttft *int32
			var stream, disc bool
			var errorCode string
			err := tx.QueryRow(ctx, `SELECT id, user_id, seller_id, buyer_cost, billing_state, ended_at, in_tokens, out_tokens, cache_read_tokens,
				cache_write_tokens, usage_source, upstream_in_tokens, upstream_out_tokens, meter_in, meter_out, meter_state, status_code,
				duration_ms, ttft_ms, is_stream, client_disconnected, coalesce(error_code,''), overhead_tokens, overhead_bearer, COALESCE(NULLIF(base_request_id,''), litellm_call_id)
				FROM usage_records WHERE user_id = $2 AND (base_request_id = $1 OR litellm_call_id = $1) AND billing_state <> $3
				ORDER BY (billing_state = $4) DESC, request_time DESC, id DESC LIMIT 1`, rid, buyerID, enum.BillingPlatformPaid, enum.BillingCharged).
				Scan(&u.id, &u.user, &u.seller, &u.cost, &u.billing, &u.ended, &inT, &outT, &cr, &cw, &usrc, &upIn, &upOut, &mIn, &mOut, &mstate,
					&status, &dur, &ttft, &stream, &disc, &errorCode, &ohTokens, &ohBearer, &u.requestID)
			if db.IsNoRows(err) || (err == nil && u.user != buyerID) {
				return httpx.NotFound("请求不存在：" + rid)
			}
			if err != nil {
				return err
			}
			if u.billing != enum.BillingCharged || u.cost <= 0 {
				return httpx.Conflict("未计费的请求不需要发起争议：" + rid)
			}
			if u.seller == nil || *u.seller == buyerID {
				return httpx.Conflict("该请求不能发起争议：" + rid)
			}
			if u.ended == nil || u.ended.After(now) || (!now.Before(u.ended.Add(window)) && !resubmit[rid]) {
				return httpx.Conflict("超过争议期限：" + rid)
			}
			if sellerID == 0 {
				sellerID = *u.seller
			} else if sellerID != *u.seller {
				return httpx.BadRequest("一笔争议里的请求必须属于同一卖家，请拆成多笔提交")
			}
			err = tx.QueryRow(ctx, `SELECT id FROM settlement_entries WHERE usage_record_id = $1 AND type = 1 AND status <> 4`, u.id).Scan(&u.entryID)
			if db.IsNoRows(err) {
				return httpx.Conflict("该请求尚未入账或已全额冲正：" + rid)
			}
			if err != nil {
				return err
			}
			// 原请求号和重试号可能指向同一笔已计费记录。
			if matched[u.id] {
				return httpx.BadRequest("request_ids 重复")
			}
			matched[u.id] = true
			u.evidence = map[string]any{"request_id": u.requestID, "in_tokens": inT, "out_tokens": outT, "cache_read_tokens": cr, "cache_write_tokens": cw,
				"upstream_in_tokens": upIn, "upstream_out_tokens": upOut, "meter_in": mIn, "meter_out": mOut, "status_code": status,
				"duration_ms": dur, "ttft_ms": ttft, "is_stream": stream, "client_disconnected": disc, "buyer_cost_micros": u.cost}
			if signal, _ := (usageMeta{status: status, stream: stream, clientDisconnected: disc, errorCode: errorCode}).deliverySignal(); signal != "" {
				u.evidence["delivery_signal"] = signal
			}
			if usrc != nil {
				u.evidence["usage_source"] = enum.UsageSource(*usrc).Code()
			}
			if mstate != nil {
				u.evidence["meter_state"] = enum.MeterState(*mstate).Code()
			}
			// 附加提示词：seller 已从输入里扣除、buyer 含在输入里
			u.evidence["overhead_tokens"], u.evidence["overhead_bearer"] = ohTokens, nil
			if ohBearer != nil && *ohBearer != 0 {
				u.evidence["overhead_bearer"] = enum.OverheadBearer(*ohBearer).Code()
			}
			items = append(items, u)
		}
		var evs []map[string]any
		for _, u := range items {
			evs = append(evs, u.evidence)
		}
		ev, _ := json.Marshal(map[string]any{"items": evs, "collected_at": now})
		id := ids.New()
		var statement any
		if in.Statement != "" {
			statement = in.Statement
		}
		keys := in.EvidenceKeys
		if keys == nil {
			keys = []string{}
		}
		var resubmitOf any
		if in.ResubmitOf != 0 {
			resubmitOf = in.ResubmitOf
		}
		if _, err := tx.Exec(ctx, `INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, buyer_statement, buyer_evidence_keys,
			platform_evidence, status, created_at, resubmit_of) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, id, ids.NewNo("DS"), buyerID, sellerID, in.Reason,
			statement, keys, ev, enum.DisputeOpen, now, resubmitOf); err != nil {
			if db.IsUniqueViolation(err, "disputes_resubmit_uq") {
				return httpx.Conflict("这笔被系统自动驳回的争议已经重提过一次")
			}
			return err
		}
		for _, u := range items {
			_, err := tx.Exec(ctx, `INSERT INTO dispute_items (id, dispute_id, usage_record_id, entry_id, amount) VALUES ($1, $2, $3, $4, $5)`,
				ids.New(), id, u.id, u.entryID, u.cost)
			if db.IsUniqueViolation(err, "") {
				return httpx.Conflict("已有进行中的争议包含该请求：" + u.requestID)
			}
			if err != nil {
				return err
			}
			if _, err := s.AddHold(ctx, tx, u.entryID, enum.HoldDispute); err != nil {
				return err
			}
		}
		created := newEvent{Kind: EvCreated, Actor: ActorBuyer, Status: enum.DisputeOpen, Files: keys}
		if in.ResubmitOf != 0 {
			created.Note = "对被系统自动驳回的争议补证据重提"
		}
		if err := s.addEvent(ctx, tx, id, created); err != nil { // 时间线
			return err
		}
		after := map[string]any{"requests": len(items), "reason": enum.DisputeReason(in.Reason).Code()}
		if in.ResubmitOf != 0 {
			after["resubmit_of"] = ids.Format(ids.Dispute, in.ResubmitOf)
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "dispute.create", ObjectType: "dispute", ObjectID: ids.Format(ids.Dispute, id),
			After: after}); err != nil {
			return err
		}
		// 提交后立即跑系统初筛（自动退款 / 自动驳回 / 自动转卖家，或留给运营），在同一事务里
		res, err := s.autoTriage(ctx, tx, id, now, false)
		if err != nil {
			return err
		}
		if res == triageManual || res == triageForward || res == triageArbitrate {
			body := "你的争议已提交，平台将先做初筛。"
			if res == triageForward {
				body = "你的争议已提交，系统初筛后已转给卖家回应（48 小时），之后由平台裁决。"
			}
			if res == triageArbitrate {
				body = "你的争议已提交，系统初筛后已转平台裁决。"
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: buyerID, Kind: notify.KindDisputeAccepted, Title: "争议已受理",
				Body: body, Target: "/buy/disputes"}); err != nil {
				return err
			}
		}
		d, err := s.load(ctx, tx, id, false)
		if err != nil {
			return err
		}
		out, err = s.dto(ctx, tx, d, AsBuyer)
		return err
	})
	return out, err
}

// ---- 买家撤回、卖家回应、复核申请 ----

// Withdraw 买家撤回：未终结的争议 → WITHDRAWN，解除暂挂。
func (s *Service) Withdraw(ctx context.Context, buyerID, id int64) (*DTO, error) {
	return s.mutate(ctx, id, AsBuyer, func(tx pgx.Tx, d *row) (string, error) {
		if d.BuyerID != buyerID {
			return "", httpx.NotFound("争议不存在")
		}
		if terminal(d.Status) {
			return "", httpx.Conflict("争议已结束，不能撤回")
		}
		if o := parseOffer(d.SellerOffer); d.Status == enum.DisputeArbitrating && o.waitingBuyer() && s.Clock.Now().After(*o.BuyerDeadline) {
			return "", httpx.Conflict("部分退款确认期已过，请刷新查看结案进度")
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, buyer_withdrawn_at = $3 WHERE id = $1`, d.ID, enum.DisputeWithdrawn, s.Clock.Now()); err != nil {
			return "", err
		}
		if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvWithdrawn, Actor: ActorBuyer, Status: enum.DisputeWithdrawn}); err != nil {
			return "", err
		}
		return "dispute.withdraw", s.closeItems(ctx, tx, d.ID)
	})
}

// Reply 卖家回应一次（SELLER_REPLY → ARBITRATING），不同意退款。同意退款见 ReplyWith。
func (s *Service) Reply(ctx context.Context, sellerID, id int64, reply string, keys []string) (*DTO, error) {
	return s.ReplyWith(ctx, sellerID, id, ReplyInput{Reply: reply, EvidenceKeys: keys})
}

// MaxSupplements 是每笔争议买家补充材料的次数上限（买家待办同口径）。
const MaxSupplements = 5

const maxSupplements = MaxSupplements

// AddBuyerEvidence 买家在裁决前补充材料（「补充材料」）：说明与文件至少一项；文件并入 buyer_evidence_keys（去重，合计不超过 20 个），
// 每次补充追加一条记录（时间线用），状态不变。已裁决、已撤回的争议不能补充。
func (s *Service) AddBuyerEvidence(ctx context.Context, buyerID, id int64, note string, keys []string) (*DTO, error) {
	note = strings.TrimSpace(note)
	if note == "" && len(keys) == 0 {
		return nil, httpx.BadRequest("请填写补充说明或上传文件")
	}
	if len([]rune(note)) > maxStatementSize {
		return nil, httpx.BadRequest("补充说明不超过 2000 字")
	}
	return s.mutate(ctx, id, AsBuyer, func(tx pgx.Tx, d *row) (string, error) {
		if d.BuyerID != buyerID {
			return "", httpx.NotFound("争议不存在")
		}
		if terminal(d.Status) {
			return "", httpx.Conflict("争议已结束，不能再补充材料")
		}
		prev := parseSupplements(d.Supplements)
		if len(prev) >= maxSupplements {
			return "", httpx.Conflict("补充材料最多 5 次")
		}
		merged := append([]string{}, d.BuyerKeys...)
		seen := map[string]bool{}
		for _, k := range merged {
			seen[k] = true
		}
		var added []string
		for _, k := range keys {
			k = strings.TrimSpace(k)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			added = append(added, k)
		}
		merged = append(merged, added...)
		if err := s.checkFiles(ctx, tx, buyerID, merged); err != nil {
			return "", err
		}
		if added == nil {
			added = []string{}
		}
		if note == "" && len(added) == 0 {
			return "", httpx.BadRequest("这些文件已经提交过了")
		}
		prev = append(prev, Supplement{At: s.Clock.Now().UTC(), Note: note, EvidenceKeys: added})
		b, _ := json.Marshal(prev)
		if _, err := tx.Exec(ctx, `UPDATE disputes SET buyer_evidence_keys = $2, buyer_supplements = $3, updated_at = now() WHERE id = $1`, d.ID, merged, b); err != nil {
			return "", err
		}
		return "dispute.buyer_evidence", s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvBuyerSupplement, Actor: ActorBuyer, Note: note, Files: added})
	})
}

// RequestAppeal 买方或卖方申请超管复核：裁决后若干工作日内、每方一次、必填理由。
func (s *Service) RequestAppeal(ctx context.Context, userID, id int64, v Viewer, reason string) (*DTO, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("申请复核必须填写理由")
	}
	return s.mutate(ctx, id, v, func(tx pgx.Tx, d *row) (string, error) {
		col, existing := "buyer_appeal", d.BuyerAppeal
		if v == AsBuyer && d.BuyerID != userID || v == AsSeller && d.SellerID != userID {
			return "", httpx.NotFound("争议不存在")
		}
		if v == AsSeller {
			col, existing = "seller_appeal", d.SellerAppeal
		}
		if !decided(d.Status) || d.DecidedAt == nil {
			return "", httpx.Conflict("裁决后才能申请复核")
		}
		if d.AppealAt != nil {
			return "", httpx.Conflict("该争议已经超管复核，不再受理")
		}
		if parseAppeal(existing) != nil {
			return "", httpx.Conflict("每方只能申请一次复核")
		}
		if s.Clock.Now().After(s.appealDeadline(ctx, d, v)) {
			return "", httpx.Conflict("已超过申请复核的期限")
		}
		b, _ := json.Marshal(Appeal{Reason: reason, At: s.Clock.Now()})
		if _, err := tx.Exec(ctx, `UPDATE disputes SET `+col+` = $2 WHERE id = $1`, d.ID, b); err != nil {
			return "", err
		}
		return "dispute.appeal", s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvAppealRequested, Actor: actorOf(v), Note: reason})
	})
}

// mutate 锁争议、执行 fn、写审计、返回最新 DTO。
func (s *Service) mutate(ctx context.Context, id int64, v Viewer, fn func(tx pgx.Tx, d *row) (string, error)) (*DTO, error) {
	var out *DTO
	var buyer int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		d, err := s.load(ctx, tx, id, true)
		if err != nil {
			return err
		}
		buyer = d.BuyerID
		before := enum.DisputeStatus(d.Status).Code()
		action, err := fn(tx, d)
		if err != nil {
			return err
		}
		nd, err := s.load(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if action != "" {
			if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "dispute", ObjectID: ids.Format(ids.Dispute, id),
				Before: map[string]any{"status": before}, After: map[string]any{"status": enum.DisputeStatus(nd.Status).Code(),
					"refund_amount_micros": nd.Refund}}); err != nil {
				return err
			}
		}
		out, err = s.dto(ctx, tx, nd, v)
		return err
	})
	if err == nil && out != nil && out.RefundMicros != nil && *out.RefundMicros > 0 {
		wallet.NotifyChanged(ctx, s.Redis, buyer)
	}
	return out, err
}

// closeItems 争议结束：明细项置非活跃并解除 dispute 暂挂。
func (s *Service) closeItems(ctx context.Context, tx pgx.Tx, disputeID int64) error {
	rows, err := tx.Query(ctx, `SELECT entry_id FROM dispute_items WHERE dispute_id = $1 AND active AND entry_id IS NOT NULL`, disputeID)
	if err != nil {
		return err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	if _, err := tx.Exec(ctx, `UPDATE dispute_items SET active = false WHERE dispute_id = $1`, disputeID); err != nil {
		return err
	}
	for _, id := range list {
		if _, err := s.ReleaseHold(ctx, tx, id, enum.HoldDispute); err != nil {
			return err
		}
	}
	return nil
}

// ---- 裁决 ----

// DecideInput 是运营裁决。
type DecideInput struct {
	Decision     string // forward（初筛通过、通知卖家）| reject | partial_refund | full_refund
	Basis        string
	EvidenceRefs []string
	RefundAmount int64 // partial_refund 必填
}

func validRefs(refs []string) error {
	ok := map[string]bool{}
	for _, r := range EvidenceRefs {
		ok[r] = true
	}
	for _, r := range refs {
		if !ok[r] {
			return httpx.BadRequest("evidence_refs 取 " + strings.Join(EvidenceRefs, "、"))
		}
	}
	return nil
}

// Decide 运营初筛与裁决（11.2）。裁决必填依据；退款类必须勾选至少一项证据（没有证据只能驳回）。
func (s *Service) Decide(ctx context.Context, staffID, id int64, in DecideInput) (*DTO, error) {
	in.Basis = strings.TrimSpace(in.Basis)
	if in.Basis == "" {
		return nil, httpx.BadRequest("必须填写裁决依据")
	}
	if err := validRefs(in.EvidenceRefs); err != nil {
		return nil, err
	}
	refund := in.Decision == "partial_refund" || in.Decision == "full_refund"
	if refund && len(in.EvidenceRefs) == 0 {
		return nil, httpx.BadRequest("退款裁决必须勾选至少一项证据；没有证据只能驳回")
	}
	return s.mutate(ctx, id, AsAdmin, func(tx pgx.Tx, d *row) (string, error) {
		now := s.Clock.Now()
		if o := parseOffer(d.SellerOffer); o.waitingBuyer() {
			return "", httpx.Conflict("卖家已同意部分退款，正在等买家表态（" + o.BuyerDeadline.In(clock.Shanghai).Format("01-02 15:04") + " 前），买家不接受后再裁决")
		}
		switch {
		case d.Status == enum.DisputeOpen && in.Decision == "forward":
			dl := now.Add(time.Duration(s.setting(ctx, keyReplyHours, 48)) * time.Hour)
			if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, seller_reply_deadline = $3, decision_basis = NULL WHERE id = $1`,
				d.ID, enum.DisputeSellerReply, dl); err != nil {
				return "", err
			}
			if err := s.addEvent(ctx, tx, d.ID, forwardEvent(ActorStaff, staffID, dl)); err != nil {
				return "", err
			}
			if d.Reason == enum.DisputeAdulterated {
				if err := s.startFingerprint(ctx, tx, d, staffID); err != nil {
					return "", err
				}
			}
			var tr *Triage
			if len(d.AutoTriage) > 0 {
				tr = &Triage{}
				if json.Unmarshal(d.AutoTriage, tr) != nil {
					tr = nil
				}
			}
			return "dispute.forward", s.notifyToReply(ctx, tx, d, dl, tr)
		case d.Status == enum.DisputeOpen && (in.Decision == "reject" || in.Decision == "full_refund"):
		case d.Status == enum.DisputeArbitrating && (in.Decision == "reject" || in.Decision == "partial_refund" || in.Decision == "full_refund"):
		default:
			return "", httpx.Conflict("当前状态不能做这个裁决")
		}
		status, amount, err := s.applyDecision(ctx, tx, d, in.Decision, in.RefundAmount)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, decision_basis = $3, evidence_refs = $4, refund_amount = $5, arbiter_id = $6,
			decided_at = $7 WHERE id = $1`, d.ID, status, in.Basis, nonNil(in.EvidenceRefs), amount, staffID, now); err != nil {
			return "", err
		}
		if err := s.closeItems(ctx, tx, d.ID); err != nil {
			return "", err
		}
		if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvDecided, Actor: ActorStaff, ActorID: staffID, Status: status, Note: in.Basis}); err != nil {
			return "", err
		}
		body := fmt.Sprintf("争议 %s 已裁决：%s。依据：%s", d.No, decisionLabel(status), in.Basis)
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: d.BuyerID, Kind: notify.KindDisputeBuyerEnd, Title: "争议裁决结果", Body: body,
			Target: "/buy/disputes"}); err != nil {
			return "", err
		}
		if d.Status != enum.DisputeOpen || status != enum.DisputeRejected { // 初筛直接驳回不打扰卖家
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: d.SellerID, Kind: notify.KindDisputeSellerEnd, Title: "争议裁决结果", Body: body,
				Target: "/buy/disputes?tab=received"}); err != nil {
				return "", err
			}
		}
		return "dispute.decide", nil
	})
}

func decisionLabel(st int16) string {
	switch st {
	case enum.DisputeRejected:
		return "驳回"
	case enum.DisputePartialRefund:
		return "部分退款"
	case enum.DisputeFullRefund:
		return "全额退款"
	}
	return enum.DisputeStatus(st).Code()
}

type itemRef struct {
	id, entry, remaining, refunded int64
}

// applyDecision 执行退款：full 冲正各项剩余全部；partial 按各项剩余可冲正额按比例分配 amount（尾差给剩余最多的项）。
// 返回终态与本次实际退款（累计到 disputes.refund_amount）。
func (s *Service) applyDecision(ctx context.Context, tx pgx.Tx, d *row, decision string, amount int64) (int16, *int64, error) {
	if decision == "reject" {
		var zero int64
		if d.Refund != nil {
			zero = *d.Refund
		}
		return enum.DisputeRejected, &zero, nil
	}
	return s.applyRefund(ctx, tx, d, decision, amount, nil)
}

// 人工议定部分退款沿用按剩余金额分摊。依据初筛自动退款时只冲正已证明项，
// 每一项都受原始证明金额和当前剩余可冲正额双重限制。
func (s *Service) applyRefund(ctx context.Context, tx pgx.Tx, d *row, decision string, amount int64, targets map[int64]int64) (int16, *int64, error) {
	rows, err := tx.Query(ctx, `SELECT id, entry_id, refunded_amount FROM dispute_items WHERE dispute_id = $1 AND entry_id IS NOT NULL ORDER BY id`, d.ID)
	if err != nil {
		return 0, nil, err
	}
	var items []itemRef
	for rows.Next() {
		var it itemRef
		if err := rows.Scan(&it.id, &it.entry, &it.refunded); err != nil {
			rows.Close()
			return 0, nil, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	var total int64
	for i := range items {
		if items[i].remaining, err = settlement.RemainingReversible(ctx, tx, items[i].entry); err != nil {
			return 0, nil, err
		}
		total += items[i].remaining
	}
	alloc := make([]int64, len(items))
	status := enum.DisputeFullRefund
	if targets != nil {
		var planned int64
		found := 0
		for i, it := range items {
			if cap, ok := targets[it.id]; ok {
				found++
				alloc[i] = min(it.remaining, cap)
				planned += alloc[i]
			}
		}
		if found != len(targets) || planned <= 0 || planned > amount {
			return 0, nil, fmt.Errorf("自动退款明细与证明金额不符")
		}
		if planned < total {
			status = enum.DisputePartialRefund
		}
	} else if decision == "full_refund" {
		for i := range items {
			alloc[i] = items[i].remaining
		}
	} else {
		status = enum.DisputePartialRefund
		if amount <= 0 {
			return 0, nil, httpx.BadRequest("部分退款必须填写 refund_amount_micros")
		}
		if amount >= total {
			return 0, nil, httpx.BadRequest("部分退款金额必须小于可退金额，全额退款请选 full_refund")
		}
		alloc = Allocate(amount, remainingOf(items))
	}
	var sum int64
	for i, it := range items {
		if alloc[i] <= 0 {
			continue
		}
		amt := alloc[i]
		if amt == it.remaining {
			amt = 0 // 剩余全部：全额冲正，服务费按剩余精确退
		}
		rev, err := s.CreateReversal(ctx, tx, settlement.ReversalInput{EntryID: it.entry, Amount: amt, Reason: enum.ReverseDispute,
			RefundBuyer: true, Remark: "争议退款 " + d.No})
		if targets == nil && errors.Is(err, settlement.ErrAlreadyReversed) {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE dispute_items SET refunded_amount = refunded_amount + $2, reversed_income = reversed_income + $3 WHERE id = $1`, it.id, rev.Gross, rev.Income); err != nil {
			return 0, nil, err
		}
		sum += rev.Gross
	}
	if d.Refund != nil {
		sum += *d.Refund
	}
	return status, &sum, nil
}

func remainingOf(items []itemRef) []int64 {
	out := make([]int64, len(items))
	for i, it := range items {
		out[i] = it.remaining
	}
	return out
}

// Allocate 把 amount 按 caps 的比例分配（向下取整，尾差按剩余空间从大到小补齐），每项不超过 cap。
func Allocate(amount int64, caps []int64) []int64 {
	out := make([]int64, len(caps))
	var total int64
	for _, c := range caps {
		total += c
	}
	if total <= 0 || amount <= 0 {
		return out
	}
	amount = min(amount, total)
	var sum int64
	for i, c := range caps {
		out[i] = mulDiv(c, amount, total)
		sum += out[i]
	}
	idx := make([]int, len(caps))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return caps[idx[a]]-out[idx[a]] > caps[idx[b]]-out[idx[b]] })
	for sum < amount {
		moved := false
		for _, i := range idx {
			if sum == amount {
				break
			}
			if out[i] < caps[i] {
				out[i]++
				sum++
				moved = true
			}
		}
		if !moved {
			break
		}
	}
	return out
}

// AppealDecideInput 是超管复核。
type AppealDecideInput struct {
	Conclusion   string
	Decision     string // maintain | partial_refund | full_refund
	RefundAmount int64  // partial_refund：本次追加退款
	EvidenceRefs []string
}

// AppealDecide 超管处理复核申请（每笔只复核一次）：维持原裁决，或改为退款 / 提高退款。已退款的不追回，所以不能改低。
func (s *Service) AppealDecide(ctx context.Context, staffID, id int64, in AppealDecideInput) (*DTO, error) {
	in.Conclusion = strings.TrimSpace(in.Conclusion)
	if in.Conclusion == "" {
		return nil, httpx.BadRequest("必须填写复核结论")
	}
	if err := validRefs(in.EvidenceRefs); err != nil {
		return nil, err
	}
	return s.mutate(ctx, id, AsAdmin, func(tx pgx.Tx, d *row) (string, error) {
		if parseAppeal(d.BuyerAppeal) == nil && parseAppeal(d.SellerAppeal) == nil {
			return "", httpx.Conflict("没有待处理的复核申请")
		}
		if d.AppealAt != nil {
			return "", httpx.Conflict("该争议已复核过")
		}
		status := d.Status
		refund := d.Refund
		switch in.Decision {
		case "compensate_seller":
			// 卖家对系统自动退款申请复核，认定不该退 → 平台赔付卖家（营业外支出—赔付），不再向买家追扣
			if err := s.compensateSeller(ctx, tx, d); err != nil {
				return "", err
			}
		case "maintain":
		case "partial_refund", "full_refund":
			if d.Status == enum.DisputeFullRefund {
				return "", httpx.Conflict("已全额退款，只能维持")
			}
			if len(in.EvidenceRefs) == 0 && len(d.Refs) == 0 {
				return "", httpx.BadRequest("改为退款必须勾选至少一项证据")
			}
			st, amt, err := s.applyDecision(ctx, tx, d, in.Decision, in.RefundAmount)
			if err != nil {
				return "", err
			}
			status, refund = st, amt
		default:
			return "", httpx.BadRequest("decision 取 maintain、partial_refund、full_refund 或 compensate_seller")
		}
		refs := d.Refs
		if len(in.EvidenceRefs) > 0 {
			refs = in.EvidenceRefs
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, refund_amount = $3, appeal_decision = $4, appeal_arbiter_id = $5,
			appeal_decided_at = $6, evidence_refs = $7 WHERE id = $1`, d.ID, status, refund, in.Conclusion, staffID, s.Clock.Now(), nonNil(refs)); err != nil {
			return "", err
		}
		if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvAppealDecided, Actor: ActorStaff, ActorID: staffID, Status: status, Note: in.Conclusion}); err != nil {
			return "", err
		}
		body := fmt.Sprintf("争议 %s 的复核已完成：%s。结论：%s", d.No, decisionLabel(status), in.Conclusion)
		if in.Decision == "compensate_seller" {
			body = fmt.Sprintf("争议 %s 的复核已完成：系统自动退款经复核认定不该退，退给买家的钱不追回，卖家的收入由平台赔付补回。结论：%s", d.No, in.Conclusion)
		}
		for _, it := range []struct {
			u int64
			k notify.Kind
		}{{d.BuyerID, notify.KindDisputeBuyerEnd}, {d.SellerID, notify.KindDisputeSellerEnd}} {
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: it.u, Kind: it.k, Title: "争议复核结果", Body: body}); err != nil {
				return "", err
			}
		}
		return "dispute.appeal_decide", nil
	})
}

// ---- 定时任务 ----

// ReplyDeadline 是 dispute.reply_deadline：卖家回应期届满 → 待裁决（记录卖家未回应，不判胜负）；
// 待裁决超过 dispute_decide_days 个工作日未裁决的升级（记 escalated_at、写日志告警），状态不变。
func (s *Service) ReplyDeadline(ctx context.Context) (moved, escalated int, err error) {
	now := s.Clock.Now()
	// 同一条语句里给每笔写 reply_timeout 事件（时间线）
	tag, err := s.DB.Exec(ctx, `WITH m AS (UPDATE disputes SET status = $1,
		platform_evidence = platform_evidence || jsonb_build_object('seller_no_reply', true, 'reply_deadline_passed_at', $2::timestamptz)
		WHERE status = $3 AND seller_reply IS NULL AND seller_reply_deadline < $2 RETURNING id)
		INSERT INTO dispute_events (dispute_id, kind, actor, status, note, created_at)
		SELECT id, '`+EvReplyTimeout+`', '`+ActorSystem+`', $1, '卖家未在期限内回应，进入待裁决（不因此判任何一方胜）', $2 FROM m`,
		enum.DisputeArbitrating, now, enum.DisputeSellerReply)
	if err != nil {
		return 0, 0, err
	}
	moved = int(tag.RowsAffected())
	days := int(s.setting(ctx, keyDecideDays, 5))
	// 卖家已同意部分退款、等买家表态的不算裁决超期
	rows, err := s.DB.Query(ctx, `SELECT id, dispute_no, created_at FROM disputes WHERE status IN ($1, $2) AND escalated_at IS NULL
		AND NOT (seller_offer IS NOT NULL AND seller_offer ? 'buyer_deadline' AND seller_offer->>'buyer_response' IS NULL)`,
		enum.DisputeOpen, enum.DisputeArbitrating)
	if err != nil {
		return moved, 0, err
	}
	type cand struct {
		id int64
		no string
		at time.Time
	}
	var list []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.no, &c.at); err != nil {
			rows.Close()
			return moved, 0, err
		}
		list = append(list, c)
	}
	rows.Close()
	for _, c := range list {
		if now.Before(AddWorkdays(c.at, days)) {
			continue
		}
		if err := s.escalate(ctx, c.id, now); err != nil {
			return moved, escalated, err
		}
		s.Log.Warn("dispute: decide deadline exceeded, escalated to super admin", "dispute", c.no)
		escalated++
	}
	return moved, escalated, nil
}

// mulDiv 返回 a × b ÷ c（向下取整），128 位中间值；a、b 非负，c > 0，结果须在 int64 内（这里 a ≤ c，所以结果 ≤ b）。
func mulDiv(a, b, c int64) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	q, _ := bits.Div64(hi, lo, uint64(c))
	return int64(q)
}

// startFingerprint 「疑似掺假」受理后对涉及的 listing 加跑一轮指纹抽检，报告 ID 记进 platform_evidence。
// 单个 listing 发起失败（如已下架）不影响受理：用保存点隔离，只记日志。
func (s *Service) startFingerprint(ctx context.Context, tx pgx.Tx, d *row, staffID int64) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ur.listing_id FROM dispute_items i JOIN usage_records ur ON ur.id = i.usage_record_id
		WHERE i.dispute_id = $1 AND ur.listing_id IS NOT NULL`, d.ID)
	if err != nil {
		return err
	}
	var listings []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		listings = append(listings, id)
	}
	rows.Close()
	var reports []string
	for _, lid := range listings {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		rid, err := verification.StartDisputeVerification(ctx, sp, lid, staffID)
		if err != nil {
			_ = sp.Rollback(ctx)
			s.Log.Warn("dispute: start fingerprint verification failed", "dispute", d.No, "listing", ids.Format(ids.Listing, lid), "err", err)
			continue
		}
		if err := sp.Commit(ctx); err != nil {
			return err
		}
		reports = append(reports, ids.Format(ids.VerifyReport, rid))
	}
	if len(reports) == 0 {
		return nil
	}
	if err := s.addEvent(ctx, tx, d.ID, newEvent{Kind: EvRetestStarted, Actor: ActorSystem, AdminOnly: true,
		Note: "疑似掺假：对涉及的挂牌加跑指纹抽检 " + strings.Join(reports, "、")}); err != nil {
		return err
	}
	b, _ := json.Marshal(reports)
	_, err = tx.Exec(ctx, `UPDATE disputes SET platform_evidence = platform_evidence || jsonb_build_object('verification_reports', $2::jsonb) WHERE id = $1`,
		d.ID, b)
	return err
}

// forwardEvent 是「转卖家回应」事件（运营转或系统自动转）。
func forwardEvent(actor string, staffID int64, deadline time.Time) newEvent {
	return newEvent{Kind: EvForwarded, Actor: actor, ActorID: staffID, Status: enum.DisputeSellerReply,
		Note: "回应期限 " + deadline.In(clock.Shanghai).Format("2006-01-02 15:04")}
}
