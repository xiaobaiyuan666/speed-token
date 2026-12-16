package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestKindCodesUniqueAndCategorized(t *testing.T) {
	seen := map[string]bool{}
	for k, v := range kinds {
		if v.code == "" || v.label == "" || v.cat == "" {
			t.Fatalf("kind %d incomplete", k)
		}
		if seen[v.code] {
			t.Fatalf("dup code %s", v.code)
		}
		seen[v.code] = true
		got, err := ParseKind(v.code)
		if err != nil || got != k {
			t.Fatalf("roundtrip %s", v.code)
		}
	}
	b, _ := json.Marshal(KindKYCApproved)
	if string(b) != `"kyc_approved"` {
		t.Fatalf("json %s", b)
	}
	b, _ = json.Marshal(Kind(9999))
	if string(b) != `"system_notice"` {
		t.Fatalf("unknown json %s", b)
	}
	if _, err := ParseCategory("nope"); err == nil {
		t.Fatal("category")
	}
	for _, k := range KindsOf(CatBuy) {
		if k.Category() != CatBuy {
			t.Fatal("KindsOf")
		}
	}
	for k := range kinds {
		want := map[Category]Side{CatBuy: SideBuy, CatSell: SideSell, CatSystem: SideSystem}[k.Category()]
		if k.Category() == CatFunds {
			want = SideSell
			if fundsBuy[k] {
				want = SideBuy
			}
		}
		if k.Side() != want {
			t.Fatalf("side %s", k.Code())
		}
	}
	if KindRechargePaid.Side() != SideBuy || KindIncomeTransferred.Side() != SideSell || KindPayoutDone.Side() != SideSell || KindKYCApproved.Side() != SideSystem {
		t.Fatal("funds side split")
	}
	if _, err := ParseSide("nope"); err == nil {
		t.Fatal("side")
	}
}

type env struct {
	t   *testing.T
	d   *app.Deps
	h   http.Handler
	ctx context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := dbtest.New(t)
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB: pool, Redis: rdb, Sessions: auth.NewManager(rdb, ur, sr, false)}
	mux := http.NewServeMux()
	Register(mux, d)
	return &env{t: t, d: d, h: httpx.Chain(mux, httpx.RequestMeta), ctx: context.Background()}
}

type client struct {
	cookies []*http.Cookie
	csrf    string
}

func (e *env) user(phone string) (int64, client) {
	e.t.Helper()
	id := ids.New()
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, phone); err != nil {
		e.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.User, id, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.User, id) })
	return id, client{rec.Result().Cookies(), s.CSRF}
}

func (e *env) staff(role int16) (int64, client) {
	e.t.Helper()
	id := ids.New()
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.Staff, id, role)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.Staff, id) })
	return id, client{rec.Result().Cookies(), s.CSRF}
}

func (e *env) do(c client, method, path string, body any, out any) (int, string) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	if c.csrf != "" {
		r.Header.Set(auth.CSRFHeader, c.csrf)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	var eb struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("decode %s: %v (%s)", path, err, rec.Body.String())
		}
	}
	return rec.Code, eb.Error.Code
}

func TestSendDedupeAndMessages(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800001001")
	other, oc := e.user("13800001002")

	send := func(m Message) int64 {
		var id int64
		if err := db.InTx(e.ctx, e.d.DB, func(tx pgx.Tx) error {
			var err error
			id, err = Send(e.ctx, tx, m)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if id := send(Message{UserID: uid, Kind: KindKYCApproved, Title: "实名审核通过", Body: "可以开通卖出", Target: "/account"}); id == 0 {
		t.Fatal("send")
	}
	send(Message{UserID: uid, Kind: KindRechargePaid, Body: "到账 10 元"}) // 标题缺省用事件名
	if id := send(Message{UserID: uid, Kind: KindStatementRemind, Body: "x", DedupeKey: "stm_1:remind:3"}); id == 0 {
		t.Fatal("dedupe first")
	}
	if id := send(Message{UserID: uid, Kind: KindStatementRemind, Body: "x", DedupeKey: "stm_1:remind:3"}); id != 0 {
		t.Fatal("dedupe second should be skipped")
	}
	if _, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: Kind(999)}); err == nil {
		t.Fatal("unknown kind should fail")
	}
	send(Message{UserID: other, Kind: KindKeyDisabled, Body: "y"})

	var page struct {
		Items []struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			Category string `json:"category"`
			Title    string `json:"title"`
			Read     bool   `json:"read"`
			Target   *string
		} `json:"items"`
		Total       int64 `json:"total"`
		UnreadCount int64 `json:"unread_count"`
		PageSize    int   `json:"page_size"`
	}
	if code, ec := e.do(c, "GET", "/api/console/messages", nil, &page); code != 200 {
		t.Fatalf("list %d %s", code, ec)
	}
	if page.Total != 3 || page.UnreadCount != 3 || len(page.Items) != 3 || page.PageSize != 20 {
		t.Fatalf("page %+v", page)
	}
	if code, _ := e.do(c, "GET", "/api/console/messages?category=funds", nil, &page); code != 200 || page.Total != 2 {
		t.Fatalf("funds filter %d", page.Total)
	}
	for _, it := range page.Items {
		if it.Category != "funds" {
			t.Fatalf("category %+v", it)
		}
		if it.Kind == "recharge_paid" && it.Title != KindRechargePaid.Label() {
			t.Fatalf("default title %q", it.Title)
		}
	}
	if code, ec := e.do(c, "GET", "/api/console/messages?category=x", nil, nil); code != 400 || ec != "invalid_request" {
		t.Fatalf("bad category %d", code)
	}
	first := page.Items[0].ID

	// 工作台口径：资金类拆到买入（充值到账）和卖出（对账单提醒）；与 category 取交集
	var sp struct {
		Items []struct {
			Kind string `json:"kind"`
			Side string `json:"side"`
		} `json:"items"`
		Total        int64            `json:"total"`
		UnreadBySide map[string]int64 `json:"unread_by_side"`
	}
	if code, _ := e.do(c, "GET", "/api/console/messages?side=sell", nil, &sp); code != 200 || sp.Total != 1 || sp.Items[0].Kind != "statement_remind" || sp.Items[0].Side != "sell" {
		t.Fatalf("side sell %+v", sp)
	}
	if sp.UnreadBySide["buy"] != 1 || sp.UnreadBySide["sell"] != 1 || sp.UnreadBySide["system"] != 1 {
		t.Fatalf("unread_by_side %+v", sp.UnreadBySide)
	}
	if code, _ := e.do(c, "GET", "/api/console/messages?side=buy&category=funds", nil, &sp); code != 200 || sp.Total != 1 || sp.Items[0].Kind != "recharge_paid" {
		t.Fatalf("side buy funds %+v", sp)
	}
	if code, _ := e.do(c, "GET", "/api/console/messages?side=buy&category=sell", nil, &sp); code != 200 || sp.Total != 0 {
		t.Fatalf("side ∩ category %+v", sp)
	}
	if code, ec := e.do(c, "GET", "/api/console/messages?side=x", nil, nil); code != 400 || ec != "invalid_request" {
		t.Fatalf("bad side %d", code)
	}

	// 别人的消息按不存在处理
	if code, _ := e.do(oc, "POST", "/api/console/messages/"+first+"/read", nil, nil); code != 404 {
		t.Fatalf("other read %d", code)
	}
	var rr readResp
	if code, _ := e.do(c, "POST", "/api/console/messages/"+first+"/read", nil, &rr); code != 200 || rr.Updated != 1 || rr.UnreadCount != 2 {
		t.Fatalf("read %d %+v", code, rr)
	}
	if code, _ := e.do(c, "POST", "/api/console/messages/"+first+"/read", nil, &rr); code != 200 || rr.Updated != 0 {
		t.Fatalf("read idempotent %+v", rr)
	}
	if code, _ := e.do(c, "GET", "/api/console/messages?unread=true", nil, &page); code != 200 || page.Total != 2 {
		t.Fatalf("unread filter %d", page.Total)
	}
	if code, _ := e.do(c, "POST", "/api/console/messages/read-all", nil, &rr); code != 200 || rr.Updated != 2 || rr.UnreadCount != 0 {
		t.Fatalf("read-all %+v", rr)
	}
	// 另一个用户不受影响
	if code, _ := e.do(oc, "GET", "/api/console/messages", nil, &page); code != 200 || page.UnreadCount != 1 {
		t.Fatalf("other unread %d", page.UnreadCount)
	}
	// 未带 CSRF 的写请求被拒
	if code, ec := e.do(client{cookies: c.cookies}, "POST", "/api/console/messages/read-all", nil, nil); code != 403 || ec != "csrf_failed" {
		t.Fatalf("csrf %d", code)
	}
}

func TestWatchAlertsReachBuyInbox(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800001009")
	const target = "/hall/deepseek-chat?view=market"
	for _, k := range []Kind{KindWatchSupply, KindWatchPriceDrop} {
		if k.EmailAvailable() || smsKinds[k] != "" {
			t.Fatalf("watch alert must stay in the inbox: %s", k.Code())
		}
		if _, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: k, Body: "查看在售报价", Target: target}); err != nil {
			t.Fatal(err)
		}
	}
	var page struct {
		Items []struct {
			ID, Kind, Category, Side, Target string
		} `json:"items"`
		UnreadBySide map[Side]int64 `json:"unread_by_side"`
	}
	const path = "/api/console/messages"
	if code, _ := e.do(c, "GET", path+"?side=buy&category=buy&unread=true", nil, &page); code != 200 ||
		len(page.Items) != 2 || page.UnreadBySide[SideBuy] != 2 || page.UnreadBySide[SideSell] != 0 {
		t.Fatalf("buy inbox %d %+v", code, page)
	}
	want := map[string]bool{"watch_supply": true, "watch_price_drop": true}
	for _, m := range page.Items {
		if !want[m.Kind] || m.Side != "buy" || m.Category != "buy" || m.Target != target {
			t.Fatalf("unexpected watch alert %+v", m)
		}
		delete(want, m.Kind)
	}
	var rr readResp
	if code, _ := e.do(c, "POST", path+"/read-all?side=sell", nil, &rr); code != 200 || rr.Updated != 0 || rr.UnreadCount != 2 {
		t.Fatalf("sell read-all %d %+v", code, rr)
	}
	if code, _ := e.do(c, "POST", path+"/"+page.Items[0].ID+"/read", nil, &rr); code != 200 ||
		rr.Updated != 1 || rr.UnreadBySide[SideBuy] != 1 || rr.UnreadCount != 1 {
		t.Fatalf("read %d %+v", code, rr)
	}
}

func TestNotifySettings(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800001011")
	var s settingsDTO
	if code, _ := e.do(c, "GET", "/api/console/account/notify-settings", nil, &s); code != 200 || len(s.Items) == 0 {
		t.Fatalf("get %d", code)
	}
	for _, it := range s.Items {
		if it.Event == "watch_supply" || it.Event == "watch_price_drop" {
			t.Fatalf("watch alerts have independent settings: %+v", it)
		}
		if !it.Site || !it.SiteLocked || it.Email || it.SMS {
			t.Fatalf("defaults %+v", it)
		}
	}
	// 只有 emailKinds 的事件可开邮件；没有邮件渠道的（如充值到账）按关闭存、不报错
	body := map[string]any{"items": []map[string]any{{"event": "balance_alert", "site": true, "email": true, "sms": false, "label": "x"},
		{"event": "recharge_paid", "email": true}}}
	if code, ec := e.do(c, "PUT", "/api/console/account/notify-settings", body, &s); code != 200 {
		t.Fatalf("put %d %s", code, ec)
	}
	on, err := EmailEnabled(e.ctx, e.d.DB, uid, KindBalanceAlert)
	if err != nil || !on {
		t.Fatalf("email enabled %v %v", on, err)
	}
	if on, _ := EmailEnabled(e.ctx, e.d.DB, uid, KindRechargePaid); on {
		t.Fatal("recharge_paid has no email channel")
	}
	for _, it := range s.Items {
		if it.EmailAvailable != KindBalanceAlert.EmailAvailable() && it.Event == "balance_alert" || (it.Event == "recharge_paid" && (it.EmailAvailable || it.Email)) {
			t.Fatalf("email_available %+v", it)
		}
	}
	if on, _ := EmailEnabled(e.ctx, e.d.DB, uid, KindKeySpike); on {
		t.Fatal("others unchanged")
	}
	for _, bad := range []map[string]any{
		{"event": "watch_supply", "email": true},
		{"event": "watch_price_drop", "site": true},
		{"event": "recharge_paid", "site": false, "email": true},
		{"event": "recharge_paid", "email": true, "sms": true},
		{"event": "nope", "email": true},
	} {
		if code, _ := e.do(c, "PUT", "/api/console/account/notify-settings", map[string]any{"items": []any{bad}}, nil); code != 400 {
			t.Fatalf("bad %v → %d", bad, code)
		}
	}
}

func TestAnnouncements(t *testing.T) {
	e := newEnv(t)
	_, op := e.staff(enum.RoleOperator)
	_, fin := e.staff(enum.RoleFinance)
	_, u := e.user("13800001021")

	var a announcementDTO
	if code, _ := e.do(fin, "POST", "/api/admin/announcements", map[string]any{"title": "t", "content": "c"}, nil); code != 403 {
		t.Fatalf("finance forbidden %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/announcements", map[string]any{"title": "", "content": "c"}, nil); code != 400 {
		t.Fatalf("empty title %d", code)
	}
	if code, ec := e.do(op, "POST", "/api/admin/announcements", map[string]any{"title": "维护通知", "content": "今晚维护"}, &a); code != 201 || int16(a.Status) != enum.AnnounceDraft {
		t.Fatalf("create draft %d %s %+v", code, ec, a)
	}
	draft := a.ID
	if code, _ := e.do(op, "POST", "/api/admin/announcements", map[string]any{"title": "上线", "content": "已上线", "publish": true}, &a); code != 201 || int16(a.Status) != enum.AnnouncePublished || a.PublishedAt == nil {
		t.Fatalf("create published %+v", a)
	}
	pub := a.ID
	future := time.Now().Add(24 * time.Hour)
	if code, _ := e.do(op, "POST", "/api/admin/announcements", map[string]any{"title": "明天", "content": "预告", "publish": true, "publish_at": future}, &a); code != 201 {
		t.Fatal("scheduled")
	}

	var list struct {
		Items []publicAnnouncementDTO `json:"items"`
		Total int64                   `json:"total"`
	}
	if code, _ := e.do(client{}, "GET", "/api/announcements", nil, &list); code != 200 || list.Total != 1 || list.Items[0].ID != pub {
		t.Fatalf("public list %+v", list)
	}
	// 发布草稿；重复发布幂等；撤回需原因；撤回后不能再发布
	if code, _ := e.do(op, "POST", "/api/admin/announcements/"+draft+"/publish", nil, &a); code != 200 || int16(a.Status) != enum.AnnouncePublished {
		t.Fatalf("publish %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/announcements/"+draft+"/publish", nil, &a); code != 200 {
		t.Fatalf("publish idempotent %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/announcements/"+draft+"/withdraw", map[string]any{"reason": ""}, nil); code != 400 {
		t.Fatalf("withdraw w/o reason %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/announcements/"+draft+"/withdraw", map[string]any{"reason": "写错了"}, &a); code != 200 || int16(a.Status) != enum.AnnounceWithdrawn {
		t.Fatalf("withdraw %d", code)
	}
	if code, ec := e.do(op, "POST", "/api/admin/announcements/"+draft+"/publish", nil, nil); code != 409 || ec != "conflict" {
		t.Fatalf("republish withdrawn %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/announcements/ann_zzzzzz/publish", nil, nil); code != 404 {
		t.Fatalf("missing %d", code)
	}
	var al struct {
		Items []announcementDTO `json:"items"`
		Total int64             `json:"total"`
	}
	if code, _ := e.do(op, "GET", "/api/admin/announcements?status=withdrawn", nil, &al); code != 200 || al.Total != 1 {
		t.Fatalf("admin list %d %d", code, al.Total)
	}
	if code, _ := e.do(u, "GET", "/api/admin/announcements", nil, nil); code != 401 {
		t.Fatalf("user on admin %d", code)
	}
	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'announcement'`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("audit rows %d %v", n, err)
	}
}

// 并发 read-all 与单条已读不会把未读数算错。
func TestConcurrentRead(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800001031")
	for i := 0; i < 20; i++ {
		if _, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: KindSystemNotice, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var updated int64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rr readResp
			e.do(c, "POST", "/api/console/messages/read-all", nil, &rr)
			mu.Lock()
			updated += rr.Updated
			mu.Unlock()
		}()
	}
	wg.Wait()
	if updated != 20 {
		t.Fatalf("updated total %d", updated)
	}
}
