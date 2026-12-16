package procurement_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/report"
)

// TestProcurementMultiRoleHTTP 通过正式路由、角色和会话中间件跑通采购到退还余款。
// 测试会话在独立 Redis 命名空间内创建，付款凭证和流水号为样本数据，不触发银行转账。
func TestProcurementMultiRoleHTTP(t *testing.T) {
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		t.Skip("需提供 ST_TEST_REDIS_URL 运行分角色路由测试")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal("ST_TEST_REDIS_URL 配置有误")
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })
	user, admin := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	user.Name, admin.Name = "po-user-"+ids.RandomToken(8), "po-admin-"+ids.RandomToken(8)
	sessions := auth.NewManager(rdb, user, admin, false)
	f := procurement.NewApprovalFixture(t)
	f.Deps.Sessions = sessions
	mux := http.NewServeMux()
	procurement.Register(mux, f.Deps)
	report.Register(mux, f.Deps)
	api := httpx.RequestMeta(mux)

	type result map[string]any
	type client func(method, path, body string, expected int) result
	as := func(realm auth.Realm, id int64, role int16) client {
		t.Helper()
		ctx := httpx.WithMeta(context.Background(), &httpx.Meta{ClientIP: "127.0.0.1"})
		login := httptest.NewRecorder()
		session, err := sessions.Create(ctx, login, realm, id, role)
		if err != nil {
			t.Fatal(err)
		}
		cookies := login.Result().Cookies()
		request := func(method, path, body string) *http.Request {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(auth.CSRFHeader, session.CSRF)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			return req
		}
		t.Cleanup(func() {
			if err := sessions.Destroy(ctx, httptest.NewRecorder(), request("GET", "/", ""), realm); err != nil {
				t.Error(err)
			}
		})
		return func(method, path, body string, expected int) result {
			t.Helper()
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, request(method, path, body))
			if rec.Code != expected {
				t.Fatalf("角色 %d %s %s: %d want %d: %.320s", role, method, path, rec.Code, expected, rec.Body.String())
			}
			var data result
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
	ops := as(admin, f.Ops, enum.RoleOperator)
	fin, fin2 := as(admin, f.Fin, enum.RoleFinance), as(admin, f.Fin2, enum.RoleFinance)
	super := as(admin, f.Super, enum.RoleSuper)
	seller := as(user, f.Seller, 0)
	checkTodo := func(c client, section, typ string, want int) {
		t.Helper()
		data := c("GET", "/api/admin/todos", "", 200)
		all, _ := data[section].([]any)
		got := 0
		for _, v := range all {
			item := v.(map[string]any)
			if item["type"] == typ {
				got += int(item["count"].(float64))
			}
		}
		if got != want {
			t.Fatalf("%s %s count %d want %d", section, typ, got, want)
		}
	}
	status := func(data result, want string) {
		t.Helper()
		if data["status"] != want {
			t.Fatalf("status %v want %s", data["status"], want)
		}
	}
	only := func(data result) map[string]any {
		t.Helper()
		rows, _ := data["items"].([]any)
		if len(rows) != 1 {
			t.Fatalf("expected one row, got %d", len(rows))
		}
		return rows[0].(map[string]any)
	}
	const pass = `{"approve":true,"note":"已核实申请和凭据"}`
	const reject = `{"approve":false,"note":"请补充合同材料"}`
	const orders = "/api/admin/purchase-orders"
	const payments = "/api/admin/po-payments"
	draft := ops("POST", orders, f.Body, 200)
	poID := draft["id"].(string)
	po := orders + "/" + poID
	supplierPO := "/api/console/sell/purchase-orders/" + poID
	status(ops("POST", po+"/submit", "", 200), "approving")
	checkTodo(fin, "items", "po_review", 1)
	checkTodo(ops, "waiting", "po_review", 1)
	seller("GET", supplierPO, "", 404)
	ops("POST", po+"/review", pass, 403)
	status(fin("POST", po+"/review", reject, 200), "draft")
	checkTodo(fin, "items", "po_review", 0)

	// 财务退回与超管退回都要重新经过财务，工作台不能读到上轮缓存。
	for i := 0; i < 2; i++ {
		ops("PUT", po, f.Body, 200)
		ops("POST", po+"/submit", "", 200)
		checkTodo(fin, "items", "po_review", 1)
		fin("GET", po+"/precheck", "", 200)
		status(fin("POST", po+"/review", pass, 200), "approving")
		checkTodo(fin, "waiting", "po_approve", 1)
		checkTodo(super, "items", "po_approve", 1)
		fin2("POST", po+"/approve", pass, 403)
		if i == 0 {
			status(super("POST", po+"/approve", reject, 200), "draft")
			checkTodo(super, "items", "po_approve", 0)
		}
	}
	status(super("POST", po+"/approve", pass, 200), "supplier_confirming")
	checkTodo(super, "items", "po_approve", 0)
	status(seller("POST", supplierPO+"/confirm", `{"agreement_id":"`+f.Agreement+`"}`, 200), "paying")

	batch := func(kind string, amount int64) string {
		t.Helper()
		row := only(fin("GET", payments+"?po_id="+poID+"&status=due&kind="+kind, "", 200))
		if row["amount_micros"] != float64(amount) {
			t.Fatalf("%s amount %v, want %d", kind, row["amount_micros"], amount)
		}
		return payments + "/" + row["id"].(string)
	}
	register := func(path, ref string) {
		t.Helper()
		status(fin("POST", path+"/register", fmt.Sprintf(`{"bank_ref":"%s","paid_on":"2026-11-14","voucher_key":"voucher/%s.pdf"}`, ref, ref), 200), "pending_review")
		checkTodo(fin, "waiting", "po_payments_review", 1)
		checkTodo(fin, "items", "po_payments_review", 0)
		checkTodo(fin2, "items", "po_payments_review", 1)
	}
	checkBalance := func(paid, balance, refunded int64) {
		t.Helper()
		order := ops("GET", po, "", 200)
		for field, want := range map[string]int64{"prepay_paid_micros": paid, "prepay_balance_micros": balance, "refunded_micros": refunded} {
			if order[field] != float64(want) {
				t.Fatalf("%s %v want %d", field, order[field], want)
			}
		}
	}
	first := batch("prepay", 500_000_000)
	register(first, "PAY-1")
	fin("POST", first+"/review", pass, 403)
	status(fin2("POST", first+"/review", reject, 200), "due")
	checkTodo(fin2, "items", "po_payments_review", 0)
	checkBalance(0, 0, 0)
	register(first, "PAY-2")
	status(fin2("POST", first+"/review", pass, 200), "done")
	fin2("POST", first+"/review", pass, 409)
	checkBalance(500_000_000, 500_000_000, 0)
	// 追加 200 元，累计超过审批线，仅超管有待办。批准只生成待付款，实付待复核。
	ops("POST", po+"/top-ups", `{"amount_micros":200000000,"reason":"扩容申请"}`, 200)
	checkTodo(fin, "items", "po_top_ups", 0)
	checkTodo(super, "items", "po_top_ups", 1)
	topup := only(super("GET", payments+"?todo=topup", "", 200))["id"].(string)
	status(super("POST", payments+"/"+topup+"/approve-top-up", pass, 200), "due")
	checkBalance(500_000_000, 500_000_000, 0)
	second := batch("prepay", 200_000_000)
	register(second, "PAY-3")
	status(fin2("POST", second+"/review", pass, 200), "done")
	checkBalance(700_000_000, 700_000_000, 0)

	// 豁免调价和超线扣款均交给超管处理。驳回后不应改变余额。
	item := ops("GET", po, "", 200)["items"].([]any)[0].(map[string]any)["id"].(string)
	sale := ops("POST", po+"/items/"+item+"/sale-price", `{"price_in_micros_per_m":2200000,"price_out_micros_per_m":8800000,"price_cache_read_micros_per_m":550000,"price_cache_write_micros_per_m":2200000,"floor_override":true,"reason":"合同约定"}`, 200)
	checkTodo(fin, "items", "po_sale_prices", 0)
	checkTodo(super, "items", "po_sale_prices", 1)
	status(super("POST", "/api/admin/procurement/sale-prices/"+sale["id"].(string)+"/review", reject, 200), "rejected")
	checkTodo(super, "items", "po_sale_prices", 0)
	ded := ops("POST", po+"/deductions", `{"rule":"other","period_from":"2026-11-14T01:00:00Z","period_to":"2026-11-14T02:00:00Z","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`, 200)
	dpath := "/api/admin/po-deductions/" + ded["id"].(string)
	status(fin("POST", dpath+"/review", pass, 200), "pending_super")
	checkTodo(super, "items", "po_deductions_approve", 1)
	status(super("POST", dpath+"/approve", reject, 200), "rejected")
	checkTodo(super, "items", "po_deductions_approve", 0)

	super("POST", po+"/terminate", `{"reason":"双方协商终止"}`, 200)
	refund := batch("refund", 700_000_000)
	register(refund, "REFUND-1")
	checkBalance(700_000_000, 700_000_000, 0)
	status(fin2("POST", refund+"/review", pass, 200), "done")
	checkTodo(fin2, "items", "po_payments_review", 0)
	status(ops("GET", po, "", 200), "closed")
	checkBalance(700_000_000, 0, 700_000_000)
	// 只有两笔预付与一次退还实际过账。核对经办与复核人、退回和重提次数。
	rawID, err := ids.Parse(ids.PurchaseOrder, poID)
	if err != nil {
		t.Fatal(err)
	}
	if f.Scalar(`SELECT count(*) FROM po_ledger WHERE po_id=$1 AND kind IN ($2,$3)`, rawID, enum.POLedPrepay, enum.POLedRefund) != 3 ||
		f.Scalar(`SELECT COALESCE(sum(amount),0)::bigint FROM po_ledger WHERE po_id=$1`, rawID) != 0 {
		t.Fatal("预付台账不平或重复过账")
	}
	for _, tc := range []struct {
		actor          int64
		action, object string
		count          int64
	}{
		{f.Ops, "purchase_order.submit", poID, 3}, {f.Fin, "purchase_order.return", poID, 1}, {f.Super, "purchase_order.return", poID, 1},
		{f.Fin, "purchase_order.review", poID, 2}, {f.Super, "purchase_order.approve", poID, 1},
		{f.Fin, "po_payment.register", strings.TrimPrefix(first, payments+"/"), 2}, {f.Fin2, "po_payment.review", strings.TrimPrefix(first, payments+"/"), 2},
	} {
		if n := f.Scalar(`SELECT count(*) FROM audit_logs WHERE actor_type=$1 AND actor_id=$2 AND action=$3 AND object_id=$4`, enum.ActorStaff, tc.actor, tc.action, tc.object); n != tc.count {
			t.Fatalf("%s actor %d: audits %d want %d", tc.action, tc.actor, n, tc.count)
		}
	}
}
