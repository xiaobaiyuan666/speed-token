package report

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func staffRow(t *testing.T, f *fixture, name string, role int16) int64 {
	t.Helper()
	id := ids.New()
	if _, err := f.d.DB.Exec(context.Background(), `INSERT INTO staff (id, username, password_hash, role, display_name) VALUES ($1, $2, 'x', $3, $2)`,
		id, name+"-"+ids.Encode(id), role); err != nil {
		t.Fatal(err)
	}
	return id
}

func todoTypes(r resp, key string) map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := r.Body[key].([]any)
	for _, x := range list {
		m := x.(map[string]any)
		out[m["type"].(string)] = m
	}
	return out
}

// 财务发起的调账只给超管复核；超管自己发起的不进他自己的「待我处理」，进「我发起、等别人」；「我的审批」带快捷处理。
func TestWorkbenchFourEyes(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	sup2 := staffRow(t, f, "sup2", enum.RoleSuper)
	for _, applicant := range []int64{fin, sup} {
		if _, err := p.Exec(bg, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, status, created_at)
			VALUES ($1, 1, $2, 1, -500000, '测试调账', $3, 1, $4)`, ids.New(), f.buyer, applicant, f.now.Add(-96*time.Hour /* 往前 4 天：无论星期几都已过 1 个工作日，周末跑也稳定 */)); err != nil {
			t.Fatal(err)
		}
	}
	// 财务：调账复核是超管的事，不在「待我处理」；自己发起的那张在「我发起、等别人」
	r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fin, enum.RoleFinance), "/api/admin/todos")
	if _, ok := todoTypes(r, "items")["adjustment_reviews"]; ok {
		t.Fatalf("finance must not get adjustment review %s", r.Raw)
	}
	if w := todoTypes(r, "waiting")["adjustment_reviews"]; w == nil || num(w["count"]) != 1 {
		t.Fatalf("finance waiting %s", r.Raw)
	}
	// 超管 sup：只算财务发起的那张（自己发起的排除），1 个工作日已过 → 超期
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/api/admin/todos")
	it := todoTypes(r, "items")["adjustment_reviews"]
	if it == nil || num(it["count"]) != 1 || num(it["amount_micros"]) != 500000 || it["target"] != "/admin/adjustments?status=pending" {
		t.Fatalf("super todo %s", r.Raw)
	}
	if w := todoTypes(r, "waiting")["adjustment_reviews"]; w == nil || num(w["count"]) != 1 {
		t.Fatalf("super waiting %s", r.Raw)
	}
	// 另一位超管两张都能处理
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, sup2, enum.RoleSuper), "/api/admin/todos")
	if it := todoTypes(r, "items")["adjustment_reviews"]; it == nil || num(it["count"]) != 2 {
		t.Fatalf("super2 todo %s", r.Raw)
	}
	// 超管按财务视角看：没有调账复核
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, sup2, enum.RoleSuper), "/api/admin/todos?role=finance")
	if _, ok := todoTypes(r, "items")["adjustment_reviews"]; ok {
		t.Fatalf("super as finance %s", r.Raw)
	}
	// 我的审批：sup 只看到财务那张，带发起人、金额、快捷处理、超期
	r = call(t, f.h.adminApprovals, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/api/admin/todos/approvals")
	list := r.Body["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("approvals %s", r.Raw)
	}
	row := list[0].(map[string]any)
	if row["type"] != "adjustment_reviews" || !strings.HasPrefix(row["id"].(string), "adj_") || row["quick"] != "adjustment" ||
		num(row["amount_micros"]) != -500000 || row["warn"] != "扣减余额" || !strings.HasPrefix(row["initiator"].(string), "fin-") || row["overdue"] != true {
		t.Fatalf("approval row %v", row)
	}
	// 财务看不到超管的审批
	if r := call(t, f.h.adminApprovals, testfx.StaffCtx(bg, fin, enum.RoleFinance), "/x"); len(r.Body["items"].([]any)) != 0 {
		t.Fatalf("finance approvals %s", r.Raw)
	}
}

// 结算复核那一步排除首审人（多人模式）。不再进「我发起、等别人」与「我的审批」，只在待办里直达结算申请页「待复核」。
func TestWorkbenchSettlementSecondReviewer(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	fin1 := staffRow(t, f, "f1", enum.RoleFinance)
	fin2 := staffRow(t, f, "f2", enum.RoleFinance)
	sr := ids.New()
	if _, err := f.d.DB.Exec(bg, `INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot, status, reviewer_id, reviewed_at, created_at, updated_at)
		VALUES ($1::bigint, 'SR-W-'||$1::text, $2, '{1}', 6000000000, '{}', $3, $4, $5, $5, $5)`, sr, f.seller, enum.SettleReviewing, fin1, f.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fin1, enum.RoleFinance), "/x")
	if _, ok := todoTypes(r, "items")["settlement_reviews"]; ok {
		t.Fatalf("first reviewer must not review again %s", r.Raw)
	}
	if w := todoTypes(r, "waiting")["settlement_reviews"]; w != nil {
		t.Fatalf("waiting %s", r.Raw)
	}
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fin2, enum.RoleFinance), "/x")
	if it := todoTypes(r, "items")["settlement_reviews"]; it == nil || it["target"] != "/admin/settlements?tab=requests&sub=second" {
		t.Fatalf("second reviewer %s", r.Raw)
	}
	r = call(t, f.h.adminApprovals, testfx.StaffCtx(bg, fin2, enum.RoleFinance), "/x")
	for _, x := range r.Body["items"].([]any) {
		if x.(map[string]any)["type"] == "settlement_reviews" {
			t.Fatalf("approvals %s", r.Raw)
		}
	}
}

// 员工通知——第一次只记基线；之后新待办、超期各通知一次（去重），你发起的单被复核也通知；标已读。
func TestStaffNotify(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	n := &staffNotifier{h: f.h}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	var c int64
	if err := p.QueryRow(bg, `SELECT count(*) FROM staff_notifications`).Scan(&c); err != nil || c != 0 {
		t.Fatalf("baseline run must not notify: %d %v", c, err)
	}
	adj := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, status, created_at)
		VALUES ($1, 1, $2, 1, 100000, '测试', $3, 1, $4)`, adj, f.buyer, fin, f.now.Add(-96*time.Hour /* 往前 4 天：无论星期几都已过 1 个工作日，周末跑也稳定 */)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := n.Run(bg); err != nil {
			t.Fatal(err)
		}
	}
	kinds := func(staff int64) map[string]int {
		out := map[string]int{}
		rows, err := p.Query(bg, `SELECT kind FROM staff_notifications WHERE staff_id = $1`, staff)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			_ = rows.Scan(&k)
			out[k]++
		}
		return out
	}
	if k := kinds(sup); k["new_todo"] != 1 || k["overdue"] != 1 {
		t.Fatalf("super notes %v", k)
	}
	if k := kinds(fin); len(k) != 0 {
		t.Fatalf("finance notes %v", k)
	}
	// 超管复核通过 → 发起人（财务）收到「你发起的调账单已通过」
	if _, err := p.Exec(bg, `UPDATE adjustments SET status = 2, reviewer_id = $2, decided_at = $3 WHERE id = $1`, adj, sup, f.now); err != nil {
		t.Fatal(err)
	}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	if k := kinds(fin); k["reviewed"] != 1 {
		t.Fatalf("finance reviewed %v", k)
	}
	// 管理端减负：调账待复核清零后，超管那两条（有新待办、已超期）自动标为已读，记录保留
	r := call(t, f.h.staffNotifications, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/api/admin/notifications")
	if num(r.Body["unread"]) != 0 || len(r.Body["items"].([]any)) != 2 {
		t.Fatalf("auto read on clear %s", r.Raw)
	}
	// 以下测手动标为已读：先把两条恢复为未读
	if _, err := p.Exec(bg, `UPDATE staff_notifications SET read_at = NULL WHERE staff_id = $1`, sup); err != nil {
		t.Fatal(err)
	}
	r = call(t, f.h.staffNotifications, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/api/admin/notifications")
	if num(r.Body["unread"]) != 2 || len(r.Body["items"].([]any)) != 2 {
		t.Fatalf("list %s", r.Raw)
	}
	first := r.Body["items"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(first["id"].(string), "snt_") || first["target"] != "/admin/adjustments?status=pending" {
		t.Fatalf("note %v", first)
	}
	rr := callPost(t, f.h.staffNotificationsRead, testfx.StaffCtx(bg, sup, enum.RoleSuper), `{"ids":["`+first["id"].(string)+`"]}`)
	if rr.Code != 200 || num(rr.Body["unread"]) != 1 {
		t.Fatalf("read %d %s", rr.Code, rr.Raw)
	}
	// 别人的通知标不了
	if rr := callPost(t, f.h.staffNotificationsRead, testfx.StaffCtx(bg, fin, enum.RoleFinance), `{"all":true}`); num(rr.Body["unread"]) != 0 {
		t.Fatalf("fin read all %s", rr.Raw)
	}
	if r := call(t, f.h.staffNotifications, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/x?unread=true"); num(r.Body["unread"]) != 1 || len(r.Body["items"].([]any)) != 1 {
		t.Fatalf("unread list %s", r.Raw)
	}
}

func TestNextAutoRetest(t *testing.T) {
	p := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		after time.Duration
		want  time.Duration
	}{{0, 30 * time.Minute}, {40 * time.Minute, 2 * time.Hour}, {3 * time.Hour, 6 * time.Hour}, {7 * time.Hour, 24 * time.Hour},
		{25 * time.Hour, 48 * time.Hour}, {50 * time.Hour, 72 * time.Hour}} {
		if got := NextAutoRetest(p, p.Add(c.after)); !got.Equal(p.Add(c.want)) {
			t.Fatalf("after %v: got %v want %v", c.after, got.Sub(p), c.want)
		}
	}
}

// 卖家统一待办——争议待回应（一笔时直达）、横幅（被系统暂停、欠款）、供应商身份。
func TestSellerTodosUnified(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	dsp := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, seller_reply_deadline, created_at)
		VALUES ($1::bigint, 'DP-S-'||$1::text, $2, $3, 1, $4, $5, $6)`, dsp, f.buyer, f.seller, enum.DisputeSellerReply, f.now.Add(30*time.Hour), f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `UPDATE listings SET status = $2, paused_by = $3, pause_reason = 'unavailable', paused_at = $4 WHERE id = $1`,
		f.lA, enum.ListingPaused, enum.PausedBySystem, f.now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `INSERT INTO seller_balances (seller_id, debt) VALUES ($1, 1200000)
		ON CONFLICT (seller_id) DO UPDATE SET debt = EXCLUDED.debt`, f.seller); err != nil {
		t.Fatal(err)
	}
	r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	td := todoTypes(r, "todos")
	d := td["disputes_to_reply"]
	if d == nil || d["target"] != "/sell/disputes?status=seller_reply&id="+ids.Format(ids.Dispute, dsp) || num(d["days_left"]) != 2 {
		t.Fatalf("dispute todo %s", r.Raw)
	}
	if _, ok := td["listings_paused_by_platform"]; !ok {
		t.Fatalf("paused todo %s", r.Raw)
	}
	bn := todoTypes(r, "banners")
	if bn["paused_by_system"] == nil || bn["arrears"] == nil || num(bn["arrears"]["amount_micros"]) != 1200000 {
		t.Fatalf("banners %s", r.Raw)
	}
	if num(r.Body["disputes_to_reply"]) != 1 || r.Body["is_supplier"] != false {
		t.Fatalf("flags %s", r.Raw)
	}
	// 暂停后自动重测是内置规则（没有开关）：给出自动重测时间
	r = call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/api/console/sell/todos")
	hd := todoTypes(r, "handling")["auto_retest"]
	if hd == nil || hd["listing_id"] != ids.Format(ids.Listing, f.lA) {
		t.Fatalf("handling %s", r.Raw)
	}
	want := f.now.Add(20 * time.Minute).UTC().Format(time.RFC3339)
	if got := r.Body["retest_at"].(map[string]any)[ids.Format(ids.Listing, f.lA)]; got != want {
		t.Fatalf("retest_at %v want %s", got, want)
	}
	// 买家（没开通卖出）只有通用部分
	if r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.buyer), "/x"); r.Code != 200 || len(r.Body["todos"].([]any)) != 0 {
		t.Fatalf("buyer %s", r.Raw)
	}
	// 企业卖家开通后还没有收款账户 → 提示先添加；个人卖家不提示（个人只能转余额）
	for _, c := range []struct {
		kycType int16
		want    bool
	}{{enum.KYCEnterprise, true}, {enum.KYCIndividual, false}} {
		if _, err := p.Exec(bg, `UPDATE users SET kyc_type = $2, can_sell = true WHERE id = $1`, f.seller, c.kycType); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(bg, `DELETE FROM payout_accounts WHERE user_id = $1`, f.seller); err != nil {
			t.Fatal(err)
		}
		r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/x")
		got := todoTypes(r, "todos")["payout_account_missing"]
		if (got != nil) != c.want || (got != nil && got["target"] != "/sell/profile?tab=payout") {
			t.Fatalf("payout_account_missing kyc_type=%d: %s", c.kycType, r.Raw)
		}
	}
}

func callPost(t *testing.T, h func(http.ResponseWriter, *http.Request) error, ctx context.Context, body string) resp {
	t.Helper()
	req := httptest.NewRequest("POST", "/x", strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	out := resp{Code: rec.Code, Raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}
