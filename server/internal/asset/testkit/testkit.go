// Package testkit 是 asset、review、pricing 测试共用的环境与数据构造器（只在测试里用；按表契约直接插入别的模块的行）。
package testkit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// Kit 是一个测试环境：隔离 schema 的库、测试 Redis（会话）、假时钟、完整加解密权限（测试里同时扮演 api 与 worker）。
type Kit struct {
	T     *testing.T
	D     *app.Deps
	Clock *clock.Fake
	Mux   *http.ServeMux
	h     http.Handler
}

// New 建测试环境；register 是要挂到路由上的模块 Register 函数。连不上库或 Redis 时跳过。
func New(t *testing.T, register ...func(*http.ServeMux, *app.Deps)) *Kit {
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
	kms, err := crypto.NewLocalKMS("test-1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	env := crypto.NewEnvelope(kms)
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	fc := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	d := &app.Deps{
		Process: app.ProcAPI,
		Config:  &config.Config{Env: "dev", EngineCallbackHeader: "x-st-callback-secret", EngineCallbackToken: "s"},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)), Clock: fc, DB: pool, Redis: rdb, Settings: settings.New(pool),
		Encrypter: env, Decrypter: env, Opener: env,
		Sessions: auth.NewManager(rdb, ur, sr, false),
	}
	mux := http.NewServeMux()
	for _, reg := range register {
		reg(mux, d)
	}
	mux.HandleFunc("/", httpx.NotFoundHandler)
	k := &Kit{T: t, D: d, Clock: fc, Mux: mux}
	k.h = httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)
	return k
}

// Ctx 返回测试用 context。
func (k *Kit) Ctx() context.Context { return context.Background() }

// Exec 执行 SQL，失败即终止测试。
func (k *Kit) Exec(sql string, args ...any) {
	k.T.Helper()
	if _, err := k.D.DB.Exec(context.Background(), sql, args...); err != nil {
		k.T.Fatalf("exec %q: %v", sql, err)
	}
}

// Client 是带会话 cookie 与 CSRF 头的 HTTP 客户端。
type Client struct {
	k       *Kit
	cookies []*http.Cookie
	csrf    string
	ID      int64
}

// Resp 是一次请求的结果。
type Resp struct {
	Status int
	Body   []byte
	Header http.Header
}

// Code 返回错误码（成功时为空串）。
func (r Resp) Code() string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &e)
	return e.Error.Code
}

// Message 返回错误消息。
func (r Resp) Message() string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &e)
	return e.Error.Message
}

// Decode 把响应体解到 v。
func (r Resp) Decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

// M 把响应体解成 map。
func (r Resp) M(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	r.Decode(t, &m)
	return m
}

// Do 发请求。body 为 nil 时不带请求体。
func (c *Client) Do(method, path string, body any) Resp {
	c.k.T.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.k.T.Fatal(err)
		}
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
	c.k.h.ServeHTTP(rec, r)
	return Resp{Status: rec.Code, Body: rec.Body.Bytes(), Header: rec.Header()}
}

// Anon 返回没有会话的客户端。
func (k *Kit) Anon() *Client { return &Client{k: k} }

func (k *Kit) session(realm auth.Realm, id int64, role int16) *Client {
	k.T.Helper()
	rec := httptest.NewRecorder()
	s, err := k.D.Sessions.Create(context.Background(), rec, realm, id, role)
	if err != nil {
		k.T.Fatal(err)
	}
	return &Client{k: k, cookies: rec.Result().Cookies(), csrf: s.CSRF, ID: id}
}

var phoneSeq = time.Now().UnixNano() % 100000000

// User 建一个普通用户（未实名、不能卖）。
func (k *Kit) User() *Client {
	k.T.Helper()
	id := ids.New()
	phoneSeq++
	k.Exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, id, "139"+pad8(phoneSeq))
	return k.session(k.D.Sessions.User, id, 0)
}

// Seller 建一个已开通卖出能力的用户（实名 APPROVED、已签卖家协议、can_sell）。kycType 取 enum.KYCIndividual / KYCEnterprise。
func (k *Kit) Seller(kycType int16) *Client {
	k.T.Helper()
	c := k.User()
	now := k.Clock.Now().Add(-30 * 24 * time.Hour)
	k.Exec(`UPDATE users SET can_sell = true, kyc_type = $2, kyc_verified_at = $3 WHERE id = $1`, c.ID, kycType, now)
	kind := int16(1)
	if kycType == enum.KYCEnterprise {
		kind = 2
	}
	k.Exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, $3, $4, '\x01', '0000', $5, $6, $7)`, ids.New(), c.ID, kind, "测试卖家"+ids.Encode(c.ID)[9:], "h"+ids.Encode(c.ID), enum.KYCApproved, now)
	k.Exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, c.ID, enum.SellerApproved)
	return c
}

// Staff 建一个后台账号并登录。role 取 enum.Role*。
func (k *Kit) Staff(role int16) *Client {
	k.T.Helper()
	id := ids.New()
	k.Exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', $3)`, id, "staff_"+ids.Encode(id), role)
	return k.session(k.D.Sessions.Staff, id, role)
}

// Model 在目录里加一个已登记基线的模型。参考价单位：微元 / 百万 token。
func (k *Kit) Model(code, vendor string, refIn, refOut int64) {
	k.T.Helper()
	k.Exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
		count_method, baseline_version, cap_ratio_ppm, floor_ratio_ppm) VALUES ($1, $1, $2, 1, $3, $4, $3, $3, 1, 'b1', 1000000, 200000)`, code, vendor, refIn, refOut)
}

// PlatformFee 写一条已生效的平台默认服务费规则。
func (k *Kit) PlatformFee(rate, min int64, from time.Time) {
	k.T.Helper()
	k.Exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, $2, $3, $4, 2)`,
		ids.New(), rate, min, from)
}

// Setting 改一项系统设置（值为 JSON 文本）并清缓存。
func (k *Kit) Setting(key, jsonValue string) {
	k.T.Helper()
	k.Exec(`INSERT INTO system_settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, jsonValue)
	k.D.Settings.Invalidate()
}

// Count 返回 SQL count 结果。
func (k *Kit) Count(sql string, args ...any) int {
	k.T.Helper()
	var n int
	if err := k.D.DB.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		k.T.Fatalf("count %q: %v", sql, err)
	}
	return n
}

func pad8(n int64) string {
	s := "00000000" + itoa(n)
	return s[len(s)-8:]
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Fixture 是直接插入的资产与挂牌。
type Fixture struct {
	AssetID, ListingID, PriceID int64
}

// Listing 直接插入一个资产和一个挂牌（status 取 enum.Listing*），价格从 from 起生效。Key 密文是占位（不能解密）。
func (k *Kit) Listing(sellerID int64, host, model string, status int16, priceIn, priceOut int64, from time.Time) Fixture {
	k.T.Helper()
	f := Fixture{AssetID: ids.New(), ListingID: ids.New(), PriceID: ids.New()}
	k.Exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, protocol, source_tag, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, '测试资产', 'https://' || $3, $3, 1, 2, '\x00', '\x00', 'test-1', $4)`, f.AssetID, sellerID, host, "fp"+ids.Encode(f.AssetID))
	var listedAt any
	if status == enum.ListingListed || status == enum.ListingPaused || status == enum.ListingDelisted {
		listedAt = from
	}
	var reason any
	if status == enum.ListingPaused {
		reason = enum.PauseSeller
	}
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, listed_at, pause_reason, paused_by, paused_at)
		VALUES ($1, $2, $3, $4, $4, 1, 2, $5, $6, $7, $8, $9, CASE WHEN $9::text IS NULL THEN NULL ELSE 1 END, CASE WHEN $9::text IS NULL THEN NULL ELSE $8::timestamptz END)`,
		f.ListingID, f.AssetID, sellerID, model, shortCode(f.ListingID), status, verifyFor(status), listedAt, reason)
	k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES ($1, $2, $3, $4, $3, $3, $5)`,
		f.PriceID, f.ListingID, priceIn, priceOut, from)
	k.Exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, f.ListingID, f.PriceID)
	return f
}

func verifyFor(status int16) int16 {
	if status == enum.ListingListed || status == enum.ListingPaused {
		return enum.VerifyVerified
	}
	return enum.VerifyNone
}

func shortCode(id int64) string {
	s := ids.Encode(id)
	b := []byte(s[len(s)-6:])
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
