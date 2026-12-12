package settlement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 超支（欠款）的结算处理。
//
// billing 入账时，指定挂牌调用把买家扣成欠款（wallets.cash_refundable < 0）的成交明细打 overdraft 暂挂；智能路由的不打。
//
//   - 解除：买家补足欠款后解除暂挂。欠款 D = max(0, −cash_refundable)；把该买家带 overdraft、未全额冲正的明细从新到旧累加成交额，
//     累加到覆盖 D 为止的那些（最新的几笔）继续暂挂，更早的解除（欠款按先欠先还抵扣）。D = 0 时全部解除。
//     settlement.overdraft 每分钟跑；入账抵欠款的一方（payment 充值、wallet 收入转入）也可在同一事务里调 ReleaseOverdraft 立即解除。
//   - 不结算：带 overdraft 的明细创建满 debt_writeoff_days（默认 90 天）仍未解除的，全额冲正（reason = overdraft_unpaid，平台承担、不退买家：欠款仍在）。
//   - 坏账：智能路由产生的欠款卖家照常结算；欠款持续满 debt_writeoff_days 仍未补足的部分由平台核销，记 platform_ledgers bad_debt
//     （ref_type = debt_writeoff，ref_id = 买家）。核销额 = D − 本轮欠款以来带 overdraft 的明细成交额（那部分平台不付卖家，不是损失）。
//     之后买家补足的，按差额写负数分录冲回（只追加）。欠款的起始时刻取钱包可退子余额最近一次由非负转负的流水。

const keyDebtWriteoffDays = "debt_writeoff_days"

// lockBuyerDebt 锁买家钱包行并返回欠款（无钱包行视为 0）。forUpdate 为假时用 FOR SHARE（只挡住并发入账，不互相阻塞）。
func lockBuyerDebt(ctx context.Context, tx pgx.Tx, buyerID int64, forUpdate bool) (int64, error) {
	mode := "FOR SHARE"
	if forUpdate {
		mode = "FOR UPDATE"
	}
	var cr int64
	err := tx.QueryRow(ctx, `SELECT cash_refundable FROM wallets WHERE user_id = $1 `+mode, buyerID).Scan(&cr)
	if db.IsNoRows(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return max(0, -cr), nil
}

// ReleaseOverdraft 按买家当前欠款解除其 overdraft 暂挂（同一事务；先锁钱包行，与入账互斥）。返回解除的明细数。
func (s *Service) ReleaseOverdraft(ctx context.Context, tx pgx.Tx, buyerID int64) (int, error) {
	debt, err := lockBuyerDebt(ctx, tx, buyerID, false)
	if err != nil {
		return 0, err
	}
	return s.releaseOverdraft(ctx, tx, buyerID, debt)
}

func (s *Service) releaseOverdraft(ctx context.Context, tx pgx.Tx, buyerID, debt int64) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id, gross_amount FROM settlement_entries
		WHERE buyer_id = $1 AND type = 1 AND (hold_flags & $2) <> 0 AND status <> 4 ORDER BY id DESC`, buyerID, enum.HoldOverdraft)
	if err != nil {
		return 0, err
	}
	var covered int64
	var release []int64
	for rows.Next() {
		var id, gross int64
		if err := rows.Scan(&id, &gross); err != nil {
			rows.Close()
			return 0, err
		}
		if covered < debt {
			covered += gross
			continue
		}
		release = append(release, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for i := len(release) - 1; i >= 0; i-- { // 从旧到新
		ok, err := s.ReleaseHold(ctx, tx, release[i], enum.HoldOverdraft)
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// voidOverdue 把创建早于 cutoff 仍带 overdraft 的明细全额冲正（指定挂牌超支 90 天未补足不结算，不退买家）。
func (s *Service) voidOverdue(ctx context.Context, tx pgx.Tx, buyerID int64, cutoff time.Time, days int64) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries
		WHERE buyer_id = $1 AND type = 1 AND (hold_flags & $2) <> 0 AND status <> 4 AND created_at < $3 ORDER BY id`,
		buyerID, enum.HoldOverdraft, cutoff)
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range list {
		if _, err := s.CreateReversal(ctx, tx, ReversalInput{EntryID: id, Reason: enum.ReverseOverdraft,
			Remark: fmt.Sprintf("指定挂牌超支 %d 天未补足，不结算", days)}); err != nil && !errors.Is(err, ErrAlreadyReversed) {
			return 0, err
		}
	}
	return len(list), nil
}

// writeoffBuyer 把买家已核销坏账调整到目标值（差额写一条 bad_debt 分录）。返回本次写入的差额。
func (s *Service) writeoffBuyer(ctx context.Context, tx pgx.Tx, buyerID, debt int64, cutoff time.Time) (int64, error) {
	var written int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM platform_ledgers WHERE account_code = $1 AND ref_type = $2 AND ref_id = $3`,
		enum.PABadDebt, enum.RefDebtWriteoff, buyerID).Scan(&written); err != nil {
		return 0, err
	}
	var target int64
	if debt > 0 {
		// 本轮欠款的起始：可退子余额最近一次非负之后的第一条为负的流水（流水 ID 按时间递增）
		var since time.Time
		err := tx.QueryRow(ctx, `SELECT created_at FROM wallet_transactions WHERE user_id = $1 AND ledger = $2 AND balance_after < 0
			AND id > COALESCE((SELECT max(id) FROM wallet_transactions WHERE user_id = $1 AND ledger = $2 AND balance_after >= 0), 0)
			ORDER BY id LIMIT 1`, buyerID, enum.LedgerCashRefundable).Scan(&since)
		if db.IsNoRows(err) {
			since = s.now()
		} else if err != nil {
			return 0, err
		}
		var pinned int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(gross_amount), 0) FROM settlement_entries
			WHERE buyer_id = $1 AND type = 1 AND (hold_flags & $2) <> 0 AND created_at >= $3`, buyerID, enum.HoldOverdraft, since).Scan(&pinned); err != nil {
			return 0, err
		}
		smart := max(0, debt-pinned)
		if since.Before(cutoff) {
			target = smart
		} else {
			target = min(written, smart) // 未满期：不新增核销，只随补足冲回
		}
	}
	delta := target - written
	if delta == 0 {
		return 0, nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), enum.PABadDebt, delta, enum.RefDebtWriteoff, buyerID)
	return delta, err
}

// OverdraftResult 是一轮超支处理的结果。
type OverdraftResult struct {
	Buyers   int
	Released int   // 解除 overdraft 暂挂的明细数
	Voided   int   // 满期不结算（全额冲正）的明细数
	BadDebt  int64 // 本轮 bad_debt 分录净额（负数为补足冲回）
}

// RunOverdraftRelease 是 settlement.overdraft 的一轮：对带 overdraft 暂挂的买家逐个（各自一个事务）按欠款解除。
func (s *Service) RunOverdraftRelease(ctx context.Context) (OverdraftResult, error) {
	var res OverdraftResult
	buyers, err := s.queryIDs(ctx, `SELECT DISTINCT buyer_id FROM settlement_entries
		WHERE type = 1 AND (hold_flags & 8) <> 0 AND status <> 4 AND buyer_id IS NOT NULL`)
	if err != nil {
		return res, err
	}
	for _, b := range buyers {
		var n int
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			n, err = s.ReleaseOverdraft(ctx, tx, b)
			return err
		}); err != nil {
			return res, err
		}
		res.Buyers++
		res.Released += n
	}
	return res, nil
}

// RunDebtWriteoff 是 settlement.debt_writeoff 的一轮：逐个买家（各自一个事务）先按欠款解除暂挂，再把满 debt_writeoff_days
// 的 overdraft 明细不结算，最后调整坏账核销额。
func (s *Service) RunDebtWriteoff(ctx context.Context) (OverdraftResult, error) {
	var res OverdraftResult
	days := s.int64Setting(ctx, keyDebtWriteoffDays, 90)
	if days <= 0 {
		days = 90
	}
	cutoff := s.now().Add(-time.Duration(days) * 24 * time.Hour)
	buyers, err := s.queryIDs(ctx, `SELECT user_id FROM wallets WHERE cash_refundable < 0
		UNION SELECT buyer_id FROM settlement_entries WHERE type = 1 AND (hold_flags & 8) <> 0 AND status <> 4 AND buyer_id IS NOT NULL
		UNION SELECT ref_id FROM platform_ledgers WHERE account_code = $1 AND ref_type = $2 GROUP BY ref_id HAVING sum(amount) <> 0`,
		enum.PABadDebt, enum.RefDebtWriteoff)
	if err != nil {
		return res, err
	}
	for _, b := range buyers {
		var rel, void int
		var bad int64
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			debt, err := lockBuyerDebt(ctx, tx, b, true)
			if err != nil {
				return err
			}
			if rel, err = s.releaseOverdraft(ctx, tx, b, debt); err != nil {
				return err
			}
			if void, err = s.voidOverdue(ctx, tx, b, cutoff, days); err != nil {
				return err
			}
			bad, err = s.writeoffBuyer(ctx, tx, b, debt, cutoff)
			return err
		}); err != nil {
			return res, err
		}
		res.Buyers++
		res.Released += rel
		res.Voided += void
		res.BadDebt += bad
	}
	if res.Voided > 0 || res.BadDebt != 0 {
		s.Log.Info("settlement: 超支处理", "buyers", res.Buyers, "released", res.Released, "voided", res.Voided, "bad_debt_micros", res.BadDebt)
	}
	return res, nil
}

func (s *Service) queryIDs(ctx context.Context, sql string, args ...any) ([]int64, error) {
	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
