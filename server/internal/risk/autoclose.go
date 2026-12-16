package risk

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/verification"
)

// 风控事件自动关闭（是内置规则，没有开关）。任务 risk.auto_close 每分钟跑一次。
//
//	record_only           生成即归档（不需要人工结论；不计「反复出现」：它们本来就是流水记录）；
//	                      对倒 wash_trade 除外（它是卖家升优选拦截的依据，留在待办等人工结论）
//	五类只告警（条件恢复后关闭，结论「系统自动解除：条件已恢复」）：
//	  po_low_balance        采购单预付余额已回到提醒线以上（预付到账后提醒标记已清），或采购单已结束
//	  po_overshoot          这次用完之后有新的预付到账，或采购单已结束
//	  probe_budget_exceeded 探针预算按北京自然日重置：已过了事件当天
//	  key_usage_spike       已过 1 小时且最近 1 小时没有新的突增事件；关闭前必须已给 Key 所有人发过站内信（没发过的先补发再关）
//	  dns_change            变化之后该挂牌已跑过一次指纹抽检（或全量验真）且通过；挂牌已下架的也关闭
//	暂停挂牌类（质量类、地址不安全、指纹 / 计量等认定类一律）：挂牌已被系统复测恢复或运营解除暂停，或已下架。
//	  暂停一直有效，没恢复前事件留在待办（不再单独计 4 小时时限）；要冲正或认定掺假的走认定程序（cases）
//	其余告警类（L1 只通知运营）：员工通知推一次（report.staff_notify），熔断告警 auto_breaker_tripped 到北京时间次日关闭，
//	  其余满 7 天以「已通知」关闭；疑似重复退回与每日核对不平除外（NotifyKeepRules，有财务待办）
//	每日核对不平（acct_invariant、po_invariant）：下一轮核对已平后关闭（不修账，持续不平的留给财务）
//	关联交易与集中度（BusinessQueueRules）：跟着业务结论关闭——关联线索已确认 / 已排除，对账单集中度已复核或放行、或对账单已作废
//	其余（暂停结算、拦截 Key 等）保留人工结论（L3 及以上须人工复核结论）。
//
// 反复出现（方案第 2 节第 4 条）：同一对象同一规则码 7 天内已被自动关闭 3 次，第 4 次起不再自动关闭，标 auto_repeat_at、留在待办。
// 跟着业务结论关闭与核对已平关闭不计反复出现（结论来自人或台账，不是系统判断）。
var (
	ruleRiskRecordOnly = automation.Define(automation.Rule{Name: "risk.record_only_archive", Version: 1, Desc: "仅记录类风控事件生成即归档（疑似对倒除外）。",
		Label: "仅记录类风控事件生成即归档"})
	ruleRiskAlertRecovered = automation.Define(automation.Rule{Name: "risk.alert_recovered", Version: 1, Desc: "告警类风控事件在条件恢复后关闭；其余告警类只通知运营，自动处置达到当日上限的告警次日关闭、其他满 7 天关闭。",
		Label: "只告警类风控事件条件恢复后自动关闭"})
	ruleRiskPauseLifted = automation.Define(automation.Rule{Name: "risk.pause_lifted", Version: 1, Desc: "暂停挂牌类风控事件在挂牌恢复或下架后关闭。",
		Label: "暂停类事件在挂牌恢复或下架后自动关闭"})
	ruleRiskQueueSynced = automation.Define(automation.Rule{Name: "risk.queue_synced", Version: 1, Desc: "关联交易与集中度事件跟着业务结论关闭；每日核对不平事件在下一轮核对已平后关闭。",
		Label: "风控事件跟随业务结论与核对结果关闭"})
)

// 采购的两类告警规则码（procurement.RuleLowBalance、RuleOvershoot；risk 不引用 procurement 包，免得循环依赖）。
const (
	ruleLowBalance = "po_low_balance"
	ruleOvershoot  = "po_overshoot"
)

// RuleKeySpikeCode 是 Key 用量突增的规则码（riskcore.RuleKeySpike）。
const RuleKeySpikeCode = "key_usage_spike"

// AutoCloseResult 是一轮自动关闭的结果。
type AutoCloseResult struct {
	Archived  int // 仅记录类归档
	Recovered int // 告警类条件恢复关闭
	Lifted    int // 暂停类关闭
	Repeated  int // 反复出现转人工
	Notified  int // 补发 Key 突增站内信
	Synced    int // 跟着业务结论或核对已平关闭
	Notice    int // 告警类已通知后关闭（熔断次日、其余满 7 天）
}

// autoCandidate 是一条可以自动关闭的事件与依据。
type autoCandidate struct {
	id, subject int64
	subjectType int16
	rule        string
	evidence    []byte
	basis       map[string]any
	status      int16 // 关闭成什么状态；0 = 已解除
}

// AutoClose 跑一轮。
func (s *Service) AutoClose(ctx context.Context) (AutoCloseResult, error) {
	var res AutoCloseResult
	now := s.Clock.Now()
	// 1. 仅记录类：生成即归档
	recs, err := s.pendingCandidates(ctx, `action = $1 AND rule_code <> ALL($2)`, enum.RiskRecordOnly, riskcore.RecordOnlyKeepHuman)
	if err != nil {
		return res, err
	}
	for _, c := range recs {
		c.basis = map[string]any{"action": "record_only"}
		ok, err := s.closeOne(ctx, c, ruleRiskRecordOnly, "系统自动归档：仅记录类事件，不需要人工结论", false, now)
		if err != nil {
			return res, err
		}
		if ok {
			res.Archived++
		}
	}
	// 2. 只告警类：条件恢复
	alerts, err := s.recoveredAlerts(ctx, now)
	if err != nil {
		return res, err
	}
	for _, c := range alerts {
		if c.rule == RuleKeySpikeCode {
			sent, err := s.ensureKeySpikeNotice(ctx, c, now)
			if err != nil {
				return res, err
			}
			if sent {
				res.Notified++
			}
		}
		ok, err := s.closeOne(ctx, c, ruleRiskAlertRecovered, "系统自动解除：条件已恢复（"+fmt.Sprint(c.basis["recovered"])+"）", true, now)
		if err != nil {
			return res, err
		}
		if ok {
			res.Recovered++
		} else {
			res.Repeated++
		}
	}
	// 3. 质量类暂停：挂牌已恢复或下架
	lifted, err := s.liftedPauses(ctx)
	if err != nil {
		return res, err
	}
	for _, c := range lifted {
		ok, err := s.closeOne(ctx, c, ruleRiskPauseLifted, "系统自动解除："+fmt.Sprint(c.basis["recovered"]), true, now)
		if err != nil {
			return res, err
		}
		if ok {
			res.Lifted++
		} else {
			res.Repeated++
		}
	}
	// 4. 关联交易与集中度跟着业务结论；每日核对不平在下一轮核对已平后
	synced, err := s.syncedEvents(ctx)
	if err != nil {
		return res, err
	}
	for _, c := range synced {
		ok, err := s.closeOne(ctx, c, ruleRiskQueueSynced, "系统自动关闭："+fmt.Sprint(c.basis["recovered"]), false, now)
		if err != nil {
			return res, err
		}
		if ok {
			res.Synced++
		}
	}
	// 5. 其余告警类：已通知运营，熔断告警到北京时间次日、其余满 7 天关闭
	notices, err := s.notifiedAlerts(ctx, now)
	if err != nil {
		return res, err
	}
	for _, c := range notices {
		ok, err := s.closeOne(ctx, c, ruleRiskAlertRecovered, "系统自动关闭：已通知（"+fmt.Sprint(c.basis["recovered"])+"）", true, now)
		if err != nil {
			return res, err
		}
		if ok {
			res.Notice++
		} else {
			res.Repeated++
		}
	}
	return res, nil
}

// noticeDays 是告警类事件「已通知」后自动关闭的天数。
const noticeDays = 7

// 断流观察期以最近一次复查更新为准，持续有新样本时不能按首次告警时间归档。
// notifiedAlerts 是告警类里不在条件恢复名单、也不在 NotifyKeepRules 的事件：熔断告警已过事件当天（北京时间），其余已满 7 天。
func (s *Service) notifiedAlerts(ctx context.Context, now time.Time) ([]autoCandidate, error) {
	keep := append(append([]string{}, riskcore.AutoAlertRules...), riskcore.NotifyKeepRules...)
	today := automation.BeijingDayStart(now)
	list, err := s.pendingCandidates(ctx, `action = $1 AND rule_code <> ALL($2) AND NOT `+riskcore.StreamReviewSQL+`
  AND NOT (rule_code='stream_delivery_risk' AND (
    coalesce(evidence->'recheck'->>'phase','')='recovered' OR (evidence ? 'recheck' AND updated_at >= $5))) AND (
		(rule_code = $3 AND created_at < $4) OR (rule_code <> $3 AND created_at < $5))`,
		enum.RiskAlert, keep, automation.RuleBreakerTripped, today, now.AddDate(0, 0, -noticeDays))
	if err != nil {
		return nil, err
	}
	for i := range list {
		why := fmt.Sprintf("满 %d 天", noticeDays)
		if list[i].rule == automation.RuleBreakerTripped {
			why = "熔断按北京自然日恢复"
		}
		list[i].basis = map[string]any{"rule_code": list[i].rule, "recovered": why}
	}
	return list, nil
}

// syncedEvents 找出跟着业务结论或核对结果可以关闭的事件：
//
//	related_party        对应关联线索（dedupe_key = link:{id}）已确认或已排除
//	buyer_concentration  对应对账单（dedupe_key = stm:{id}）集中度已复核或放行，或对账单已作废
//	acct_invariant       事件之后又核对过、且最近一次核对已平
//	po_invariant         对应采购单的不平标记已在之后的核对里清掉
func (s *Service) syncedEvents(ctx context.Context) ([]autoCandidate, error) {
	var out []autoCandidate
	// 关联线索：dedupe_key 是对外 ID，在 Go 里解析
	rp, err := s.pendingCandidates(ctx, `rule_code = $1`, riskcore.RuleRelatedParty)
	if err != nil {
		return nil, err
	}
	for _, c := range rp {
		var ev struct {
			Link string `json:"link_id"`
		}
		_ = json.Unmarshal(c.evidence, &ev)
		lid, err := ids.Parse(ids.RelatedParty, ev.Link)
		if err != nil {
			continue
		}
		var st int16
		if err := s.DB.QueryRow(ctx, `SELECT status FROM related_party_links WHERE id = $1`, lid).Scan(&st); err != nil {
			if db.IsNoRows(err) {
				continue
			}
			return nil, err
		}
		switch st {
		case enum.RiskConfirmed:
			c.basis = map[string]any{"rule_code": c.rule, "recovered": "关联线索已确认，已按结论冲正", "link_id": ev.Link}
			c.status = enum.RiskConfirmed
		case enum.RiskDismissed:
			c.basis = map[string]any{"rule_code": c.rule, "recovered": "关联线索已排除", "link_id": ev.Link}
		default:
			continue
		}
		out = append(out, c)
	}
	cc, err := s.pendingCandidates(ctx, `rule_code = $1`, riskcore.RuleConcentration)
	if err != nil {
		return nil, err
	}
	for _, c := range cc {
		var ev struct {
			Stm string `json:"statement_id"`
		}
		_ = json.Unmarshal(c.evidence, &ev)
		sid, err := ids.Parse(ids.Statement, ev.Stm)
		if err != nil {
			continue
		}
		var reviewed *time.Time
		var st int16
		if err := s.DB.QueryRow(ctx, `SELECT concentration_reviewed_at, status FROM statements WHERE id = $1`, sid).Scan(&reviewed, &st); err != nil {
			if db.IsNoRows(err) {
				continue
			}
			return nil, err
		}
		switch {
		case reviewed != nil:
			c.basis = map[string]any{"rule_code": c.rule, "recovered": "对账单集中度已复核放行", "statement_id": ev.Stm}
		case st == enum.StatementVoided:
			c.basis = map[string]any{"rule_code": c.rule, "recovered": "对账单已作废", "statement_id": ev.Stm}
		default:
			continue
		}
		out = append(out, c)
	}
	// 会计每日核对：事件之后又核对过，且最近一次核对已平
	ai, err := s.pendingCandidates(ctx, `rule_code = 'acct_invariant' AND EXISTS (SELECT 1 FROM (SELECT check_ok, checked_at FROM acct_days
		WHERE checked_at IS NOT NULL ORDER BY checked_at DESC LIMIT 1) d WHERE d.check_ok AND d.checked_at > risk_events.created_at)`)
	if err != nil {
		return nil, err
	}
	for _, c := range ai {
		c.basis = map[string]any{"rule_code": c.rule, "recovered": "之后的每日核对已平"}
		out = append(out, c)
	}
	// 采购单台账：不平标记在之后的核对里清掉（核对平了会把 invariant_failed_at 置空）
	pi, err := s.pendingCandidates(ctx, `rule_code = 'po_invariant'`)
	if err != nil {
		return nil, err
	}
	for _, c := range pi {
		var ev struct {
			PO string `json:"po_id"`
		}
		_ = json.Unmarshal(c.evidence, &ev)
		pid, err := ids.Parse(ids.PurchaseOrder, ev.PO)
		if err != nil {
			continue
		}
		var failed *time.Time
		if err := s.DB.QueryRow(ctx, `SELECT invariant_failed_at FROM purchase_orders WHERE id = $1`, pid).Scan(&failed); err != nil {
			if db.IsNoRows(err) {
				continue
			}
			return nil, err
		}
		if failed != nil {
			continue
		}
		c.basis = map[string]any{"rule_code": c.rule, "recovered": "之后的采购单台账核对已平", "po_id": ev.PO}
		out = append(out, c)
	}
	return out, nil
}

const autoBatch = 500

func (s *Service) pendingCandidates(ctx context.Context, cond string, args ...any) ([]autoCandidate, error) {
	n := len(args)
	rows, err := s.DB.Query(ctx, fmt.Sprintf(`SELECT id, rule_code, subject_type, subject_id, evidence FROM risk_events
		WHERE status = $%d AND auto_repeat_at IS NULL AND %s ORDER BY created_at LIMIT %d`, n+1, cond, autoBatch), append(args, enum.RiskPending)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []autoCandidate
	for rows.Next() {
		var c autoCandidate
		if err := rows.Scan(&c.id, &c.rule, &c.subjectType, &c.subject, &c.evidence); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// recoveredAlerts 找出经复查确认恢复、仍由系统处理的告警。
func (s *Service) recoveredAlerts(ctx context.Context, now time.Time) ([]autoCandidate, error) {
	// 采购单号在证据里是对外 ID（po_xxx），在 Go 里解析
	var out []autoCandidate
	add := func(c autoCandidate, why string, extra map[string]any) {
		c.basis = map[string]any{"rule_code": c.rule, "recovered": why}
		for k, v := range extra {
			c.basis[k] = v
		}
		out = append(out, c)
	}
	// 卖家与运营共用质量任务的复查证据。样本不足、仅一个小时正常或人工接管都不能自动结案。
	streams, err := s.pendingCandidates(ctx, `rule_code=$1 AND action=$2 AND subject_type=$3
  AND evidence->'recheck'->>'phase'='recovered' AND NOT `+riskcore.StreamReviewSQL,
		riskcore.RuleStreamDelivery, enum.RiskAlert, enum.SubjectListing)
	if err != nil {
		return nil, err
	}
	for _, c := range streams {
		var ev riskcore.StreamEvidence
		if json.Unmarshal(c.evidence, &ev) != nil || ev.Recheck == nil || ev.Until.IsZero() || ev.Recheck.From.Before(ev.Until) ||
			ev.Recheck.Until.Sub(ev.Recheck.From) != 2*time.Hour || ev.Recheck.Until.After(now) ||
			ev.Recheck.StreamWindow.Phase(ev.Minimum, ev.Threshold) != "recovered" {
			continue
		}
		add(c, "告警后连续两个小时段的流式中断均已回到阈值内", map[string]any{"recheck": ev.Recheck})
	}
	po, err := s.pendingCandidates(ctx, `rule_code IN ($1, $2)`, ruleLowBalance, ruleOvershoot)
	if err != nil {
		return nil, err
	}
	for _, c := range po {
		var ev struct {
			PO string `json:"po_id"`
		}
		_ = json.Unmarshal(c.evidence, &ev)
		pid, err := ids.Parse(ids.PurchaseOrder, ev.PO)
		if err != nil {
			continue
		}
		var status int16
		var alerted *time.Time
		var balance, line int64
		var newPrepay bool
		err = s.DB.QueryRow(ctx, `SELECT p.status, p.low_balance_alerted_at, p.prepay_balance, p.low_balance_alert,
				EXISTS (SELECT 1 FROM po_ledger l WHERE l.po_id = p.id AND l.kind = $2 AND l.created_at > (SELECT created_at FROM risk_events WHERE id = $3))
			FROM purchase_orders p WHERE p.id = $1`, pid, enum.POLedPrepay, c.id).Scan(&status, &alerted, &balance, &line, &newPrepay)
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ended := status == enum.POClosed || status == enum.POTerminated || status == enum.POCanceled
		basis := map[string]any{"po_id": ev.PO, "po_status": enum.POStatus(status).Code(), "prepay_balance_micros": balance, "low_balance_alert_micros": line}
		switch {
		case ended:
			add(c, "采购单已结束", basis)
		case c.rule == ruleLowBalance && (alerted == nil || balance >= line):
			add(c, "预付余额已回到提醒线以上", basis)
		case c.rule == ruleOvershoot && newPrepay:
			add(c, "这次用完之后已有新的预付到账", basis)
		}
	}
	// 探针预算：按北京自然日重置
	today := automation.BeijingDayStart(now)
	pb, err := s.pendingCandidates(ctx, `rule_code = 'probe_budget_exceeded' AND created_at < $1`, today)
	if err != nil {
		return nil, err
	}
	for _, c := range pb {
		add(c, "探针预算已按北京自然日重置", map[string]any{"day_start": today})
	}
	// Key 突增：已过 1 小时，最近 1 小时同一 Key 没有新的突增
	hour := now.Add(-time.Hour)
	ks, err := s.pendingCandidates(ctx, `rule_code = $1 AND created_at < $2 AND NOT EXISTS (SELECT 1 FROM risk_events x
		WHERE x.rule_code = $1 AND x.subject_type = risk_events.subject_type AND x.subject_id = risk_events.subject_id AND x.created_at >= $2)`, RuleKeySpikeCode, hour)
	if err != nil {
		return nil, err
	}
	for _, c := range ks {
		add(c, "最近 1 小时没有再出现用量突增", map[string]any{"quiet_since": hour})
	}
	// DNS 变化：之后跑过一次指纹抽检（或全量 / 快速 + 指纹验真）且通过；挂牌已下架
	dns, err := s.pendingCandidates(ctx, `rule_code = 'dns_change' AND subject_type = $1 AND (
		EXISTS (SELECT 1 FROM verification_reports r WHERE r.listing_id = risk_events.subject_id AND r.state = $2 AND r.verdict = $3
		        AND r.scope = ANY($4) AND r.finished_at > risk_events.created_at)
		OR EXISTS (SELECT 1 FROM listings l WHERE l.id = risk_events.subject_id AND l.status = $5))`,
		enum.SubjectListing, verification.StateFinished, enum.VerdictPass,
		[]int16{int16(verification.ScopeFull), int16(verification.ScopeQuickIdentity), int16(verification.ScopeIdentity)}, enum.ListingDelisted)
	if err != nil {
		return nil, err
	}
	for _, c := range dns {
		var st int16
		_ = s.DB.QueryRow(ctx, `SELECT status FROM listings WHERE id = $1`, c.subject).Scan(&st)
		if st == enum.ListingDelisted {
			add(c, "挂牌已下架", nil)
		} else {
			add(c, "地址变化之后指纹抽检已通过", nil)
		}
	}
	return out, nil
}

// liftedPauses 找出暂停挂牌类事件（质量类、地址不安全、指纹 / 计量等认定类一律）里挂牌已恢复（系统自动恢复或运营解除）或已下架的。
func (s *Service) liftedPauses(ctx context.Context) ([]autoCandidate, error) {
	// 恢复动作要看审计里的动作名（listing.system_resume / listing.unpause），按挂牌逐条查
	all, err := s.pendingCandidates(ctx, `action = $1 AND subject_type = $2`, enum.RiskPauseListing, enum.SubjectListing)
	if err != nil {
		return nil, err
	}
	var out []autoCandidate
	for _, c := range all {
		var st int16
		var created time.Time
		if err := s.DB.QueryRow(ctx, `SELECT l.status, e.created_at FROM listings l, risk_events e WHERE l.id = $1 AND e.id = $2`, c.subject, c.id).
			Scan(&st, &created); err != nil {
			if db.IsNoRows(err) {
				continue
			}
			return nil, err
		}
		lst := ids.Format(ids.Listing, c.subject)
		switch st {
		case enum.ListingDelisted:
			c.basis = map[string]any{"rule_code": c.rule, "recovered": "挂牌已下架", "listing_id": lst}
			out = append(out, c)
		case enum.ListingListed:
			var action string
			// listing.resume_after_verify 是验证挂钩里的系统恢复（asset.ResumeAfterVerification，含指纹、附加量重测通过后的恢复）；
			// 漏了它，系统恢复的挂牌对应的风控事件会永远留在待办里
			err := s.DB.QueryRow(ctx, `SELECT action FROM audit_logs WHERE object_type = 'listing' AND object_id = $1
				AND action IN ('listing.system_resume', 'listing.unpause', 'listing.resume_after_verify', 'listing.review_pause_resume')
				AND created_at > $2 ORDER BY created_at DESC LIMIT 1`, lst, created).Scan(&action)
			if db.IsNoRows(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			why := "挂牌已由系统复测通过后自动恢复"
			if action == "listing.unpause" {
				why = "运营已解除暂停"
			}
			c.basis = map[string]any{"rule_code": c.rule, "recovered": why, "listing_id": lst, "resume_action": action}
			out = append(out, c)
		}
	}
	return out, nil
}

// subjectRef 是事件对象的对外 ID。
func subjectRef(st int16, sid int64) string {
	if k, ok := subjectKinds[st]; ok {
		return ids.Format(k, sid)
	}
	return ids.Encode(sid)
}

// closeOne 自动关闭一条事件（同一事务里写事件、auto_actions 与审计）。countRepeat 为真时先看「反复出现」：
// 到了上限不关闭，标 auto_repeat_at、记转人工，返回 false。
func (s *Service) closeOne(ctx context.Context, c autoCandidate, rule automation.Rule, note string, countRepeat bool, now time.Time) (bool, error) {
	closed := false
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		closed = false
		var st int16
		var repeat *time.Time
		if err := tx.QueryRow(ctx, `SELECT status, auto_repeat_at FROM risk_events WHERE id = $1 FOR UPDATE`, c.id).Scan(&st, &repeat); err != nil {
			if db.IsNoRows(err) {
				return nil
			}
			return err
		}
		if st != enum.RiskPending || repeat != nil {
			return nil
		}
		// 运营接管或并发复查后，旧的通知归档任务不能再自动关闭它。
		if c.rule == riskcore.RuleStreamDelivery {
			var same bool
			if err := tx.QueryRow(ctx, `SELECT evidence=$2::jsonb AND NOT `+riskcore.StreamReviewSQL+` FROM risk_events WHERE id=$1`, c.id, c.evidence).Scan(&same); err != nil {
				return err
			}
			if !same {
				return nil
			}
		}
		oid := ids.Format(ids.RiskEvent, c.id)
		act := automation.Action{Rule: rule, ObjectType: "risk_event", ObjectID: oid, RepeatKey: c.rule + ":" + subjectRef(c.subjectType, c.subject),
			AuditAction: "risk_event.auto_close", Basis: c.basis}
		if countRepeat {
			info, err := automation.Repeated(ctx, tx, s.Settings, rule, act.RepeatKey, now)
			if err != nil {
				return err
			}
			if info.Over() {
				if _, err := tx.Exec(ctx, `UPDATE risk_events SET auto_repeat_at = $2, updated_at = $2 WHERE id = $1`, c.id, now); err != nil {
					return err
				}
				return automation.Escalate(ctx, tx, act, info, now)
			}
		}
		to := c.status
		if to == 0 {
			to = enum.RiskDismissed
		}
		if _, err := tx.Exec(ctx, `UPDATE risk_events SET status = $2, review_note = $3, reviewed_at = $4, auto_rule = $5, updated_at = $4 WHERE id = $1`,
			c.id, to, note, now, rule.Name); err != nil {
			return err
		}
		act.Before, act.After = map[string]any{"status": "pending"}, map[string]any{"status": enum.RiskStatus(to).Code(), "note": note}
		if _, err := automation.Done(ctx, tx, act, now); err != nil {
			return err
		}
		closed = true
		return nil
	})
	return closed, err
}

// keySpikeNotice 是 Key 突增给 Key 所有人的站内信（KeySpike 生成事件时发；自动关闭前没发过的补发）。
func keySpikeNotice(ctx context.Context, q db.Querier, eventID, keyID int64) (bool, error) {
	var uid int64
	var name, prefix, tail string
	if err := q.QueryRow(ctx, `SELECT user_id, name, key_prefix, key_tail FROM api_keys WHERE id = $1`, keyID).Scan(&uid, &name, &prefix, &tail); err != nil {
		if db.IsNoRows(err) {
			return false, nil
		}
		return false, err
	}
	id, err := notify.Send(ctx, q, notify.Message{UserID: uid, Kind: notify.KindKeySpike, Title: "API Key 用量突增",
		Body:   fmt.Sprintf("您的 API Key「%s」（%s…%s）最近 10 分钟的消费明显高于平时。如非本人使用，请立即停用该 API Key 并新建。", name, prefix, tail),
		Target: "/buy/keys", DedupeKey: "risk:" + ids.Format(ids.RiskEvent, eventID)})
	if err != nil {
		return false, err
	}
	_, err = q.Exec(ctx, `UPDATE risk_events SET evidence = evidence || jsonb_build_object('owner_notified_at', now()) WHERE id = $1`, eventID)
	return id != 0, err
}

// ensureKeySpikeNotice 自动关闭 Key 突增前确认已给 Key 所有人发过站内信，没发过的补发。
func (s *Service) ensureKeySpikeNotice(ctx context.Context, c autoCandidate, now time.Time) (bool, error) {
	var ev map[string]any
	_ = json.Unmarshal(c.evidence, &ev)
	if _, ok := ev["owner_notified_at"]; ok {
		c.basis["owner_notified"] = true
		return false, nil
	}
	sent, err := keySpikeNotice(ctx, s.DB, c.id, c.subject)
	c.basis["owner_notified"] = true
	c.basis["owner_notified_at"] = now
	return sent, err
}
