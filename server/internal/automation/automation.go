// Package automation 是平台自动化的公共底座（自动化是流程本身，不是开关）。
//
// 全部规则内置、默认执行，管理端没有 auto_* 开关，「系统设置 › 自动化」只读列出系统内置规则
// （做了什么、处理了多少、最近一次）。金额上限、天数等阈值仍是系统设置参数。只有规则判定不了、超出限额或反复出现的「例外」才进人工待办。
//
//	Define       登记一条内置规则（规则名、版本、中文名、做了什么），写进审计与管理端「系统内置规则」清单
//	Enabled      恒为 true（规则没有开关）；只为存量调用点保留，新代码不要再调用
//	Done         记一条系统自动动作：auto_actions 一行 + 审计（actor=system、规则名、规则版本、命中依据），与业务写同一事务
//	Repeated     同一对象在 auto_repeat_window_days（7）天内被同类规则自动处理达到 auto_repeat_max（3）次，
//	             下一次转人工，调用方随后调 Escalate 记录并在待办标「反复出现」
//	Reserve      资金类单日总额熔断（refund / dispute_refund / settle 三组，北京自然日），超过当天其余转人工，
//	             记风控告警，第二天自然恢复
//	人工复核申请  用户对系统自动做出的不利结论申请人工复核（auto_review_requests），人工结论覆盖系统结论
//
// 取代原第 10 条「系统不能当四眼里的一只眼」：规则按事先定好的条件执行、全部留痕（auto_actions + 审计），本身就是流程，
// 不再要求每一单再由人确认；兜底靠单日熔断、反复出现转人工、每日不变式核对与用户的人工复核申请，不靠人逐单盯。
// 原每周 5% 资金类抽查（auto_sample_ratio_ppm）一并删除：单管理员下抽查人就是定规则的人，防不住什么。
// 系统动作 actor 固定为系统，auto_actions 不记 staff。
//
// 本包只依赖 platform、notify 与 risk/riskcore（风控告警），不依赖业务模块，业务模块可以直接引用。
package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

// Rule 是一条自动处理规则。
type Rule struct {
	Name    string // 规则名，如 risk.alert_recovered；写进审计 auto_rule
	Version int    // 规则版本：判断条件或阈值口径改了就加一
	Label   string // 中文名，管理端「系统自动」标签与「系统内置规则」清单
	Desc    string // 做了什么（「系统内置规则」清单的说明）；空 = 只显示中文名
	Fund    bool   // 资金类（auto_actions.fund，便于筛选；不再抽查）
	Breaker string // 计入哪一组单日熔断（BreakerRefund…），空 = 不计
	// Adverse 表示这条规则做出的是对受影响用户不利的结论（自动驳回、自动暂停、自动扣款等），用户可以申请人工复核（第 2 节第 9 条）。
	// 有利的处理（如自动受理申诉）不是结论，不开放复核申请。
	Adverse bool
}

// 动作结果（auto_actions.outcome）。
const (
	OutcomeDone    int16 = 1 // 系统已办
	OutcomeRepeat  int16 = 2 // 反复出现，转人工
	OutcomeTripped int16 = 3 // 单日熔断，转人工
)

// 资金类单日熔断的组（第 2 节第 8 条）。
const (
	BreakerRefund        = "refund"         // 充值退款自动退
	BreakerDisputeRefund = "dispute_refund" // 争议自动退款
	BreakerSettle        = "settle"         // 结算申请自动初审
)

// BreakerCapKeys 是各组熔断额的设置键（微元）。
var BreakerCapKeys = map[string]string{
	BreakerRefund:        "refund_auto_daily_total",
	BreakerDisputeRefund: "dispute_auto_refund_daily_total",
	BreakerSettle:        "settle_auto_daily_total",
}

// BreakerLabels 是各组的中文名。
var BreakerLabels = map[string]string{BreakerRefund: "充值退款自动退", BreakerDisputeRefund: "争议自动退款", BreakerSettle: "结算申请自动初审"}

// 设置键（默认值在迁移 20261116000001）。
const (
	SettingRepeatWindowDays = "auto_repeat_window_days" // 7
	SettingRepeatMax        = "auto_repeat_max"         // 3
)

// RuleBreakerTripped 是熔断触发时写的风控告警规则码。
const RuleBreakerTripped = "auto_breaker_tripped"

var (
	regMu sync.RWMutex
	reg   = map[string]Rule{}
)

// Define 登记一条规则（各包 init 或包级变量初始化时调用），用于管理端显示规则中文名。重复登记以最后一次为准。
func Define(r Rule) Rule {
	regMu.Lock()
	reg[r.Name] = r
	regMu.Unlock()
	return r
}

// Lookup 返回登记过的规则。
func Lookup(name string) (Rule, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	r, ok := reg[name]
	return r, ok
}

// Label 返回规则中文名；没登记返回规则名本身。
func Label(name string) string {
	if r, ok := Lookup(name); ok && r.Label != "" {
		return r.Label
	}
	return name
}

// Rules 返回全部登记的规则（按名称排序）。
func Rules() []Rule {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]Rule, 0, len(reg))
	for _, r := range reg {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// AdverseRuleNames 返回登记过的、做出不利结论的规则名（可申请人工复核）。
func AdverseRuleNames() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := []string{}
	for _, r := range reg {
		if r.Adverse {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Enabled 恒为 true：规则一律内置、没有开关（原 auto_* 开关已由迁移 20261202000101 删除）。
// 只为存量调用点编译通过而保留，各业务清理时把调用连同「关掉回到人工」的分支一起删掉；新代码不要再调用。
func Enabled(_ context.Context, _ *settings.Store, _ Rule) bool { return true }

// Action 是一次系统自动动作。
type Action struct {
	Rule       Rule
	ObjectType string // 业务对象（与审计同口径），如 risk_event、trust_appeal
	ObjectID   string // 对外 ID
	RepeatKey  string // 「反复出现」按什么算同一对象；空 = ObjectType:ObjectID
	UserID     int64  // 受影响的用户（申请人工复核时据此核对是本人的单子）；没有填 0
	Amount     int64  // 资金类的金额（微元）
	Basis      map[string]any

	// 审计：AuditAction 为空时用规则名
	AuditAction string
	Before      any
	After       any
}

func (a *Action) repeatKey() string {
	if a.RepeatKey != "" {
		return a.RepeatKey
	}
	return a.ObjectType + ":" + a.ObjectID
}

func (a *Action) auditAction() string {
	if a.AuditAction != "" {
		return a.AuditAction
	}
	return a.Rule.Name
}

func (a *Action) basis() map[string]any {
	if a.Basis == nil {
		return map[string]any{}
	}
	return a.Basis
}

func insertAction(ctx context.Context, q db.Querier, a *Action, outcome int16, now time.Time) (int64, error) {
	b, err := json.Marshal(a.basis())
	if err != nil {
		return 0, err
	}
	var uid, br any
	if a.UserID != 0 {
		uid = a.UserID
	}
	if a.Rule.Breaker != "" && outcome == OutcomeDone {
		br = a.Rule.Breaker
	}
	id := ids.New()
	_, err = q.Exec(ctx, `INSERT INTO auto_actions (id, rule, rule_version, object_type, object_id, repeat_key, user_id, outcome, amount, fund, breaker_group, basis, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		id, a.Rule.Name, a.Rule.Version, a.ObjectType, a.ObjectID, a.repeatKey(), uid, outcome, a.Amount, a.Rule.Fund && outcome == OutcomeDone, br, b, now)
	return id, err
}

// Done 记一条系统已办的自动动作（auto_actions + 审计），q 传业务事务。返回 auto_actions.id。
func Done(ctx context.Context, q db.Querier, a Action, now time.Time) (int64, error) {
	if a.Rule.Name == "" || a.ObjectType == "" || a.ObjectID == "" {
		return 0, fmt.Errorf("automation: 规则名与对象必填")
	}
	id, err := insertAction(ctx, q, &a, OutcomeDone, now)
	if err != nil {
		return 0, err
	}
	basis := a.basis()
	basis["auto_action_id"] = ids.Format(ids.AutoAction, id)
	return id, audit.Write(ctx, q, audit.Entry{Action: a.auditAction(), ObjectType: a.ObjectType, ObjectID: a.ObjectID, Before: a.Before, After: a.After,
		AutoRule: a.Rule.Name, AutoVersion: a.Rule.Version, AutoBasis: basis})
}

// RepeatInfo 是「反复出现」的判定结果。
type RepeatInfo struct {
	Count      int64 // 窗口内同类规则已自动处理的次数
	Max        int64
	WindowDays int64
}

// Over 表示这一次应转人工。
func (r RepeatInfo) Over() bool { return r.Max > 0 && r.Count >= r.Max }

// Basis 是写进审计的依据。
func (r RepeatInfo) Basis() map[string]any {
	return map[string]any{"repeat_count": r.Count, "repeat_max": r.Max, "repeat_window_days": r.WindowDays}
}

// RepeatParams 读窗口天数与次数上限（缺设置用 7 天、3 次）。
func RepeatParams(ctx context.Context, st *settings.Store) (windowDays, max int64) {
	windowDays, max = 7, 3
	if st == nil {
		return
	}
	if v, err := st.Int64(ctx, SettingRepeatWindowDays); err == nil && v > 0 && v <= 90 {
		windowDays = v
	}
	if v, err := st.Int64(ctx, SettingRepeatMax); err == nil && v >= 0 && v <= 100 {
		max = v
	}
	return
}

// Repeated 统计 repeatKey 在窗口内被 rule 自动处理（系统已办）的次数。repeatKey 为空时按 objectType:objectID。
// q 必须是业务事务：计数前按「规则名 + repeatKey」取事务级 advisory lock，同一对象的并发自动处理排队，
// 后一个能看到前一个提交的次数，不会一起判成「没超限」。
func Repeated(ctx context.Context, q db.Querier, st *settings.Store, rule Rule, repeatKey string, now time.Time) (RepeatInfo, error) {
	w, m := RepeatParams(ctx, st)
	info := RepeatInfo{Max: m, WindowDays: w}
	if m == 0 {
		return info, nil // 0 = 不限次数
	}
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "auto_repeat:"+rule.Name+":"+repeatKey); err != nil {
		return info, err
	}
	err := q.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = $1 AND repeat_key = $2 AND outcome = $3 AND created_at > $4`,
		rule.Name, repeatKey, OutcomeDone, now.Add(-time.Duration(w)*24*time.Hour)).Scan(&info.Count)
	return info, err
}

// Escalate 记一次「反复出现、转人工」的决定（auto_actions outcome=2 + 审计 automation.repeat_escalate）。
// 调用方负责把业务单子留在人工队列并标「反复出现」。
func Escalate(ctx context.Context, q db.Querier, a Action, info RepeatInfo, now time.Time) error {
	basis := a.basis()
	for k, v := range info.Basis() {
		basis[k] = v
	}
	a.Basis = basis
	if _, err := insertAction(ctx, q, &a, OutcomeRepeat, now); err != nil {
		return err
	}
	return audit.Write(ctx, q, audit.Entry{Action: "automation.repeat_escalate", ObjectType: a.ObjectType, ObjectID: a.ObjectID,
		After:    map[string]any{"note": fmt.Sprintf("%d 天内已被「%s」自动处理 %d 次，这一次转人工", info.WindowDays, a.Rule.Label, info.Count)},
		AutoRule: a.Rule.Name, AutoVersion: a.Rule.Version, AutoBasis: basis})
}

// BeijingDayStart 返回 t 所在北京自然日的 0 点（UTC）。
func BeijingDayStart(t time.Time) time.Time {
	d := t.In(clock.Shanghai)
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, clock.Shanghai).UTC()
}

// BreakerState 是一组熔断当天的情况。
type BreakerState struct {
	Group   string `json:"group"`
	Label   string `json:"label"`
	Cap     int64  `json:"cap_micros"`
	Used    int64  `json:"used_micros"` // 当天已自动处理的合计
	Tripped bool   `json:"tripped"`
}

// BreakerCap 读一组的熔断额；设置缺失返回 0（= 不允许自动处理，转人工）。
func BreakerCap(ctx context.Context, st *settings.Store, group string) int64 {
	key, ok := BreakerCapKeys[group]
	if !ok || st == nil {
		return 0
	}
	v, err := st.Int64(ctx, key)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// Breakers 返回三组熔断当天的情况（管理端展示用）。
func Breakers(ctx context.Context, q db.Querier, st *settings.Store, now time.Time) ([]BreakerState, error) {
	day := BeijingDayStart(now)
	out := []BreakerState{}
	for _, g := range []string{BreakerRefund, BreakerDisputeRefund, BreakerSettle} {
		s := BreakerState{Group: g, Label: BreakerLabels[g], Cap: BreakerCap(ctx, st, g)}
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint,
				EXISTS (SELECT 1 FROM auto_breaker_trips WHERE breaker_group = $1 AND day = ($2 AT TIME ZONE 'Asia/Shanghai')::date)
			FROM auto_actions WHERE breaker_group = $1 AND outcome = 1 AND created_at >= $2`, g, day).Scan(&s.Used, &s.Tripped); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// Reserve 在业务事务里检查资金类单日熔断：当天（北京）这一组已自动处理的合计加上 a.Amount 不超过熔断额才返回 true，
// 调用方随后照常自动处理并调 Done（Done 会把金额计入这一组）。超过、或当天已熔断，返回 false：
// 记一条 outcome=3 的动作与审计；当天第一次熔断时另写 auto_breaker_trips 与一条风控告警（待办「自动处理熔断」）。
// 调用方把这一单转人工。同一组的检查用事务级 advisory lock 串行，防止并发把合计冲过熔断额。
func Reserve(ctx context.Context, q db.Querier, st *settings.Store, a Action, now time.Time) (bool, error) {
	g := a.Rule.Breaker
	if g == "" {
		return true, nil
	}
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "auto_breaker:"+g); err != nil {
		return false, err
	}
	day := BeijingDayStart(now)
	cap := BreakerCap(ctx, st, g)
	var used int64
	var tripped bool
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint,
			EXISTS (SELECT 1 FROM auto_breaker_trips WHERE breaker_group = $1 AND day = ($2 AT TIME ZONE 'Asia/Shanghai')::date)
		FROM auto_actions WHERE breaker_group = $1 AND outcome = 1 AND created_at >= $2`, g, day).Scan(&used, &tripped); err != nil {
		return false, err
	}
	if !tripped && used+a.Amount <= cap {
		return true, nil
	}
	basis := a.basis()
	basis["breaker_group"], basis["daily_used_micros"], basis["daily_cap_micros"], basis["amount_micros"] = g, used, cap, a.Amount
	a.Basis = basis
	if _, err := insertAction(ctx, q, &a, OutcomeTripped, now); err != nil {
		return false, err
	}
	if err := audit.Write(ctx, q, audit.Entry{Action: "automation.breaker_manual", ObjectType: a.ObjectType, ObjectID: a.ObjectID,
		After:    map[string]any{"note": fmt.Sprintf("「%s」当天自动处理合计已到熔断额，这一单转人工", BreakerLabels[g])},
		AutoRule: a.Rule.Name, AutoVersion: a.Rule.Version, AutoBasis: basis}); err != nil {
		return false, err
	}
	if !tripped {
		tag, err := q.Exec(ctx, `INSERT INTO auto_breaker_trips (breaker_group, day, total, cap, tripped_at)
			VALUES ($1, ($2 AT TIME ZONE 'Asia/Shanghai')::date, $3, $4, $5) ON CONFLICT DO NOTHING`, g, day, used, cap, now)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() == 1 && a.UserID != 0 {
			// 风控告警的对象必须是用户 / 资产 / 挂牌 / Key：取触发熔断的这一单的用户
			if _, _, err := riskcore.RecordEvent(ctx, q, riskcore.Event{RuleCode: RuleBreakerTripped, SubjectType: enum.SubjectUser, SubjectID: a.UserID,
				Action: enum.RiskAlert, DedupeKey: g + ":" + day.In(clock.Shanghai).Format(time.DateOnly),
				Evidence: map[string]any{"breaker_group": g, "label": BreakerLabels[g], "daily_used_micros": used, "daily_cap_micros": cap,
					"trigger_object": a.ObjectType + ":" + a.ObjectID, "detail": "当天其余单子转人工，北京时间次日 0 点自动恢复"}}); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}
