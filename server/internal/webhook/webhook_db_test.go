package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

type tfx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	d    *app.Deps
	h    http.Handler
	ck   []*http.Cookie
	csrf string
	uid  int64
}

var phone int64 = time.Now().UnixNano() % 100_000_000

func newTfx(t *testing.T) *tfx {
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
	h, _ := crypto.NewHasher("webhook-test-pepper-0123456789")
	d := &app.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb, Settings: settings.New(pool),
		Sessions: auth.NewManager(rdb, ur, sr, false), Hasher: h, Config: &config.Config{Env: config.EnvTest}}
	mux := http.NewServeMux()
	Register(mux, d)
	f := &tfx{t: t, ctx: context.Background(), pool: pool, d: d, h: httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)}
	f.uid = ids.New()
	phone++
	if _, err := pool.Exec(f.ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, f.uid, fmt.Sprintf("139%08d", phone)); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s, err := d.Sessions.Create(f.ctx, rec, d.Sessions.User, f.uid, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Sessions.DestroyAll(context.Background(), d.Sessions.User, f.uid) })
	f.ck, f.csrf = rec.Result().Cookies(), s.CSRF
	return f
}

func (f *tfx) call(method, path string, body any) (int, string) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range f.ck {
		req.AddCookie(c)
	}
	req.Header.Set(auth.CSRFHeader, f.csrf)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// runOutbox 跑一轮 webhook.deliver（同一进程里直接调处理函数）。
func (f *tfx) runOutbox() {
	f.t.Helper()
	r := &outbox.Runner{Pool: f.pool, Handlers: SyncHandlers(f.d), Log: f.d.Log, WorkerID: "t", BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	for i := 0; i < 20; i++ {
		n, err := r.RunOnce(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if n == 0 {
			// 退避中的任务：等它到点
			var pending int
			_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1 AND status IN (1, 2)`, TaskDeliver).Scan(&pending)
			if pending == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

type recv struct {
	mu     sync.Mutex
	bodies [][]byte
	sigs   []string
	events []string
	status int
}

func (rv *recv) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rv.mu.Lock()
		rv.bodies = append(rv.bodies, b)
		rv.sigs = append(rv.sigs, r.Header.Get(SignatureHdr))
		rv.events = append(rv.events, r.Header.Get(EventHdr))
		st := rv.status
		rv.mu.Unlock()
		if st == 0 {
			st = 200
		}
		w.WriteHeader(st)
	}
}

// 建 Webhook（密钥只给一次）→ 发测试事件 → worker 投递、签名可校验 → 投递记录；最多 3 个；事件订阅过滤；
// 经 notify.Send 的事件与站内信同去重；500 重试、400 直接失败、重新投递。
func TestWebhookFlow(t *testing.T) {
	f := newTfx(t)
	rv := &recv{}
	srv := httptest.NewServer(rv.handler())
	defer srv.Close()

	code, body := f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": "https://10.0.0.1/x"})
	if code != 400 {
		t.Fatalf("private ip %d %s", code, body)
	}
	code, body = f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": srv.URL + "/hook", "events": []string{"balance.low"}, "remark": "监控"})
	if code != 201 {
		t.Fatalf("create %d %s", code, body)
	}
	var c createdDTO
	_ = json.Unmarshal([]byte(body), &c)
	if !strings.HasPrefix(c.Secret, SecretPrefix) || !strings.HasSuffix(c.SecretMasked, c.Secret[len(c.Secret)-4:]) {
		t.Fatalf("secret %q %q", c.Secret, c.SecretMasked)
	}
	var stored int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM buyer_webhooks WHERE position($1 in url) > 0 OR secret_tail = $2`, c.Secret, c.Secret).Scan(&stored)
	if stored != 0 {
		t.Fatal("secret stored in db")
	}
	// 列表不含密钥
	_, body = f.call("GET", "/api/console/buy/webhooks", nil)
	if strings.Contains(body, c.Secret) || !strings.Contains(body, `"limit":3`) || !strings.Contains(body, `"allow_http":true`) {
		t.Fatalf("list %s", body)
	}

	// 测试事件
	code, body = f.call("POST", "/api/console/buy/webhooks/"+c.ID+"/test", nil)
	if code != 202 {
		t.Fatalf("test %d %s", code, body)
	}
	if code, _ = f.call("POST", "/api/console/buy/webhooks/"+c.ID+"/test", nil); code != 429 {
		t.Fatalf("test twice %d", code)
	}
	f.runOutbox()
	if len(rv.bodies) != 1 || rv.events[0] != EventTest {
		t.Fatalf("received %d %v", len(rv.bodies), rv.events)
	}
	if !Verify(c.Secret, rv.sigs[0], rv.bodies[0], time.Now(), 5*time.Minute) {
		t.Fatalf("signature %s", rv.sigs[0])
	}

	// 事件：订阅了 balance.low，没订阅 key.quota_exhausted
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindBalanceAlert, Title: "余额预警", Body: "x",
		Event: EventBalanceLow, EventData: map[string]any{"balance_micros": 1_000_000}, DedupeKey: "bal:1"}); err != nil {
		t.Fatal(err)
	}
	// 同一去重键再发：站内信去重命中，Webhook 也不再投
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindBalanceAlert, Title: "余额预警", Body: "x",
		Event: EventBalanceLow, DedupeKey: "bal:1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindKeyQuotaOut, Title: "用尽", Body: "x",
		Event: EventKeyQuotaExhausted, DedupeKey: "q:1"}); err != nil {
		t.Fatal(err)
	}
	f.runOutbox()
	if len(rv.bodies) != 2 || rv.events[1] != EventBalanceLow {
		t.Fatalf("events %v", rv.events)
	}
	var b Body
	_ = json.Unmarshal(rv.bodies[1], &b)
	if b.Event != EventBalanceLow || b.Data["balance_micros"] != float64(1_000_000) || !strings.HasPrefix(b.ID, "whd_") {
		t.Fatalf("body %s", rv.bodies[1])
	}

	// 500 → 重试直到成功
	rv.mu.Lock()
	rv.status = 500
	rv.mu.Unlock()
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindBalanceAlert, Title: "余额预警", Body: "x",
		Event: EventBalanceLow, DedupeKey: "bal:2"}); err != nil {
		t.Fatal(err)
	}
	r := &outbox.Runner{Pool: f.pool, Handlers: SyncHandlers(f.d), Log: f.d.Log, WorkerID: "t", BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	if _, err := r.RunOnce(f.ctx); err != nil {
		t.Fatal(err)
	}
	var st int16
	var att int
	_ = f.pool.QueryRow(f.ctx, `SELECT status, attempts FROM webhook_deliveries WHERE event_key LIKE '%bal:2'`).Scan(&st, &att)
	if st != DeliveryPending || att != 1 {
		t.Fatalf("after 500: %d %d", st, att)
	}
	rv.mu.Lock()
	rv.status = 0
	rv.mu.Unlock()
	f.runOutbox()
	_ = f.pool.QueryRow(f.ctx, `SELECT status, attempts FROM webhook_deliveries WHERE event_key LIKE '%bal:2'`).Scan(&st, &att)
	if st != DeliverySent || att < 2 {
		t.Fatalf("after retry: %d %d", st, att)
	}

	// 400 → 直接失败；重新投递后成功
	rv.mu.Lock()
	rv.status = 400
	rv.mu.Unlock()
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindBalanceAlert, Title: "余额预警", Body: "x",
		Event: EventBalanceLow, DedupeKey: "bal:3"}); err != nil {
		t.Fatal(err)
	}
	f.runOutbox()
	var did int64
	_ = f.pool.QueryRow(f.ctx, `SELECT id, status FROM webhook_deliveries WHERE event_key LIKE '%bal:3'`).Scan(&did, &st)
	if st != DeliveryFailed {
		t.Fatalf("after 400: %d", st)
	}
	rv.mu.Lock()
	rv.status = 0
	rv.mu.Unlock()
	if code, body = f.call("POST", "/api/console/buy/webhooks/deliveries/"+ids.Format(KindDelivery, did)+"/redeliver", nil); code != 202 {
		t.Fatalf("redeliver %d %s", code, body)
	}
	f.runOutbox()
	_ = f.pool.QueryRow(f.ctx, `SELECT status FROM webhook_deliveries WHERE id = $1`, did).Scan(&st)
	if st != DeliverySent {
		t.Fatalf("after redeliver: %d", st)
	}

	// 投递记录
	code, body = f.call("GET", "/api/console/buy/webhooks/"+c.ID+"/deliveries", nil)
	if code != 200 || !strings.Contains(body, `"total":4`) {
		t.Fatalf("deliveries %d %s", code, body)
	}

	// 重置密钥：新密钥签名
	code, body = f.call("POST", "/api/console/buy/webhooks/"+c.ID+"/rotate-secret", nil)
	var c2 createdDTO
	_ = json.Unmarshal([]byte(body), &c2)
	if code != 200 || c2.Secret == c.Secret || c2.Secret == "" {
		t.Fatalf("rotate %d %s", code, body)
	}

	// 停用：事件不再投（测试仍可发）
	if code, body = f.call("PATCH", "/api/console/buy/webhooks/"+c.ID, map[string]any{"enabled": false}); code != 200 {
		t.Fatalf("disable %d %s", code, body)
	}
	if _, err := notify.Send(f.ctx, f.pool, notify.Message{UserID: f.uid, Kind: notify.KindBalanceAlert, Title: "余额预警", Body: "x",
		Event: EventBalanceLow, DedupeKey: "bal:4"}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM webhook_deliveries WHERE event_key LIKE '%bal:4'`).Scan(&n)
	if n != 0 {
		t.Fatal("disabled hook got delivery")
	}

	// 上限 3 个
	for i := 0; i < 2; i++ {
		if code, body = f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": srv.URL + fmt.Sprintf("/h%d", i)}); code != 201 {
			t.Fatalf("create %d %d %s", i, code, body)
		}
	}
	if code, _ = f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": srv.URL + "/h9"}); code != 409 {
		t.Fatalf("limit %d", code)
	}
	if code, _ = f.call("DELETE", "/api/console/buy/webhooks/"+c.ID, nil); code != 204 {
		t.Fatalf("delete %d", code)
	}
	if code, _ = f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": srv.URL + "/h9"}); code != 201 {
		t.Fatalf("after delete %d", code)
	}
}

// 生产环境（非 dev）：http 与本机地址都拒绝。
func TestWebhookProdRejectsHTTP(t *testing.T) {
	f := newTfx(t)
	f.d.Config = &config.Config{Env: config.EnvProd}
	if code, body := f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": "http://example.com/x"}); code != 400 {
		t.Fatalf("http %d %s", code, body)
	}
	if code, _ := f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": "https://127.0.0.1/x"}); code != 400 {
		t.Fatal("loopback")
	}
	if code, body := f.call("POST", "/api/console/buy/webhooks", map[string]any{"url": "https://hooks.example.com/x"}); code != 201 {
		t.Fatalf("https %d %s", code, body)
	}
}

// 拿不到签名密钥时投递记录也要收口为「失败」（可重新投递），不能一直停在「待投递」。
func TestDeliverSecretFailureMarksFailed(t *testing.T) {
	f := newTfx(t)
	mk := func(salt []byte) int64 {
		wid, did := ids.New(), ids.New()
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO buyer_webhooks (id, user_id, url, secret_salt, secret_tail) VALUES ($1, $2, 'https://hooks.example.com/s', $3, 'abcd')`,
			wid, f.uid, salt); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO webhook_deliveries (id, webhook_id, user_id, event, event_key, payload)
			VALUES ($1, $2, $3, 'balance.low', $4, '{}')`, did, wid, f.uid, "k"+ids.Encode(did)); err != nil {
			t.Fatal(err)
		}
		return did
	}
	status := func(did int64) (int16, string) {
		var st int16
		var msg *string
		_ = f.pool.QueryRow(f.ctx, `SELECT status, last_error FROM webhook_deliveries WHERE id = $1`, did).Scan(&st, &msg)
		if msg == nil {
			return st, ""
		}
		return st, *msg
	}
	// 盐损坏：永久错误，直接记失败
	s := &Sender{DB: f.pool, Q: f.pool, Secret: secretFunc(f.d.Hasher), Now: time.Now}
	bad := mk(make([]byte, 7))
	err := s.Handle(f.ctx, outbox.Task{ObjectID: ids.Format(KindDelivery, bad), Attempts: 1})
	if st, msg := status(bad); err == nil || st != DeliveryFailed || !strings.Contains(msg, "损坏") {
		t.Fatalf("bad salt: err=%v st=%d msg=%q", err, st, msg)
	}
	// 服务端密钥未配置：前几次留给 outbox 重试（记录不动），用完次数后记失败
	s.Secret = secretFunc(nil)
	did := mk(make([]byte, saltBytes))
	if err := s.Handle(f.ctx, outbox.Task{ObjectID: ids.Format(KindDelivery, did), Attempts: 1}); err == nil {
		t.Fatal("want retry error")
	}
	if st, _ := status(did); st != DeliveryPending {
		t.Fatalf("early attempt must stay pending: %d", st)
	}
	if err := s.Handle(f.ctx, outbox.Task{ObjectID: ids.Format(KindDelivery, did), Attempts: MaxAttempts}); err == nil {
		t.Fatal("want permanent error")
	}
	if st, msg := status(did); st != DeliveryFailed || msg == "" {
		t.Fatalf("last attempt: st=%d msg=%q", st, msg)
	}
}
