package procurement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 第二步的后台处理，挂在 procurement.monitor 每分钟一轮里：
//
//	每张执行中的单子（monitorOne）：验真 / 抽检认定掉包 → 自动生成待复核扣款单；采购对账单生成与逾期视为确认；
//	                                等级「暂停」→ 平台采购挂牌暂停并标「建议发起终止」；「观察」未复核 → 到期不顺延；按等级系数重算后超上限 → 下一批暂不转待付款。
//	收尾单子（已关闭 / 已取消）：剩余保证金退还批次；关单当月的采购对账单。
//	扣款单：申辩期满未申辩 → 生效。
//	供应商：有未结追偿应收或有 po_recovery 暂挂的，重算开放市场收入暂挂（新成交进来补挂、收回后解除）。

// runStep2 是 RunMonitor 的第二步部分（每项一个事务，单项失败只记日志）。
func (s *Service) runStep2(ctx context.Context, res *MonitorResult, now time.Time) error {
	var firstErr error
	keep := func(err error, what string, id int64) {
		if err == nil {
			return
		}
		s.log().Error("procurement.monitor: "+what, "id", id, "err", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	// 1. 申辩期满的扣款单生效
	rows, err := s.d.DB.Query(ctx, `SELECT id, po_id FROM po_deductions WHERE status = $1 AND appeal_deadline < $2 ORDER BY id`, enum.PODedNotified, now)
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
			p, err := GetPO(ctx, tx, x.po, true)
			if err != nil {
				return err
			}
			d, err := GetDeduction(ctx, tx, x.id, true)
			if err != nil {
				return err
			}
			if d.Status != enum.PODedNotified || d.AppealDeadline == nil || !now.After(*d.AppealDeadline) {
				return nil
			}
			// 自动生效记系统动作与审计（规则内置）
			ok, err := s.autoEffective(ctx, tx, p, d, now)
			if err != nil {
				return err
			}
			if ok {
				res.DeductionsEffective++
			}
			return nil
		})
		keep(err, "扣款单到期生效失败", x.id)
	}
	// 1b.：申辩期满前 24 小时提醒供应商
	keep(s.remindDue(ctx, now), "扣款申辩期提醒失败", 0)
	// 1c.：已确认、等供应商开票的采购对账单每 3 天提醒一次（超过 30 天才回到员工待办）
	keep(s.remindInvoices(ctx, now), "采购对账单开票提醒失败", 0)
	// 2. 收尾单子：保证金退还、关单当月对账单
	rows, err = s.d.DB.Query(ctx, `SELECT id FROM purchase_orders WHERE
		(status IN ($1, $2) AND deposit_received - deposit_used - deposit_refunded > 0)
		OR (status = $1 AND (payment_terms = $3 OR overage_allowed OR stmt_since IS NOT NULL) AND closed_at >= $4)
		OR EXISTS (SELECT 1 FROM po_statements st WHERE st.po_id = purchase_orders.id AND st.status = $5 AND st.confirm_deadline < $6)
		ORDER BY id`, enum.POClosed, enum.POCanceled, enum.POPostpay, now.AddDate(0, -2, 0), enum.POStmtPendingConfirm, now)
	if err != nil {
		return err
	}
	tail, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range tail {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			p, err := GetPO(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if p.Status == enum.POClosed || p.Status == enum.POCanceled {
				ok, err := ensureDepositRefund(ctx, tx, p, now)
				if err != nil {
					return err
				}
				if ok {
					res.DepositRefunds++
				}
			}
			n, err := s.statementsDue(ctx, tx, p, now)
			res.Statements += n
			return err
		})
		keep(err, "收尾采购单处理失败", id)
	}
	// 3. 追偿暂挂重算
	rows, err = s.d.DB.Query(ctx, `SELECT supplier_id FROM po_deductions WHERE status = $1 AND recovered < to_receivable
		UNION SELECT seller_id FROM settlement_entries WHERE hold_flags <> 0 AND (hold_flags & $2) <> 0`, enum.PODedEffective, enum.HoldPORecovery)
	if err != nil {
		return err
	}
	sups, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, uid := range sups {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error { return syncRecoveryHolds(ctx, tx, uid, now) })
		keep(err, "追偿暂挂重算失败", uid)
		if err == nil {
			res.HoldsSynced++
		}
	}
	return firstErr
}

// monitorStep2 是 monitorOne 里执行中单子的第二步处理（p 已加锁）。
func (s *Service) monitorStep2(ctx context.Context, tx pgx.Tx, p *PO, r *MonitorResult, now time.Time) error {
	n, err := scanSubstitution(ctx, tx, p, settingInt(ctx, s.d.Settings, "po_deduction_appeal_days", 7), now)
	if err != nil {
		return err
	}
	r.DeductionsAuto += n
	m, err := s.statementsDue(ctx, tx, p, now)
	r.Statements += m
	return err
}

// scanSubstitution：采购单上线以来，来源开放挂牌或平台采购挂牌有验真 / 抽检认定掉包（身份组失败，或灰区经人工不予放行；上架验真、变更验真不算），
// 且本单还没有对应扣款单的，自动生成掉包扣款单（灰区已经人工不予放行的直接通知供应商、进 days 天申辩期；
// 身份组失败、没有人判断过的留「待财务复核」确认一次）：认定时段 = 上一次身份验真通过（不早于上线）→ 认定的验真结束，采购成本全额扣回；
// 起点不早于本单已有掉包扣款单覆盖到的最晚时刻（连续几份认定报告之间没有通过的，不重复扣前面那段）。同一份报告按「报告 + 采购单」去重。
func scanSubstitution(ctx context.Context, tx pgx.Tx, p *PO, days int64, now time.Time) (int, error) {
	since := p.ActivatedAt
	if since == nil {
		since = p.GoingLiveAt
	}
	if since == nil {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT source_listing_id FROM purchase_order_items WHERE po_id = $1
		UNION SELECT platform_listing_id FROM purchase_order_items WHERE po_id = $1 AND platform_listing_id IS NOT NULL`, p.ID)
	if err != nil {
		return 0, err
	}
	lids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(lids) == 0 {
		return 0, err
	}
	rows, err = tx.Query(ctx, `SELECT r.id, r.finished_at, r.items->'groups'->'identity'->>'status' = 'gray' FROM verification_reports r
		WHERE r.listing_id = ANY($1) AND r.state = 3 AND r.trigger NOT IN ($2, $3) AND r.finished_at >= $4
		  AND COALESCE(r.decided_at, r.finished_at) >= $5
		  AND (r.items->'groups'->'identity'->>'status' = 'fail' OR (r.items->'groups'->'identity'->>'status' = 'gray' AND r.decision = $6))
		  AND NOT EXISTS (SELECT 1 FROM po_deductions d WHERE d.source_report_id = r.id AND d.po_id = $7)
		ORDER BY r.finished_at LIMIT 50`, lids, enum.TriggerListing, enum.TriggerChange, *since, now.Add(-7*24*time.Hour), enum.ApprovalRejected, p.ID)
	if err != nil {
		return 0, err
	}
	type rep struct {
		id    int64
		at    time.Time
		human bool // 灰区经人工不予放行（已经有人判断过）
	}
	reps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rep, error) {
		var x rep
		return x, r.Scan(&x.id, &x.at, &x.human)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, x := range reps {
		var lastPass *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(finished_at) FROM verification_reports WHERE listing_id = ANY($1) AND state = 3 AND finished_at < $2
			AND items->'groups'->'identity'->>'status' = 'pass'`, lids, x.at).Scan(&lastPass); err != nil {
			return n, err
		}
		from := *since
		if lastPass != nil && lastPass.After(from) {
			from = *lastPass
		}
		// 不重复扣同一段成本：从本单已有掉包扣款单（驳回、撤销的除外）覆盖到的最晚时刻之后算起
		var covered *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(period_to) FROM po_deductions WHERE po_id = $1 AND rule = $2 AND status NOT IN ($3, $4) AND period_from < $5`,
			p.ID, enum.PODedSubstitution, enum.PODedRejected, enum.PODedWithdrawn, x.at).Scan(&covered); err != nil {
			return n, err
		}
		if covered != nil && covered.After(from) {
			from = *covered
		}
		if !x.at.After(from) {
			continue // 这段已被之前的掉包扣款单覆盖（报告仍在 7 天窗口内，之后不再看）
		}
		c, err := calcDeduction(ctx, tx, p, enum.PODedSubstitution, from, x.at, DeductionInputs{}, now)
		if err != nil {
			return n, err
		}
		if c.Amount <= 0 {
			continue // 认定时段没有采购成本，不生成（报告仍在 7 天窗口内，之后不再看）
		}
		rid := x.id
		evidence := map[string]any{"text": "验真 / 抽检认定模型身份不符（报告 " + ids.Format(ids.VerifyReport, x.id) + "）", "files": []string{},
			"report_id": ids.Format(ids.VerifyReport, x.id)}
		did, err := insertDeduction(ctx, tx, p, enum.PODedSubstitution, c, c.Amount,
			fmt.Sprintf("系统：验真 / 抽检认定掉包，认定时段采购成本全额扣回（报告 %s）", ids.Format(ids.VerifyReport, x.id)), evidence, 0, &rid, now)
		if err != nil {
			if errors.Is(err, errDupReport) {
				continue
			}
			return n, err
		}
		n++
		if x.human {
			// 灰区已由人工不予放行，掉包认定已有人判断过，直接通知供应商（申辩照旧由财务裁定）
			d, err := GetDeduction(ctx, tx, did, true)
			if err != nil {
				return n, err
			}
			if err := notifyDeduction(ctx, tx, p, d, days, now); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// InvoiceRemindEvery 是采购对账单确认后提醒供应商开票的间隔。
const InvoiceRemindEvery = 3 * 24 * time.Hour

// remindInvoices：已确认、应付净额 > 0、还没登记发票的采购对账单，确认满 3 天起每 3 天给供应商发一次站内信
// （时间线 statement_invoice_reminded 记最近一次）。等的是供应商开票，不进员工待办；确认超过 30 天仍没开票的才算例外（见 handleTodo）。
func (s *Service) remindInvoices(ctx context.Context, now time.Time) error {
	rows, err := s.d.DB.Query(ctx, `SELECT id FROM po_statements WHERE status = $1 AND net_payable > 0
		AND COALESCE(invoice_reminded_at, COALESCE(confirmed_at, created_at)) < $2
		ORDER BY id LIMIT 200`, enum.POStmtConfirmed, now.Add(-InvoiceRemindEvery))
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range list {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			x, err := GetStatement(ctx, tx, id, true)
			if err != nil || x.Status != enum.POStmtConfirmed {
				return err
			}
			// 行锁内再核一次：同一轮被别的进程提醒过的跳过（invoice_reminded_at 是最近一次的注入时钟时刻）
			var last *time.Time
			if err := tx.QueryRow(ctx, `SELECT invoice_reminded_at FROM po_statements WHERE id = $1`, id).Scan(&last); err != nil {
				return err
			}
			if last != nil && !last.Before(now.Add(-InvoiceRemindEvery)) {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE po_statements SET invoice_reminded_at = $2 WHERE id = $1`, id, now); err != nil {
				return err
			}
			p, err := GetPO(ctx, tx, x.POID, false)
			if err != nil {
				return err
			}
			if err := event(ctx, tx, p.ID, 0, 0, "statement_invoice_reminded", enum.ActorSystem, 0, x.No+" 已提醒供应商开具专票"); err != nil {
				return err
			}
			_, err = notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOStatement, Title: "平台采购对账单待开票",
				Body: fmt.Sprintf("采购对账单 %s（采购单 %s）已确认，应付净额 ¥%s。请开具增值税专用发票并到卖家中心「平台采购对账单」上传，平台核对后付款。",
					x.No, p.No, money.FormatYuan(money.Micros(x.NetPayable), 2)),
				Target: "/sell/po-statements/" + ids.Format(ids.POStatement, x.ID)})
			return err
		})
		if err != nil {
			s.log().Error("procurement.monitor: 采购对账单开票提醒失败", "id", id, "err", err)
		}
	}
	return nil
}
