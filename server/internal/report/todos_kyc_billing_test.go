package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 买家开票、冲红进财务待办；落点、到期时间、员工通知标题齐全。取消实名事后抽查：存量未处理的抽查不再进待办。
func TestKYCBillingTodos(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	vid := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, submitted_at)
		VALUES ($1, $2, 1, '张三', '\x00', '1234', 'h-kyc-todo', 3, now())`, vid, f.buyer); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `INSERT INTO kyc_audits (verification_id, user_id, kind, reason, created_at, due_at) VALUES ($1, $2, 1, 1, $3, $4)`,
		vid, f.buyer, f.now.Add(-96*time.Hour), f.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i, st := range []int16{1, 2, 3} {
		if _, err := p.Exec(bg, `INSERT INTO buyer_bills (id, user_id, month, invoiceable, generated_at, refreshed_at, invoice_status, invoice_amount, requested_at,
			invoice_no, issued_at, red_needed, red_flagged_at)
			VALUES ($1, $2, make_date(2026, $3::int, 1), 1000000, now(), now(), $4::smallint, 1000000, $5, CASE WHEN $4::smallint = 3 THEN 'INV0000001' END, CASE WHEN $4::smallint = 3 THEN now() END,
			CASE WHEN $4::smallint = 3 THEN 200000 ELSE 0 END, CASE WHEN $4::smallint = 3 THEN now() END)`,
			ids.New(), f.buyer, 7+i, st, f.now.Add(-time.Duration(i+1)*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, ops, enum.RoleOperator), "/api/admin/todos")
	if _, ok := todoTypes(r, "items")["kyc_audits"]; ok {
		t.Fatalf("kyc audits removed in D84 %s", r.Raw)
	}
	if _, ok := todoTypes(r, "items")["buyer_invoices"]; ok {
		t.Fatalf("ops must not see buyer invoices %s", r.Raw)
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fin, enum.RoleFinance), "/api/admin/todos")
	bi := todoTypes(r, "items")["buyer_invoices"]
	if bi == nil || num(bi["count"]) != 2 || bi["target"] != "/admin/buyer-invoices?tab=requested" || bi["due_at"] == nil || num(bi["amount_micros"]) != 2_000_000 {
		t.Fatalf("finance buyer invoices %s", r.Raw)
	}
	red := todoTypes(r, "items")["buyer_invoices_red"]
	if red == nil || num(red["count"]) != 1 || red["target"] != "/admin/buyer-invoices?tab=red" || num(red["amount_micros"]) != 200_000 {
		t.Fatalf("finance red %s", r.Raw)
	}
	for _, k := range []string{"buyer_invoices", "buyer_invoices_red"} {
		if todoTitle(k) == k {
			t.Fatalf("staff notify title missing for %s", k)
		}
	}
}
