// Package riskcore 负责记录风控事件、比对关联交易的四项哈希并保存关联线索。
//
// 它只依赖 platform，供 settlement（对账单锁定前检查）与 risk（定时扫描、处置、收入转入前检查）共用，
// 避免 settlement ↔ risk 循环引用。暂挂与冲正由调用方经 settlement 包完成。
//
// 自动比对的四项（任一相同即关联）：
//
//	identity       实名证件号哈希（identity_verifications.id_no_hash，双方都是 APPROVED）
//	legal_person   法定代表人证件号哈希（legal_person_hash 相同，或一方的法人哈希等于另一方的证件号哈希）
//	payout_account 收款账户哈希（payout_accounts.account_no_hash，未停用）
//	payer_account  付款账户哈希（recharge_orders.payer_account_hash、identity_signals kind=3；另比对买家付款账户 = 卖家收款账户）
//	account_group  同一关联账户组（risk/acctgroup 维护；含设备 ID、手机号、员工绑定等强信号与人工确认的疑似关联）
//
// 设备、登录与调用 IP、上游主机名（identity_signals kind 1、2、5、4）只进「疑似关联」抽查清单（SoftMatches），不自动暂挂。
// 跨列比对要求各模块用同一个 crypto.Hasher 的同一个 kind 计算证件号与账户号哈希（README「跨模块需求」）。
package riskcore

import (
	"context"
	"encoding/json"
	"errors"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 规则码（risk_events.rule_code）。
const (
	RuleRelatedParty     = "related_party"
	RuleSelfPurchase     = "self_purchase"
	RuleConcentration    = "buyer_concentration"
	RuleKeySpike         = "key_usage_spike"
	RuleKeyIPs           = "key_ip_spread"
	RuleWashTrade        = "wash_trade"
	RuleSuspectRelated   = "suspect_related"
	RuleEgressDenied     = "egress_denied"
	RuleMeteringMismatch = "metering_mismatch" // billing 入账时计量交叉校验超容差（meter_state 2 / 5），每挂牌每天一条
	// RuleContentSafety 是内容安全重复命中：同一用户 content_safety_repeat_window_hours 内命中
	// content_safety_repeat_max 次，主体是用户、动作 enum.RiskBlockKey（L3）。系统停用了 Key 的事件当场以「系统已停用 Key」关闭；
	// 没停用成的、停用后 7 天内在另一个 Key 上再次达到阈值的留给人工（contentsafety.closeAfterDisable）。
	// 证据只放命中记录 ID 与次数，不放命中原文。
	RuleContentSafety = "content_safety"
)

// Event 是一条风控事件。
type Event struct {
	RuleCode    string
	SubjectType int16 // enum.Subject*
	SubjectID   int64
	Evidence    any
	Action      int16 // enum.Risk*
	DedupeKey   string
}

// RecordEvent 写风控事件；DedupeKey 非空且已存在时不重复写，返回已有 ID 与 created=false。
func RecordEvent(ctx context.Context, q db.Querier, e Event) (id int64, created bool, err error) {
	if e.RuleCode == "" || e.SubjectID == 0 || e.SubjectType == 0 || e.Action == 0 {
		return 0, false, errors.New("riskcore: 事件缺少必填字段")
	}
	ev := []byte(`{}`)
	if e.Evidence != nil {
		if ev, err = json.Marshal(e.Evidence); err != nil {
			return 0, false, err
		}
	}
	var dk any
	if e.DedupeKey != "" {
		dk = e.DedupeKey
	}
	id = ids.New()
	tag, err := q.Exec(ctx, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status, dedupe_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (rule_code, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		id, e.RuleCode, e.SubjectType, e.SubjectID, ev, e.Action, enum.RiskPending, dk)
	if err != nil {
		return 0, false, err
	}
	if tag.RowsAffected() == 0 {
		err = q.QueryRow(ctx, `SELECT id FROM risk_events WHERE rule_code = $1 AND dedupe_key = $2`, e.RuleCode, e.DedupeKey).Scan(&id)
		return id, false, err
	}
	return id, true, nil
}

// Match 是一项命中的信号。Detail 只写命中的类别，不含哈希原值。
type Match struct {
	Signal int16  // enum.Rel*
	Detail string // 给运营看的说明
}

// HardSignals 是自动比对、命中即暂挂的信号（加「同一关联账户组」：强信号并组或疑似经人工确认；处置上限仍是暂挂 + 人工复核）。
var HardSignals = []int16{enum.RelIdentity, enum.RelLegalPerson, enum.RelPayoutAcct, enum.RelPayerAcct, enum.RelAccountGroup}

// IsHard 判断信号是否属于 自动暂挂的四项。
func IsHard(sig int16) bool {
	for _, s := range HardSignals {
		if s == sig {
			return true
		}
	}
	return false
}

// MatchPair 比对买家与卖家的四项哈希，返回命中的信号（没有命中返回空）。
func MatchPair(ctx context.Context, q db.Querier, buyerID, sellerID int64) ([]Match, error) {
	if buyerID == 0 || sellerID == 0 || buyerID == sellerID {
		return nil, nil
	}
	var identity, legal, payout, payer, group bool
	err := q.QueryRow(ctx, `
		WITH b AS (SELECT id_no_hash, legal_person_hash FROM identity_verifications WHERE user_id = $1 AND status = $3),
		     s AS (SELECT id_no_hash, legal_person_hash FROM identity_verifications WHERE user_id = $2 AND status = $3),
		     bpay AS (SELECT payer_account_hash h FROM recharge_orders WHERE user_id = $1 AND payer_account_hash IS NOT NULL
		              UNION SELECT value_hash FROM identity_signals WHERE user_id = $1 AND kind = $4),
		     spay AS (SELECT payer_account_hash h FROM recharge_orders WHERE user_id = $2 AND payer_account_hash IS NOT NULL
		              UNION SELECT value_hash FROM identity_signals WHERE user_id = $2 AND kind = $4),
		     bout AS (SELECT account_no_hash h FROM payout_accounts WHERE user_id = $1 AND status <> $5),
		     sout AS (SELECT account_no_hash h FROM payout_accounts WHERE user_id = $2 AND status <> $5)
		SELECT
		  EXISTS (SELECT 1 FROM b JOIN s ON s.id_no_hash = b.id_no_hash),
		  EXISTS (SELECT 1 FROM b, s WHERE (b.legal_person_hash IS NOT NULL AND b.legal_person_hash IN (s.legal_person_hash, s.id_no_hash))
		                               OR (s.legal_person_hash IS NOT NULL AND s.legal_person_hash = b.id_no_hash)),
		  EXISTS (SELECT 1 FROM bout JOIN sout ON sout.h = bout.h),
		  EXISTS (SELECT 1 FROM bpay WHERE h IN (SELECT h FROM spay UNION SELECT h FROM sout))
		    OR EXISTS (SELECT 1 FROM spay WHERE h IN (SELECT h FROM bout)),
		  EXISTS (SELECT 1 FROM account_group_members mb JOIN account_group_members ms ON ms.group_id = mb.group_id
		           WHERE mb.node_kind = 1 AND mb.node_id = $1 AND ms.node_kind = 1 AND ms.node_id = $2)`,
		buyerID, sellerID, enum.KYCApproved, enum.SignalPayAccount, enum.PayoutDisabled).Scan(&identity, &legal, &payout, &payer, &group)
	if err != nil {
		return nil, err
	}
	var out []Match
	if identity {
		out = append(out, Match{enum.RelIdentity, "买卖双方实名证件号相同"})
	}
	if legal {
		out = append(out, Match{enum.RelLegalPerson, "买卖双方法定代表人相同（或一方法人即另一方本人）"})
	}
	if payout {
		out = append(out, Match{enum.RelPayoutAcct, "买卖双方收款账户相同"})
	}
	if payer {
		out = append(out, Match{enum.RelPayerAcct, "付款账户相同（或买家付款账户为卖家收款账户）"})
	}
	if group {
		out = append(out, Match{enum.RelAccountGroup, "买卖双方在同一关联账户组（强信号相同或疑似关联经人工确认），视同自买"})
	}
	return out, nil
}

// SoftMatches 比对设备指纹、登录 IP、调用 IP、上游主机名（只进抽查清单）。
func SoftMatches(ctx context.Context, q db.Querier, buyerID, sellerID int64) ([]Match, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT b.kind FROM identity_signals b
		JOIN identity_signals s ON s.kind = b.kind AND s.value_hash = b.value_hash
		WHERE b.user_id = $1 AND s.user_id = $2 AND b.kind IN ($3, $4, $5, $6)`,
		buyerID, sellerID, enum.SignalDevice, enum.SignalLoginIP, enum.SignalCallIP, enum.SignalUpstreamHost)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[int16]bool{}
	var out []Match
	for rows.Next() {
		var k int16
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		var m Match
		switch k {
		case enum.SignalDevice:
			m = Match{enum.RelDevice, "设备指纹相同"}
		case enum.SignalLoginIP, enum.SignalCallIP:
			m = Match{enum.RelIP, "登录或调用 IP 相同"}
		case enum.SignalUpstreamHost:
			m = Match{enum.RelUpstreamHost, "上游主机名相同"}
		}
		if !seen[m.Signal] {
			seen[m.Signal] = true
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// Link 是 related_party_links 一行的要点。
type Link struct {
	ID      int64
	Status  int16
	Created bool
}

// UpsertLink 写关联线索（唯一 buyer × seller × signal）。已有的不改状态，只刷新证据。
func UpsertLink(ctx context.Context, q db.Querier, buyerID, sellerID int64, m Match) (Link, error) {
	ev, _ := json.Marshal(map[string]any{"signal": enum.RelatedSignal(m.Signal).Code(), "detail": m.Detail})
	var l Link
	id := ids.New()
	err := q.QueryRow(ctx, `INSERT INTO related_party_links (id, buyer_id, seller_id, signal, evidence, status)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (buyer_id, seller_id, signal) DO UPDATE SET evidence = EXCLUDED.evidence
		RETURNING id, status, (xmax = 0)`, id, buyerID, sellerID, m.Signal, ev, enum.RiskPending).Scan(&l.ID, &l.Status, &l.Created)
	return l, err
}

// PairState 汇总一对买卖的关联线索：hold 为真表示有未排除的四项信号（应暂挂）；confirmed 为真表示已确认（应全额冲正）。
func PairState(ctx context.Context, q db.Querier, buyerID, sellerID int64) (hold, confirmed bool, err error) {
	err = q.QueryRow(ctx, `SELECT
		  COALESCE(bool_or(status <> $3 AND signal = ANY($4)), false),
		  COALESCE(bool_or(status = $5), false)
		FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2`,
		buyerID, sellerID, enum.RiskDismissed, HardSignals, enum.RiskConfirmed).Scan(&hold, &confirmed)
	return
}

// AutoAlertRules 是条件恢复后由系统自动关闭的只告警类规则码：采购低余额、预付穿透、探针预算超、Key 突增、DNS 变化。
var AutoAlertRules = []string{"po_low_balance", "po_overshoot", "probe_budget_exceeded", RuleKeySpike, "dns_change"}

// RecordOnlyKeepHuman 是仅记录类里不自动归档、要等人工结论的规则码：对倒（wash_trade）是卖家等级「有待复核线索不能升优选」的依据之一，
// 归档了拦截就失效。
var RecordOnlyKeepHuman = []string{RuleWashTrade}

// FinanceInvariantRules 是每日核对不平的规则码（会计凭证与台账、采购单台账）。它们由财务看核对明细处理，
// 在财务待办单独一项「每日核对不平」，不进运营的风控待办。
var FinanceInvariantRules = []string{"acct_invariant", "po_invariant"}

// RuleDoubleReturn 是「疑似重复退回」告警（payment，审查修正）：原路退回单已人工登记「已在商户后台退回」，渠道又报这笔退款成功，
// 平台可能把同一笔钱退了两次。进财务待办「疑似重复退回」，财务对渠道账单核实、找买家追回；运营在风控页照常可见、可处理。
const RuleDoubleReturn = "recharge_double_return"

// BusinessQueueRules 是在各自业务队列里处理、风控事件跟着业务结论关闭的规则码：关联交易（related_party_links 确认 / 排除）、
// 单一买家占比（对账单集中度复核 / 自动放行）。它们不计入风控待办，由业务队列计数（关联交易线索待处理、对账单待锁定）。
var BusinessQueueRules = []string{RuleRelatedParty, RuleConcentration}

// NotifyKeepRules 是告警类（action = 告警）里不按「已通知满 7 天」自动关闭的规则码：疑似重复退回要财务找渠道追回，
// 每日核对不平要在下一轮核对已平后才关闭（见 risk.AutoClose），它们各有财务待办。
var NotifyKeepRules = []string{RuleDoubleReturn, "acct_invariant", "po_invariant"}

// OpsNeedsHumanSQL 是运营风控待办的口径：NeedsHumanSQL 再去掉每日核对不平（推给财务，见 FinanceInvariantRules）。
func OpsNeedsHumanSQL() string {
	return NeedsHumanSQL() + ` AND rule_code NOT IN ('acct_invariant', 'po_invariant')`
}

// NeedsHumanSQL 是「待复核的风控事件里需要人判断的」条件（待办计数与管理端「只看需人判断」共用，表别名为空）。
// 自动关闭是内置规则，不再有开关。不算的有：仅记录类（对倒除外，见 RecordOnlyKeepHuman）；告警类（L1 只通知运营，
// 由员工通知推一次，条件恢复或满 7 天后系统自动关闭）；关联交易与集中度（BusinessQueueRules，在业务队列里处理）。
// 已标「反复出现」的仍算（7 天内同一对象自动关闭满 3 次，第 4 次起转人工）。
func NeedsHumanSQL() string {
	return `status = 1 AND rule_code NOT IN ('related_party', 'buyer_concentration') AND (auto_repeat_at IS NOT NULL OR action NOT IN (1, 2) OR rule_code = 'wash_trade' OR ` + StreamReviewSQL + `)`
}
