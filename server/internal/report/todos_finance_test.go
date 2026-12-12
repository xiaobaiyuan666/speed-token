package report

import (
	"context"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 银行文件配不上 / 关单后到账、视为确认后的异议进财务的统一待办（运营看不到），落点与员工通知标题都登记了。
func TestFinanceBatch3Todos(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	imp := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO bank_imports (id, import_no, kind, object_key, file_sha256, row_count, total_amount, uploaded_by)
		VALUES ($1, 'BI1', 2, 'k', 'h', 2, 3000000, $2)`, imp, fin); err != nil {
		t.Fatal(err)
	}
	for i, st := range []int16{2, 6} {
		if _, err := p.Exec(bg, `INSERT INTO bank_import_rows (id, import_id, kind, line_no, serial, amount, state) VALUES ($1, $2, 2, $3, $4, 1000000, $5)`,
			ids.New(), imp, i+2, "S"+ids.Encode(ids.New()), st); err != nil {
			t.Fatal(err)
		}
	}
	r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fin, enum.RoleFinance), "/api/admin/todos")
	got := todoTypes(r, "items")
	for typ, target := range map[string]string{"bank_rows_unmatched": "/admin/bank-files?tab=unmatched", "bank_late_arrivals": "/admin/bank-files?tab=late"} {
		if got[typ] == nil || got[typ]["target"] != target || num(got[typ]["count"]) != 1 {
			t.Fatalf("%s: %s", typ, r.Raw)
		}
		if todoTitle(typ) == typ {
			t.Fatalf("%s has no notification title", typ)
		}
	}
	for _, typ := range []string{"statements_late_disputed", "bank_rows_matched"} {
		if todoTitle(typ) == typ {
			t.Fatalf("%s has no notification title", typ)
		}
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, ops, enum.RoleOperator), "/api/admin/todos")
	if todoTypes(r, "items")["bank_late_arrivals"] != nil {
		t.Fatal("ops must not see bank rows")
	}
}
