package settlement

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// RunOneStepBacklog 收口单管理员模式下存量的待复核中间状态（发起即生效）。升级前发起、还停在待复核的：
// 结算明细暂挂 / 解除暂挂 / 不结算、对账单集中度复核、服务费返还、大额结算申请的第二人复核、调账，按原复核通过的业务逻辑执行
// （复核人记发起人，审计 approval.one_step），与现在「发起即生效」的结果一致。不是单管理员模式时什么都不做（回到两步）。
// 执行失败（如明细状态已变、带风险项）的留在原状态，财务在业务页照旧处理。返回收口条数。
func (s *Service) RunOneStepBacklog(ctx context.Context) (int, error) {
	if !approval.OneStep(ctx, s.DB) {
		return 0, nil
	}
	n := 0
	// 1. 结算明细操作
	rows, err := s.DB.Query(ctx, `SELECT entry_id, action, applicant_id FROM settlement_entry_actions WHERE status = $1 ORDER BY created_at LIMIT 100`,
		enum.ApprovalPending)
	if err != nil {
		return 0, err
	}
	type ea struct {
		entry, applicant int64
		action           int16
	}
	var actions []ea
	for rows.Next() {
		var x ea
		if err := rows.Scan(&x.entry, &x.action, &x.applicant); err != nil {
			rows.Close()
			return 0, err
		}
		actions = append(actions, x)
	}
	rows.Close()
	for _, x := range actions {
		// 「不结算」会把钱从卖家扣回（已结清的部分记欠款）：钱已经出平台的明细不自动执行，留给财务在业务页判断
		if x.action == ActionVoid {
			var paid bool
			if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_entries e JOIN statements st ON st.id = e.statement_id
				WHERE e.id = $1 AND st.status = $2)`, x.entry, enum.StatementPaid).Scan(&paid); err != nil {
				s.Log.Warn("settlement.one_step_backlog", "entry", x.entry, "err", err)
				continue
			}
			if paid {
				s.Log.Warn("settlement.one_step_backlog", "entry", x.entry, "skip", "对账单已结清，不自动冲回，留给财务")
				continue
			}
		}
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := s.reviewEntryActionTx(ctx, tx, Staff{ID: x.applicant, Role: enum.RoleSuper}, x.entry, x.action, Decision{Decision: "approve"}, true); err != nil {
				return err
			}
			return approval.RecordOneStep(ctx, tx, "settlement_entry_action.review", "settlement_entry", ids.Format(ids.SettlementEntry, x.entry))
		})
		if err != nil {
			s.Log.Warn("settlement.one_step_backlog", "entry", x.entry, "err", err)
			continue
		}
		n++
	}
	// 2. 对账单集中度复核
	pairs, err := s.pendingPairs(ctx, `SELECT statement_id, applicant_id FROM statement_concentration_reviews WHERE status = $1 ORDER BY created_at LIMIT 100`)
	if err != nil {
		return n, err
	}
	for _, x := range pairs {
		// 对账单已作废的复核没有对象可放行：按「不放行」关闭（否则每分钟重试、永远卡着）
		var voided bool
		if err := s.DB.QueryRow(ctx, `SELECT status = $2 FROM statements WHERE id = $1`, x[0], enum.StatementVoided).Scan(&voided); err != nil {
			if db.IsNoRows(err) {
				voided = true // 对账单不存在也当失效处理
			} else {
				s.Log.Warn("settlement.one_step_backlog", "statement", x[0], "err", err)
				continue
			}
		}
		d := Decision{Decision: "approve"}
		if voided {
			d = Decision{Decision: "reject", Note: "对账单已作废，复核失效（D84 存量收口）"}
		}
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := s.reviewConcentrationTx(ctx, tx, Staff{ID: x[1], Role: enum.RoleSuper}, x[0], d, true); err != nil {
				return err
			}
			return approval.RecordOneStep(ctx, tx, "concentration_review.review", "statement", ids.Format(ids.Statement, x[0]))
		})
		if err != nil {
			s.Log.Warn("settlement.one_step_backlog", "statement", x[0], "err", err)
			continue
		}
		n++
	}
	// 3. 服务费返还（财务发起的；系统生成的不会停在待复核）
	pairs, err = s.pendingPairs(ctx, `SELECT id, created_by FROM fee_rebates WHERE status = $1 AND created_by IS NOT NULL ORDER BY created_at LIMIT 100`)
	if err != nil {
		return n, err
	}
	for _, x := range pairs {
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := s.reviewRebateTx(ctx, tx, Staff{ID: x[1], Role: enum.RoleSuper}, x[0], Decision{Decision: "approve"}, true); err != nil {
				return err
			}
			return approval.RecordOneStep(ctx, tx, "fee_rebate.review", "fee_rebate", ids.Format(ids.FeeRebate, x[0]))
		})
		if err != nil {
			s.Log.Warn("settlement.one_step_backlog", "fee_rebate", x[0], "err", err)
			continue
		}
		n++
	}
	// 4. 大额结算申请：首审已过、等第二人复核的，首审人即复核人。
	// 首审之后新出现的风险项（争议、欠款、认定程序、采购逾期）不能借收口自动放过，留在待复核给财务。
	rows, err = s.DB.Query(ctx, `SELECT id, reviewer_id, seller_id FROM settlement_requests WHERE status = $1 AND reviewer_id IS NOT NULL AND second_reviewer_id IS NULL
		ORDER BY reviewed_at LIMIT 100`, enum.SettleReviewing)
	if err != nil {
		return n, err
	}
	var reqs [][3]int64
	for rows.Next() {
		var x [3]int64
		if err := rows.Scan(&x[0], &x[1], &x[2]); err != nil {
			rows.Close()
			return n, err
		}
		reqs = append(reqs, x)
	}
	rows.Close()
	for _, x := range reqs {
		rc, err := riskChecks(ctx, s.DB, x[2])
		if err != nil {
			s.Log.Warn("settlement.one_step_backlog", "request", x[0], "err", err)
			continue
		}
		if why := riskReasons(rc); len(why) > 0 {
			// 待办「结算申请待审核」照常显示这一张，日志只记一行信息，不每分钟告警
			s.Log.Info("settlement.one_step_backlog", "request", x[0], "risk", strings.Join(why, "；"))
			continue
		}
		if _, err := s.ApproveRequest(ctx, Staff{ID: x[1], Role: enum.RoleSuper}, x[0], AdminRequestAction{Note: "单管理员模式：首审即复核（D84 存量收口）"}); err != nil {
			s.Log.Warn("settlement.one_step_backlog", "request", x[0], "err", err)
			continue
		}
		n++
	}
	// 5. 调账（钱包 / 卖出收入）：发起人即复核人，按复核通过记账（调减后为负等硬校验不过的留给财务）
	pairs, err = s.pendingPairs(ctx, `SELECT id, applicant_id FROM adjustments WHERE status = $1 ORDER BY created_at LIMIT 100`)
	if err != nil {
		return n, err
	}
	wd := wallet.Deps{DB: s.DB, Redis: s.Redis, Settings: s.Settings, Clock: s.Clock, SyncThreshold: wallet.DefaultSyncThreshold}
	for _, x := range pairs {
		if _, err := wallet.ReviewAdjustment(ctx, wd, x[0], x[1], true, "单管理员模式：发起即生效（D84 存量收口）"); err != nil {
			s.Log.Warn("settlement.one_step_backlog", "adjustment", x[0], "err", err)
			continue
		}
		if err := approval.RecordOneStep(ctx, s.DB, "adjustment.review", "adjustment", ids.Format(ids.Adjustment, x[0])); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// pendingPairs 读「对象 ID、发起人」两列的待复核行（$1 = 待复核状态）。
func (s *Service) pendingPairs(ctx context.Context, sql string) ([][2]int64, error) {
	rows, err := s.DB.Query(ctx, sql, enum.ApprovalPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]int64
	for rows.Next() {
		var x [2]int64
		if err := rows.Scan(&x[0], &x[1]); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
