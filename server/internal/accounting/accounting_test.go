package accounting

import (
	"bytes"
	"context"
	"encoding/csv"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/settlement/settletest"
	"speedtoken/server/internal/wallet"
)

// ---- 纯函数 ----

func TestVATAndFen(t *testing.T) {
	// 106 元含税、6%：税额 6 元
	if got := vatOf(106_000_000, 60_000); got != 6_000_000 {
		t.Fatalf("vat 106 = %d", got)
	}
	if got := vatOf(-106_000_000, 60_000); got != -6_000_000 {
		t.Fatalf("vat -106 = %d", got)
	}
	if got := vatOf(1_000_000, 0); got != 0 {
		t.Fatalf("vat rate 0 = %d", got)
	}
	// 大额不溢出：1 亿元
	if got := vatOf(100_000_000*1_000_000, 60_000); got != 5_660_377_360_000 {
		t.Fatalf("vat 1e8 = %d", got)
	}
	for in, want := range map[int64]int64{0: 0, 4_999: 0, 5_000: 1, 15_000: 2, -5_000: -1, -4_999: 0} {
		if got := fen(in); got != want {
			t.Fatalf("fen(%d) = %d, want %d", in, got, want)
		}
	}
	if fenText(12_345) != "123.45" || fenText(-5) != "-0.05" || fenText(0) != "" {
		t.Fatalf("fenText")
	}
}

func TestBookVouchersBalanced(t *testing.T) {
	b := newBook()
	b.pair(BizRecharge, RolePayWechat, RoleBuyerPrepaid, "充值", 100)
	b.pair(BizRecharge, RolePayWechat, RoleBuyerPrepaid, "充值", 50)
	b.post(BizConsume, RoleBuyerPrepaid, "扣费", 30)
	b.post(BizConsume, RoleSellerUnposted, "成交", -20) // 故意不平：差 10
	vs := b.vouchers(map[string]int{})
	if len(vs) != 2 {
		t.Fatalf("vouchers = %d", len(vs))
	}
	for _, v := range vs {
		if v.debit != v.credit {
			t.Fatalf("voucher %v not balanced", v.biz)
		}
	}
	if vs[0].biz != BizRecharge || vs[0].debit != 150 || len(vs[0].lines) != 2 {
		t.Fatalf("recharge voucher %+v", vs[0])
	}
	var sus int64
	for _, l := range vs[1].lines {
		if l.role == RoleSuspense {
			sus += l.credit - l.debit
		}
	}
	if sus != 10 {
		t.Fatalf("suspense = %d", sus)
	}
}

func TestExportLinesRounding(t *testing.T) {
	subj := map[string]subject{RoleRounding: {code: "660301", name: "财务费用-尾差"}}
	v := VoucherDTO{Day: "2026-11-15", No: "记-0003", Lines: []LineDTO{
		{SubjectCode: "2203", Memo: "a", Debit: 1_004_000}, {SubjectCode: "2203", Memo: "b", Debit: 1_004_000},
		{SubjectCode: "220202", Memo: "c", Credit: 2_008_000},
	}}
	ls := exportLines(v, subj)
	var dr, cr int64
	for _, l := range ls {
		dr, cr = dr+l.dr, cr+l.cr
	}
	if dr != cr || len(ls) != 4 || ls[3].memo != "导出取整差" {
		t.Fatalf("export lines %+v", ls)
	}
	row := exportRow("kingdee", v, 1, ls[0])
	if len(row) != len(exportFormats["kingdee"]) || row[4] != "0003" || row[2] != "11" {
		t.Fatalf("kingdee row %v", row)
	}
	if r := exportRow("yonyou", v, 1, ls[0]); len(r) != len(exportFormats["yonyou"]) {
		t.Fatalf("yonyou row %v", r)
	}
}

// ---- 数据库：开放市场的一段业务 → 生成 → 借贷平衡、与台账一致 ----

type afx struct {
	*settletest.Kit
	s      *Service
	clk    *clock.Fake
	buyer  int64
	seller int64
	self   int64
}

func newAfx(t *testing.T) *afx {
	k := settletest.New(t)
	clk := clock.NewFake(time.Now().Add(48 * time.Hour)) // 会计侧的「现在」放到两天后：今天按全天生成
	d := &app.Deps{DB: k.DB, Settings: settings.New(k.DB), Clock: clk}
	f := &afx{Kit: k, s: New(d), clk: clk}
	f.buyer = k.User(0, "", false)
	f.seller = k.User(enum.KYCEnterprise, "h-seller", true)
	f.self = k.User(enum.KYCEnterprise, "h-self", true)
	k.Exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, f.self)
	return f
}

func (f *afx) tx(fn func(tx pgx.Tx) error) {
	f.T.Helper()
	if err := db.InTx(f.Ctx, f.DB, fn); err != nil {
		f.T.Fatal(err)
	}
}

// recharge 记一笔微信充值（订单 + 钱包流水）。
func (f *afx) recharge(amount int64, gift int64) {
	oid := ids.New()
	f.Exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at) VALUES ($1, $2, $3, $4, 1, 2, now())`,
		oid, "R"+ids.Encode(oid), f.buyer, amount)
	f.tx(func(tx pgx.Tx) error {
		b, err := wallet.Open(f.Ctx, tx, f.buyer)
		if err != nil {
			return err
		}
		if _, _, err := b.CreditCash(enum.LedgerCashRefundable, enum.WTxRecharge, amount, enum.RefRechargeOrder, oid, "微信"); err != nil {
			return err
		}
		if gift > 0 {
			if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: gift, RefType: enum.RefGiftGrant, RefID: oid}); err != nil {
				return err
			}
		}
		_, err = b.Commit(f.Ctx)
		return err
	})
}

// consume 模拟一次入账：扣钱包 + 写用量与成交明细（同一事务，同入账）。返回明细 ID。
func (f *afx) consume(seller int64, gross int64, self bool) int64 {
	var eid int64
	f.tx(func(tx pgx.Tx) error {
		b, err := wallet.Open(f.Ctx, tx, f.buyer)
		if err != nil {
			return err
		}
		b.SetBatch(ids.New(), "测试批次")
		paid, err := b.Charge(gross, self)
		if err != nil {
			return err
		}
		fee := int64(0)
		if !self {
			fee = gross * 8 / 100
		}
		uid := ids.New()
		eid = ids.New()
		ended := settletest.BJ(2026, 10, 20, 10)
		if _, err := tx.Exec(f.Ctx, `INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
			paid_by_cash_refundable, paid_by_cash_transferred, paid_by_gift, platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id, api_key_id,
			in_tokens, out_tokens) VALUES ($1, $2, $3, $4, 'gpt-4o', 80000, 1, 1, $5, $6, $7, $8, $9, $10, 1, $11, $11, 1, 42, 77, 100, 200)`,
			uid, ids.NewRequestID(), f.buyer, seller, gross, paid.CashRefundable, paid.CashTransferred, paid.Gift, fee, gross-fee, ended); err != nil {
			return err
		}
		if _, err := tx.Exec(f.Ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
			VALUES ($1, $2, 1, $3, $4, $5, $6, $7, 2, $8)`, eid, seller, uid, f.buyer, gross, fee, gross-fee, ended.AddDate(0, 0, 8)); err != nil {
			return err
		}
		_, err = b.Commit(f.Ctx)
		return err
	})
	return eid
}

func (f *afx) probe(seller int64, gross int64) {
	uid, eid := ids.New(), ids.New()
	ended := settletest.BJ(2026, 10, 20, 11)
	f.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		platform_fee, seller_income, billing_state, request_time, ended_at, source, listing_id, in_tokens, out_tokens)
		VALUES ($1, $2, 0, $3, 'gpt-4o', 0, 1, 1, 0, 0, $4, 4, $5, $5, 1, 42, 10, 10)`, uid, ids.NewRequestID(), seller, gross, ended)
	f.Exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 2, $3, $4, 0, $4, 2, $5)`, eid, seller, uid, gross, ended.AddDate(0, 0, 8))
}

func (f *afx) rebuildAll() *CheckResult {
	f.T.Helper()
	var first time.Time
	f.tx(func(tx pgx.Tx) error {
		var err error
		first, err = firstLedgerDay(f.Ctx, tx)
		return err
	})
	days, res, err := f.s.Rebuild(f.Ctx, first, bjDay(f.clk.Now()), 9001)
	if err != nil {
		f.T.Fatalf("rebuild: %v", err)
	}
	if len(days) == 0 || res == nil {
		f.T.Fatalf("rebuild days=%d res=%v", len(days), res)
	}
	return res
}

func failed(res *CheckResult) []string {
	var out []string
	for _, it := range res.Items {
		if !it.OK {
			out = append(out, it.Key+": 台账 "+strconv.FormatInt(it.Ledger, 10)+" 分录 "+strconv.FormatInt(it.GL, 10)+" "+it.Note)
		}
	}
	return out
}

func TestAccountingOpenMarketFlow(t *testing.T) {
	f := newAfx(t)
	ctx := f.Ctx
	f.recharge(100_000_000, 5_000_000) // 充 100 元，送 5 元
	e1 := f.consume(f.seller, 10_000_000, false)
	f.consume(f.seller, 3_000_000, false)
	f.consume(f.self, 7_000_000, true) // 自营：先扣赠送 5 元，再扣 2 元现金
	f.probe(f.seller, 400_000)
	f.Post()
	// 部分争议退款（退回买家）、整笔不结算（不退买家）
	e3 := f.consume(f.seller, 2_000_000, false)
	f.Post()
	f.tx(func(tx pgx.Tx) error {
		if _, err := f.S.CreateReversal(ctx, tx, settlement.ReversalInput{EntryID: e1, Amount: 1_000_000, Reason: enum.ReverseDispute, RefundBuyer: true}); err != nil {
			return err
		}
		_, err := f.S.CreateReversal(ctx, tx, settlement.ReversalInput{EntryID: e3, Reason: enum.ReverseFinanceVoid})
		return err
	})
	f.Release()
	// 收入转余额 1 元、保证金 50 元、卖家调账 +0.5 元（调账单与调整明细同一事务）、坏账 0.3 元
	f.tx(func(tx pgx.Tx) error {
		tid := ids.New()
		if _, err := (settlement.Ledger{}).Move(ctx, tx, f.seller, enum.SAPayable, enum.SATransferred, 1_000_000, enum.SLTransfer, enum.RefIncomeTransfer, tid); err != nil {
			return err
		}
		b, err := wallet.Open(ctx, tx, f.seller)
		if err != nil {
			return err
		}
		if _, _, err := b.CreditCash(enum.LedgerCashTransferred, enum.WTxIncomeTransfer, 1_000_000, enum.RefIncomeTransfer, tid, "转入"); err != nil {
			return err
		}
		_, err = b.Commit(ctx)
		return err
	})
	f.tx(func(tx pgx.Tx) error {
		_, err := settlement.PostDeposit(ctx, tx, f.seller, 50_000_000, enum.RefDeposit, ids.New())
		return err
	})
	now := f.Clk.Now()
	f.tx(func(tx pgx.Tx) error {
		aid := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, reviewer_id, status, decided_at)
			VALUES ($1, 2, $2, 2, 500000, '测试调账', 1, 2, 2, $3)`, aid, f.seller, now); err != nil {
			return err
		}
		_, err := (settlement.Ledger{}).Adjust(ctx, tx, f.seller, enum.SAPayable, 500_000, enum.RefAdjustment, aid, now)
		return err
	})
	f.Exec(`INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id) VALUES ($1, 'bad_debt', 300000, $2, $3)`, ids.New(), enum.RefDebtWriteoff, f.buyer)
	f.Post()

	res := f.rebuildAll()
	if !res.OK {
		t.Fatalf("check failed: %v", failed(res))
	}
	gl, led := map[string]int64{}, map[string]int64{}
	for _, it := range res.Items {
		gl[it.Key], led[it.Key] = it.GL, it.Ledger
	}
	// 买家余额：100 − 10 − 3 − 2（自营现金部分）− 2 + 1（争议退回）+ 1（卖家转入）= 85 元
	if gl[RoleBuyerPrepaid] != 85_000_000 {
		t.Fatalf("buyer_prepaid = %d", gl[RoleBuyerPrepaid])
	}
	if gl[RoleSellerDeposit] != 50_000_000 || gl[RoleBadDebtAllowance] != 300_000 {
		t.Fatalf("deposit %d bad debt %d", gl[RoleSellerDeposit], gl[RoleBadDebtAllowance])
	}
	// 损益：佣金、自营收入、赠送消耗、不结算款、验真成本
	bal := func(role string) int64 {
		return f.Int64(`SELECT COALESCE(sum(debit - credit), 0) FROM acct_voucher_lines WHERE role = $1`, role)
	}
	// 佣金：(10 + 3 + 2) × 8% − 1 × 8%（争议按比例退服务费）− 2 × 8%（不结算全额退服务费）= 0.96 元
	if got := -bal(RoleFeeIncome); got != 960_000 {
		t.Fatalf("fee_income = %d", got)
	}
	if got := -bal(RoleSelfIncome); got != 7_000_000 {
		t.Fatalf("self_income = %d", got)
	}
	if got := bal(RoleGiftExpense); got != 5_000_000 {
		t.Fatalf("gift_expense = %d", got)
	}
	if got := -bal(RoleOtherIncome); got != 2_000_000 {
		t.Fatalf("other_income (不结算没退买家) = %d", got)
	}
	if got := bal(RoleVerifyCost); got != 400_000 {
		t.Fatalf("verify_cost = %d", got)
	}
	if got := bal(RoleSuspense); got != 0 {
		t.Fatalf("suspense = %d", got)
	}
	if got := bal(RoleClearing); got != 0 {
		t.Fatalf("clearing = %d", got)
	}
	if got := bal(RolePayWechat); got != 100_000_000 {
		t.Fatalf("wechat = %d", got)
	}
	// 每张凭证借贷相等；当月最后一天没过完，不计提销项税
	if n := f.Int64(`SELECT count(*) FROM acct_vouchers WHERE debit <> credit`); n != 0 {
		t.Fatalf("unbalanced vouchers %d", n)
	}
	// 试算平衡
	tb, err := trialBalance(ctx, f.DB, bjDay(f.clk.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if !tb.Balanced || len(tb.Rows) == 0 {
		t.Fatalf("trial balance %+v", tb.Total)
	}
	// 导出：每张凭证取整后借贷相等
	list, _, err := queryVouchers(ctx, f.DB, voucherFilter{from: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), to: bjDay(f.clk.Now())}, 0, 0)
	if err != nil || len(list) == 0 {
		t.Fatalf("vouchers %d %v", len(list), err)
	}
	_, subj, _ := loadSubjects(ctx, f.DB)
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	sums := map[string][2]int64{}
	for _, v := range list {
		if !strings.HasPrefix(v.No, "记-") {
			t.Fatalf("voucher no %s", v.No)
		}
		for i, l := range exportLines(v, subj) {
			_ = cw.Write(exportRow("generic", v, i+1, l))
			s := sums[v.ID]
			s[0], s[1] = s[0]+l.dr, s[1]+l.cr
			sums[v.ID] = s
		}
	}
	cw.Flush()
	for id, s := range sums {
		if s[0] != s[1] {
			t.Fatalf("export voucher %s %d != %d", id, s[0], s[1])
		}
	}
	// 幂等：再生成一遍结果一样
	before := f.Int64(`SELECT COALESCE(sum(debit), 0) FROM acct_voucher_lines`)
	res2 := f.rebuildAll()
	if !res2.OK || f.Int64(`SELECT COALESCE(sum(debit), 0) FROM acct_voucher_lines`) != before {
		t.Fatalf("rebuild not idempotent: %v", failed(res2))
	}

	// 台账后来又补进已生成的日子（模拟回拨）：核对报不平，重新生成后恢复
	f.Exec(`INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id, created_at) VALUES ($1, 'bad_debt', 100000, $2, $3, now() - interval '1 hour')`,
		ids.New(), enum.RefDebtWriteoff, f.buyer)
	res3, err := f.s.CheckLatest(ctx)
	if err != nil || res3.OK {
		t.Fatalf("backfill should break the check: %v %v", err, res3)
	}
	var bad string
	for _, it := range res3.Items {
		if !it.OK {
			bad = it.Key
		}
	}
	if bad != RoleBadDebtAllowance {
		t.Fatalf("failed item %s", bad)
	}
	if res4 := f.rebuildAll(); !res4.OK {
		t.Fatalf("after rebuild: %v", failed(res4))
	}
}

func TestAccountingSuspenseOnOrphanCharge(t *testing.T) {
	f := newAfx(t)
	f.recharge(10_000_000, 0)
	// 只扣了钱包、没有成交明细（不该发生）：差额进待查差异，核对不平
	f.tx(func(tx pgx.Tx) error {
		b, err := wallet.Open(f.Ctx, tx, f.buyer)
		if err != nil {
			return err
		}
		b.SetBatch(ids.New(), "孤立扣费")
		if _, err := b.Charge(1_000_000, false); err != nil {
			return err
		}
		_, err = b.Commit(f.Ctx)
		return err
	})
	res := f.rebuildAll()
	if res.OK {
		t.Fatal("orphan charge should fail the check")
	}
	got := map[string]bool{}
	for _, it := range res.Items {
		if !it.OK {
			got[it.Key] = true
		}
	}
	if !got[RoleSuspense] || len(got) != 1 {
		t.Fatalf("failed items %v", got)
	}
	if n := f.Int64(`SELECT count(*) FROM acct_vouchers WHERE debit <> credit`); n != 0 {
		t.Fatalf("vouchers must stay balanced, %d not", n)
	}
	// 风控告警：没有平台自营卖家时只记日志（本夹具有自营卖家 → 写一条）
	if n := f.Int64(`SELECT count(*) FROM risk_events WHERE rule_code = $1`, RuleInvariant); n != 1 {
		t.Fatalf("risk events %d", n)
	}
}

func TestAccountingVATAtMonthEnd(t *testing.T) {
	f := newAfx(t)
	ctx := context.Background()
	// 上个月末一天的一笔自营成交（created_at 回拨到上月最后一天中午）：生成上月最后一天时计提销项税
	f.recharge(50_000_000, 0)
	e := f.consume(f.self, 10_600_000, true)
	now := f.clk.Now()
	first := time.Date(bjDay(now).Year(), bjDay(now).Month(), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 0, -1)
	at := time.Date(last.Year(), last.Month(), last.Day(), 12, 0, 0, 0, clock.Shanghai)
	f.Exec(`ALTER TABLE wallet_transactions DISABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE wallet_transactions SET created_at = $1`, at)
	f.Exec(`ALTER TABLE wallet_transactions ENABLE TRIGGER wallet_transactions_append_only`)
	f.Exec(`UPDATE settlement_entries SET created_at = $1 WHERE id = $2`, at, e)
	f.Exec(`UPDATE recharge_orders SET created_at = $1`, at)
	res := f.rebuildAll()
	if !res.OK {
		t.Fatalf("check: %v", failed(res))
	}
	tax := f.Int64(`SELECT COALESCE(sum(l.credit), 0) FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id
		WHERE v.biz_type = $1 AND v.day = $2::date AND l.role = $3`, int16(BizVATOutput), last.Format(time.DateOnly), RoleVATOutput)
	if tax != 600_000 {
		t.Fatalf("vat output = %d", tax)
	}
	// 税率改成 0 后重新生成：不再计提
	f.Exec(`UPDATE system_settings SET value = '0' WHERE key = 'acct_output_vat_rate_ppm'`)
	f.s.d.Settings.Invalidate()
	if _, err := f.s.GenerateDay(ctx, last, nil); err != nil {
		t.Fatal(err)
	}
	if n := f.Int64(`SELECT count(*) FROM acct_vouchers WHERE biz_type = $1`, int16(BizVATOutput)); n != 0 {
		t.Fatalf("vat vouchers after rate 0: %d", n)
	}
}

// 刚过零点（前一天结束不满 30 分钟）生成前一天：标「当天未结束」，截止到前一天结束（不把今天的行算进去）。
func TestAccountingJustAfterMidnight(t *testing.T) {
	f := newAfx(t)
	now := time.Date(2026, 11, 20, 0, 10, 0, 0, clock.Shanghai)
	s := New(&app.Deps{DB: f.DB, Settings: settings.New(f.DB), Clock: clock.NewFake(now)})
	d, err := s.GenerateDay(f.Ctx, time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, end := dayRange(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC))
	if !d.Partial || !d.Cutoff.Equal(end) {
		t.Fatalf("partial %v cutoff %v want %v", d.Partial, d.Cutoff, end)
	}
	if _, err := s.GenerateDay(f.Ctx, time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC), nil); err != ErrFutureDay {
		t.Fatalf("future day err %v", err)
	}
}

// 导出跳过「当天未结束」与还没生成的日子，以及同月排在它们之后的日子（凭证号会挪）；凭证列表标出未结束的日子。
func TestAccountingExportSkipsUnstableDays(t *testing.T) {
	f := newAfx(t)
	ctx := f.Ctx
	f.recharge(10_000_000, 0)
	f.rebuildAll()
	realNow := time.Now()
	today := bjDay(realNow)
	// 当天没结束时手工生成：只截到 2 分钟前，标「当天未结束」
	s2 := New(&app.Deps{DB: f.DB, Settings: settings.New(f.DB), Clock: clock.NewFake(realNow.Add(5 * time.Minute))}) // 截止 = 3 分钟后，含刚才的充值
	if d, err := s2.GenerateDay(ctx, today, nil); err != nil || !d.Partial {
		t.Fatalf("partial day %v %v", d, err)
	}
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := bjDay(f.clk.Now())
	sk, err := f.s.unstableDays(ctx, monthStart, to)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, x := range sk {
		got[x.Day] = x.Reason
	}
	if !strings.Contains(got[today.Format(time.DateOnly)], "没结束") {
		t.Fatalf("today should be skipped as partial: %v", sk)
	}
	for d := today.AddDate(0, 0, 1); !d.After(to); d = d.AddDate(0, 0, 1) {
		// 同月之后的日子都跳过（夹具的「现在」在两天后，那天本身也是当天未结束）
		if d.Month() == today.Month() && got[d.Format(time.DateOnly)] == "" {
			t.Fatalf("%s after partial day in the same month should be skipped: %v", d.Format(time.DateOnly), sk)
		}
		if d.Month() != today.Month() && got[d.Format(time.DateOnly)] != "" {
			t.Fatalf("%s in the next month is stable: %v", d.Format(time.DateOnly), sk)
		}
	}
	if d := today.AddDate(0, 0, 1); d.Month() == today.Month() && !strings.Contains(got[d.Format(time.DateOnly)], "凭证号会往后挪") {
		t.Fatalf("day after partial day: %v", sk)
	}
	if today.Day() > 1 && got[monthStart.Format(time.DateOnly)] != "" {
		t.Fatalf("days before the first ledger day have no vouchers and are not skipped: %v", sk)
	}
	// 列表标出未结束；导出口径不含被跳过的日子
	all, _, err := queryVouchers(ctx, f.DB, voucherFilter{from: today, to: today}, 0, 0)
	if err != nil || len(all) == 0 || !all[0].Partial {
		t.Fatalf("partial vouchers %v %v", all, err)
	}
	ex, total, err := queryVouchers(ctx, f.DB, voucherFilter{from: today, to: today, skip: skippedList(sk)}, 0, 0)
	if err != nil || len(ex) != 0 || total != 0 {
		t.Fatalf("export should skip partial day: %d %d %v", len(ex), total, err)
	}
	// 导出接口：默认不含未定稿的日子，跳过天数放在响应头；include_unstable=1 时导出并在摘要上标注；按科目筛选
	export := func(q string) (*httptest.ResponseRecorder, [][]string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/admin/accounting/export?"+q, nil)
		if err := f.s.handleExport(w, r); err != nil {
			t.Fatalf("export %s: %v", q, err)
		}
		rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(w.Body.String(), bom))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return w, rows
	}
	ds := today.Format(time.DateOnly)
	w, rows := export("from=" + ds + "&to=" + ds)
	if len(rows) != 1 || w.Header().Get("X-Acct-Skipped-Days") != "1" {
		t.Fatalf("default export should skip partial day: %d rows, header %q", len(rows), w.Header().Get("X-Acct-Skipped-Days"))
	}
	_, rows = export("from=" + ds + "&to=" + ds + "&include_unstable=1")
	if len(rows) < 3 || !strings.HasPrefix(rows[1][6], ds[5:]+" "+unstableMemo) {
		t.Fatalf("include_unstable export %v", rows)
	}
	_, rows2 := export("from=" + ds + "&to=" + ds + "&include_unstable=1&subject=" + RoleBadDebtAllowance)
	if len(rows2) != 1 {
		t.Fatalf("subject filter should leave no vouchers: %v", rows2)
	}
	// 按全天重算后不再跳过（只看到昨天为止：夹具的「现在」那天本身没结束）
	if _, err := f.s.GenerateDay(ctx, today, nil); err != nil {
		t.Fatal(err)
	}
	if sk, err = f.s.unstableDays(ctx, monthStart, to.AddDate(0, 0, -1)); err != nil || len(sk) != 0 {
		t.Fatalf("after full rebuild %v %v", sk, err)
	}
	// 删掉一天（有台账但没生成）：跳过，原因「还没生成」
	f.Exec(`DELETE FROM acct_days WHERE day = $1::date`, today.Format(time.DateOnly))
	if sk, err = f.s.unstableDays(ctx, today, today); err != nil || len(sk) != 1 || sk[0].Reason != "还没生成" {
		t.Fatalf("missing day %v %v", sk, err)
	}
}

// 上线后任务还没跑，财务先手工重新生成了较晚的一段：任务仍从最早有台账的那天补起，核对通过。
func TestAccountingJobStartsFromFirstLedgerDay(t *testing.T) {
	f := newAfx(t)
	ctx := f.Ctx
	f.recharge(10_000_000, 0)
	early := time.Now().Add(-5 * 24 * time.Hour)
	f.Exec(`INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id, created_at) VALUES ($1, 'bad_debt', 100000, $2, $3, $4)`,
		ids.New(), enum.RefDebtWriteoff, f.buyer, early)
	today := bjDay(time.Now())
	if _, _, err := f.s.Rebuild(ctx, today, bjDay(f.clk.Now()), 9001); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.RunJournal(ctx); err != nil || n == 0 {
		t.Fatalf("journal n=%d err=%v", n, err)
	}
	if n := f.Int64(`SELECT count(*) FROM acct_days WHERE day = $1::date AND NOT partial`, bjDay(early).Format(time.DateOnly)); n != 1 {
		t.Fatalf("earliest ledger day not generated")
	}
	res, err := f.s.CheckLatest(ctx)
	if err != nil || res == nil || !res.OK || len(res.Gaps) != 0 {
		t.Fatalf("check %v %v %v", err, res, failed(res))
	}
	var first time.Time
	f.tx(func(tx pgx.Tx) error {
		var err error
		first, err = f.s.firstDay(ctx, tx)
		return err
	})
	if !first.Equal(bjDay(early)) || f.s.ledgerFirst.Load() == 0 {
		t.Fatalf("first day %v cached %v", first, f.s.ledgerFirst.Load())
	}
}
