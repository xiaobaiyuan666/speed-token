package procurement

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/risk/riskcore"
)

// 后台任务（方案 14.3）：
//
//	procurement.monitor（每分钟）：供应商 7 天未确认取消；上线验真（建平台采购挂牌、全部上架后进入执行中，7 天未通过终止）；
//	  独家暂停补齐；供应商不可卖出时暂停、恢复后恢复；分批预付到触发线生成下一批待付款；剩余低于提醒线告警；穿透超过上限告警；
//	  到期顺延 / 结清、退款批次金额跟随余额、结清后关闭。用完自动暂停在入账事务里（Consume），这里只兜底「已用完 → 恢复」。
//	procurement.invariants（每日）：方案 7.3 三条不变式，不平记风控告警并在采购单上标记。

// 风控规则码（risk_events.rule_code，subject = 供应商用户）。
const (
	RuleLowBalance = "po_low_balance"
	RuleOvershoot  = "po_overshoot"
	RuleInvariant  = "po_invariant"
)

// MonitorResult 是一轮监控的处理计数（测试与日志用）。
type MonitorResult struct {
	Canceled, Activated, Terminated, Extended, Settled, Closed, Resumed, TranchesDue int
	// 第二步
	DeductionsAuto, DeductionsEffective, Statements, DepositRefunds, HoldsSynced, NotExtended int
	// 退还批次逾期转追偿、追偿标逾期、逾期自动抵扣（有实际抵到钱的次数）、到期前提醒
	RefundsOverdue, RecoveriesOverdue, AutoOffsets, OverdueReminders int
}

// RunMonitor 执行一轮 procurement.monitor。每张采购单一个事务。
func (s *Service) RunMonitor(ctx context.Context) (MonitorResult, error) {
	var res MonitorResult
	now := s.now()
	var firstErr error
	rows, err := s.d.DB.Query(ctx, `SELECT id FROM purchase_orders WHERE status IN ($1, $2, $3, $4, $5, $6, $7, $8) ORDER BY id`,
		enum.POSupplierConfirming, enum.POPaying, enum.POGoingLive, enum.POActive, enum.POExhausted, enum.POSettling, enum.POTerminated, enum.POApproving)
	if err != nil {
		return res, err
	}
	poIDs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return res, err
	}
	seller, serr := PlatformSeller(ctx, s.d.DB, s.d.Settings)
	goLiveDays := settingInt(ctx, s.d.Settings, "po_golive_timeout_days", 7)
	overshootPPM := settingInt(ctx, s.d.Settings, "po_overshoot_ppm", 10_000)
	for _, id := range poIDs {
		var models []string
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			models = models[:0]
			p, err := GetPO(ctx, tx, id, true)
			if err != nil {
				return err
			}
			r, err := s.monitorOne(ctx, tx, p, seller, serr, goLiveDays, overshootPPM, now)
			if err != nil {
				return err
			}
			res.Canceled += r.Canceled
			res.Activated += r.Activated
			res.Terminated += r.Terminated
			res.Extended += r.Extended
			res.Settled += r.Settled
			res.Closed += r.Closed
			res.Resumed += r.Resumed
			res.TranchesDue += r.TranchesDue
			res.DeductionsAuto += r.DeductionsAuto
			res.Statements += r.Statements
			res.NotExtended += r.NotExtended
			items, _ := Items(ctx, tx, p.ID)
			for _, it := range items {
				models = append(models, it.ModelCode)
			}
			return nil
		})
		if err != nil {
			s.log().Error("procurement.monitor: 处理采购单失败", "po", ids.Format(ids.PurchaseOrder, id), "err", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		listingsync.RefreshMarket(ctx, s.d, models...)
	}
	if err := s.runStep2(ctx, &res, now); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.runOverdue(ctx, &res, now); err != nil && firstErr == nil {
		firstErr = err
	}
	return res, firstErr
}

func (s *Service) log() *slog.Logger {
	if s.d != nil && s.d.Log != nil {
		return s.d.Log
	}
	return slog.Default()
}

func (s *Service) monitorOne(ctx context.Context, tx pgx.Tx, p *PO, seller int64, serr error, goLiveDays, overshootPPM int64, now time.Time) (MonitorResult, error) {
	r, err := s.monitorOne1(ctx, tx, p, seller, serr, goLiveDays, overshootPPM, now)
	if err != nil {
		return r, err
	}
	switch p.Status {
	case enum.POGoingLive, enum.POActive, enum.POExhausted, enum.POSettling, enum.POTerminated, enum.POClosed:
		if err := s.monitorStep2(ctx, tx, p, &r, now); err != nil {
			return r, err
		}
	}
	// 存量修复：迁移时已结清 / 已终止的单子，上面按新规则处理过一轮（尾差抹零关单、补出期末对账单）后在时间线留一条说明
	return r, legacyTailFix(ctx, tx, p, r.Statements)
}

func (s *Service) monitorOne1(ctx context.Context, tx pgx.Tx, p *PO, seller int64, serr error, goLiveDays, overshootPPM int64, now time.Time) (MonitorResult, error) {
	var r MonitorResult
	switch p.Status {
	case enum.POSupplierConfirming:
		if p.ConfirmDeadline != nil && now.After(*p.ConfirmDeadline) {
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET cancel_reason = $2 WHERE id = $1`, p.ID, "供应商逾期未确认"); err != nil {
				return r, err
			}
			if err := moveStatus(ctx, tx, p, enum.POCanceled, "confirm_timeout", enum.ActorSystem, 0, "供应商逾期未确认", now); err != nil {
				return r, err
			}
			r.Canceled++
			return r, notifySupplier(ctx, tx, p, "平台采购单已取消", fmt.Sprintf("采购单 %s 逾期未确认，已自动取消。", p.No))
		}
		return r, nil
	case enum.POGoingLive:
		if serr != nil {
			s.log().Warn("procurement.monitor: 找不到平台自营卖家，平台采购挂牌暂不能上线", "err", serr)
		} else {
			ok, err := tryGoLive(ctx, tx, p, seller, now)
			if err != nil {
				return r, err
			}
			if ok {
				r.Activated++
				return r, nil
			}
		}
		if p.GoingLiveAt != nil && now.Sub(*p.GoingLiveAt) > time.Duration(goLiveDays)*24*time.Hour {
			if err := terminate(ctx, tx, p, fmt.Sprintf("上线验真 %d 天未通过", goLiveDays), enum.ActorSystem, 0, s.confirmDays(ctx), now); err != nil {
				return r, err
			}
			r.Terminated++
			return r, nil
		}
		return r, s.trancheAndAlerts(ctx, tx, p, &r, overshootPPM, now)
	case enum.POActive, enum.POExhausted:
		if p.Status == enum.POExhausted && (p.PrepayBalance > 0 || p.OverageAllowed) {
			if err := resumeActive(ctx, tx, p, "余额已补足", now); err != nil {
				return r, err
			}
			r.Resumed++
		}
		if p.Status == enum.POExhausted {
			// 兜底：已用完期间平台采购挂牌不应在售（asset.Transition 已拦下各条恢复路径）
			if err := pauseExhausted(ctx, tx, p, now); err != nil {
				return r, err
			}
		}
		if !now.Before(p.ValidTo) {
			canExtend := p.Prepay() && p.PrepayBalance > 0 && p.UnusedPolicy == enum.POExtendThenRefund && p.ExtendedAt == nil
			if canExtend {
				// 等级联动（固定口径）：供应商「观察」「暂停」一律不顺延、直接结清
				// （挂牌已暂停或在观察，预付余额不该再在供应商手里多留一个顺延期；不再依赖运营写的复核意见）
				g, err := supplierGrade(ctx, tx, p.SupplierID)
				if err != nil {
					return r, err
				}
				if g.small == gradeSuspended {
					canExtend = false
					r.NotExtended++
					if err := event(ctx, tx, p.ID, 0, 0, "extend_skipped", enum.ActorSystem, 0, "供应商等级为「暂停」，到期不顺延、直接结清"); err != nil {
						return r, err
					}
				} else if g.small == gradeWatch {
					canExtend = false
					r.NotExtended++
					if err := event(ctx, tx, p.ID, 0, 0, "extend_skipped", enum.ActorSystem, 0, "供应商等级为「观察」，到期不顺延、直接结清"); err != nil {
						return r, err
					}
				}
			}
			if canExtend {
				if err := extend(ctx, tx, p, now); err != nil {
					return r, err
				}
				r.Extended++
			} else {
				if err := settle(ctx, tx, p, s.confirmDays(ctx), now); err != nil {
					return r, err
				}
				r.Settled++
				if p.Status == enum.POClosed {
					r.Closed++
				}
				return r, nil
			}
		}
		items, err := Items(ctx, tx, p.ID)
		if err != nil {
			return r, err
		}
		if err := enforceExclusive(ctx, tx, p, items, now); err != nil {
			return r, err
		}
		if err := supplierGate(ctx, tx, p, now); err != nil {
			return r, err
		}
		return r, s.trancheAndAlerts(ctx, tx, p, &r, overshootPPM, now)
	case enum.POSettling, enum.POTerminated:
		if err := ensureRefund(ctx, tx, p, now); err != nil {
			return r, err
		}
		if err := autoPayableSettle(ctx, tx, p, now); err != nil {
			return r, err
		}
		ok, err := tryClose(ctx, tx, p, now)
		if ok {
			r.Closed++
		}
		return r, err
	}
	return r, nil
}

// supplierGate：供应商卖出能力冻结、账号禁用时暂停平台采购挂牌（po_supplier），恢复后恢复（方案第 12 节；终止由超管决定）。
func supplierGate(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	ok, err := asset.SellerMayList(ctx, q, p.SupplierID)
	if err != nil {
		return err
	}
	// 等级「暂停」：同样暂停平台采购挂牌，并提示发起终止流程
	g, err := supplierGrade(ctx, q, p.SupplierID)
	if err != nil {
		return err
	}
	if g.small == gradeSuspended {
		ok = false
		if err := suggestTerminate(ctx, q, p, "供应商卖家等级为「暂停」", now); err != nil {
			return err
		}
	}
	return forListings(ctx, q, p.ID, func(lid int64) error {
		if ok {
			_, err := asset.POResume(ctx, q, lid, enum.PausePOSupplier, now)
			return err
		}
		_, err := asset.POPause(ctx, q, lid, enum.PausePOSupplier, "供应商当前不能卖出", now)
		return err
	})
}

// trancheAndAlerts：分批预付下一批转待付款；剩余低于提醒线告警；穿透超过上限告警。
func (s *Service) trancheAndAlerts(ctx context.Context, q db.Querier, p *PO, r *MonitorResult, overshootPPM int64, now time.Time) error {
	allowed, err := s.trancheAllowed(ctx, q, p, now)
	if err != nil {
		return err
	}
	if !allowed {
		// 等级系数重算后超上限：下一批暂不转待付款（方案第 12 节）
	} else if ok, err := dueNextTranche(ctx, q, p, now); err != nil {
		return err
	} else if ok {
		r.TranchesDue++
	}
	if p.Prepay() && p.LowBalanceAlert > 0 && p.PrepayPaid > 0 && p.PrepayBalance < p.LowBalanceAlert && p.LowBalanceAlertedAt == nil {
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET low_balance_alerted_at = $2 WHERE id = $1`, p.ID, now); err != nil {
			return err
		}
		if _, _, err := riskcore.RecordEvent(ctx, q, riskcore.Event{RuleCode: RuleLowBalance, SubjectType: enum.SubjectUser, SubjectID: p.SupplierID,
			Action: enum.RiskAlert, DedupeKey: fmt.Sprintf("%s:%d", ids.Format(ids.PurchaseOrder, p.ID), p.PrepayPaid),
			Evidence: map[string]any{"po_id": ids.Format(ids.PurchaseOrder, p.ID), "po_no": p.No, "prepay_balance_micros": p.PrepayBalance,
				"low_balance_alert_micros": p.LowBalanceAlert}}); err != nil {
			return err
		}
	}
	if p.OvershootTotal > 0 && overshootPPM > 0 {
		// 方案 9.4：每次用完的穿透不超过该单日均用量 × po_overshoot_ppm。一次用完 = 最近一笔预付到账之后的穿透；
		// 日均用量按这次第一笔穿透之前 7 天的抵扣 + 应付 + 穿透算（停在「已用完」等付款的日子不拉低基数）；每次用完最多告警一次。
		var first *time.Time
		var firstID *int64
		var episode int64
		if err := q.QueryRow(ctx, `WITH ep AS (SELECT COALESCE(max(created_at), '-infinity'::timestamptz) AS t FROM po_ledger WHERE po_id = $1 AND kind = $2)
			SELECT min(l.created_at), (array_agg(l.id ORDER BY l.created_at, l.id))[1], COALESCE(sum(l.payable_delta), 0)
			  FROM po_ledger l, ep WHERE l.po_id = $1 AND l.kind = $3 AND l.created_at > ep.t`, p.ID, enum.POLedPrepay, enum.POLedOvershoot).
			Scan(&first, &firstID, &episode); err != nil {
			return err
		}
		if first != nil && firstID != nil && episode > 0 {
			var c7 int64
			if err := q.QueryRow(ctx, `SELECT COALESCE(sum(-amount) FILTER (WHERE kind = $2), 0) + COALESCE(sum(payable_delta) FILTER (WHERE kind IN ($3, $4)), 0)
				FROM po_ledger WHERE po_id = $1 AND created_at >= $5 AND created_at < $6`, p.ID, enum.POLedConsume, enum.POLedPayable, enum.POLedOvershoot,
				first.Add(-7*24*time.Hour), *first).Scan(&c7); err != nil {
				return err
			}
			limit := c7 / 7 * overshootPPM / 1_000_000
			if episode > limit {
				if _, _, err := riskcore.RecordEvent(ctx, q, riskcore.Event{RuleCode: RuleOvershoot, SubjectType: enum.SubjectUser, SubjectID: p.SupplierID,
					Action: enum.RiskAlert, DedupeKey: ids.Format(ids.PurchaseOrder, p.ID) + ":" + strconv.FormatInt(*firstID, 10),
					Evidence: map[string]any{"po_id": ids.Format(ids.PurchaseOrder, p.ID), "po_no": p.No, "overshoot_micros": episode,
						"overshoot_total_micros": p.OvershootTotal, "limit_micros": limit, "daily_estimate_micros": c7 / 7}}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// InvariantResult 是一次不变式核对的结果。
type InvariantResult struct {
	Checked int
	Failed  []int64 // 不平的采购单
	Details map[int64][]string
}

// CheckInvariants 核对方案 7.3 的不变式（每张非草稿采购单）：
//
//  1. 预付已付 − 已抵扣 − 抵扣应付 − 已退还 − 作废 + 追回 + 预付尾差抹零 − 退款逾期转追偿= 预付余额，且 = 台账 amount 之和；
//     应付累计 − 抵扣 − 已结清 − 扣款冲抵 + 应付尾差（对账单舍入 + 关单抹零）+ 对账单负净额转追偿与已收回追偿抵入= 应付余额，
//     且 = 台账 payable_delta 之和；
//  2. 平台采购挂牌的入账明细都有采购成本：usage_records 里 po_item_id 非空的计费记录 po_cost 非空，且 po_cost 之和 = 台账里抵扣 + 应付 + 穿透之和；
//     近 2 天的记录逐条按采购价重算 = po_cost；
//  3. 平台采购挂牌的服务费恒为 0（usage_records.platform_fee = 0）；
//  4. 已关闭的单子预付余额、应付余额都为 0（关单后入账的会把单子重新打开，这里兜底）。
//     5～8（第二步）：扣款、追偿、保证金、采购对账单，见 step2Invariants；13：退款逾期与逾期抵扣，见 overdueInvariants。
//
// 不平：记风控告警（po_invariant，每单每天一条）、在采购单上写 invariant_failed_at；平了清空。
func (s *Service) CheckInvariants(ctx context.Context) (InvariantResult, error) {
	res := InvariantResult{Details: map[int64][]string{}}
	now := s.now()
	rows, err := s.d.DB.Query(ctx, `
		WITH led AS (
		  SELECT po_id, sum(amount) AS a, sum(payable_delta) AS pd,
		         COALESCE(sum(-amount) FILTER (WHERE kind = $1), 0) + COALESCE(sum(payable_delta) FILTER (WHERE kind IN ($2, $3)), 0) AS cost
		    FROM po_ledger GROUP BY po_id),
		ur AS (
		  SELECT i.po_id, COALESCE(sum(u.po_cost), 0) AS cost, count(*) FILTER (WHERE u.po_cost IS NULL AND u.billing_state IN (1, 4)) AS missing,
		         count(*) FILTER (WHERE u.platform_fee <> 0) AS fee
		    FROM usage_records u JOIN purchase_order_items i ON i.id = u.po_item_id WHERE u.po_item_id IS NOT NULL GROUP BY i.po_id),
		lr AS (
		  SELECT i.po_id, count(*) AS n FROM usage_records u JOIN listings l ON l.id = u.listing_id JOIN purchase_order_items i ON i.id = l.po_item_id
		   WHERE u.po_item_id IS NULL AND u.billing_state IN (1, 4) AND u.request_time >= $4 GROUP BY i.po_id)
		SELECT p.id, p.supplier_id, p.po_no,
		       p.prepay_paid - p.consumed - p.payable_offset - p.refunded - p.forfeited + p.recovered + p.prepay_round_off - p.refund_overdue = p.prepay_balance,
		       p.payable_total - p.payable_offset - p.payable_settled - p.payable_deducted + p.payable_round_off + p.payable_stmt_recovery = p.payable_balance,
		       COALESCE(led.a, 0) = p.prepay_balance, COALESCE(led.pd, 0) = p.payable_balance,
		       COALESCE(led.cost, 0) = COALESCE(ur.cost, 0), COALESCE(ur.missing, 0) + COALESCE(lr.n, 0) = 0, COALESCE(ur.fee, 0) = 0,
		       p.status <> $6 OR (p.prepay_balance = 0 AND p.payable_balance = 0),
		       p.invariant_failed_at IS NOT NULL
		  FROM purchase_orders p LEFT JOIN led ON led.po_id = p.id LEFT JOIN ur ON ur.po_id = p.id LEFT JOIN lr ON lr.po_id = p.id
		 WHERE p.status <> $5`, enum.POLedConsume, enum.POLedPayable, enum.POLedOvershoot, now.Add(-48*time.Hour), enum.PODraft, enum.POClosed)
	if err != nil {
		return res, err
	}
	type row struct {
		id, supplier                              int64
		no                                        string
		bal, pay, ledBal, ledPay, cost, miss, fee bool
		closed                                    bool
		flagged                                   bool
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.supplier, &x.no, &x.bal, &x.pay, &x.ledBal, &x.ledPay, &x.cost, &x.miss, &x.fee, &x.closed, &x.flagged)
	})
	if err != nil {
		return res, err
	}
	for _, x := range list {
		res.Checked++
		var bad []string
		for _, c := range []struct {
			ok   bool
			name string
		}{{x.bal, "prepay_balance_formula"}, {x.pay, "payable_balance_formula"}, {x.ledBal, "prepay_balance_ledger"}, {x.ledPay, "payable_balance_ledger"},
			{x.cost, "cost_records_vs_ledger"}, {x.miss, "records_without_cost"}, {x.fee, "service_fee_nonzero"},
			{x.closed, "closed_with_balance"}} {
			if !c.ok {
				bad = append(bad, c.name)
			}
		}
		recalc, err := s.recalcCost(ctx, x.id, now)
		if err != nil {
			return res, err
		}
		if recalc > 0 {
			bad = append(bad, fmt.Sprintf("cost_recalc_mismatch:%d", recalc))
		}
		more, err := s.step2Invariants(ctx, x.id)
		if err != nil {
			return res, err
		}
		bad = append(bad, more...)
		if len(bad) == 0 {
			if x.flagged {
				if _, err := s.d.DB.Exec(ctx, `UPDATE purchase_orders SET invariant_failed_at = NULL WHERE id = $1`, x.id); err != nil {
					return res, err
				}
			}
			continue
		}
		res.Failed = append(res.Failed, x.id)
		res.Details[x.id] = bad
		s.log().Error("procurement.invariants: 采购单不变式不平", "po", ids.Format(ids.PurchaseOrder, x.id), "checks", bad)
		day := now.In(clock.Shanghai).Format("2006-01-02")
		err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET invariant_failed_at = $2 WHERE id = $1`, x.id, now); err != nil {
				return err
			}
			_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleInvariant, SubjectType: enum.SubjectUser, SubjectID: x.supplier,
				Action: enum.RiskAlert, DedupeKey: ids.Format(ids.PurchaseOrder, x.id) + ":" + day,
				Evidence: map[string]any{"po_id": ids.Format(ids.PurchaseOrder, x.id), "po_no": x.no, "failed": bad}})
			return err
		})
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// recalcCost 逐条重算近 2 天平台采购记录的采购成本（采购价在采购单生效期间不变），返回不一致的条数。
func (s *Service) recalcCost(ctx context.Context, poID int64, now time.Time) (int, error) {
	rows, err := s.d.DB.Query(ctx, `SELECT u.in_tokens, u.out_tokens, u.cache_read_tokens, u.cache_write_tokens, u.po_cost,
		i.cost_in, i.cost_out, i.cost_cache_read, i.cost_cache_write
		FROM usage_records u JOIN purchase_order_items i ON i.id = u.po_item_id
		WHERE i.po_id = $1 AND u.po_cost IS NOT NULL AND u.request_time >= $2`, poID, now.Add(-48*time.Hour))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	bad := 0
	for rows.Next() {
		var in, out, cr, cw, cost, pi, po, pcr, pcw int64
		if err := rows.Scan(&in, &out, &cr, &cw, &cost, &pi, &po, &pcr, &pcw); err != nil {
			return 0, err
		}
		c, err := money.Cost(money.Tokens{In: in, Out: out, CacheRead: cr, CacheWrite: cw},
			money.Prices{In: money.UnitPrice(pi), Out: money.UnitPrice(po), CacheRead: money.UnitPrice(pcr), CacheWrite: money.UnitPrice(pcw)})
		if err != nil || int64(c) != cost {
			bad++
		}
	}
	return bad, rows.Err()
}

// step2Invariants 是第二步扩展的 7.3 不变式（每张采购单）：
//
//  5. 扣款：已生效扣款单（不含对账单负净额转追偿的 statement 单）Σ 金额 = deduction_total，且每张 = 预付 + 应付 + 追偿应收三部分（库约束）；Σ 预付部分 = recovered = 台账 deduct_prepay 之和；
//     Σ 应付部分 = payable_deducted = −台账 deduct_payable 之和；
//  6. 追偿：每张扣款单的追偿台账之和 = 追偿应收 − 已收回（≥ 0）；
//  7. 保证金：卖家保证金科目里本单的收取 − 退还流水（ref_type = po_deposit）= deposit_received − deposit_refunded；
//     追偿台账里用本单保证金抵扣的合计 = deposit_used；deposit_received − used − refunded ≥ 0（库约束）；
//  8. 采购对账单：未作废的每张 opening + cost − deductions − offsets + other + carry_in + recovery_credit + rounding = net_payable + carry_out − to_recovery；已付款且净额 > 0 的有一笔已完成、金额相等的应付结清批次；
//  9. 应付占用：payable_balance ≥ 不挂对账单的在途结清批次 + 未付款对账单净额（payableReserved）——扣款、预付到账都不冲抵已占用的应付；
//     允许低出链上最后一张对账单的负数结转与还没出单台账的负数部分（payableSlack）。
//  11. 对账单负净额转追偿：见 stmtRecoveryInvariants（加：已终止 / 结清 / 关闭单子链尾已付款对账单的结转不能为负）。
//  12. 供应商上传发票（加）：见 supplierInvoiceInvariants。
//  10. 尾差：round_off 台账 amount 之和 = prepay_round_off、payable_delta 之和 = payable_round_off；其中挂对账单的（ref_type = po_statement）
//     payable_delta 之和 = 未作废对账单 rounding 之和；每张未作废对账单 |rounding| < 1 分，升级后出的（有舍入差额或是期末单）净额是整分
//     （升级前出的旧单 rounding = 0、净额可能带零头，不算）；关单抹零的每笔两项都不足一分；
//     期末对账单认领的台账都属于未作废的期末对账单。
func (s *Service) step2Invariants(ctx context.Context, poID int64) ([]string, error) {
	var ded, dedTotal, prep, recov, ledPrep, pay, payDed, ledPay, recBad, depIn, depLed, depUsed, depUsedLed, stmtArith, stmtPaid int64
	err := s.d.DB.QueryRow(ctx, `SELECT
		COALESCE((SELECT sum(amount) FROM po_deductions WHERE po_id = $1 AND status = $2 AND statement_id IS NULL AND refund_payment_id IS NULL), 0), p.deduction_total,
		COALESCE((SELECT sum(from_prepay) FROM po_deductions WHERE po_id = $1 AND status = $2), 0), p.recovered,
		COALESCE((SELECT sum(amount) FROM po_ledger WHERE po_id = $1 AND kind = $3), 0),
		COALESCE((SELECT sum(from_payable) FROM po_deductions WHERE po_id = $1 AND status = $2), 0), p.payable_deducted,
		COALESCE((SELECT -sum(payable_delta) FROM po_ledger WHERE po_id = $1 AND kind = $4), 0),
		(SELECT count(*) FROM po_deductions d WHERE d.po_id = $1 AND d.status = $2
		   AND COALESCE((SELECT sum(amount) FROM po_recovery_ledger r WHERE r.deduction_id = d.id), 0) <> d.to_receivable - d.recovered),
		p.deposit_received - p.deposit_refunded,
		COALESCE((SELECT sum(l.amount) FROM seller_ledgers l WHERE l.seller_id = p.supplier_id AND l.account = $5 AND l.ref_type = $6
		   AND l.ref_id IN (SELECT id FROM po_payments WHERE po_id = $1 AND kind IN ($7, $8))), 0),
		p.deposit_used,
		COALESCE((SELECT -sum(amount) FROM po_recovery_ledger WHERE kind = $9 AND ref_type = 'po_deposit' AND ref_id = $1), 0),
		(SELECT count(*) FROM po_statements WHERE po_id = $1 AND status <> $10 AND opening + cost - deductions - offsets + other + carry_in + recovery_credit + rounding <> net_payable + carry_out - to_recovery),
		(SELECT count(*) FROM po_statements st WHERE st.po_id = $1 AND st.status = $11 AND st.net_payable > 0
		   AND NOT EXISTS (SELECT 1 FROM po_payments x WHERE x.id = st.payment_id AND x.status = $12 AND x.amount = st.net_payable))
		FROM purchase_orders p WHERE p.id = $1`, poID, enum.PODedEffective, enum.POLedDeductPrepay, enum.POLedDeductPayable,
		enum.SADeposit, enum.RefPODeposit, enum.POPayDepositIn, enum.POPayDepositRefund, enum.PORecDeposit, enum.POStmtVoided, enum.POStmtPaid, enum.POPayDone).
		Scan(&ded, &dedTotal, &prep, &recov, &ledPrep, &pay, &payDed, &ledPay, &recBad, &depIn, &depLed, &depUsed, &depUsedLed, &stmtArith, &stmtPaid)
	if err != nil {
		return nil, err
	}
	var bad []string
	if ded != dedTotal {
		bad = append(bad, "deduction_total")
	}
	if prep != recov || recov != ledPrep {
		bad = append(bad, "deduction_prepay_vs_ledger")
	}
	if pay != payDed || payDed != ledPay {
		bad = append(bad, "deduction_payable_vs_ledger")
	}
	if recBad > 0 {
		bad = append(bad, fmt.Sprintf("recovery_ledger_mismatch:%d", recBad))
	}
	if depIn != depLed {
		bad = append(bad, "deposit_vs_seller_ledger")
	}
	if depUsed != depUsedLed {
		bad = append(bad, "deposit_used_vs_recovery")
	}
	if stmtArith > 0 {
		bad = append(bad, fmt.Sprintf("statement_arith:%d", stmtArith))
	}
	if stmtPaid > 0 {
		bad = append(bad, fmt.Sprintf("statement_paid_without_payment:%d", stmtPaid))
	}
	var payBal int64
	if err := s.d.DB.QueryRow(ctx, `SELECT payable_balance FROM purchase_orders WHERE id = $1`, poID).Scan(&payBal); err != nil {
		return nil, err
	}
	reserved, err := payableReserved(ctx, s.d.DB, poID)
	if err != nil {
		return nil, err
	}
	p, err := GetPO(ctx, s.d.DB, poID, false)
	if err != nil {
		return nil, err
	}
	slack, err := payableSlack(ctx, s.d.DB, p)
	if err != nil {
		return nil, err
	}
	if payBal+slack < reserved {
		bad = append(bad, "payable_below_reserved")
	}
	more, err := s.tailInvariants(ctx, poID)
	if err != nil {
		return nil, err
	}
	bad = append(bad, more...)
	more, err = s.stmtRecoveryInvariants(ctx, poID)
	if err != nil {
		return nil, err
	}
	bad = append(bad, more...)
	more, err = s.supplierInvoiceInvariants(ctx, poID)
	if err != nil {
		return nil, err
	}
	bad = append(bad, more...)
	more, err = s.overdueInvariants(ctx, poID)
	if err != nil {
		return nil, err
	}
	return append(bad, more...), nil
}

// supplierInvoiceInvariants 校验供应商发票与对账单的一致性：
//
//	a. 已确认的供应商上传恰好对应一张 supplier_invoice_id 指向它、已开票或已付款的对账单，且该单发票号 = 上传号码、
//	   发票价税合计 = 应付净额 = 上传 total；
//	b. 对账单 supplier_invoice_id 指向的上传必须是已确认的；
//	c. 待核对的上传只能挂在「已确认」的对账单上（作废、已开票、已付款的单子不能还挂着待核对上传）；
//	d. 同一发票号码不能出现在两张已开票 / 已付款的对账单上（两张都来自供应商上传且代码不同的除外）。
func (s *Service) supplierInvoiceInvariants(ctx context.Context, poID int64) ([]string, error) {
	var accBad, refBad, pendBad, dupBad int64
	err := s.d.DB.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM po_supplier_invoices i WHERE i.po_id = $1 AND i.status = $2 AND 1 <> (SELECT count(*) FROM po_statements st
		   WHERE st.supplier_invoice_id = i.id AND st.status IN ($3, $4) AND st.invoice_no = i.invoice_number
		     AND st.invoice_amount = i.total AND st.net_payable = i.total)),
		(SELECT count(*) FROM po_statements st WHERE st.po_id = $1 AND st.supplier_invoice_id IS NOT NULL
		   AND NOT EXISTS (SELECT 1 FROM po_supplier_invoices i WHERE i.id = st.supplier_invoice_id AND i.status = $2 AND i.statement_id = st.id)),
		(SELECT count(*) FROM po_supplier_invoices i JOIN po_statements st ON st.id = i.statement_id
		   WHERE i.po_id = $1 AND i.status = $5 AND st.status <> $6),
		(SELECT count(*) FROM po_statements a WHERE a.po_id = $1 AND a.status IN ($3, $4) AND a.invoice_no IS NOT NULL AND EXISTS (
		   SELECT 1 FROM po_statements b WHERE b.id <> a.id AND b.status IN ($3, $4) AND b.invoice_no = a.invoice_no
		     AND NOT (a.supplier_invoice_id IS NOT NULL AND b.supplier_invoice_id IS NOT NULL
		              AND (SELECT invoice_code FROM po_supplier_invoices WHERE id = a.supplier_invoice_id)
		                  IS DISTINCT FROM (SELECT invoice_code FROM po_supplier_invoices WHERE id = b.supplier_invoice_id))))`,
		poID, enum.POInvAccepted, enum.POStmtInvoiced, enum.POStmtPaid, enum.POInvPending, enum.POStmtConfirmed).
		Scan(&accBad, &refBad, &pendBad, &dupBad)
	if err != nil {
		return nil, err
	}
	var bad []string
	if accBad > 0 {
		bad = append(bad, fmt.Sprintf("supplier_invoice_vs_statement:%d", accBad))
	}
	if refBad > 0 {
		bad = append(bad, fmt.Sprintf("statement_invoice_ref_bad:%d", refBad))
	}
	if pendBad > 0 {
		bad = append(bad, fmt.Sprintf("pending_invoice_on_closed_statement:%d", pendBad))
	}
	if dupBad > 0 {
		bad = append(bad, fmt.Sprintf("invoice_no_reused:%d", dupBad))
	}
	return bad, nil
}

// tailInvariants 检查尾款与结清时的余额（见 step2Invariants）。
func (s *Service) tailInvariants(ctx context.Context, poID int64) ([]string, error) {
	var ledA, ledPD, colA, colPD, ledStmt, stmtRound, badStmt, badClose, badClaims int64
	err := s.d.DB.QueryRow(ctx, `SELECT
		COALESCE((SELECT sum(amount) FROM po_ledger WHERE po_id = $1 AND kind = $2), 0),
		COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = $1 AND kind = $2), 0),
		p.prepay_round_off, p.payable_round_off,
		COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND ref_type = 'po_statement'), 0),
		COALESCE((SELECT sum(rounding) FROM po_statements WHERE po_id = $1 AND status <> $3), 0),
		(SELECT count(*) FROM po_statements WHERE po_id = $1 AND status <> $3 AND (abs(rounding) >= $4
		   OR (net_payable % $4 <> 0 AND (rounding <> 0 OR is_final)))),
		(SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND ref_type = 'po' AND (abs(amount) >= $4 OR abs(payable_delta) >= $4)),
		(SELECT count(*) FROM po_stmt_claims c JOIN po_statements st ON st.id = c.statement_id WHERE c.po_id = $1 AND (st.status = $3 OR NOT st.is_final))
		FROM purchase_orders p WHERE p.id = $1`, poID, enum.POLedRoundOff, enum.POStmtVoided, fen).
		Scan(&ledA, &ledPD, &colA, &colPD, &ledStmt, &stmtRound, &badStmt, &badClose, &badClaims)
	if err != nil {
		return nil, err
	}
	var bad []string
	if ledA != colA || ledPD != colPD {
		bad = append(bad, "round_off_vs_ledger")
	}
	if ledStmt != stmtRound {
		bad = append(bad, "statement_rounding_vs_ledger")
	}
	if badStmt > 0 {
		bad = append(bad, fmt.Sprintf("statement_not_fen:%d", badStmt))
	}
	if badClose > 0 {
		bad = append(bad, fmt.Sprintf("round_off_not_tail:%d", badClose))
	}
	if badClaims > 0 {
		bad = append(bad, fmt.Sprintf("claims_on_voided:%d", badClaims))
	}
	return bad, nil
}
