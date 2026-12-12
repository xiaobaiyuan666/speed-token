package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/wallet"
)

// 退款与异常单自动处理（第二步）。
//
//	payment.refund_auto    在途结算完、进入待审核的退款单逐张判一次（auto_checked_at）：在线渠道、非重点审核、可退 ≤ refund_auto_max、
//	                           无未结争议、无欠款、近 30 天无风控事件与关联（含观察名单）、对应充值未开票（上线前恒为真）、
//	                           近 30 天自动退合计 + 本笔 ≤ 2 × refund_auto_max、7 天内没改过手机号和登录密码，再过「反复出现」与单日熔断
//	                           → 系统直接调渠道原路退（auto_rule）；任何一项不满足写 manual_reason 留给财务。
//	                           规则内置（没有开关）；重点审核只有「30 天内退款次数」一项转人工，「充值后短时间内全额退」仍整笔扣回赠送、
//	                           但不再挡自动退；当天熔断转人工的单子，北京时间次日由本任务自动重新判定一次（仍超限才留给财务）。
//	payment.refund_retry   渠道明确失败且类别可重试的（FailRefund 里排 next_retry_at：1、5、30 分钟），到点系统沿用原退款单号重试，
//	                           3 次仍失败只转人工；不可重试的直接转人工，管理端给出建议的线下退法。结果不明（unavailable）照旧留在退款中。
//	payment.abnormal_auto  异常单逐张判一次（abnormal_auto_at）：关单后到账且实收 = 订单额、限额复核（同事务锁用户行）通过 → 自动补单入账；
//	                           金额不符、超限 → 自动调渠道原路全额退（kind 1 退回单，auto_rule）；对公、实收非整分、没有渠道流水号 → 人工。
//	同一任务               重复支付待退回的记录按多出来那一笔的渠道流水号自动原路退回（绝不退原订单那笔），失败转人工。
//
// 原路退回（②）不计单日熔断：钱从没进过钱包、只退回原付款账户，没有被刷走的风险。
// 原路退回「反复出现」只写一条风控告警（RuleReturnRepeated），钱照样退回原付款账户——留着不退反而是平台占着买家的钱；
// 原路退回的渠道失败与退款单同口径按 1、5、30 分钟自动重试（RunRefundRetries），3 次仍失败或不可重试的才转人工。

var (
	ruleRefundAuto = automation.Define(automation.Rule{Name: "recharge_refund.auto_approve", Version: 1, Desc: "小额在线退款（不超过「自动退款单笔上限」，且非重点审核、无争议欠款与风控事项）由系统直接原路退回，无需财务审核。",
		Label: "小额在线退款系统直接原路退", Fund: true, Breaker: automation.BreakerRefund})
	ruleRefundRetry = automation.Define(automation.Rule{Name: "recharge_refund.auto_retry", Version: 1, Desc: "渠道退款因可重试原因失败（如商户余额不足、渠道未受理）时，按 1、5、30 分钟自动重试 3 次，仍失败转人工。",
		Label: "渠道退款可重试的失败自动重试"})
	ruleAbnormalCredit = automation.Define(automation.Rule{Name: "recharge.abnormal_auto_credit", Version: 1, Desc: "关单后到账、实收金额等于订单金额且限额复核通过的异常单，系统自动补单入账。",
		Label: "关单后到账的异常单自动补单入账"})
	ruleAbnormalReturn = automation.Define(automation.Rule{Name: "recharge.abnormal_auto_return", Version: 1, Desc: "金额不符或超出限额的异常单，系统自动原路全额退回。",
		Label: "金额不符或超限的异常单自动原路退回", Fund: true})
	ruleDuplicateReturn = automation.Define(automation.Rule{Name: "recharge.duplicate_auto_return", Version: 1, Desc: "重复支付多出的款项，系统自动按原渠道退回，失败时转人工。",
		Label: "重复支付多出来的一笔自动原路退回", Fund: true})
)

// SettingRefundAutoMax 是单笔上限（微元，默认 500 元）。
const SettingRefundAutoMax = "refund_auto_max"

// RuleReturnRepeated 是原路退回「反复出现」时写的风控告警规则码（只告警，钱照样退回）。
const RuleReturnRepeated = "recharge_return_repeated"

// focusCountPrefix 是重点审核原因里「30 天内退款次数」那一类的前缀（focusFor 写、autoRefundReasons 认）。
const focusCountPrefix = "30 天内退款已 "

// 熔断转人工的两种 manual_reason：当天的会在北京时间次日由 payment.refund_auto 自动重新判定一次（breakerRecheck），
// 重新判定仍超限的写第二种，不再自动重判。
const (
	ManualBreakerRecheck = "已达当日自动退款上限，次日系统自动重新判定"
	manualBreakerTwice   = "已达当日自动退款上限（次日重新判定仍超限），转人工审核"
)

// refundRetryBackoff 是第 1、2、3 次自动重试前的等待（与 FailRefund 的 SQL 同口径）。
var refundRetryBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// RefundRetryable 判断渠道明确失败的类别能否原单号重试：
//
//	可重试：insufficient_funds 商户号余额不足（补足后可退）、not_found 渠道没受理这笔退款、refund_failed / channel_refund_failed 渠道没给出具体原因的失败
//	不可重试：trade_not_found 渠道没有这笔交易、account_abnormal 买家账户异常或已注销、rejected 请求不被接受（如超过退款期）、closed 退款关闭、
//	          channel_not_ready 渠道没接退款
//
// 网络、超时、渠道繁忙（unavailable）是「结果不明」，不在这里：照留在退款中等回调或查退款，不能直接重发。
func RefundRetryable(category string) bool {
	switch category {
	case "insufficient_funds", "not_found", "refund_failed", "channel_refund_failed":
		return true
	}
	return false
}

// failSuggestion 是渠道退款转人工时给财务的建议（不能重试的给线下退法）。
func failSuggestion(failed bool, category *string) *string {
	if !failed || category == nil {
		return nil
	}
	var s string
	switch *category {
	case "insufficient_funds":
		s = "商户号余额不足：补足商户号余额后点「重试」（系统已按 1、5、30 分钟自动重试过的，仍不行再人工处理）"
	case "account_abnormal", "closed":
		s = "买家原付款账户异常或已注销，渠道退不回去：联系买家提供本人同名银行卡，网银转账退回后在后台登记"
	case "rejected":
		s = "渠道不接受这笔退款（常见是超过渠道退款期限）：联系买家提供本人同名银行卡，网银转账退回后在后台登记"
	case "trade_not_found":
		s = "渠道查不到这笔交易：先在商户后台核对原交易，确认后在商户后台退回或网银转账退回，再在后台登记"
	case "channel_not_ready":
		s = "退款渠道还没接入：在商户后台退回后在后台登记"
	default:
		s = "渠道退款失败：可点「重试」（沿用原退款单号，不会重复退）；多次失败请在商户后台核对后处理"
	}
	return &s
}

func ruleLabel(rule *string) *string {
	if rule == nil {
		return nil
	}
	l := automation.Label(*rule)
	return &l
}

// ---- 小额在线退款系统直接原路退 ----

// RunAutoRefunds 是任务 payment.refund_auto 的一轮：返回系统直接发起原路退的张数。
func (s *Service) RunAutoRefunds(ctx context.Context) (int, error) {
	if err := s.breakerRecheck(ctx); err != nil {
		return 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM recharge_refunds WHERE status = $1 AND auto_checked_at IS NULL AND channel_error IS NULL
		ORDER BY settled_at NULLS FIRST, id LIMIT 100`, enum.RefundReviewing)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		ok, err := s.autoRefundOne(ctx, id)
		if err != nil {
			s.log().Warn("payment: 自动退款判定失败，留给财务", "refund_id", id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// breakerRecheck：前一天（北京）因熔断转人工、只差熔断这一条的退款单，清掉 auto_checked_at 让本任务重新判定一次。
// 熔断按北京自然日恢复，当天转出的单子当天不重判。
func (s *Service) breakerRecheck(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `UPDATE recharge_refunds SET auto_checked_at = NULL, manual_reason = NULL
		WHERE status = $1 AND channel_error IS NULL AND manual_reason = $2 AND auto_checked_at < $3`,
		enum.RefundReviewing, ManualBreakerRecheck, automation.BeijingDayStart(s.now()))
	return err
}

// autoRefundReasons 逐条核对的条件，返回不满足的原因与写进审计的依据。
func (s *Service) autoRefundReasons(ctx context.Context, tx pgx.Tx, f *Refund, o *Order, now time.Time) ([]string, map[string]any, error) {
	var why []string
	amount := int64(0)
	if f.RefundableAmount != nil {
		amount = *f.RefundableAmount
	}
	max := s.setting(ctx, SettingRefundAutoMax, 500_000_000)
	basis := map[string]any{"refundable_micros": amount, "refund_auto_max_micros": max, "channel": enum.PayChannel(o.Channel).Code(),
		"focus_review": f.FocusReview, "order_invoiced": false}
	if o.Channel != enum.ChannelWechat && o.Channel != enum.ChannelAlipay {
		why = append(why, "不是微信 / 支付宝在线充值（对公转账退款要财务网银退回）")
	}
	// 重点审核只有「30 天内退款次数」转人工；「充值后短时间内全额退」照样整笔扣回赠送（giftClawEstimate），不挡自动退
	if f.FocusReview && f.FocusReason != nil && strings.HasPrefix(*f.FocusReason, focusCountPrefix) {
		why = append(why, "重点审核："+*f.FocusReason)
	}
	// 「退回全部」拆出来的同一批按一次申请算——单笔上限与 30 天合计都用这一批的合计（不能靠拆单绕过上限）
	total, siblings := amount, []string{}
	if f.BatchNo != nil {
		rows, err := tx.Query(ctx, `SELECT refund_no, COALESCE(refundable_amount, requested_amount) FROM recharge_refunds
			WHERE batch_no = $1 AND id <> $2 AND status NOT IN ($3, $4)`, *f.BatchNo, f.ID, enum.RefundCanceled, enum.RefundRejected)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var no string
			var a int64
			if err := rows.Scan(&no, &a); err != nil {
				rows.Close()
				return nil, nil, err
			}
			siblings, total = append(siblings, no), total+a
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		basis["batch_no"], basis["batch_total_micros"] = *f.BatchNo, total
	}
	if amount <= 0 {
		why = append(why, "可退金额为 0")
	} else if total > max {
		what := "可退"
		if f.BatchNo != nil {
			what = "这一批退回全部合计"
		}
		why = append(why, fmt.Sprintf("%s ¥%s 超过系统直接退款上限 ¥%s", what, money.FormatYuan(money.Micros(total), 2), money.FormatYuan(money.Micros(max), 2)))
	}
	open, err := hasOpenDispute(ctx, tx, f.UserID)
	if err != nil {
		return nil, nil, err
	}
	basis["open_dispute"] = open
	if open {
		why = append(why, "有未结争议")
	}
	w, err := wallet.Get(ctx, tx, f.UserID)
	if err != nil {
		return nil, nil, err
	}
	basis["debt_micros"] = w.Debt()
	if w.CashRefundable < 0 || w.Debt() > 0 {
		why = append(why, "有欠款")
	}
	since := now.Add(-30 * 24 * time.Hour)
	var riskN int64
	var grouped, suspect bool
	if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM risk_events WHERE subject_type = $1 AND subject_id = $2 AND created_at > $3 AND status <> 3 AND rule_code <> $4),
			EXISTS (SELECT 1 FROM account_group_members m JOIN account_groups g ON g.id = m.group_id WHERE m.node_kind = 1 AND m.node_id = $2 AND g.status = 1),
			EXISTS (SELECT 1 FROM account_suspects WHERE (user_a = $2 OR user_b = $2) AND status IN (1, 2))`,
		enum.SubjectUser, f.UserID, since, automation.RuleBreakerTripped).Scan(&riskN, &grouped, &suspect); err != nil {
		return nil, nil, err
	}
	basis["risk_events_30d"], basis["account_group"], basis["account_suspect"] = riskN, grouped, suspect
	if riskN > 0 {
		why = append(why, fmt.Sprintf("近 30 天有 %d 条风控事件", riskN))
	}
	if grouped || suspect {
		why = append(why, "命中关联账户（含疑似关联观察名单）")
	}
	var auto30 int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM auto_actions WHERE rule = $1 AND user_id = $2 AND outcome = $3 AND created_at > $4
		AND object_id <> ALL($5)`,
		ruleRefundAuto.Name, f.UserID, automation.OutcomeDone, since, siblings).Scan(&auto30); err != nil {
		return nil, nil, err
	}
	basis["auto_refund_30d_micros"] = auto30
	if auto30+total > 2*max {
		why = append(why, fmt.Sprintf("近 30 天系统已直接退 ¥%s，加本笔超过 ¥%s", money.FormatYuan(money.Micros(auto30), 2), money.FormatYuan(money.Micros(2*max), 2)))
	}
	var pwdChanged, phoneChanged bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(u.password_changed_at > u.created_at + interval '1 minute' AND u.password_changed_at > $2, false),
			EXISTS (SELECT 1 FROM audit_logs a WHERE a.object_type = 'user' AND a.object_id = $3 AND a.action LIKE '%phone%' AND a.created_at > $2)
		FROM users u WHERE u.id = $1`, f.UserID, now.Add(-7*24*time.Hour), ids.Format(ids.User, f.UserID)).Scan(&pwdChanged, &phoneChanged); err != nil {
		return nil, nil, err
	}
	basis["password_changed_7d"], basis["phone_changed_7d"] = pwdChanged, phoneChanged
	if pwdChanged || phoneChanged {
		why = append(why, "账号 7 天内改过登录密码或手机号")
	}
	return why, basis, nil
}

// autoRefundOne 判一张退款单；通过的在事务里置 PROCESSING（记规则、熔断额度），事务外调渠道。
func (s *Service) autoRefundOne(ctx context.Context, id int64) (bool, error) {
	var f *Refund
	var o *Order
	var go_ bool
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		go_ = false
		var err error
		if f, err = lockRefund(ctx, tx, "id = $1", id); err != nil {
			return err
		}
		var checked *time.Time
		if err := tx.QueryRow(ctx, `SELECT auto_checked_at FROM recharge_refunds WHERE id = $1`, id).Scan(&checked); err != nil {
			return err
		}
		if f.Status != enum.RefundReviewing || f.ChannelError != nil || checked != nil {
			return nil
		}
		if o, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, f.OrderID)); err != nil {
			return err
		}
		manual := func(reason string) error {
			_, err := tx.Exec(ctx, `UPDATE recharge_refunds SET auto_checked_at = $2, manual_reason = $3 WHERE id = $1`, id, now, reason)
			return err
		}
		why, basis, err := s.autoRefundReasons(ctx, tx, f, o, now)
		if err != nil {
			return err
		}
		if len(why) > 0 {
			return manual(strings.Join(why, "；"))
		}
		amount := *f.RefundableAmount
		act := automation.Action{Rule: ruleRefundAuto, ObjectType: "recharge_refund", ObjectID: f.RefundNo, RepeatKey: "user:" + ids.Format(ids.User, f.UserID),
			UserID: f.UserID, Amount: amount, Basis: basis, AuditAction: "recharge_refund.approve",
			Before: map[string]any{"status": "reviewing"}, After: map[string]any{"status": "processing", "refundable_micros": amount}}
		rep, err := automation.Repeated(ctx, tx, s.Settings, ruleRefundAuto, act.RepeatKey, now)
		if err != nil {
			return err
		}
		// 同一批「退回全部」是一次申请，批里已有系统直接退过的，这一张不再算一次「反复出现」
		var sameBatch bool
		if f.BatchNo != nil {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recharge_refunds WHERE batch_no = $1 AND id <> $2 AND auto_rule = $3)`,
				*f.BatchNo, f.ID, ruleRefundAuto.Name).Scan(&sameBatch); err != nil {
				return err
			}
		}
		if rep.Over() && !sameBatch {
			if err := automation.Escalate(ctx, tx, act, rep, now); err != nil {
				return err
			}
			return manual(fmt.Sprintf("反复出现：%d 天内系统已给这个买家直接退款 %d 次", rep.WindowDays, rep.Count))
		}
		ok, err := automation.Reserve(ctx, tx, s.Settings, act, now)
		if err != nil {
			return err
		}
		if !ok {
			var prev *string
			if err := tx.QueryRow(ctx, `SELECT manual_reason FROM recharge_refunds WHERE id = $1`, id).Scan(&prev); err != nil {
				return err
			}
			// 次日重新判定（breakerRecheck 清掉了 manual_reason）的单子看审计里有没有过熔断转人工：有就不再重判
			var tripped bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auto_actions WHERE rule = $1 AND object_type = 'recharge_refund' AND object_id = $2
				AND outcome = $3 AND created_at < $4)`, ruleRefundAuto.Name, f.RefundNo, automation.OutcomeTripped, automation.BeijingDayStart(now)).Scan(&tripped); err != nil {
				return err
			}
			if tripped {
				return manual(manualBreakerTwice)
			}
			return manual(ManualBreakerRecheck)
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, auto_rule = $3, auto_checked_at = $4, channel_error = NULL WHERE id = $1`,
			id, enum.RefundProcessing, ruleRefundAuto.Name, now); err != nil {
			return err
		}
		if _, err := automation.Done(ctx, tx, act, now); err != nil {
			return err
		}
		go_ = true
		return nil
	})
	if err != nil || !go_ {
		return false, err
	}
	_, err = s.dispatchRefund(ctx, o, f, "")
	return true, err
}

// ---- 渠道退款可重试的失败自动重试 ----

// RunRefundRetries 是任务 payment.refund_retry 的一轮：到点的自动重试（FailRefund / failReturn 排的 next_retry_at），
// 退款单与原路退回单都在这里。返回重试张数。
func (s *Service) RunRefundRetries(ctx context.Context) (int, error) {
	n, err := s.retryReturns(ctx)
	if err != nil {
		return n, err
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM recharge_refunds WHERE status = $1 AND channel_error IS NOT NULL AND next_retry_at <= $2
		ORDER BY next_retry_at LIMIT 100`, enum.RefundReviewing, s.now())
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return n, err
	}
	for _, id := range list {
		ok, err := s.retryRefundOne(ctx, id)
		if err != nil {
			s.log().Warn("payment: 自动重试退款失败", "refund_id", id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// retryReturns 是原路退回单的自动重试：退回失败、可重试、到点的沿用同一退回单号再调渠道（渠道侧幂等）。
func (s *Service) retryReturns(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT id FROM recharge_returns WHERE status = $1 AND next_retry_at <= $2 ORDER BY next_retry_at LIMIT 100`,
		ReturnFailed, s.now())
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		var go_ bool
		now := s.now()
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			go_ = false
			rt, err := getReturn(ctx, tx, `r.id = $1`, id, true)
			if err != nil {
				return err
			}
			var next *time.Time
			var retries int16
			if err := tx.QueryRow(ctx, `SELECT next_retry_at, retry_count FROM recharge_returns WHERE id = $1`, id).Scan(&next, &retries); err != nil {
				return err
			}
			if rt.Status != ReturnFailed || next == nil || next.After(now) {
				return nil
			}
			cat := ""
			if rt.ChannelError != nil {
				cat = *rt.ChannelError
			}
			if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, channel_error = NULL, next_retry_at = NULL, retry_count = retry_count + 1,
				updated_at = $3 WHERE id = $1`, id, ReturnProcessing, now); err != nil {
				return err
			}
			k := int(retries) + 1
			if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleRefundRetry, ObjectType: "recharge_return", ObjectID: rt.ReturnNo, UserID: rt.UserID,
				Amount: rt.Amount, AuditAction: "recharge_return.retry", Before: map[string]any{"status": "failed", "channel_error": cat},
				After: map[string]any{"status": "processing"},
				Basis: map[string]any{"channel_error": cat, "retry_no": k, "retry_max": len(refundRetryBackoff),
					"waited": refundRetryBackoff[min(k, len(refundRetryBackoff))-1].String()}}, now); err != nil {
				return err
			}
			go_ = true
			return nil
		})
		if err == nil && go_ {
			_, err = s.sendReturn(ctx, id)
			n++
		}
		if err != nil {
			s.log().Warn("payment: 原路退回自动重试失败", "return_id", id, "err", err)
		}
	}
	return n, nil
}

func (s *Service) retryRefundOne(ctx context.Context, id int64) (bool, error) {
	var f *Refund
	var o *Order
	var go_ bool
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		go_ = false
		var err error
		if f, err = lockRefund(ctx, tx, "id = $1", id); err != nil {
			return err
		}
		if f.Status != enum.RefundReviewing || f.ChannelError == nil || f.NextRetryAt == nil || f.NextRetryAt.After(now) {
			return nil
		}
		// 与财务「重试」同样的前置：出现未结争议或欠款就不再自动重试，留给财务
		open, err := hasOpenDispute(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		w, err := wallet.Get(ctx, tx, f.UserID)
		if err != nil {
			return err
		}
		if open || w.CashRefundable < 0 {
			_, err := tx.Exec(ctx, `UPDATE recharge_refunds SET next_retry_at = NULL, manual_reason = $2 WHERE id = $1`, id, "自动重试前发现未结争议或欠款，转人工")
			return err
		}
		if o, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, f.OrderID)); err != nil {
			return err
		}
		n := int(f.RetryCount) + 1
		if _, err := tx.Exec(ctx, `UPDATE recharge_refunds SET status = $2, channel_error = NULL, next_retry_at = NULL, retry_count = retry_count + 1,
			auto_rule = COALESCE(auto_rule, $3) WHERE id = $1`, id, enum.RefundProcessing, ruleRefundRetry.Name); err != nil {
			return err
		}
		amount := int64(0)
		if f.RefundableAmount != nil {
			amount = *f.RefundableAmount
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleRefundRetry, ObjectType: "recharge_refund", ObjectID: f.RefundNo, UserID: f.UserID,
			Amount: amount, AuditAction: "recharge_refund.retry", Before: map[string]any{"status": "reviewing", "channel_error": *f.ChannelError},
			After: map[string]any{"status": "processing"},
			Basis: map[string]any{"channel_error": *f.ChannelError, "retry_no": n, "retry_max": len(refundRetryBackoff),
				"waited": refundRetryBackoff[min(n, len(refundRetryBackoff))-1].String()}}, now); err != nil {
			return err
		}
		go_ = true
		return nil
	})
	if err != nil || !go_ {
		return false, err
	}
	_, err = s.dispatchRefund(ctx, o, f, "")
	return true, err
}

// ---- 充值异常单；第二步：重复支付自动原路退 ----

// RunAbnormalAuto 是任务 payment.abnormal_auto 的一轮：先处理异常订单，再处理重复支付待退回。返回系统处理的笔数。
func (s *Service) RunAbnormalAuto(ctx context.Context) (int, error) {
	n := 0
	{
		// 按上次看过的时间轮转（没看过的排最前），暂不处理、不标记的单不会一直占着前 100 张。
		rows, err := s.DB.Query(ctx, `SELECT id FROM recharge_orders WHERE status = $1 AND abnormal_auto_at IS NULL
			ORDER BY abnormal_auto_tried_at NULLS FIRST, created_at LIMIT 100`, enum.RechargeAbnormal)
		if err != nil {
			return 0, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return 0, err
		}
		if _, err := s.DB.Exec(ctx, `UPDATE recharge_orders SET abnormal_auto_tried_at = $2 WHERE id = ANY($1)`, list, s.now()); err != nil {
			return 0, err
		}
		for _, id := range list {
			ok, err := s.autoAbnormalOne(ctx, id)
			if err != nil {
				s.log().Warn("payment: 异常单自动处理失败，留给财务", "order_id", id, "err", err)
				continue
			}
			if ok {
				n++
			}
		}
	}
	{
		rows, err := s.DB.Query(ctx, `SELECT r.id FROM recharge_returns r WHERE r.kind = $1 AND r.status = $2
			AND NOT EXISTS (SELECT 1 FROM auto_actions a WHERE a.object_type = 'recharge_return' AND a.object_id = r.return_no)
			ORDER BY r.created_at LIMIT 100`, ReturnKindDuplicate, ReturnPending)
		if err != nil {
			return n, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return n, err
		}
		for _, id := range list {
			ok, err := s.autoDuplicateOne(ctx, id)
			if err != nil {
				s.log().Warn("payment: 重复支付自动退回失败，留给财务", "return_id", id, "err", err)
				continue
			}
			if ok {
				n++
			}
		}
	}
	return n, nil
}

var abnormalReasonText = map[string]string{
	"amount_mismatch":              "实收与订单金额不符",
	"paid_after_close":             "订单关闭后才到账",
	"first_recharge_max_exceeded":  "超过首充上限",
	"kyc_required_amount_exceeded": "超过未实名累计上限",
	"wallet_balance_max_exceeded":  "超过单用户余额上限",
}

// alertReturnRepeated 是原路退回「反复出现」的处置：写一条风控告警（每个买家每天一条，依据进这笔自动动作的审计），
// 不转人工、钱照样原路退回——退回的是买家自己付的那一笔，留着不退只会让平台占着买家的钱。
func alertReturnRepeated(ctx context.Context, tx pgx.Tx, act automation.Action, rep automation.RepeatInfo, now time.Time) error {
	ev := rep.Basis()
	ev["rule"], ev["object"], ev["amount_micros"] = act.Rule.Name, act.ObjectType+":"+act.ObjectID, act.Amount
	ev["detail"] = fmt.Sprintf("%d 天内这个买家已被系统原路退回 %d 次，这一笔照样退回；请留意是否有人借充值试探渠道", rep.WindowDays, rep.Count)
	_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleReturnRepeated, SubjectType: enum.SubjectUser, SubjectID: act.UserID,
		Action: enum.RiskAlert, DedupeKey: "return_repeat:" + ids.Format(ids.User, act.UserID) + ":" + automation.BeijingDayStart(now).Format(time.DateOnly),
		Evidence: ev})
	return err
}

func (s *Service) autoAbnormalOne(ctx context.Context, id int64) (bool, error) {
	var returnID int64
	var credited bool
	var uid int64
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		returnID, credited = 0, false
		o, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		uid = o.UserID
		var done *time.Time
		if err := tx.QueryRow(ctx, `SELECT abnormal_auto_at FROM recharge_orders WHERE id = $1`, id).Scan(&done); err != nil {
			return err
		}
		if o.Status != enum.RechargeAbnormal || done != nil {
			return nil
		}
		mark := func(note string) error {
			_, err := tx.Exec(ctx, `UPDATE recharge_orders SET abnormal_auto_at = $2, abnormal_auto_note = $3 WHERE id = $1`, id, now, note)
			return err
		}
		var hasReturn bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recharge_returns WHERE order_id = $1 AND kind = $2)`, id, ReturnKindAbnormal).Scan(&hasReturn); err != nil {
			return err
		}
		if hasReturn {
			return mark("已人工发起原路退回")
		}
		paid := o.paidTotal()
		reason := ""
		if o.AbnormalReason != nil {
			reason = *o.AbnormalReason
		}
		switch {
		case o.Channel == enum.ChannelOffline:
			return mark("对公转账，由财务人工处理")
		case o.ChannelTradeNo == nil || *o.ChannelTradeNo == "":
			return mark("没有渠道流水号，由财务人工处理")
		case !money.IsFenMultiple(money.Micros(paid)) || paid <= 0:
			return mark("实收金额异常，需人工处理")
		}
		basis := map[string]any{"abnormal_reason": reason, "paid_micros": paid, "order_amount_micros": o.Amount, "channel": enum.PayChannel(o.Channel).Code()}
		repeatKey := "user:" + ids.Format(ids.User, o.UserID)
		toReturn := ""
		switch reason {
		case "paid_after_close":
			if paid != o.Amount {
				toReturn = "订单关闭后才到账且实收与订单金额不符"
				break
			}
			lim, err := s.recheckLimits(ctx, tx, o, paid)
			if err != nil {
				return err
			}
			basis["recheck_limits"] = map[bool]string{true: "pass", false: lim}[lim == ""]
			if lim != "" {
				toReturn = "订单关闭后才到账，限额复核不通过（" + abnormalReasonText[lim] + "）"
				break
			}
			act := automation.Action{Rule: ruleAbnormalCredit, ObjectType: "recharge_order", ObjectID: o.OrderNo, RepeatKey: repeatKey, UserID: o.UserID,
				Amount: paid, Basis: basis, AuditAction: "recharge.repair.credit", Before: map[string]any{"status": "abnormal", "abnormal_reason": reason},
				After: map[string]any{"status": "paid", "note": "系统自动补单入账"}}
			rep, err := automation.Repeated(ctx, tx, s.Settings, ruleAbnormalCredit, repeatKey, now)
			if err != nil {
				return err
			}
			if rep.Over() {
				if err := automation.Escalate(ctx, tx, act, rep, now); err != nil {
					return err
				}
				return mark(fmt.Sprintf("反复出现：%d 天内这个买家已有 %d 张关单后到账的单被系统补单，这张留给财务", rep.WindowDays, rep.Count))
			}
			paidAt := now
			if o.PaidAt != nil {
				paidAt = *o.PaidAt
			}
			if err := s.credit(ctx, tx, o, paid, *o.ChannelTradeNo, paidAt, nil); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET repair_note = $2 WHERE id = $1`, id, "系统自动补单入账（关单后到账，限额复核通过）"); err != nil {
				return err
			}
			if err := notifyPaid(ctx, tx, o, paid); err != nil {
				return err
			}
			if _, err := automation.Done(ctx, tx, act, now); err != nil {
				return err
			}
			credited = true
			return mark("系统自动补单入账")
		case "amount_mismatch":
			toReturn = abnormalReasonText[reason]
		case "first_recharge_max_exceeded", "kyc_required_amount_exceeded", "wallet_balance_max_exceeded":
			toReturn = abnormalReasonText[reason]
		default:
			return mark("需人工处理")
		}
		basis["return_reason"] = toReturn
		act := automation.Action{Rule: ruleAbnormalReturn, ObjectType: "recharge_order", ObjectID: o.OrderNo, RepeatKey: repeatKey, UserID: o.UserID,
			Amount: paid, Basis: basis, AuditAction: "recharge.repair.return", Before: map[string]any{"status": "abnormal", "abnormal_reason": reason}}
		rep, err := automation.Repeated(ctx, tx, s.Settings, ruleAbnormalReturn, repeatKey, now)
		if err != nil {
			return err
		}
		if rep.Over() {
			if err := alertReturnRepeated(ctx, tx, act, rep, now); err != nil {
				return err
			}
			basis["repeat_alerted"] = true
		}
		rid, no := ids.New(), ids.NewNo(ReturnNoPrefix)
		note := "系统自动原路退回：" + toReturn
		if _, err := tx.Exec(ctx, `INSERT INTO recharge_returns (id, return_no, order_id, user_id, kind, channel, channel_trade_no, amount, paid_at,
			payer_account_hash, status, note, handled_at, auto_rule) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			rid, no, o.ID, o.UserID, ReturnKindAbnormal, o.Channel, *o.ChannelTradeNo, paid, o.PaidAt, o.PayerAccountHash, ReturnProcessing, note, now,
			ruleAbnormalReturn.Name); err != nil {
			return err
		}
		act.After = map[string]any{"return_no": no, "amount_micros": paid, "channel_trade_no": *o.ChannelTradeNo, "note": note}
		if _, err := automation.Done(ctx, tx, act, now); err != nil {
			return err
		}
		returnID = rid
		return mark(note)
	})
	if err != nil {
		return false, err
	}
	if credited {
		wallet.NotifyChanged(ctx, s.Redis, uid)
		return true, nil
	}
	if returnID == 0 {
		return false, nil
	}
	_, err = s.sendReturn(ctx, returnID)
	return true, err
}

func (s *Service) autoDuplicateOne(ctx context.Context, id int64) (bool, error) {
	var go_ bool
	now := s.now()
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		go_ = false
		rt, err := getReturn(ctx, tx, `r.id = $1`, id, true)
		if err != nil {
			return err
		}
		if rt.Kind != ReturnKindDuplicate || rt.Status != ReturnPending {
			return nil
		}
		var orderTrade *string
		if err := tx.QueryRow(ctx, `SELECT channel_trade_no FROM recharge_orders WHERE id = $1 FOR UPDATE`, rt.OrderID).Scan(&orderTrade); err != nil {
			return err
		}
		repeatKey := "user:" + ids.Format(ids.User, rt.UserID)
		act := automation.Action{Rule: ruleDuplicateReturn, ObjectType: "recharge_return", ObjectID: rt.ReturnNo, RepeatKey: repeatKey, UserID: rt.UserID,
			Amount: rt.Amount, AuditAction: "recharge_return.start", Before: map[string]any{"status": "pending"},
			Basis: map[string]any{"channel_trade_no": rt.ChannelTradeNo, "order_channel_trade_no": orderTrade, "amount_micros": rt.Amount, "order_no": rt.OrderNo}}
		if orderTrade != nil && *orderTrade == rt.ChannelTradeNo {
			return errors.New("payment: 重复支付记录的流水号与订单本身相同，不能退") // 防御：绝不能退到原订单那笔（留在待退回给财务看）
		}
		rep, err := automation.Repeated(ctx, tx, s.Settings, ruleDuplicateReturn, repeatKey, now)
		if err != nil {
			return err
		}
		if rep.Over() {
			if err := alertReturnRepeated(ctx, tx, act, rep, now); err != nil {
				return err
			}
			act.Basis["repeat_alerted"] = true
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_returns SET status = $2, channel_error = NULL, note = COALESCE(note, $3), handled_at = $4, updated_at = $4,
			auto_rule = $5 WHERE id = $1`, rt.ID, ReturnProcessing, "系统自动原路退回多付的一笔", now, ruleDuplicateReturn.Name); err != nil {
			return err
		}
		act.After = map[string]any{"status": "processing", "amount_micros": rt.Amount, "channel_trade_no": rt.ChannelTradeNo}
		if _, err := automation.Done(ctx, tx, act, now); err != nil {
			return err
		}
		go_ = true
		return nil
	})
	if err != nil || !go_ {
		return false, err
	}
	_, err = s.sendReturn(ctx, id)
	return true, err
}
