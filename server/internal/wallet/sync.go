package wallet

import (
	"context"
	"fmt"
	"log/slog"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
)

// BudgetEngine 是 user.budget 同步需要的引擎能力（*engine.Client 实现；测试可替换）。
type BudgetEngine interface {
	UserSetBudget(ctx context.Context, userID string, maxBudgetYuan float64) error
	UserInfo(ctx context.Context, userID string) (*engine.UserInfo, error)
}

// RefundSettling 判断买家是否有处于「等待在途结算」且暂停 Key 的充值退款（这期间 max_budget 写 0）。
// 申请时已冻结申请额、不停 Key 的（keys_paused = false）不算，预算照常按 C + D（冻结额已不在 C 里）。
// 只读 payment 的 recharge_refunds。
func RefundSettling(ctx context.Context, q db.Querier, userID int64) (bool, error) {
	var v bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recharge_refunds WHERE user_id = $1 AND status = $2 AND keys_paused)`, userID, enum.RefundSettling).Scan(&v)
	return v, err
}

// BudgetFor 计算要写入引擎的 max_budget（微元）：退款等待期 0，否则 C + D（不为负）。
func BudgetFor(ctx context.Context, q db.Querier, w *Wallet) (int64, error) {
	settling, err := RefundSettling(ctx, q, w.UserID)
	if err != nil {
		return 0, err
	}
	if settling {
		return 0, nil
	}
	return w.BudgetTarget(), nil
}

// BudgetHandler 是 user.budget 引擎同步任务（3.2（4）、8.5）：写 max_budget 绝对值并回读，绝不写 spend。
// 幂等：每次按当前账本重算目标值，旧版本任务执行也写当前值。
func BudgetHandler(pool db.Querier, eng BudgetEngine, log *slog.Logger) outbox.Handler {
	return func(ctx context.Context, t outbox.Task) error {
		uid, err := ids.Parse(ids.User, t.ObjectID)
		if err != nil {
			return outbox.Permanent(fmt.Errorf("wallet: user.budget 的 object_id 不对: %w", err))
		}
		w, err := Get(ctx, pool, uid)
		if err != nil {
			return err
		}
		target, err := BudgetFor(ctx, pool, w)
		if err != nil {
			return err
		}
		yuan := money.EngineBudget(money.Micros(target))
		if err := eng.UserSetBudget(ctx, t.ObjectID, yuan); err != nil {
			return err
		}
		info, err := eng.UserInfo(ctx, t.ObjectID)
		if err != nil {
			return err
		}
		if info.MaxBudget == nil || math.Abs(*info.MaxBudget-yuan) > 1e-6 {
			return outbox.Permanent(fmt.Errorf("wallet: 回读 max_budget 不一致：写 %v，读到 %v", yuan, info.MaxBudget))
		}
		if info.BudgetDuration != nil && *info.BudgetDuration != "" {
			if log != nil {
				log.Error("wallet: 引擎用户设置了 budget_duration，spend 会被周期清零", "user", t.ObjectID)
			}
		}
		_, err = pool.Exec(ctx, `UPDATE wallets SET engine_budget = $2, budget_synced_at = now() WHERE user_id = $1`, uid, target)
		return err
	}
}

// ---- 每日不变量核对（5.1：各子余额 = 对应流水之和；不一致告警并冻结相关出账）----

// InvariantResult 是一次核对的结果。
type InvariantResult struct {
	Checked    int
	Mismatched []int64
}

// CheckInvariants 核对全部钱包：四个子余额各自等于该账本流水之和，C 等于非消费流水之和。
// 不一致的钱包写 outflow_frozen_at（冻结退款与调减）并写审计；一致的不改。
func CheckInvariants(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) (InvariantResult, error) {
	var res InvariantResult
	rows, err := pool.Query(ctx, `
		WITH t AS (
		  SELECT user_id,
		         COALESCE(sum(amount) FILTER (WHERE ledger = 1), 0) AS r,
		         COALESCE(sum(amount) FILTER (WHERE ledger = 2), 0) AS tr,
		         COALESCE(sum(amount) FILTER (WHERE ledger = 3), 0) AS g,
		         COALESCE(sum(amount) FILTER (WHERE ledger = 4), 0) AS f,
		         COALESCE(sum(amount) FILTER (WHERE ledger IN (1, 2, 3) AND type <> $1), 0) AS c
		    FROM wallet_transactions GROUP BY user_id)
		SELECT w.user_id, w.outflow_frozen_at IS NOT NULL,
		       (w.cash_refundable = COALESCE(t.r, 0) AND w.cash_transferred = COALESCE(t.tr, 0) AND w.gift = COALESCE(t.g, 0)
		        AND w.frozen = COALESCE(t.f, 0) AND w.total_credited = COALESCE(t.c, 0)) AS ok
		  FROM wallets w LEFT JOIN t ON t.user_id = w.user_id`, enum.WTxConsume)
	if err != nil {
		return res, err
	}
	type r struct {
		uid    int64
		frozen bool
		ok     bool
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (r, error) {
		var x r
		return x, row.Scan(&x.uid, &x.frozen, &x.ok)
	})
	if err != nil {
		return res, err
	}
	for _, x := range list {
		res.Checked++
		if x.ok {
			continue
		}
		res.Mismatched = append(res.Mismatched, x.uid)
		if log != nil {
			log.Error("wallet: 子余额与流水之和不一致，冻结出账", "user", ids.Format(ids.User, x.uid))
		}
		if x.frozen {
			continue
		}
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE wallets SET outflow_frozen_at = now(), outflow_frozen_reason = 'invariant_mismatch' WHERE user_id = $1`, x.uid); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "wallet.outflow_freeze", ObjectType: "wallet",
				ObjectID: ids.Format(ids.User, x.uid), After: map[string]any{"reason": "invariant_mismatch"}})
		})
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// CheckEngineSpend 是低频总量核对：比较引擎 user.spend 与业务侧「累计消费 + D」，
// 并检查引擎用户的 max_budget 不为空、没有 budget_duration。只告警（日志），不修正。返回不一致的用户数。
func CheckEngineSpend(ctx context.Context, pool db.Querier, eng BudgetEngine, log *slog.Logger) (int, error) {
	rows, err := pool.Query(ctx, `SELECT w.user_id, w.total_consumed, w.engine_drift FROM wallets w
		JOIN users u ON u.id = w.user_id WHERE u.engine_synced_at IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	type r struct{ uid, consumed, drift int64 }
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (r, error) {
		var x r
		return x, row.Scan(&x.uid, &x.consumed, &x.drift)
	})
	if err != nil {
		return 0, err
	}
	bad, unbounded, maxDrift, readFailed := 0, 0, int64(0), 0
	defer func() {
		// 指标（worker）：全部用户都读失败时不覆盖上一次的值（引擎不可用不等于熔断器正常）
		if len(list) == 0 || readFailed < len(list) {
			engineUnbounded.Set(float64(unbounded))
			engineBudgetDrift.Set(float64(maxDrift))
		}
	}()
	for _, x := range list {
		uid := ids.Format(ids.User, x.uid)
		info, err := eng.UserInfo(ctx, uid)
		if err != nil {
			readFailed++
			if log != nil {
				log.Warn("wallet: 读引擎用户失败", "user", uid, "err", err)
			}
			continue
		}
		if info.MaxBudget == nil || (info.BudgetDuration != nil && *info.BudgetDuration != "") {
			bad++
			unbounded++
			if log != nil {
				log.Error("wallet: 引擎用户 max_budget 为空或设置了 budget_duration，需立即在网关封禁其 Key", "user", uid)
			}
			continue
		}
		spend, err := money.FromEngine(info.Spend)
		if err != nil {
			continue
		}
		diff := int64(spend) - (x.consumed + x.drift)
		maxDrift = max(maxDrift, diff, -diff)
		if diff > 10_000 || diff < -10_000 {
			bad++
			if log != nil {
				log.Warn("wallet: 引擎 spend 与业务侧累计消费 + D 不一致", "user", uid, "engine_spend_micros", int64(spend),
					"business_micros", x.consumed+x.drift, "diff_micros", diff)
			}
		}
	}
	return bad, nil
}

// OnLowBalance 替换余额预警的通知方式（测试用）；为 nil 时发站内信 notify.KindBalanceAlert（邮件渠道由 notify 决定）。
// 低于买家设的阈值发站内信和邮件，同一阈值 24 小时内只提醒一次。
var OnLowBalance func(ctx context.Context, userID, cash, threshold int64)

// CheckAlert 在余额变动（消费入账）后调用：可用充值余额低于预警线、且 24 小时内没提醒过时，记下提醒时刻并触发 OnLowBalance。
func CheckAlert(ctx context.Context, pool db.Beginner, log *slog.Logger, userID int64) error {
	// 「标记已提醒」与站内信、邮件入队、balance.low Webhook 投递行及其 outbox 任务放进同一个事务：
	// 任何一步失败整体回滚，下一次入账再试；不会出现投递行停在「待投递」却没有 outbox 任务、而 alert_notified_at 又挡住重试。
	var cash, threshold int64
	hit := false
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		hit = false
		err := tx.QueryRow(ctx, `UPDATE wallets SET alert_notified_at = now()
			WHERE user_id = $1 AND alert_threshold IS NOT NULL AND cash_refundable + cash_transferred < alert_threshold
			  AND (alert_notified_at IS NULL OR alert_notified_at < now() - interval '24 hours')
			RETURNING cash_refundable + cash_transferred, alert_threshold`, userID).Scan(&cash, &threshold)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		hit = true
		if OnLowBalance != nil {
			return nil // 钩子在提交后调用（事务重试不会重复调）
		}
		_, err = notify.Send(ctx, tx, notify.Message{UserID: userID, Kind: notify.KindBalanceAlert, Title: "余额预警",
			Body: fmt.Sprintf("充值余额 ¥%s 已低于你设置的预警线 ¥%s。如有可用的卖出收入，可直接转入余额。",
				money.FormatYuan(money.Micros(cash), 2), money.FormatYuan(money.Micros(threshold), 2)), Target: "/wallet",
			// 同时推买家 Webhook balance.low（只带金额；24 小时内只提醒一次由 alert_notified_at 保证）
			Event:     "balance.low",
			EventData: map[string]any{"balance_micros": cash, "threshold_micros": threshold, "currency": "CNY"}})
		return err
	})
	if err != nil {
		return err
	}
	if hit && OnLowBalance != nil {
		OnLowBalance(ctx, userID, cash, threshold)
	}
	return nil
}
