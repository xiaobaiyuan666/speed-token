package payment

import (
	"context"
	"encoding/csv"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/enum"
)

func readCSV(t *testing.T, b []byte) [][]string {
	t.Helper()
	s := string(b)
	if !strings.HasPrefix(s, csvx.BOM) {
		t.Fatalf("no BOM: %q", s[:min(len(s), 40)])
	}
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(s, csvx.BOM))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// 买家充值订单导出只含本人、按展示状态筛选；管理端导出先写审计、带脱敏手机号。
func TestRechargeOrderExports(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	paid := f.pay(f.user, 20_000_000)
	pending, err := f.create(f.user, 30_000_000)
	if err != nil {
		t.Fatal(err)
	}
	other := f.newUser("13700000390", enum.KYCNone)
	f.pay(other, 10_000_000)

	uctx := auth.WithUser(context.Background(), &auth.Session{SubjectID: f.user})
	code, b := f.call(uctx, h.exportMyOrders, "GET", "/x", "", nil)
	if code != 200 {
		t.Fatalf("buyer export %d %s", code, b)
	}
	recs := readCSV(t, b)
	if len(recs) != 3 || recs[0][0] != "订单号" {
		t.Fatalf("buyer rows %v", recs)
	}
	nos := map[string]string{}
	for _, r := range recs[1:] {
		nos[r[0]] = r[4]
	}
	if nos[paid] != "已支付" || nos[pending] != "待支付" {
		t.Fatalf("buyer statuses %v", nos)
	}
	if recs[1][5] != "30.00" && recs[1][5] != "20.00" {
		t.Fatalf("amount yuan %v", recs[1])
	}
	code, b = f.call(uctx, h.exportMyOrders, "GET", "/x?status=paid", "", nil)
	if recs := readCSV(t, b); code != 200 || len(recs) != 2 || recs[1][0] != paid {
		t.Fatalf("buyer status filter %d %v", code, recs)
	}
	if code, _ := f.call(uctx, h.exportMyOrders, "GET", "/x?status=bogus", "", nil); code != 400 {
		t.Fatalf("bad status %d", code)
	}
	if code, _ := f.call(uctx, h.exportMyOrders, "GET", "/x?from=nope", "", nil); code != 400 {
		t.Fatalf("bad from %d", code)
	}

	_, sctx := f.newStaff("fin_exp")
	code, b = f.call(sctx, h.adminExportOrders, "GET", "/x?status=paid", "", nil)
	if code != 200 {
		t.Fatalf("admin export %d %s", code, b)
	}
	recs = readCSV(t, b)
	if len(recs) != 3 || recs[0][1] != "用户 ID" {
		t.Fatalf("admin rows %v", recs)
	}
	for _, r := range recs[1:] {
		if !strings.Contains(r[2], "****") || len(r[2]) != 11 {
			t.Fatalf("phone not masked %v", r)
		}
	}
	var n int
	var after string
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*), max(after::text) FROM audit_logs WHERE action = 'recharge_order.export'`).Scan(&n, &after); err != nil || n != 1 ||
		!strings.Contains(after, `"expected_rows": 2`) || !strings.Contains(after, `"status": "paid"`) {
		t.Fatalf("export audit %d %s %v", n, after, err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'recharge_order.export_done' AND after->>'complete' = 'true'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("export done audit %d %v", n, err)
	}
	if code, _ := f.call(sctx, h.adminExportOrders, "GET", "/x?tab=nope", "", nil); code != 400 {
		t.Fatalf("bad tab %d", code)
	}
}
