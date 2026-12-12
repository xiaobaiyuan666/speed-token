package accounting

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 按天生成凭证。
//
// 一天 = 北京时间自然日 [day 00:00, 次日 00:00)；当天手工生成时截止到 cutoff（生成时刻前 2 分钟）。
// 生成在一个 REPEATABLE READ 事务里：读各本台账当天的行（按 created_at）→ 按账务规则记分录 →
// 删掉这一天原来的凭证（acct_days 一行级联）→ 写新的。台账只读，入账热路径不受影响。
//
// 记分录的约定：post(biz, role, memo, amt) 的 amt 为正记借方、为负记贷方；同一 (业务, 科目, 摘要, 方向) 合计成一行。
// 资产类科目（预付、追偿应收、卖家欠款）记台账金额本身，负债类（买家余额、应付卖家、保证金、应付采购款）记台账金额的相反数。

// dayRange 返回北京时间某天的起止（UTC）。
func dayRange(day time.Time) (time.Time, time.Time) {
	d := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, clock.Shanghai)
	return d.UTC(), d.AddDate(0, 0, 1).UTC()
}

// bjDay 返回 t 所在的北京时间日期（UTC 零点表示，方便与 DATE 列互转）。
func bjDay(t time.Time) time.Time {
	b := t.In(clock.Shanghai)
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
}

type lineKey struct {
	biz   BizType
	role  string
	memo  string
	debit bool
}

// book 收集一天的分录。
type book struct {
	lines map[lineKey]int64
	src   map[BizType]int
	rows  int64 // 读到的台账行数（含不出凭证的）
}

func newBook() *book { return &book{lines: map[lineKey]int64{}, src: map[BizType]int{}} }

func (b *book) post(biz BizType, role, memo string, amt int64) {
	if amt == 0 {
		return
	}
	k := lineKey{biz: biz, role: role, memo: memo, debit: amt > 0}
	if amt < 0 {
		amt = -amt
	}
	b.lines[k] += amt
}

// pair 记一借一贷：dr 借 amt、cr 贷 amt（amt 为负时借贷对调）。
func (b *book) pair(biz BizType, dr, cr, memo string, amt int64) {
	b.post(biz, dr, memo, amt)
	b.post(biz, cr, memo, -amt)
}

func (b *book) count(biz BizType, n int64) {
	b.src[biz] += int(n)
}

// channelRole 是充值渠道对应的资金科目。
func channelRole(ch int16) (string, string) {
	switch ch {
	case enum.ChannelWechat:
		return RolePayWechat, "微信"
	case enum.ChannelAlipay:
		return RolePayAlipay, "支付宝"
	}
	return RoleBank, "对公转账"
}

// collect 读一天的台账并记分录。
func collect(ctx context.Context, tx pgx.Tx, from, to time.Time) (*book, error) {
	b := newBook()
	steps := []func(context.Context, pgx.Tx, *book, time.Time, time.Time) error{
		collectWallet, collectEntries, collectSellerLedgers, collectPlatform, collectAdjustments, collectPOLedger, collectRecovery, collectVATInput,
	}
	for _, f := range steps {
		if err := f(ctx, tx, b, from, to); err != nil {
			return nil, err
		}
	}
	// 调用扣费：钱包扣款（借）与成交明细（贷）来自同一入账事务，必然相等；不等的差额进待查差异（每日不变式会报）
	var dr, cr int64
	for k, v := range b.lines {
		if k.biz != BizConsume {
			continue
		}
		if k.debit {
			dr += v
		} else {
			cr += v
		}
	}
	if dr != cr {
		b.post(BizConsume, RoleSuspense, "钱包扣款与成交明细不等（待查）", cr-dr)
	}
	return b, nil
}

// collectWallet：钱包流水。现金部分（可退、转入、冻结）是买家余额；赠送部分只在消费时记赠送消耗。
func collectWallet(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	rows, err := tx.Query(ctx, `SELECT w.ledger, w.type, COALESCE(ro.channel, ro2.channel, 0)::smallint, sum(w.amount)::bigint, count(*)
		FROM wallet_transactions w
		LEFT JOIN recharge_orders ro ON w.ref_type = $3 AND ro.id = w.ref_id
		LEFT JOIN recharge_refunds rr ON w.ref_type = $4 AND rr.id = w.ref_id
		LEFT JOIN recharge_orders ro2 ON ro2.id = rr.order_id
		WHERE w.created_at >= $1 AND w.created_at < $2
		GROUP BY 1, 2, 3`, from, to, enum.RefRechargeOrder, enum.RefRechargeRefund)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ledger, typ, ch int16
		var amt, n int64
		if err := rows.Scan(&ledger, &typ, &ch, &amt, &n); err != nil {
			return err
		}
		b.rows += n
		if ledger == enum.LedgerGift {
			if typ == enum.WTxConsume {
				b.post(BizConsume, RoleGiftExpense, "买家用赠送余额消费", -amt)
				b.count(BizConsume, n)
			}
			continue // 赠送的发放、回收、过期不入账；争议退回随冲正凭证记
		}
		ctrl := -amt // 买家余额是负债：钱包增加记贷方
		switch typ {
		case enum.WTxRecharge:
			role, name := channelRole(ch)
			b.post(BizRecharge, RoleBuyerPrepaid, "买家充值（"+name+"）", ctrl)
			b.post(BizRecharge, role, "买家充值（"+name+"）", -ctrl)
			b.count(BizRecharge, n)
		case enum.WTxConsume:
			b.post(BizConsume, RoleBuyerPrepaid, "买家调用扣费（充值余额）", ctrl)
			b.count(BizConsume, n)
		case enum.WTxRefund:
			role, name := channelRole(ch)
			b.post(BizRefund, RoleBuyerPrepaid, "充值退款（"+name+"）", ctrl)
			b.post(BizRefund, role, "充值退款（"+name+"）", -ctrl)
			b.count(BizRefund, n)
		case enum.WTxAdjustUp, enum.WTxAdjustDown:
			memo := "钱包调增"
			if amt < 0 {
				memo = "钱包调减"
			}
			b.post(BizWalletAdjust, RoleBuyerPrepaid, memo, ctrl)
			b.post(BizWalletAdjust, RoleAdjustPL, memo, -ctrl)
			b.count(BizWalletAdjust, n)
		case enum.WTxFreeze, enum.WTxUnfreeze, enum.WTxIncomeTransfer, enum.WTxDisputeReturn, enum.WTxVoidReturn:
			// 冻结 / 解冻在买家余额内部；收入转入随卖家侧「转入余额」记；争议 / 不结算退回随冲正凭证记
		default:
			memo := fmt.Sprintf("未识别的钱包流水（子余额 %d，类型 %d）", ledger, typ)
			b.post(BizWalletAdjust, RoleBuyerPrepaid, memo, ctrl)
			b.post(BizWalletAdjust, RoleSuspense, memo, -ctrl)
			b.count(BizWalletAdjust, n)
		}
	}
	return rows.Err()
}

// collectEntries：当天生成的结算明细（成交、探针、冲正、返还、赔付、调整）。卖家侧先记「应付卖家（待过账）」，过账时转「应付卖家」。
func collectEntries(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	rows, err := tx.Query(ctx, `SELECT e.type, COALESCE(sp.is_self_operated, false), COALESCE(o.type, 0)::smallint, COALESCE(e.reversal_reason, 0)::smallint,
		sum(e.gross_amount)::bigint, sum(e.platform_fee)::bigint, sum(e.seller_income)::bigint, count(*),
		COALESCE(sum(r.cash), 0)::bigint, COALESCE(sum(r.gift), 0)::bigint
		FROM settlement_entries e
		LEFT JOIN seller_profiles sp ON sp.user_id = e.seller_id
		LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id
		LEFT JOIN LATERAL (SELECT sum(w.amount) FILTER (WHERE w.ledger IN (1, 2)) AS cash, sum(w.amount) FILTER (WHERE w.ledger = 3) AS gift
			FROM wallet_transactions w WHERE e.type = 3 AND w.ref_type = $3 AND w.ref_id = e.id AND w.type IN ($4, $5)) r ON true
		WHERE e.created_at >= $1 AND e.created_at < $2
		GROUP BY 1, 2, 3, 4`, from, to, enum.RefSettlementEntry, enum.WTxDisputeReturn, enum.WTxVoidReturn)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var typ, origType, reason int16
		var self bool
		var gross, fee, income, n, cash, gift int64
		if err := rows.Scan(&typ, &self, &origType, &reason, &gross, &fee, &income, &n, &cash, &gift); err != nil {
			return err
		}
		b.rows += n
		seller := RoleSellerUnposted
		if self {
			seller = RoleSelfIncome
		}
		switch typ {
		case enum.EntryDeal:
			memo := "成交：卖家应结与平台服务费"
			if self {
				memo = "成交：自营收入"
			}
			b.post(BizConsume, seller, memo, -income)
			b.post(BizConsume, RoleFeeIncome, "成交：平台服务费", -fee)
			b.count(BizConsume, n)
		case enum.EntryProbe:
			if self {
				continue // 自营挂牌的探针是平台内部的事，不出凭证
			}
			b.pair(BizProbe, RoleVerifyCost, RoleSellerUnposted, "平台检测费用应付卖家", income)
			b.count(BizProbe, n)
		case enum.EntryReversal:
			memo := "冲正"
			if reason == enum.ReverseDispute {
				memo = "争议退款"
			}
			if origType == enum.EntryProbe {
				if self {
					continue
				}
				b.pair(BizReversal, RoleSellerUnposted, RoleVerifyCost, "平台检测费用冲正", -income)
				b.count(BizReversal, n)
				continue
			}
			// 冲正金额为负：卖家应结、服务费（自营为自营收入）借方冲回；退回买家的现金、赠送与没退回的部分记贷方
			b.post(BizReversal, seller, memo+"：冲回卖家应结", -income)
			b.post(BizReversal, RoleFeeIncome, memo+"：冲回平台服务费", -fee)
			b.post(BizReversal, RoleBuyerPrepaid, memo+"：退回买家充值余额", -cash)
			b.post(BizReversal, RoleGiftExpense, memo+"：退回买家赠送余额", -gift)
			b.post(BizReversal, RoleOtherIncome, memo+"：没退给买家的部分（不结算款）", gross+cash+gift)
			b.count(BizReversal, n)
		case enum.EntryRebate:
			b.pair(BizSellerAdjust, RoleFeeIncome, seller, "服务费返还", income)
			b.count(BizSellerAdjust, n)
		case enum.EntryCompensation:
			if self {
				continue
			}
			b.pair(BizSellerAdjust, RoleCompensation, RoleSellerUnposted, "赔付", income)
			b.count(BizSellerAdjust, n)
		case enum.EntryAdjustment:
			b.pair(BizSellerAdjust, RoleClearing, seller, "调整明细（调账单、暂挂收入抵扣）", income)
			b.count(BizSellerAdjust, n)
		default:
			b.pair(BizSellerAdjust, RoleSuspense, seller, fmt.Sprintf("未识别的结算明细类型 %d", typ), income)
			b.count(BizSellerAdjust, n)
		}
	}
	return rows.Err()
}

// sellerAccountRole 是卖家科目对应的会计科目与记账符号（负债取反、资产取原值）；已结、已转入是累计数，不入账。
func sellerAccountRole(account int16) (string, int64, bool) {
	switch account {
	case enum.SAPending, enum.SAPayable, enum.SARequested:
		return RoleSellerPayable, -1, true
	case enum.SADeposit:
		return RoleSellerDeposit, -1, true
	case enum.SADebt:
		return RoleSellerDebt, 1, true
	}
	return "", 0, false
}

// collectSellerLedgers：卖家科目流水（自营卖家是平台内部户，不出凭证）。
func collectSellerLedgers(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	var selfRows int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM seller_ledgers l JOIN seller_profiles sp ON sp.user_id = l.seller_id AND sp.is_self_operated
		WHERE l.created_at >= $1 AND l.created_at < $2`, from, to).Scan(&selfRows); err != nil {
		return err
	}
	b.rows += selfRows
	rows, err := tx.Query(ctx, `SELECT l.account, l.type, l.ref_type, sum(l.amount)::bigint, count(*)
		FROM seller_ledgers l LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		WHERE l.created_at >= $1 AND l.created_at < $2 AND NOT COALESCE(sp.is_self_operated, false)
		GROUP BY 1, 2, 3`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	type agg struct {
		biz  BizType
		memo string
		ctr  string // 对方科目；空 = 本组只有卖家侧科目，自身应平衡（不平进待查差异）
	}
	groups := map[agg]int64{}
	for rows.Next() {
		var account, typ, refType int16
		var amt, n int64
		if err := rows.Scan(&account, &typ, &refType, &amt, &n); err != nil {
			return err
		}
		b.rows += n
		role, sign, ok := sellerAccountRole(account)
		if !ok {
			continue
		}
		var g agg
		switch {
		case typ == enum.SLRelease || typ == enum.SLRequestHold || typ == enum.SLRequestRelease:
			continue // 应付卖家内部的移动（待结算 → 可用 → 申请中）
		case refType == enum.RefPostBatch:
			g = agg{BizPosting, "结算明细过账进卖家科目", RoleSellerUnposted}
		case typ == enum.SLReversal && refType == enum.RefSettlementEntry:
			g = agg{BizPosting, "冲正扣回（按 10.6 顺序）", RoleSellerUnposted}
		case typ == enum.SLTransfer:
			g = agg{BizIncomeTransfer, "卖出收入转入充值余额", RoleBuyerPrepaid}
		case typ == enum.SLPayout:
			g = agg{BizSellerPayout, "卖家结算付款", RoleBank}
		case (typ == enum.SLDepositIn || typ == enum.SLDepositOut) && refType == enum.RefPORecovery:
			g = agg{BizPORecovery, "履约保证金抵扣追偿", RoleRecovery}
		case typ == enum.SLDepositIn:
			g = agg{BizDeposit, "保证金收取", RoleBank}
		case typ == enum.SLDepositOut:
			g = agg{BizDeposit, "保证金退还", RoleBank}
		case typ == enum.SLAdjustment && refType == enum.RefAdjustment:
			g = agg{BizSellerAdjust, "卖家欠款 / 保证金调账", RoleAdjustPL}
		case typ == enum.SLAdjustment && refType == enum.RefStatement:
			g = agg{BizSellerAdjust, "对账单出单抵扣欠款", ""}
		default:
			g = agg{BizSellerAdjust, fmt.Sprintf("未识别的卖家科目流水（科目 %d，类型 %d，单据 %d）", account, typ, refType), RoleSuspense}
		}
		v := sign * amt
		b.post(g.biz, role, g.memo, v)
		groups[g] += v
		b.count(g.biz, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for g, v := range groups {
		ctr := g.ctr
		if ctr == "" {
			ctr = RoleSuspense
		}
		b.post(g.biz, ctr, g.memo, -v)
	}
	return nil
}

// collectPlatform：platform_ledgers 只取坏账（其余科目是过账时的单边汇总，凭证直接从结算明细取）。
func collectPlatform(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	rows, err := tx.Query(ctx, `SELECT account_code, sum(amount)::bigint, count(*) FROM platform_ledgers
		WHERE created_at >= $1 AND created_at < $2 GROUP BY 1`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var code string
		var amt, n int64
		if err := rows.Scan(&code, &amt, &n); err != nil {
			return err
		}
		b.rows += n
		if code == enum.PABadDebt {
			memo := "买家欠款核销坏账"
			if amt < 0 {
				memo = "已核销欠款补足冲回"
			}
			b.pair(BizBadDebt, RoleBadDebtLoss, RoleBadDebtAllowance, memo, amt)
			b.count(BizBadDebt, n)
		}
	}
	return rows.Err()
}

// collectAdjustments：卖家待结算 / 可用的调账单（复核通过时生成调整明细，那一边记在待清算）。
func collectAdjustments(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	var amt, n int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint, count(*) FROM adjustments
		WHERE status = $3 AND target_type = $4 AND ledger IN ($5, $6) AND decided_at >= $1 AND decided_at < $2`,
		from, to, enum.ApprovalApproved, enum.AdjustSellerLedger, enum.SAPending, enum.SAPayable).Scan(&amt, &n); err != nil {
		return err
	}
	b.rows += n
	b.pair(BizSellerAdjust, RoleAdjustPL, RoleClearing, "卖家收入调账单", amt)
	b.count(BizSellerAdjust, n)
	return nil
}

// poKindRule 是预付台账各类行的业务类型、摘要与对方科目。
var poKindRule = map[int16]struct {
	biz  BizType
	memo string
	ctr  string
}{
	enum.POLedPrepay:         {BizPOPrepay, "采购预付到账", RoleBank},
	enum.POLedConsume:        {BizPOCost, "调用抵扣预付（采购成本）", RolePOCost},
	enum.POLedPayable:        {BizPOCost, "采购成本记应付（后付、允许超额）", RolePOCost},
	enum.POLedOvershoot:      {BizPOCost, "用完后穿透记应付", RolePOCost},
	enum.POLedOffset:         {BizPOOffset, "预付到账抵扣应付", ""},
	enum.POLedRefund:         {BizPOPayment, "供应商退还未用预付", RoleBank},
	enum.POLedPayableSettle:  {BizPOPayment, "应付采购款付款", RoleBank},
	enum.POLedForfeit:        {BizPOForfeit, "到期作废未用预付", RoleForfeitLoss},
	enum.POLedRefundExcess:   {BizPOPayment, "供应商多退部分记应付", RoleBank},
	enum.POLedDeductPrepay:   {BizPODeduction, "质量扣款从预付扣", RolePOCostDeduction},
	enum.POLedDeductPayable:  {BizPODeduction, "质量扣款冲抵应付", RolePOCostDeduction},
	enum.POLedRoundOff:       {BizPORounding, "采购尾差抹零", RoleRounding},
	enum.POLedStmtRecovery:   {BizPOStmtRecovery, "对账单负净额转追偿", RoleRecovery},
	enum.POLedRecoveryCredit: {BizPOStmtRecovery, "已收回追偿抵入新对账单", RoleRecovery},
	enum.POLedRefundOverdue:  {BizPORecovery, "退还未用预付逾期转追偿", RoleRecovery},
}

// collectPOLedger：预付台账（amount = 预付余额变动，资产；payable_delta = 应付余额变动，负债）。
func collectPOLedger(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	rows, err := tx.Query(ctx, `SELECT kind, sum(amount)::bigint, sum(payable_delta)::bigint, count(*) FROM po_ledger
		WHERE created_at >= $1 AND created_at < $2 GROUP BY 1`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind int16
		var amt, pd, n int64
		if err := rows.Scan(&kind, &amt, &pd, &n); err != nil {
			return err
		}
		b.rows += n
		if amt == 0 && pd == 0 {
			continue // 顺延等记事行
		}
		r, ok := poKindRule[kind]
		if !ok {
			r.biz, r.memo, r.ctr = BizPORounding, fmt.Sprintf("未识别的预付台账类型 %d", kind), RoleSuspense
		}
		b.post(r.biz, RolePOPrepaid, r.memo, amt)
		b.post(r.biz, RolePOPayable, r.memo, -pd)
		ctr := r.ctr
		if ctr == "" {
			ctr = RoleSuspense // 预付抵扣应付：两边自身相等，不平才会落到这里
		}
		b.post(r.biz, ctr, r.memo, -(amt - pd))
		b.count(r.biz, n)
	}
	return rows.Err()
}

// collectRecovery：追偿台账。对账单负数转追偿、退款逾期转追偿的「记应收」与对账单作废的「撤回」已在预付台账那一侧记；
// 保证金抵扣已在卖家保证金那一侧记。
func collectRecovery(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	rows, err := tx.Query(ctx, `SELECT r.kind, d.rule, sum(r.amount)::bigint, count(*) FROM po_recovery_ledger r JOIN po_deductions d ON d.id = r.deduction_id
		WHERE r.created_at >= $1 AND r.created_at < $2 GROUP BY 1, 2`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, rule int16
		var amt, n int64
		if err := rows.Scan(&kind, &rule, &amt, &n); err != nil {
			return err
		}
		b.rows += n
		switch kind {
		case enum.PORecReceivable:
			if rule == enum.PODedStatement || rule == enum.PODedRefundOverdue {
				continue
			}
			b.pair(BizPODeduction, RoleRecovery, RolePOCostDeduction, "质量扣款记追偿应收", amt)
			b.count(BizPODeduction, n)
		case enum.PORecCash:
			b.pair(BizPORecovery, RoleRecovery, RoleBank, "供应商付款收回追偿", amt)
			b.count(BizPORecovery, n)
		case enum.PORecHoldOffset:
			b.pair(BizPORecovery, RoleRecovery, RoleClearing, "暂挂的开放市场收入抵扣追偿", amt)
			b.count(BizPORecovery, n)
		case enum.PORecRoundOff:
			b.pair(BizPORounding, RoleRecovery, RoleRounding, "追偿应收尾差抹零", amt)
			b.count(BizPORounding, n)
		case enum.PORecDeposit, enum.PORecWithdrawn:
		default:
			b.pair(BizPORecovery, RoleRecovery, RoleSuspense, fmt.Sprintf("未识别的追偿台账类型 %d", kind), amt)
			b.count(BizPORecovery, n)
		}
	}
	return rows.Err()
}

// collectVATInput：当天登记的采购对账单专票（含供应商上传后财务确认），税额从采购成本转出。
func collectVATInput(ctx context.Context, tx pgx.Tx, b *book, from, to time.Time) error {
	var tax, n int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(COALESCE(invoice_tax,
			(round(invoice_amount::numeric / 10000 * invoice_tax_rate_ppm / (1000000 + invoice_tax_rate_ppm)) * 10000)::bigint)), 0)::bigint, count(*)
		FROM po_statements WHERE invoice_registered_at >= $1 AND invoice_registered_at < $2 AND status IN ($3, $4)
		  AND invoice_amount IS NOT NULL AND invoice_tax_rate_ppm IS NOT NULL`,
		from, to, enum.POStmtInvoiced, enum.POStmtPaid).Scan(&tax, &n); err != nil {
		return err
	}
	b.rows += n
	b.pair(BizVATInput, RoleVATInput, RolePOCost, "采购专票进项税额（从采购成本转出）", tax)
	b.count(BizVATInput, n)
	return nil
}

// voucher 是待写入的一张凭证。
type voucher struct {
	biz    BizType
	lines  []vline
	debit  int64
	credit int64
	rows   int
}

type vline struct {
	role   string
	memo   string
	debit  int64
	credit int64
}

// vouchers 把分录按业务类型组成凭证；借贷不等的补一行待查差异（按构造不会发生，防御）。roleOrder 是科目排序。
func (b *book) vouchers(roleOrder map[string]int) []voucher {
	byBiz := map[BizType]*voucher{}
	for k, v := range b.lines {
		if v == 0 {
			continue
		}
		x := byBiz[k.biz]
		if x == nil {
			x = &voucher{biz: k.biz, rows: b.src[k.biz]}
			byBiz[k.biz] = x
		}
		l := vline{role: k.role, memo: k.memo}
		if k.debit {
			l.debit, x.debit = v, x.debit+v
		} else {
			l.credit, x.credit = v, x.credit+v
		}
		x.lines = append(x.lines, l)
	}
	out := make([]voucher, 0, len(byBiz))
	for _, x := range byBiz {
		if d := x.debit - x.credit; d != 0 {
			l := vline{role: RoleSuspense, memo: "借贷差额（待查）"}
			if d > 0 {
				l.credit, x.credit = d, x.credit+d
			} else {
				l.debit, x.debit = -d, x.debit-d
			}
			x.lines = append(x.lines, l)
		}
		sort.Slice(x.lines, func(i, j int) bool {
			a, c := x.lines[i], x.lines[j]
			if (a.debit > 0) != (c.debit > 0) {
				return a.debit > 0
			}
			if roleOrder[a.role] != roleOrder[c.role] {
				return roleOrder[a.role] < roleOrder[c.role]
			}
			return a.memo < c.memo
		})
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].biz < out[j].biz })
	return out
}

// roleOrder 读科目排序。
func roleOrder(ctx context.Context, q pgx.Tx) (map[string]int, error) {
	rows, err := q.Query(ctx, `SELECT role, sort FROM acct_subjects`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int{}
	for rows.Next() {
		var r string
		var s int
		if err := rows.Scan(&r, &s); err != nil {
			return nil, err
		}
		m[r] = s
	}
	return m, rows.Err()
}

// writeDay 删掉这一天原来的凭证并写入新的（同一事务）。
func writeDay(ctx context.Context, tx pgx.Tx, day time.Time, cutoff time.Time, partial bool, b *book, vs []voucher, actor *int64, now time.Time) error {
	ds := day.Format(time.DateOnly)
	if _, err := tx.Exec(ctx, `DELETE FROM acct_days WHERE day = $1::date`, ds); err != nil {
		return err
	}
	var nl int
	var dr, cr int64
	for _, v := range vs {
		nl += len(v.lines)
		dr += v.debit
		cr += v.credit
	}
	if _, err := tx.Exec(ctx, `INSERT INTO acct_days (day, cutoff, partial, vouchers, lines, debit, credit, source_rows, generated_by, generated_at)
		VALUES ($1::date, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, ds, cutoff, partial, len(vs), nl, dr, cr, b.rows, actor, now); err != nil {
		return err
	}
	for _, v := range vs {
		if err := insertVoucher(ctx, tx, ds, v); err != nil {
			return err
		}
	}
	return nil
}

func insertVoucher(ctx context.Context, tx pgx.Tx, ds string, v voucher) error {
	vid := ids.New()
	summary := fmt.Sprintf("%s %s", ds, v.biz.Label())
	if _, err := tx.Exec(ctx, `INSERT INTO acct_vouchers (id, day, biz_type, summary, debit, credit, source_rows) VALUES ($1, $2::date, $3, $4, $5, $6, $7)`,
		vid, ds, int16(v.biz), summary, v.debit, v.credit, v.rows); err != nil {
		return err
	}
	for i, l := range v.lines {
		if _, err := tx.Exec(ctx, `INSERT INTO acct_voucher_lines (id, voucher_id, line_no, role, memo, debit, credit) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), vid, i+1, l.role, l.memo, l.debit, l.credit); err != nil {
			return err
		}
	}
	return nil
}

// refreshVAT 重算某月的月末销项税凭证（挂在当月最后一天；最后一天还没按全天生成时不计提）。
func refreshVAT(ctx context.Context, tx pgx.Tx, monthDay time.Time, ratePPM int64) error {
	first := time.Date(monthDay.Year(), monthDay.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1)
	ls := last.Format(time.DateOnly)
	var partial bool
	err := tx.QueryRow(ctx, `SELECT partial FROM acct_days WHERE day = $1::date`, ls).Scan(&partial)
	if err == pgx.ErrNoRows || (err == nil && partial) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM acct_vouchers WHERE day = $1::date AND biz_type = $2`, ls, int16(BizVATOutput)); err != nil {
		return err
	}
	var fee, self int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(l.credit - l.debit) FILTER (WHERE l.role = $3), 0)::bigint,
		COALESCE(sum(l.credit - l.debit) FILTER (WHERE l.role = $4), 0)::bigint
		FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id
		WHERE v.day >= $1::date AND v.day <= $2::date AND v.biz_type <> $5`,
		first.Format(time.DateOnly), ls, RoleFeeIncome, RoleSelfIncome, int16(BizVATOutput)).Scan(&fee, &self); err != nil {
		return err
	}
	tf, ts := vatOf(fee, ratePPM), vatOf(self, ratePPM)
	nb := newBook()
	nb.pair(BizVATOutput, RoleFeeIncome, RoleVATOutput, "平台佣金收入价税分离", tf)
	nb.pair(BizVATOutput, RoleSelfIncome, RoleVATOutput, "自营及平台采购收入价税分离", ts)
	for _, v := range nb.vouchers(map[string]int{}) {
		if err := insertVoucher(ctx, tx, ls, v); err != nil {
			return err
		}
	}
	// 重新汇总这一天的合计（删掉旧的销项税凭证、加上新的）
	_, err = tx.Exec(ctx, `UPDATE acct_days d SET vouchers = s.n, lines = s.l, debit = s.dr, credit = s.cr FROM (
		SELECT count(DISTINCT v.id) AS n, count(l.id) AS l, COALESCE(sum(l.debit), 0) AS dr, COALESCE(sum(l.credit), 0) AS cr
		FROM acct_vouchers v LEFT JOIN acct_voucher_lines l ON l.voucher_id = v.id WHERE v.day = $1::date) s WHERE d.day = $1::date`, ls)
	return err
}

// vatOf 是含税收入 net 里的税额 = net × r ÷ (1 + r)，四舍五入到分（net 为负时对称处理）。
func vatOf(net, ratePPM int64) int64 {
	if ratePPM <= 0 || net == 0 {
		return 0
	}
	neg := net < 0
	if neg {
		net = -net
	}
	num := new(big.Int).Mul(big.NewInt(net), big.NewInt(ratePPM))
	num.Quo(num, big.NewInt(1_000_000+ratePPM)) // 微元
	t := (num.Int64() + 5_000) / 10_000 * 10_000
	if neg {
		t = -t
	}
	return t
}
