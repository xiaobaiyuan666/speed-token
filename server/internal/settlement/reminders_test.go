package settlement

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestInvoiceRemindDays(t *testing.T) {
	for _, c := range []struct {
		timeout int
		want    string
	}{{30, "[7 20 27]"}, {15, "[7 12]"}, {10, "[7]"}, {5, "[2]"}, {1, "[]"}} {
		if got := fmt.Sprint(invoiceRemindDays(c.timeout)); got != c.want {
			t.Errorf("timeout %d: %s want %s", c.timeout, got, c.want)
		}
	}
}

// 方案：待开票第 7、20、27 天各提醒一次（去重、只发最近一档），满 30 天自动取消并通知可重新申请。
func TestInvoicePendingRemindAndCancel(t *testing.T) {
	k := newKit(t)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	msgs := func() []string {
		rows, err := k.db.Query(k.ctx, `SELECT dedupe_key FROM messages WHERE user_id = $1 AND kind IN (33, 34) ORDER BY created_at, dedupe_key`, seller)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s[strings.LastIndex(s, ":")+1:])
		}
		return out
	}
	if err := k.s.SendInvoiceReminders(k.ctx); err != nil || len(msgs()) != 0 {
		t.Fatalf("day 0 %v %v", msgs(), err)
	}
	k.clk.Advance(7*24*time.Hour + time.Minute)
	_ = k.s.SendInvoiceReminders(k.ctx)
	_ = k.s.SendInvoiceReminders(k.ctx) // 重跑不重发
	if got := msgs(); len(got) != 1 || got[0] != "7" {
		t.Fatalf("day 7 %v", got)
	}
	k.clk.Advance(20 * 24 * time.Hour) // 第 27 天：跳过了第 20 天那档，只发最近的 27
	_ = k.s.SendInvoiceReminders(k.ctx)
	if got := msgs(); len(got) != 2 || got[1] != "27" {
		t.Fatalf("day 27 %v", got)
	}
	k.clk.Advance(3 * 24 * time.Hour)
	if n, err := k.s.ExpireInvoicePending(k.ctx); err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	if got := msgs(); len(got) != 3 || got[2] != "auto_cancel" {
		t.Fatalf("cancel message %v", got)
	}
	var body, target string
	_ = k.db.QueryRow(k.ctx, `SELECT body, target FROM messages WHERE user_id = $1 AND kind = 34`, seller).Scan(&body, &target)
	if !strings.Contains(body, "重新发起结算申请") || target != "/sell/statements?tab=statements" {
		t.Fatalf("cancel body %q %q", body, target)
	}
	if b := k.bal(seller); b.Requested != 0 {
		t.Fatalf("not released %+v", b)
	}
	_ = r
}

// 方案：号码、日期、价税合计、税额必填，价税合计 = 申请金额；同一发票号码不能用在两个结算申请上（被退回的可以再用）。
func TestInvoiceFieldsAndDuplicate(t *testing.T) {
	k := newKit(t)
	sellerA, _, stA := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	accA := k.payout(sellerA, enum.AccountCorporate, true)
	ra, err := k.s.CreateRequest(k.ctx, sellerA, CreateRequestInput{StatementIDs: []int64{stA.ID}, PayoutAccountID: accA})
	if err != nil {
		t.Fatal(err)
	}
	ida, _ := ids.Parse(ids.SettlementRequest, ra.ID)
	k.file(enum.FileOwnerUser, sellerA, enum.FileInvoice, "invoice/ta.pdf")
	tax := int64(1_000_000)
	neg := int64(-1)
	good := InvoiceInput{No: "24110000000000000001", Date: "2026-11-09", TotalMicros: ra.AmountMicros, TaxMicros: &tax, FileKeys: []string{"invoice/ta.pdf"}}
	for name, c := range map[string]func(*InvoiceInput){
		"no":      func(x *InvoiceInput) { x.No = "" },
		"no fmt":  func(x *InvoiceInput) { x.No = "No.1" },
		"date":    func(x *InvoiceInput) { x.Date = "" },
		"future":  func(x *InvoiceInput) { x.Date = "2027-01-01" },
		"total":   func(x *InvoiceInput) { x.TotalMicros = 0 },
		"tax nil": func(x *InvoiceInput) { x.TaxMicros = nil },
		"tax neg": func(x *InvoiceInput) { x.TaxMicros = &neg },
		"mismatch": func(x *InvoiceInput) {
			x.TotalMicros = ra.AmountMicros - 10_000
		},
	} {
		in := good
		c(&in)
		if _, err := k.s.UploadInvoice(k.ctx, sellerA, ida, in); errCode(err) != "invalid_request" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	got, err := k.s.UploadInvoice(k.ctx, sellerA, ida, good)
	if err != nil || got.Invoice == nil || got.Invoice.TaxMicros == nil || *got.Invoice.TaxMicros != tax {
		t.Fatalf("upload %+v %v", got, err)
	}
	// 另一个卖家用同一号码（小写也算同一个）→ 409
	sellerB, _, stB := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	accB := k.payout(sellerB, enum.AccountCorporate, true)
	rb, err := k.s.CreateRequest(k.ctx, sellerB, CreateRequestInput{StatementIDs: []int64{stB.ID}, PayoutAccountID: accB})
	if err != nil {
		t.Fatal(err)
	}
	idb, _ := ids.Parse(ids.SettlementRequest, rb.ID)
	k.file(enum.FileOwnerUser, sellerB, enum.FileInvoice, "invoice/tb.pdf")
	dup := InvoiceInput{No: strings.ToLower(good.No), Date: good.Date, TotalMicros: rb.AmountMicros, TaxMicros: &tax, FileKeys: []string{"invoice/tb.pdf"}}
	if _, err := k.s.UploadInvoice(k.ctx, sellerB, idb, dup); errCode(err) != "conflict" {
		t.Fatalf("duplicate: %v", err)
	}
	// 财务退回 A 的发票后，号码可以再用
	if _, err := k.s.ReturnInvoice(k.ctx, Staff{ID: 41, Role: enum.RoleFinance}, ida, "抬头不对"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.UploadInvoice(k.ctx, sellerB, idb, dup); err != nil {
		t.Fatalf("after return: %v", err)
	}
}

// 方案：申请结算的置灰原因在打开页面时就能读到，口径与发起时一致；个人卖家文案不提内部待定事项。
func TestSettlePrecheck(t *testing.T) {
	k := newKit(t)
	get := func(uid int64) SettlePrecheck {
		rec := k.call(httpx.Handle(k.s.handleSettlePrecheck), "GET", "/", "", uid, nil, nil)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		var out SettlePrecheck
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	ent := k.user(enum.KYCEnterprise, "pc-ent", true)
	if p := get(ent); !p.CanRequest || p.BlockedReason != nil || p.POOverdue == nil {
		t.Fatalf("clean %+v", p)
	}
	ind := k.user(enum.KYCIndividual, "pc-ind", true)
	p := get(ind)
	if p.CanRequest || *p.BlockedCode != "individual" || strings.Contains(*p.BlockedReason, "税务师") || *p.BlockedReason != individualSettleText {
		t.Fatalf("individual %+v", p)
	}
	k.exec(`INSERT INTO seller_balances (seller_id, debt) VALUES ($1, 5000000) ON CONFLICT (seller_id) DO UPDATE SET debt = 5000000`, ent)
	p = get(ent)
	if p.CanRequest || *p.BlockedCode != "debt" || p.DebtMicros != 5_000_000 || !strings.Contains(*p.BlockedReason, "¥5.00") {
		t.Fatalf("debt %+v", p)
	}
	if _, err := k.s.CreateRequest(k.ctx, ent, CreateRequestInput{StatementIDs: []int64{1}, PayoutAccountID: 1}); errCode(err) != "conflict" ||
		!strings.Contains(err.Error(), "欠款") {
		t.Fatalf("create with debt: %v", err)
	}
	if rec := k.call(httpx.Handle(k.s.handleSettlePrecheck), "GET", "/", "", 0, nil, nil); rec.Code != 401 {
		t.Fatalf("anonymous %d", rec.Code)
	}
}

// 方案：保存即提交核验（同一事务记审计），户名预检接口给出应填户名与账户类型。
func TestPayoutSaveSubmitsAndExpectedHolder(t *testing.T) {
	k := newKit(t)
	ent := k.user(enum.KYCEnterprise, "ph-ent", true)
	id := k.payout(ent, enum.AccountCorporate, false)
	if n := k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'payout_account.verify_submit' AND object_id = $1`, ids.Format(ids.PayoutAccount, id)); n != 1 {
		t.Fatalf("auto submit audit %d", n)
	}
	bank := "工商银行"
	if _, err := k.s.UpdatePayoutAccount(k.ctx, ent, id, PayoutInput{BankName: &bank}); err != nil {
		t.Fatal(err)
	}
	if n := k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'payout_account.verify_submit' AND object_id = $1`, ids.Format(ids.PayoutAccount, id)); n != 2 {
		t.Fatalf("resubmit on change %d", n)
	}
	rec := k.call(httpx.Handle(k.s.handleExpectedHolder), "GET", "/", "", ent, nil, nil)
	var eh map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &eh)
	if rec.Code != 200 || eh["holder_name"] != k.name(ent) || eh["account_kind"] != "corporate" || eh["cooldown_days"] != float64(3) {
		t.Fatalf("expected holder %d %s", rec.Code, rec.Body)
	}
	none := k.user(0, "", false)
	rec = k.call(httpx.Handle(k.s.handleExpectedHolder), "GET", "/", "", none, nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &eh)
	if rec.Code != 200 || eh["holder_name"] != nil {
		t.Fatalf("no kyc %s", rec.Body)
	}
}

// 审查修正：提醒里的剩余天数按离截止还剩多久现算；已过期限（任务停过几天）的不再发「约 N 天后取消」，只走超期取消。
func TestInvoiceReminderLeftDaysAndOverdue(t *testing.T) {
	k := newKit(t)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	if _, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc}); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(25 * 24 * time.Hour) // 落在第 20 天那档，实际还剩 5 天
	if err := k.s.SendInvoiceReminders(k.ctx); err != nil {
		t.Fatal(err)
	}
	var body string
	_ = k.db.QueryRow(k.ctx, `SELECT body FROM messages WHERE user_id = $1 AND kind = 33`, seller).Scan(&body)
	if !strings.Contains(body, "约 5 天后") {
		t.Fatalf("left days %q", body)
	}
	// 另一张申请：停到第 31 天才跑，第 27 天那档没发过，也不能再发
	seller2, _, st2 := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc2 := k.payout(seller2, enum.AccountCorporate, true)
	if _, err := k.s.CreateRequest(k.ctx, seller2, CreateRequestInput{StatementIDs: []int64{st2.ID}, PayoutAccountID: acc2}); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(31 * 24 * time.Hour)
	if err := k.s.SendInvoiceReminders(k.ctx); err != nil {
		t.Fatal(err)
	}
	if n := k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 33`, seller2); n != 0 {
		t.Fatalf("overdue request must not get a reminder: %d", n)
	}
}
