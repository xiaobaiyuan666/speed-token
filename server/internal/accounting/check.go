package accounting

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/enum"
)

// 每日不变式第 14 项：截止到某个已生成日子的 cutoff，
//  ① 每张凭证、每天借贷相等；② 九个往来科目余额 = 对应台账同一时点的余额；③ 待查差异、待清算为 0；④ 生成日期连续。

// CheckItem 是一项核对。
type CheckItem struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Ledger int64  `json:"ledger_micros"` // 台账值（按科目方向的余额：资产借方为正，负债贷方为正）
	GL     int64  `json:"gl_micros"`     // 分录值（同上）
	Diff   int64  `json:"diff_micros"`   // 分录 − 台账
	OK     bool   `json:"ok"`
	Note   string `json:"note,omitempty"`
}

// CheckResult 是一次核对的结果。
type CheckResult struct {
	Day        string      `json:"day"`
	Cutoff     time.Time   `json:"cutoff"`
	OK         bool        `json:"ok"`
	Items      []CheckItem `json:"items"`
	Gaps       []string    `json:"gaps"`       // 中间没生成的日子（最多列 31 个）
	Unbalanced int         `json:"unbalanced"` // 借贷不等的凭证数
	FirstDay   string      `json:"first_day"`
	CheckedAt  time.Time   `json:"checked_at"`
}

// firstLedgerDay 是最早有台账的那天（北京时间）；没有任何台账时返回零值。
func firstLedgerDay(ctx context.Context, q pgx.Tx) (time.Time, error) {
	var t *time.Time
	err := q.QueryRow(ctx, `SELECT min(t) FROM (
		SELECT min(created_at) AS t FROM wallet_transactions
		UNION ALL SELECT min(created_at) FROM seller_ledgers
		UNION ALL SELECT min(created_at) FROM settlement_entries
		UNION ALL SELECT min(created_at) FROM platform_ledgers
		UNION ALL SELECT min(created_at) FROM po_ledger
		UNION ALL SELECT min(created_at) FROM po_recovery_ledger
		UNION ALL SELECT min(decided_at) FROM adjustments WHERE decided_at IS NOT NULL
		UNION ALL SELECT min(invoice_registered_at) FROM po_statements WHERE invoice_registered_at IS NOT NULL) x`).Scan(&t)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return bjDay(*t), nil
}

// firstDay 是任务与概况页用的「从哪天起生成」：最早生成的日子与最早有台账的那天取早的。
// 只看 acct_days 不够：上线后任务还没跑第一轮，财务先手工重新生成了较晚的一段，min(acct_days) 就比最早台账晚，
// 更早的日子永远不补、每天核对都报不平。最早台账那天本进程只扫一次（台账只追加、不会再出现更早的行；
// 真被回拨进更早日子的，每日核对的余额比对会报出来）。
func (s *Service) firstDay(ctx context.Context, q pgx.Tx) (time.Time, error) {
	var d *time.Time
	if err := q.QueryRow(ctx, `SELECT min(day) FROM acct_days`).Scan(&d); err != nil {
		return time.Time{}, err
	}
	var lf time.Time
	if u := s.ledgerFirst.Load(); u != 0 {
		lf = time.Unix(u, 0).UTC()
	} else {
		var err error
		if lf, err = firstLedgerDay(ctx, q); err != nil {
			return time.Time{}, err
		}
		if !lf.IsZero() {
			s.ledgerFirst.Store(lf.Unix())
		}
	}
	if d == nil || (!lf.IsZero() && lf.Before(d.UTC())) {
		return lf, nil
	}
	return d.UTC(), nil
}

// glBalances 是截止到某天（含）的各科目分录余额（借 − 贷）。
func glBalances(ctx context.Context, q pgx.Tx, day string) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT l.role, sum(l.debit - l.credit)::bigint FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id
		WHERE v.day <= $1::date GROUP BY 1`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int64{}
	for rows.Next() {
		var r string
		var v int64
		if err := rows.Scan(&r, &v); err != nil {
			return nil, err
		}
		m[r] = v
	}
	return m, rows.Err()
}

// ledgerBalances 是截止到 cutoff 各往来科目对应台账的余额（资产借方为正、负债贷方为正）。
func ledgerBalances(ctx context.Context, q pgx.Tx, cutoff time.Time) (map[string]int64, error) {
	m := map[string]int64{}
	var buyer, sp, dep, debt, unposted, prepaid, payable, rec, bad int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM wallet_transactions WHERE ledger IN ($2, $3, $4) AND created_at < $1`,
		cutoff, enum.LedgerCashRefundable, enum.LedgerCashTransferred, enum.LedgerFrozen).Scan(&buyer); err != nil {
		return nil, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(l.amount) FILTER (WHERE l.account IN ($2, $3, $4)), 0)::bigint,
		COALESCE(sum(l.amount) FILTER (WHERE l.account = $5), 0)::bigint, COALESCE(sum(l.amount) FILTER (WHERE l.account = $6), 0)::bigint
		FROM seller_ledgers l LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		WHERE l.created_at < $1 AND NOT COALESCE(sp.is_self_operated, false)`,
		cutoff, enum.SAPending, enum.SAPayable, enum.SARequested, enum.SADeposit, enum.SADebt).Scan(&sp, &dep, &debt); err != nil {
		return nil, err
	}
	// 待过账：截止时已生成、还没过账进卖家科目的结算明细（正数明细看它的过账批次有没有那个卖家的流水，负数明细看有没有它自己的冲正扣回流水）
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(e.seller_income), 0)::bigint FROM settlement_entries e
		LEFT JOIN seller_profiles sp ON sp.user_id = e.seller_id
		WHERE e.created_at < $1 AND e.seller_income <> 0 AND NOT COALESCE(sp.is_self_operated, false)
		  AND NOT (CASE WHEN e.type = 3 OR e.seller_income < 0
		    THEN EXISTS (SELECT 1 FROM seller_ledgers l WHERE l.ref_type = $2 AND l.ref_id = e.id AND l.type = $3 AND l.created_at < $1)
		    ELSE e.posted_batch_id IS NOT NULL AND EXISTS (SELECT 1 FROM seller_ledgers l WHERE l.ref_type = $4 AND l.ref_id = e.posted_batch_id
		      AND l.seller_id = e.seller_id AND l.created_at < $1) END)`,
		cutoff, enum.RefSettlementEntry, enum.SLReversal, enum.RefPostBatch).Scan(&unposted); err != nil {
		return nil, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint, COALESCE(sum(payable_delta), 0)::bigint FROM po_ledger WHERE created_at < $1`,
		cutoff).Scan(&prepaid, &payable); err != nil {
		return nil, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM po_recovery_ledger WHERE created_at < $1`, cutoff).Scan(&rec); err != nil {
		return nil, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM platform_ledgers WHERE account_code = $2 AND created_at < $1`,
		cutoff, enum.PABadDebt).Scan(&bad); err != nil {
		return nil, err
	}
	m[RoleBuyerPrepaid], m[RoleSellerPayable], m[RoleSellerDeposit], m[RoleSellerDebt] = buyer, sp, dep, debt
	m[RoleSellerUnposted], m[RolePOPrepaid], m[RolePOPayable], m[RoleRecovery], m[RoleBadDebtAllowance] = unposted, prepaid, payable, rec, bad
	return m, nil
}

// checkItems 是第 ② ③ 项的核对清单：科目、台账说明、科目是不是负债（负债类分录余额取 贷 − 借 比较）。
var checkItems = []struct {
	role, name string
	liab       bool
}{
	{RoleBuyerPrepaid, "买家余额 = 钱包充值余额（可退 + 转入 + 冻结中）", true},
	{RoleSellerPayable, "应付卖家 = 卖家待结算 + 可用 + 结算申请中（不含自营）", true},
	{RoleSellerUnposted, "应付卖家（待过账）= 已生成、还没过账的结算明细", true},
	{RoleSellerDeposit, "卖家保证金 = 卖家保证金科目", true},
	{RoleSellerDebt, "卖家欠款 = 卖家欠款科目", false},
	{RolePOPrepaid, "采购预付 = 预付台账余额", false},
	{RolePOPayable, "应付采购款 = 预付台账应付余额", true},
	{RoleRecovery, "追偿应收 = 追偿台账余额", false},
	{RoleBadDebtAllowance, "坏账准备 = 已核销坏账", true},
}

// runCheck 核对截止到 day（含）的分录（day 须已生成）。
func runCheck(ctx context.Context, tx pgx.Tx, day time.Time, now time.Time) (*CheckResult, error) {
	ds := day.Format(time.DateOnly)
	res := &CheckResult{Day: ds, OK: true, CheckedAt: now, Gaps: []string{}}
	if err := tx.QueryRow(ctx, `SELECT cutoff FROM acct_days WHERE day = $1::date`, ds).Scan(&res.Cutoff); err != nil {
		return nil, err
	}
	first, err := firstLedgerDay(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !first.IsZero() {
		res.FirstDay = first.Format(time.DateOnly)
		rows, err := tx.Query(ctx, `SELECT g::date::text FROM generate_series($1::date, $2::date, interval '1 day') g
			WHERE NOT EXISTS (SELECT 1 FROM acct_days d WHERE d.day = g::date AND (NOT d.partial OR d.day = $2::date)) ORDER BY 1 LIMIT 31`,
			res.FirstDay, ds)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var g string
			if err := rows.Scan(&g); err != nil {
				rows.Close()
				return nil, err
			}
			res.Gaps = append(res.Gaps, g)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT v.id FROM acct_vouchers v LEFT JOIN acct_voucher_lines l ON l.voucher_id = v.id
		WHERE v.day <= $1::date GROUP BY v.id, v.debit, v.credit
		HAVING v.debit <> v.credit OR COALESCE(sum(l.debit), 0) <> v.debit OR COALESCE(sum(l.credit), 0) <> v.credit) x`, ds).Scan(&res.Unbalanced); err != nil {
		return nil, err
	}
	gl, err := glBalances(ctx, tx, ds)
	if err != nil {
		return nil, err
	}
	led, err := ledgerBalances(ctx, tx, res.Cutoff)
	if err != nil {
		return nil, err
	}
	var totDr int64
	for _, v := range gl {
		totDr += v
	}
	res.Items = append(res.Items, CheckItem{Key: "balanced", Name: "每张凭证、全部分录借贷相等", GL: totDr, OK: totDr == 0 && res.Unbalanced == 0,
		Note: fmt.Sprintf("借贷不等的凭证 %d 张", res.Unbalanced)})
	for _, it := range checkItems {
		g := gl[it.role]
		if it.liab {
			g = -g
		}
		l := led[it.role]
		res.Items = append(res.Items, CheckItem{Key: it.role, Name: it.name, Ledger: l, GL: g, Diff: g - l, OK: g == l})
	}
	for _, r := range []struct{ role, name string }{{RoleSuspense, "待查差异为 0"}, {RoleClearing, "待清算为 0"}} {
		g := -gl[r.role]
		res.Items = append(res.Items, CheckItem{Key: r.role, Name: r.name, GL: g, Diff: g, OK: g == 0})
	}
	gapItem := CheckItem{Key: "continuous", Name: "凭证生成连续无缺失", OK: len(res.Gaps) == 0}
	if len(res.Gaps) > 0 {
		gapItem.Note = fmt.Sprintf("未生成日期自 %s 起共 %d 天（最多列出 31 天）", res.Gaps[0], len(res.Gaps))
	}
	res.Items = append(res.Items, gapItem)
	for _, it := range res.Items {
		if !it.OK {
			res.OK = false
		}
	}
	return res, nil
}
