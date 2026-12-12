package report

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 联系平台：留言进运营待办（落点用户 › 用户留言）、回复以站内信发给用户；目录缺口进运营待办。
func TestContactAndCatalogGapTodos(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	op := staffRow(t, f, "op", enum.RoleOperator)
	if r := callPost(t, f.h.createContact, testfx.UserCtx(bg, f.seller), `{"topic":"catalog","page":"/sell/new","object_ref":"mock-x","body":""}`); r.Code != 400 {
		t.Fatalf("empty body %d", r.Code)
	}
	r := callPost(t, f.h.createContact, testfx.UserCtx(bg, f.seller), `{"topic":"catalog","page":"//evil.example.com","object_ref":"mock-x","body":"想卖 mock-x"}`)
	if r.Code != 200 {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	cid := r.Body["id"].(string)
	var page string
	if err := p.QueryRow(bg, `SELECT page FROM contact_requests`).Scan(&page); err != nil || page != "/" {
		t.Fatalf("page must be cleaned: %q %v", page, err)
	}
	if _, err := p.Exec(bg, `INSERT INTO catalog_gaps (name, status, occurrences, requested, first_seen_at, last_seen_at) VALUES ('mock-x', 1, 3, true, $1, $1),
		('gpt-4o', 1, 1, false, $1, $1)`, f.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// 只计卖家申请的和近 7 天新出现的：8 天前检测发现、没人申请的不计；30 天前卖家申请的照计
	if _, err := p.Exec(bg, `INSERT INTO catalog_gaps (name, status, occurrences, requested, first_seen_at, last_seen_at) VALUES ('old-seen', 1, 5, false, $1, $1),
		('old-asked', 1, 1, true, $2, $2)`, f.now.Add(-8*24*time.Hour), f.now.Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, op, enum.RoleOperator), "/api/admin/todos")
	td := todoTypes(r, "items")
	if c := td["contact_requests"]; c == nil || c["target"] != "/admin/contacts" || num(c["count"]) != 1 {
		t.Fatalf("contact todo %s", r.Raw)
	}
	// 已在目录里的（gpt-4o）不算缺口；mock-x + old-asked
	if g := td["catalog_gaps"]; g == nil || num(g["count"]) != 2 || g["target"] != "/admin/models?tab=gaps" {
		t.Fatalf("gap todo %s", r.Raw)
	}
	if todoTitle("contact_requests") == "contact_requests" || todoTitle("catalog_gaps") == "catalog_gaps" {
		t.Fatal("staff notify titles")
	}
	r = call(t, f.h.adminContacts, testfx.StaffCtx(bg, op, enum.RoleOperator), "/api/admin/contact-requests?status=open")
	if r.Code != 200 || num(r.Body["total"]) != 1 {
		t.Fatalf("admin list %s", r.Raw)
	}
	req := httptest.NewRequest("POST", "/x", strings.NewReader(`{"reply":"已安排收录，预计本周内上线"}`)).WithContext(testfx.StaffCtx(bg, op, enum.RoleOperator))
	req.SetPathValue("id", cid)
	rec := httptest.NewRecorder()
	httpx.Handle(f.h.replyContact).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("reply %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := p.QueryRow(bg, `SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '平台回复了你的留言%'`, f.seller).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reply message %d %v", n, err)
	}
	req = httptest.NewRequest("POST", "/x", strings.NewReader(`{"reply":"再回一次"}`)).WithContext(testfx.StaffCtx(bg, op, enum.RoleOperator))
	req.SetPathValue("id", cid)
	rec = httptest.NewRecorder()
	httpx.Handle(f.h.replyContact).ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("reply twice %d", rec.Code)
	}
	r = call(t, f.h.myContacts, testfx.UserCtx(bg, f.seller), "/api/console/contact")
	var items []map[string]any
	b, _ := json.Marshal(r.Body["items"])
	_ = json.Unmarshal(b, &items)
	if len(items) != 1 || items[0]["status"] != "replied" {
		t.Fatalf("my contacts %s", r.Raw)
	}
}

// 高于新限价且没开自动调价规则的进卖家待办（只有一个时直达资产）；开了规则的不进；规则要卖家确认的进「自动调价需要你确认」。
func TestSellerPriceTodos(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	if _, err := p.Exec(bg, `UPDATE listings SET price_cap_exceeded_since = $2 WHERE id = $1`, f.lA, f.now.Add(-2*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var asset int64
	_ = p.QueryRow(bg, `SELECT asset_id FROM listings WHERE id = $1`, f.lA).Scan(&asset)
	r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
	td := todoTypes(r, "todos")
	c := td["listings_above_cap"]
	if c == nil || c["target"] != "/sell/assets/"+ids.Format(ids.Asset, asset) || num(c["days_left"]) != 5 {
		t.Fatalf("above cap todo %s", r.Raw)
	}
	if _, err := p.Exec(bg, `INSERT INTO listing_price_rules (listing_id, seller_id, mode, ratio_ppm, floor_in, floor_out, enabled, last_run_day, last_run_at,
		last_outcome, last_note, suggest_in, suggest_out, suggest_at, created_at, updated_at)
		VALUES ($1, $2, 1, 900000, 100, 100, true, ($3 AT TIME ZONE 'Asia/Shanghai')::date, $3, 3, '低于限价下限', 100, 100, $3, $3, $3)`, f.lA, f.seller, f.now); err != nil {
		t.Fatal(err)
	}
	r = call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
	td = todoTypes(r, "todos")
	// 审查修复：规则执行了但没调成（这里是「要你确认」），超上限的待办照常出
	if _, ok := td["listings_above_cap"]; !ok {
		t.Fatalf("rule ran but did not fix: still a todo %s", r.Raw)
	}
	if a := td["price_rule_attention"]; a == nil || num(a["count"]) != 1 {
		t.Fatalf("rule attention %s", r.Raw)
	}
	aboveCap := func(want bool, why string) {
		t.Helper()
		f.d.Settings.Invalidate()
		r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
		if _, ok := todoTypes(r, "todos")["listings_above_cap"]; ok != want {
			t.Fatalf("%s: above cap todo shown=%v want %v %s", why, ok, want, r.Raw)
		}
	}
	setRule := func(outcome int16, ranAt time.Time) {
		t.Helper()
		if _, err := p.Exec(bg, `UPDATE listing_price_rules SET last_outcome = $2, last_run_at = $3 WHERE listing_id = $1`, f.lA, outcome, ranAt); err != nil {
			t.Fatal(err)
		}
	}
	setRule(6, f.now) // 暂无指导价，今天没有调价
	aboveCap(true, "no reference")
	setRule(4, f.now) // 改价次数用完
	aboveCap(true, "no quota")
	setRule(1, f.now) // 已代调
	aboveCap(false, "changed")
	setRule(6, f.now.Add(-3*24*time.Hour)) // 超出上限后还没执行过：等系统下一次执行
	aboveCap(false, "waiting for next run")
	// 自动调价是内置规则，没有平台总开关（原 auto_listing_price_rule 已删除）
}
