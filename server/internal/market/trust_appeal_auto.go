package market

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 申诉提交即受理 + 系统草案（内置、无开关）。
//
// 卖家提交申诉在同一事务里由系统受理（状态直接「处理中」、受理人为空、时间线记「系统」）、发「已受理」站内信，
// 并预填一份结论草案 system_draft：近 grade 统计窗口（30 天）内，申诉范围（挂牌类 = 该挂牌，等级类 = 该卖家全部挂牌）
// 与平台自身故障记录重合、且故障影响的指标正是申诉对象对应的指标的，草案为「更正 + 剔除该时段」并列出依据；
// 没有平台原因、或故障影响的指标与申诉对象对不上的，草案为「维持」。
// 草案为「更正 + 剔除时段」（剔除时段通过校验、申诉对象不是争议统计或真实性）的，系统直接出结论（autoConcludeAppeal）；
// 其余（草案维持、要看卖家证据、对象是争议统计或真实性、剔除时段不合格）由运营出结论，一次生效。
// 同一卖家 7 天内反复申诉只在草案上标「反复出现」供参考，照常受理。
//
// 平台自身故障记录（只取平台侧原因，卖家自己的地址、代理、上游问题不算）：
//
//	egress        出站代理因「登记名单未同步 / 拉不到名单」拒绝该挂牌（egress_denied_logs reason = host_not_allowed、allowlist_unavailable）→ 成功率
//	engine_sync   该挂牌的引擎同步任务失败或重试 ≥ 3 次（engine_sync_tasks）→ 成功率
//	probe_budget  探针预算用完停测（risk_events probe_budget_exceeded），停到当天北京时间结束 → 抽检通过率
//	reconcile     增量对账两次完成之间超过 30 分钟（对账水位卡住，全平台）→ 计量一致率
var ruleAppealAccept = automation.Define(automation.Rule{Name: "trust_appeal.auto_accept", Version: 1, Desc: "卖家申诉提交后由系统受理并预填结论草案。",
	Label: "申诉提交即受理并预填结论草案"})

// reconcileStuckGap 是增量对账两次完成之间算「水位卡住」的间隔。
const reconcileStuckGap = 30 * time.Minute

// AppealFault 是一条平台自身故障记录。
type AppealFault struct {
	Kind      string    `json:"kind"` // egress / engine_sync / probe_budget / reconcile
	Label     string    `json:"label"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Count     int64     `json:"count"`
	Criterion string    `json:"criterion"` // 影响的等级指标
}

var faultLabels = map[string]string{"egress": "平台出口网络故障", "engine_sync": "平台服务同步故障", "probe_budget": "平台检测暂停",
	"reconcile": "平台对账延迟"}

var faultCriterion = map[string]string{"egress": CritSuccess, "engine_sync": CritSuccess, "probe_budget": CritSampling, "reconcile": CritMeter}

// AppealDraft 是系统预填的草案（trust_appeals.system_draft）。
type AppealDraft struct {
	Rule       string         `json:"rule"`
	Version    int            `json:"version"`
	Proposal   AppealProposal `json:"proposal"`
	Faults     []AppealFault  `json:"faults"`
	WindowDays int64          `json:"window_days"`
	Repeat     bool           `json:"repeat,omitempty"` // 反复出现（只作提示，照常受理）
	At         time.Time      `json:"at"`
}

// appealFaults 读申诉范围内近 windowDays 天的平台自身故障记录（按开始时间排序）。
func appealFaults(ctx context.Context, q db.Querier, seller int64, lid *int64, windowDays int64, now time.Time) ([]AppealFault, error) {
	from := now.Add(-time.Duration(windowDays) * 24 * time.Hour)
	var list []int64
	if lid != nil {
		list = []int64{*lid}
	} else {
		rows, err := q.Query(ctx, `SELECT id FROM listings WHERE seller_id = $1`, seller)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			list = append(list, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return PlatformFaults(ctx, q, list, from, now)
}

// PlatformFaults 返回这些挂牌在 [from, now) 内的平台自身故障记录（按开始时间排序；对账水位卡住是全平台的，列表为空也照查）。
// 申诉草案与采购可用率（剔除平台自身故障时段）共用同一口径。
func PlatformFaults(ctx context.Context, q db.Querier, list []int64, from, now time.Time) ([]AppealFault, error) {
	out := []AppealFault{}
	add := func(kind string, f, t time.Time, n int64) {
		if !f.Before(now) { // 时段上限之后才开始的故障不算（把考核期末尾当 now 传进来，下个月的故障不能剔到上个月最后一格）
			return
		}
		if t.After(now) {
			t = now
		}
		if f.Before(from) {
			f = from
		}
		if !t.After(f) {
			t = f.Add(5 * time.Minute)
			if t.After(now) {
				f, t = now.Add(-5*time.Minute), now
			}
		}
		out = append(out, AppealFault{Kind: kind, Label: faultLabels[kind], From: f.UTC(), To: t.UTC(), Count: n, Criterion: faultCriterion[kind]})
	}
	scan := func(kind, sql string, args ...any) error {
		rows, err := q.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f, t time.Time
			var n int64
			if err := rows.Scan(&f, &t, &n); err != nil {
				return err
			}
			add(kind, f, t, n)
		}
		return rows.Err()
	}
	if len(list) > 0 {
		strIDs := make([]string, len(list))
		for i, id := range list {
			strIDs[i] = ids.Format(ids.Listing, id)
		}
		if err := scan("egress", `SELECT min(e.created_at), max(e.created_at) + interval '5 minutes', count(*) FROM egress_denied_logs e
			WHERE e.created_at >= $2 AND e.created_at < $3 AND e.reason IN ('host_not_allowed', 'allowlist_unavailable')
			  AND (e.listing_id = ANY($1) OR e.asset_id IN (SELECT asset_id FROM listings WHERE id = ANY($1)))
			GROUP BY (e.created_at AT TIME ZONE 'Asia/Shanghai')::date`, list, from, now); err != nil {
			return nil, err
		}
		if err := scan("engine_sync", `SELECT created_at, GREATEST(updated_at, created_at + interval '5 minutes'), attempts::bigint FROM engine_sync_tasks
			WHERE object_id = ANY($1) AND created_at >= $2 AND created_at < $4 AND (status = $3 OR attempts >= 3)`, strIDs, from, enum.SyncFailed, now); err != nil {
			return nil, err
		}
		if err := scan("probe_budget", `SELECT min(created_at),
				((((min(created_at) AT TIME ZONE 'Asia/Shanghai')::date + 1)::timestamp) AT TIME ZONE 'Asia/Shanghai'), count(*)
			FROM risk_events WHERE rule_code = 'probe_budget_exceeded' AND subject_type = $2 AND subject_id = ANY($1) AND created_at >= $3 AND created_at < $4
			GROUP BY (created_at AT TIME ZONE 'Asia/Shanghai')::date`, list, enum.SubjectListing, from, now); err != nil {
			return nil, err
		}
	}
	if err := scan("reconcile", `SELECT prev, finished_at, 1::bigint FROM (
			SELECT finished_at, lag(finished_at) OVER (ORDER BY finished_at) AS prev FROM reconcile_runs
			WHERE kind = 1 AND finished_at IS NOT NULL AND finished_at >= $1) x
		WHERE prev IS NOT NULL AND prev < $3 AND finished_at - prev > $2`, from.Add(-reconcileStuckGap), reconcileStuckGap, now); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From.Before(out[j].From) })
	return out, nil
}

// buildAppealDraft 按故障记录给草案：有平台原因 → 更正 + 剔除最长的一段（不超过 7 天）；没有 → 维持。
func buildAppealDraft(target string, faults []AppealFault, windowDays int64, now time.Time) AppealDraft {
	d := AppealDraft{Rule: ruleAppealAccept.Name, Version: ruleAppealAccept.Version, Faults: faults, WindowDays: windowDays, At: now}
	if len(faults) == 0 {
		d.Proposal = AppealProposal{Decision: "maintain",
			Reason: fmt.Sprintf("系统核对：近 %d 天申诉范围内未发现平台故障记录，建议维持原结果。", windowDays)}
		return d
	}
	// 选最长的一段作为剔除时段，再把与它重叠的故障的指标都带上
	best := faults[0]
	for _, f := range faults[1:] {
		if f.To.Sub(f.From) > best.To.Sub(best.From) {
			best = f
		}
	}
	from, to := best.From, best.To
	if to.Sub(from) > MaxExcludeSpan {
		to = from.Add(MaxExcludeSpan)
	}
	kinds := map[string]bool{}
	var names []string
	crit := map[string]bool{}
	for _, f := range faults {
		if !kinds[f.Kind] {
			kinds[f.Kind] = true
			names = append(names, f.Label)
		}
		if f.From.Before(to) && f.To.After(from) {
			crit[f.Criterion] = true
		}
	}
	var criteria []string
	if target == "grade" {
		for _, k := range []string{CritSuccess, CritMeter, CritSampling} {
			if crit[k] {
				criteria = append(criteria, k)
			}
		}
	} else {
		allowed := appealPeriodCriteria(target, nil)
		for _, k := range allowed {
			if crit[k] {
				criteria = append(criteria, k)
			}
		}
		if len(criteria) == 0 {
			// 故障影响的指标与申诉对象对不上（或这类申诉不影响等级计算）：平台故障不是这一项的原因，草案维持
			d.Proposal = AppealProposal{Decision: "maintain",
				Reason: fmt.Sprintf("系统核对：近 %d 天申诉范围内的平台故障记录（%s）不影响「%s」，建议维持原结果。", windowDays, strings.Join(names, "、"), appealTargetLabels[target])}
			return d
		}
	}
	span := fmt.Sprintf("%s 至 %s", from.In(clock.Shanghai).Format("01-02 15:04"), to.In(clock.Shanghai).Format("01-02 15:04"))
	d.Proposal = AppealProposal{Decision: "correct", Recompute: true,
		Reason: fmt.Sprintf("系统核对：申诉范围内近 %d 天有 %d 条平台故障记录（%s），建议更正并剔除 %s（北京时间）的数据。",
			windowDays, len(faults), strings.Join(names, "、"), span),
		PublicNote: fmt.Sprintf("%s（北京时间）因平台故障（%s），该时段数据不计入。", span, strings.Join(names, "、"))}
	if len(criteria) > 0 {
		f, t := from, to
		d.Proposal.ExcludeFrom, d.Proposal.ExcludeTo, d.Proposal.ExcludeCriteria = &f, &t, criteria
	}
	// 草案也要过初审的校验（窗口、时长、指标）；剔除时段不合格就只留标注说明
	p := d.Proposal
	if validateProposal(&p, target, now, windowDays) != nil {
		d.Proposal.ExcludeFrom, d.Proposal.ExcludeTo, d.Proposal.ExcludeCriteria, d.Proposal.Recompute = nil, nil, nil, false
	} else {
		d.Proposal = p
	}
	return d
}

// autoAcceptAppeal 在提交申诉的事务里做：系统受理并预填草案；草案可直接生效的由系统出结论。
// 返回卖家等级是否因自动结论变化（调用方事务提交后清缓存）。
func (h *handlers) autoAcceptAppeal(ctx context.Context, tx pgx.Tx, id, seller int64, lid *int64, target, no string, deadline, now time.Time) (bool, error) {
	rules := LoadGradeRules(ctx, h.d.Settings)
	faults, err := appealFaults(ctx, tx, seller, lid, rules.WindowDays, now)
	if err != nil {
		return false, err
	}
	draft := buildAppealDraft(target, faults, rules.WindowDays, now)
	oid := ids.Format(TrustAppealKind, id)
	act := automation.Action{Rule: ruleAppealAccept, ObjectType: "trust_appeal", ObjectID: oid, RepeatKey: ids.Format(ids.User, seller), UserID: seller,
		AuditAction: "trust_appeal.accept",
		Basis: map[string]any{"faults": len(faults), "draft_decision": draft.Proposal.Decision, "window_days": rules.WindowDays,
			"reply_deadline": deadline}}
	rep, err := automation.Repeated(ctx, tx, h.d.Settings, ruleAppealAccept, act.RepeatKey, now)
	if err != nil {
		return false, err
	}
	draft.Repeat = rep.Over()
	b, _ := json.Marshal(draft)
	if _, err := tx.Exec(ctx, `UPDATE trust_appeals SET status = $2, handled_at = $3, auto_accepted = true, system_draft = $4, updated_at = $3 WHERE id = $1`,
		id, AppealProcessing, now, b); err != nil {
		return false, err
	}
	if err := writeAppealEventAs(ctx, tx, id, "accept", enum.ActorSystem, nil, "系统自动受理", map[string]any{"auto": true, "rule": ruleAppealAccept.Name}, now); err != nil {
		return false, err
	}
	act.Before, act.After = map[string]any{"status": "open"}, map[string]any{"status": "processing"}
	if _, err := automation.Done(ctx, tx, act, now); err != nil {
		return false, err
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: seller, Kind: notify.KindTrustAppeal, Title: "申诉已受理",
		Body: fmt.Sprintf("你对「%s」的申诉 %s 已受理，平台会在 %s（北京时间）前给出结论。", appealTargetLabels[target], no,
			deadline.In(clock.Shanghai).Format("2006-01-02 15:04")), Target: "/sell/grade?tab=appeals"}); err != nil {
		return false, err
	}
	return h.autoConcludeAppeal(ctx, tx, id, seller, lid, target, no, draft, rules, now)
}

// ruleAppealConclude：草案为「更正 + 剔除平台故障时段」且依据充分的，系统直接出结论。
var ruleAppealConclude = automation.Define(automation.Rule{Name: "trust_appeal.auto_conclude", Version: 1,
	Desc:  "申诉范围内有平台自身故障记录、且故障影响的指标正是申诉对象对应的指标时，系统按草案直接更正并剔除该时段（最长 7 天），重算卖家等级；争议统计、真实性申诉和其余情况由运营出结论。",
	Label: "申诉平台故障时段自动更正"})

// autoConcludeTargets 不由系统直接出结论的申诉对象：争议统计（买家退款统计）、真实性（要看证据）。
var noAutoConcludeTargets = map[string]bool{"dispute": true, "authenticity": true}

// autoConcludeAppeal 在系统受理之后判断草案能否直接生效：更正、带剔除时段（buildAppealDraft 已按初审同一套校验过）、对象不是争议统计或真实性。
// 同一卖家、同一对象的同一段平台故障已经更正过的，不再自动更正（卖家反复提交同一条只会不停重算、重复公示；留给运营看）。
// 不满足的留给运营，不做任何事。
func (h *handlers) autoConcludeAppeal(ctx context.Context, tx pgx.Tx, id, seller int64, lid *int64, target, no string, draft AppealDraft,
	rules GradeRules, now time.Time) (bool, error) {
	p := draft.Proposal
	if p.Decision != "correct" || p.ExcludeFrom == nil || noAutoConcludeTargets[target] {
		return false, nil
	}
	if validateProposal(&p, target, now, rules.WindowDays) != nil {
		return false, nil
	}
	var lidArg any
	if lid != nil {
		lidArg = *lid
	}
	var dup bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trust_appeals WHERE seller_id = $1 AND target = $2
			AND listing_id IS NOT DISTINCT FROM $3::bigint AND status = $4 AND exclude_from IS NOT NULL
			AND exclude_from < $6 AND exclude_to > $5 AND id <> $7)`,
		seller, target, lidArg, AppealCorrected, p.ExcludeFrom, p.ExcludeTo, id).Scan(&dup); err != nil {
		return false, err
	}
	if dup {
		return false, nil
	}
	x, err := lockAppeal(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if x.status != AppealProcessing {
		return false, nil
	}
	changed, err := h.applyAppealConclusion(ctx, tx, id, x, p, 0, "", rules, now)
	if err != nil {
		return false, err
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleAppealConclude, ObjectType: "trust_appeal", ObjectID: ids.Format(TrustAppealKind, id),
		UserID: seller, AuditAction: "trust_appeal.conclude",
		Basis: map[string]any{"faults": len(draft.Faults), "exclude_from": p.ExcludeFrom, "exclude_to": p.ExcludeTo, "exclude_criteria": p.ExcludeCriteria,
			"target": target, "appeal_no": no},
		Before: map[string]any{"status": "processing"}, After: map[string]any{"status": appealStatusCodes[AppealCorrected], "decision": p.Decision}}, now)
	return changed, err
}
