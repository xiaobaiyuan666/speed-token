package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// testEnv 是一套隔离的测试环境：dbtest 的独立 schema、Redis 15 号库、真实中间件链（会话、CSRF、角色）。
type testEnv struct {
	t     *testing.T
	pool  *pgxpool.Pool
	rdb   *redis.Client
	d     *app.Deps
	h     *handler
	srv   *httptest.Server
	clock *fakeClock
	tag   string // 本次测试的随机后缀，避免与上次运行留在 Redis 里的锁冲突
	ip    string // 本次测试的客户端 IP（经 X-Real-IP 传入），避免同 IP 失败计数跨测试累积
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newEnv(t *testing.T, opts ...func(*app.Deps)) *testEnv {
	t.Helper()
	pool := dbtest.New(t)
	u := os.Getenv("ST_TEST_REDIS_URL")
	if u == "" {
		u = "redis://127.0.0.1:16379/15"
	}
	ro, err := redis.ParseURL(u)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(ro)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	scoped := crypto.NewScoped(kms, crypto.PurposeEngineUserKey, crypto.PurposeTOTPSecret)
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	d := &app.Deps{
		Process: app.ProcAPI, Config: &config.Config{Env: "dev"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb, Settings: settings.New(pool),
		Encrypter: scoped, Opener: scoped, Sessions: auth.NewManager(rdb, ur, sr, false),
		Engine: engine.New("http://127.0.0.1:1", ""),
	}
	for _, o := range opts {
		o(d)
	}
	clk := &fakeClock{t: time.Now().UTC()}
	h := newHandler(d)
	h.now = clk.Now
	mux := http.NewServeMux()
	register(mux, d, h)
	mux.HandleFunc("/", httpx.NotFoundHandler)
	srv := httptest.NewServer(httpx.Chain(mux, httpx.RequestMeta, httpx.Recover))
	t.Cleanup(srv.Close)
	n := ids.New()
	ip := fmt.Sprintf("10.%d.%d.%d", n>>16&0xff, n>>8&0xff, n&0xff)
	return &testEnv{t: t, pool: pool, rdb: rdb, d: d, h: h, srv: srv, clock: clk, tag: strings.ToLower(ids.RandomToken(4)), ip: ip}
}

// client 是带 cookie 的浏览器模拟：写请求自动带 X-CSRF-Token。
type client struct {
	e  *testEnv
	hc *http.Client
}

func (e *testEnv) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, hc: &http.Client{Jar: jar}}
}

type resp struct {
	Status int
	Body   []byte
	Header http.Header
}

func (r resp) code() string {
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &b)
	return b.Error.Code
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
	return m
}

func (r resp) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

func (c *client) do(method, path string, body any, hdr ...string) resp {
	c.e.t.Helper()
	var rd io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rd = strings.NewReader(b)
		default:
			bb, _ := json.Marshal(b)
			rd = bytes.NewReader(bb)
		}
	}
	req, _ := http.NewRequest(method, c.e.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		u, _ := url.Parse(c.e.srv.URL)
		for _, ck := range c.hc.Jar.Cookies(u) {
			if ck.Name == "st_admin_csrf" {
				req.Header.Set(auth.CSRFHeader, ck.Value)
			}
		}
	}
	req.Header.Set("X-Real-IP", c.e.ip)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{Status: res.StatusCode, Body: b, Header: res.Header}
}

func (c *client) expect(method, path string, body any, status int, hdr ...string) resp {
	c.e.t.Helper()
	r := c.do(method, path, body, hdr...)
	if r.Status != status {
		c.e.t.Fatalf("%s %s: want %d, got %d %s", method, path, status, r.Status, r.Body)
	}
	return r
}

type testStaff struct {
	ID       int64
	Ref      string
	Username string
	Password string
	Secret   string // 已绑定两步验证时有值
}

// mkStaff 直接在库里建后台账号；bound 为真时同时绑定两步验证。
func (e *testEnv) mkStaff(role int16, bound bool) *testStaff {
	e.t.Helper()
	ctx := context.Background()
	s := &testStaff{ID: ids.New(), Password: "Passw0rd-" + e.tag}
	s.Ref = ids.Format(ids.Staff, s.ID)
	s.Username = "u" + strings.ToLower(ids.Encode(s.ID))[6:] + e.tag
	hash, err := auth.HashPassword(s.Password)
	if err != nil {
		e.t.Fatal(err)
	}
	var enc []byte
	if bound {
		s.Secret = auth.NewTOTPSecret()
		sealed, err := e.d.Encrypter.SealFor(ctx, crypto.PurposeTOTPSecret, []byte(s.Secret), totpAAD(s.ID))
		if err != nil {
			e.t.Fatal(err)
		}
		enc = sealed.Pack()
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO staff (id, username, password_hash, totp_secret_enc, role, status, totp_bound_at)
		VALUES ($1, $2, $3, $4, $5, 1, CASE WHEN $4::bytea IS NULL THEN NULL ELSE now() END)`, s.ID, s.Username, hash, enc, role); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *testEnv) otp(secret string, offset time.Duration) string {
	e.t.Helper()
	c, err := auth.TOTPCode(secret, e.clock.Now().Add(offset))
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// login 用账号密码 + 当前验证码登录，返回已登录的客户端。
func (e *testEnv) login(s *testStaff) *client {
	e.t.Helper()
	c := e.client()
	r := c.expect("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 0)}, 200)
	if m := r.json(e.t); m["status"] != "ok" {
		e.t.Fatalf("login status %v", m)
	}
	return c
}

// as 建一个指定角色的已绑定账号并登录。
func (e *testEnv) as(role int16) (*testStaff, *client) {
	s := e.mkStaff(role, true)
	return s, e.login(s)
}

func (e *testEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *testEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// mkUser 建一个前台用户（可选卖家档案状态、钱包、卖出余额）。sellerStatus < 0 表示不建卖家档案。
func (e *testEnv) mkUser(phone string, sellerStatus int16) int64 {
	e.t.Helper()
	id := ids.New()
	e.exec(`INSERT INTO users (id, phone, kyc_type, can_sell) VALUES ($1, $2, 1, $3)`, id, phone, sellerStatus == enum.SellerApproved)
	if sellerStatus >= 0 {
		e.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, id, sellerStatus)
	}
	e.exec(`INSERT INTO wallets (user_id, cash_refundable, cash_transferred, gift) VALUES ($1, 1500000000, 0, 20000000)`, id)
	e.exec(`INSERT INTO seller_balances (seller_id, pending, payable) VALUES ($1, 3000000, 250000000000)`, id)
	return id
}

// mkListing 建一个挂牌（自带资产与模型目录行）。
func (e *testEnv) mkListing(sellerID int64, status int16, version int64) int64 {
	e.t.Helper()
	e.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('m-test', 'M', 'v', 1, 1, 1, 0, 0, 1) ON CONFLICT DO NOTHING`)
	aid := ids.New()
	e.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint, source_tag, protocol)
		VALUES ($1, $2, 'a', 'https://relay.example.com/v1', 'relay.example.com', '\x00', '\x00', 'v1', $3, 2, 1)`, aid, sellerID, ids.Encode(aid))
	lid := ids.New()
	var reason any
	if status == enum.ListingPaused {
		reason = enum.PauseSeller
	}
	e.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, pause_reason, version)
		VALUES ($1, $2, $3, 'm-test', 'up', 1, 2, $4, $5, $6, $7)`, lid, aid, sellerID, strings.ToLower(ids.Encode(lid))[7:], status, reason, version)
	return lid
}
