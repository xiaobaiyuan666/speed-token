package procurement

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 扣款生效：
//
//	供应商点「确认扣款」→ 立即生效（原有，人的动作）；7 天申辩期满未申辩 → 系统自动生效（原有，procurement.monitor 每分钟），
//	本条补：自动生效记 automation 动作与审计（操作人系统 + 规则 + 依据：申辩期限、到期时刻）；申辩期满前 24 小时给供应商发一次
//	「还有 24 小时，逾期未申辩将自动生效」提醒（po_deductions.remind_sent_at，只发一次）；卖家中心与管理端详情显示倒计时。
//	规则内置、没有开关，原来「开关关掉时财务点生效」的接口与待办已删除。
//	有申辩的照旧由财务裁定，系统不碰。
//	本条不是对供应商新增的不利结论（扣款经财务复核、申辩期是合同条款），不开放通用人工复核申请；申辩就是复核途径。
var ruleDeductionEffective = automation.Define(automation.Rule{Name: "po_deduction.auto_effective", Version: 1, Desc: "扣款单申辩期满、供应商未申辩的，系统按《平台采购协议》自动生效。",
	Label: "扣款单申辩期满未申辩自动生效"})

// remindBefore 是申辩期满前多久提醒供应商。
const remindBefore = 24 * time.Hour

// autoEffective 是 runStep2 第 1 步里的一张：开关开着时生效并记自动动作；关着什么都不做（留给财务）。返回是否生效。
func (s *Service) autoEffective(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, now time.Time) (bool, error) {
	dl := *d.AppealDeadline
	if err := s.makeEffective(ctx, tx, p, d, "申辩期满未申辩", now); err != nil {
		return false, err
	}
	_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleDeductionEffective, ObjectType: "po_deduction", ObjectID: ids.Format(ids.PODeduction, d.ID),
		UserID: p.SupplierID, Amount: d.Amount, AuditAction: "po_deduction.effective",
		Before: map[string]any{"status": enum.PODeductionStatus(enum.PODedNotified)},
		After: map[string]any{"status": enum.PODeductionStatus(enum.PODedEffective), "from_prepay_micros": d.FromPrepay, "from_payable_micros": d.FromPayable,
			"to_receivable_micros": d.ToReceivable},
		Basis: map[string]any{"appeal_deadline": dl, "appealed": false, "accepted": false, "amount_micros": d.Amount}}, now)
	return err == nil, err
}

// remindDue 给申辩期满前 24 小时内、还没提醒过的扣款单发提醒（每轮最多 200 张）。
func (s *Service) remindDue(ctx context.Context, now time.Time) error {
	rows, err := s.d.DB.Query(ctx, `SELECT id, po_id FROM po_deductions WHERE status = $1 AND remind_sent_at IS NULL
		AND appeal_deadline > $2 AND appeal_deadline <= $3 ORDER BY appeal_deadline LIMIT 200`, enum.PODedNotified, now, now.Add(remindBefore))
	if err != nil {
		return err
	}
	type pair struct{ id, po int64 }
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
		var x pair
		return x, r.Scan(&x.id, &x.po)
	})
	if err != nil {
		return err
	}
	for _, x := range due {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			p, err := GetPO(ctx, tx, x.po, false)
			if err != nil {
				return err
			}
			d, err := GetDeduction(ctx, tx, x.id, true)
			if err != nil {
				return err
			}
			if d.Status != enum.PODedNotified || d.RemindSentAt != nil || d.AppealDeadline == nil {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET remind_sent_at = $2 WHERE id = $1`, d.ID, now); err != nil {
				return err
			}
			tail := "逾期未申辩将自动生效"
			return notifySupplier2(ctx, tx, p, d, "平台采购扣款申辩期快到了",
				fmt.Sprintf("采购单 %s 的扣款 %s ¥%s 申辩期到 %s（北京时间），还剩不到 24 小时。如有异议请尽快到卖家中心「平台采购单」申辩，%s；确认无误也可以直接点「确认扣款」。",
					p.No, d.No, money.FormatYuan(money.Micros(d.Amount), 2), d.AppealDeadline.In(clock.Shanghai).Format("2006-01-02 15:04"), tail))
		})
		if err != nil {
			s.log().Error("procurement.monitor: 扣款申辩期提醒失败", "id", x.id, "err", err)
		}
	}
	return nil
}
