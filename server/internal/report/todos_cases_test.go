package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 认定程序：卖家「认定程序待申诉」（截止前、未申诉）；运营「待出结论」（已申诉，或已披露且申诉已截止）；
// 没有「认定程序结论待复核」待办（超管或单管理员出结论即结案）。
func TestCaseTodos(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	ins := func(status int16, deadline time.Time, concludedBy *int64) {
		t.Helper()
		// 同一挂牌只能有一条未结案的：每条挂一个新挂牌
		lid, _ := testfx.Listing(t, p, testfx.Asset(t, p, f.seller, "案"+ids.Encode(ids.New()), "relay.example.com", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
		if _, err := p.Exec(bg, `INSERT INTO seller_cases (id, listing_id, seller_id, kind, status, period_from, period_to, summary, opened_by, opened_at,
			disclosed_at, appeal_deadline, appealed_at, result, basis, concluded_by, concluded_at)
			VALUES ($1, $2, $3, 1, $4::smallint, $5, $6, '摘要', $7, $5, $5, $8, CASE WHEN $4::smallint >= 3 THEN $5::timestamptz END,
			CASE WHEN $4::smallint = 4 THEN 1 END, CASE WHEN $4::smallint = 4 THEN '依据' END, $9, CASE WHEN $4::smallint = 4 THEN $5::timestamptz END)`,
			ids.New(), lid, f.seller, status, f.now.Add(-10*24*time.Hour), f.now.Add(-9*24*time.Hour), ops, deadline, concludedBy); err != nil {
			t.Fatal(err)
		}
	}
	future, past := f.now.Add(48*time.Hour), f.now.Add(-time.Hour)
	ins(enum.CaseDisclosed, future, nil) // 卖家待申诉
	ins(enum.CaseDisclosed, past, nil)   // 截止未申诉 → 运营待出结论
	ins(enum.CaseAppealed, future, nil)  // 已申诉、没到截止：卖家还能补充，不进待出结论
	ins(enum.CaseAppealed, past, nil)    // 已申诉、已截止 → 运营待出结论
	ins(enum.CaseConcluded, future, &sup)
	ins(enum.CaseDraft, future, nil) // 草稿不进任何待办

	r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
	c := todoTypes(r, "todos")["case_appeal_pending"]
	if c == nil || num(c["count"]) != 1 || c["target"] != "/sell/cases" || c["due_at"] == nil {
		t.Fatalf("seller case todo %s", r.Raw)
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, ops, enum.RoleOperator), "/api/admin/todos")
	if c := todoTypes(r, "items")["cases_to_conclude"]; c == nil || num(c["count"]) != 2 || c["target"] != "/admin/cases?tab=conclude" {
		t.Fatalf("ops conclude todo %s", r.Raw)
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/api/admin/todos")
	if _, ok := todoTypes(r, "items")["cases_to_review"]; ok {
		t.Fatalf("cases_to_review removed in D84 %s", r.Raw)
	}
	for _, k := range []string{"cases_to_conclude"} {
		if todoTitle(k) == k {
			t.Fatalf("staff notify title missing for %s", k)
		}
	}
}
