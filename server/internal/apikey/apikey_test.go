package apikey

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
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

type tfx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	d    *app.Deps
	h    http.Handler
}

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
	d := &app.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb, Settings: settings.New(pool),
		Sessions: auth.NewManager(rdb, ur, sr, false)}
	mux := http.NewServeMux()
	Register(mux, d)
	return &tfx{t: t, ctx: context.Background(), pool: pool, d: d, h: httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)}
}

var phone int64 = time.Now().UnixNano() % 100_000_000

func (f *tfx) user() (int64, []*http.Cookie, string) {
	f.t.Helper()
	id := ids.New()
	phone++
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, fmt.Sprintf("138%08d", phone)); err != nil {
		f.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s, err := f.d.Sessions.Create(f.ctx, rec, f.d.Sessions.User, id, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = f.d.Sessions.DestroyAll(context.Background(), f.d.Sessions.User, id) })
	return id, rec.Result().Cookies(), s.CSRF
}

type res struct {
	Status int
	Body   string
	Header http.Header
}

func (r res) code() string {
	var v struct {
		Error struct{ Code, Next string } `json:"error"`
	}
	_ = json.Unmarshal([]byte(r.Body), &v)
	return v.Error.Code
}

func (f *tfx) call(method, path string, body any, ck []*http.Cookie, csrf string, hdr ...string) res {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range ck {
		req.AddCookie(c)
	}
	if csrf != "" {
		req.Header.Set(auth.CSRFHeader, csrf)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return res{Status: rec.Code, Body: rec.Body.String(), Header: rec.Header()}
}

func decode[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func (f *tfx) model(code string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out,
		ref_price_cache_read, ref_price_cache_write, count_method) VALUES ($1, $1, 'v', 1, 1, 1, 1, 1, 1)`, code); err != nil {
		f.t.Fatal(err)
	}
}

func TestCreateRequiresDisclosureThenCreates(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	uid, ck, csrf := f.user()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO disclosure_versions (id, code, version, content, effective_from) VALUES ($1, $2, 'v3', 'x', now() - interval '1 day')`,
		ids.New(), DisclosureCode); err != nil {
		t.Fatal(err)
	}
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "生产"}, ck, csrf)
	if r.Status != 400 || !strings.Contains(r.Body, `"next":"disclosure_ack"`) {
		t.Fatalf("disclosure: %d %s", r.Status, r.Body)
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "x"}, ck, ""); r.Status != 403 || r.code() != "csrf_failed" {
		t.Fatalf("csrf: %d", r.Status)
	}
	exp := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	r = f.call("POST", "/api/console/buy/keys", map[string]any{"name": " 生产 ", "remark": "客服", "quota_limit_micros": 1_000_000_000,
		"model_scope": []string{"m1", "m1"}, "expires_at": exp, "route_source": "official_only", "disclosure_ack": true}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create: %d %s", r.Status, r.Body)
	}
	c := decode[CreatedDTO](t, r.Body)
	if c.Secret == nil || !strings.HasPrefix(*c.Secret, "sk-st-") || c.Name != "生产" || *c.Remark != "客服" || *c.QuotaLimitMicros != 1_000_000_000 ||
		len(c.ModelScope) != 1 || !c.ExpiresAt.Equal(exp) || c.RouteSource != enum.RouteSource(enum.RouteOfficialOnly) || c.KeyTail != (*c.Secret)[len(*c.Secret)-4:] ||
		c.Status != enum.KeyStatus(enum.KeyEnabled) || c.CreatedVia != enum.KeyCreatedVia(enum.KeyViaManual) || c.EngineReady || !strings.HasPrefix(c.ID, "key_") {
		t.Fatalf("dto: %s", r.Body)
	}
	// 库里只有哈希
	var hash []byte
	var engineHash *string
	kid, _ := ids.Parse(ids.APIKey, c.ID)
	_ = f.pool.QueryRow(f.ctx, `SELECT key_hash, engine_key_hash FROM api_keys WHERE id = $1`, kid).Scan(&hash, &engineHash)
	if !bytes.Equal(hash, Hash(*c.Secret)) || engineHash != nil {
		t.Fatal("hash mismatch or engine hash written")
	}
	var ver string
	_ = f.pool.QueryRow(f.ctx, `SELECT disclosure_version FROM api_key_disclosure_acks WHERE user_id = $1`, uid).Scan(&ver)
	if ver != "v3" {
		t.Fatalf("ack version %q", ver)
	}
	// 第二次不需要再确认
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "b"}, ck, csrf); r.Status != 201 {
		t.Fatalf("second: %d %s", r.Status, r.Body)
	}
	// 审计
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'api_key.create'`).Scan(&n)
	if n != 2 {
		t.Fatalf("audit %d", n)
	}
	// 不出现明文
	var leaked int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE after::text LIKE '%'||$1||'%'`, *c.Secret).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("secret in audit")
	}
}

func TestCreateValidation(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	_, ck, csrf := f.user()
	past := time.Now().Add(-time.Hour)
	for name, body := range map[string]map[string]any{
		"empty-name":   {"name": "  ", "disclosure_ack": true},
		"long-name":    {"name": strings.Repeat("名", 31), "disclosure_ack": true},
		"neg-quota":    {"name": "a", "quota_limit_micros": -1, "disclosure_ack": true},
		"past-expiry":  {"name": "a", "expires_at": past, "disclosure_ack": true},
		"bad-model":    {"name": "a", "model_scope": []string{"nope"}, "disclosure_ack": true},
		"bad-route":    {"name": "a", "route_source": "cheap", "disclosure_ack": true},
		"unknown-fld":  {"name": "a", "quota": 1, "disclosure_ack": true},
		"float-amount": {"name": "a", "quota_limit_micros": 1.5, "disclosure_ack": true},
	} {
		if r := f.call("POST", "/api/console/buy/keys", body, ck, csrf); r.Status != 400 || r.code() != "invalid_request" {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
}

func TestKYCGate(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	if _, err := f.pool.Exec(f.ctx, `UPDATE system_settings SET value = 'true' WHERE key = $1`, settings.BuyRequiresKYC); err != nil {
		t.Fatal(err)
	}
	f.d.Settings.Invalidate()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "a", "disclosure_ack": true}, ck, csrf)
	if r.Status != 403 || r.code() != "kyc_required" || !strings.Contains(r.Body, `"next":"kyc"`) {
		t.Fatalf("kyc: %d %s", r.Status, r.Body)
	}
	if r := f.call("POST", "/api/console/hall/quick-buy/key", nil, ck, csrf); r.Status != 403 {
		t.Fatalf("quick kyc: %d", r.Status)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status)
		VALUES ($1, $2, 1, 'x', '\x00', '1234', $3, $4)`, ids.New(), uid, ids.RandomToken(8), enum.KYCApproved); err != nil {
		t.Fatal(err)
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "a", "disclosure_ack": true}, ck, csrf); r.Status != 201 {
		t.Fatalf("after kyc: %d %s", r.Status, r.Body)
	}
}

func TestLifecycleListPatchDisableRotateDelete(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	f.model("m2")
	uid, ck, csrf := f.user()
	other, ock, ocsrf := f.user()
	_ = other
	var created []CreatedDTO
	for _, n := range []string{"alpha", "beta", "gamma_1"} {
		r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": n, "disclosure_ack": true}, ck, csrf)
		if r.Status != 201 {
			t.Fatalf("create %s: %d %s", n, r.Status, r.Body)
		}
		created = append(created, decode[CreatedDTO](t, r.Body))
	}
	id := created[0].ID
	// 列表、筛选、分页
	type listT struct {
		Items    []KeyDTO `json:"items"`
		Total    int64    `json:"total"`
		Page     int      `json:"page"`
		PageSize int      `json:"page_size"`
		KeyLimit int      `json:"key_limit"`
		KeyCount int64    `json:"key_count"`
	}
	l := decode[listT](t, f.call("GET", "/api/console/buy/keys?page=1&page_size=2", nil, ck, "").Body)
	if l.Total != 3 || len(l.Items) != 2 || l.KeyLimit != MaxKeysPerUser || l.KeyCount != 3 || l.PageSize != 2 {
		t.Fatalf("list: %+v", l)
	}
	l = decode[listT](t, f.call("GET", "/api/console/buy/keys?name=_1", nil, ck, "").Body)
	if l.Total != 1 || l.Items[0].Name != "gamma_1" {
		t.Fatalf("name filter (underscore literal): %+v", l)
	}
	if r := f.call("GET", "/api/console/buy/keys?status=deleted", nil, ck, ""); r.Status != 400 {
		t.Fatalf("status filter: %d", r.Status)
	}
	for _, it := range l.Items {
		if strings.Contains(fmt.Sprint(it), "sk-st-") && it.KeyMasked == "" {
			t.Fatal("mask")
		}
	}
	// PATCH：部分字段、null 清空
	r := f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"name": "renamed", "quota_limit_micros": 5_000_000, "model_scope": []string{"m2"},
		"route_source": "official_only"}, ck, csrf)
	k := decode[KeyDTO](t, r.Body)
	if r.Status != 200 || k.Name != "renamed" || *k.QuotaLimitMicros != 5_000_000 || k.ModelScope[0] != "m2" || k.EffectiveRouteSource != enum.RouteSource(enum.RouteOfficialOnly) {
		t.Fatalf("patch: %d %s", r.Status, r.Body)
	}
	r = f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"quota_limit_micros": nil, "model_scope": nil, "expires_at": nil, "remark": nil}, ck, csrf)
	k = decode[KeyDTO](t, r.Body)
	if k.QuotaLimitMicros != nil || k.ModelScope != nil || k.Name != "renamed" {
		t.Fatalf("patch null: %s", r.Body)
	}
	if r := f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"status": "disabled"}, ck, csrf); r.Status != 400 {
		t.Fatalf("unknown patch field: %d", r.Status)
	}
	if r := f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"model_scope": []string{"zzz"}}, ck, csrf); r.Status != 400 {
		t.Fatalf("bad scope: %d", r.Status)
	}
	// 别人的 Key：404
	if r := f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"name": "x"}, ock, ocsrf); r.Status != 404 {
		t.Fatalf("other user: %d", r.Status)
	}
	if r := f.call("POST", "/api/console/buy/keys/"+id+"/disable", nil, ock, ocsrf); r.Status != 404 {
		t.Fatalf("other disable: %d", r.Status)
	}
	// 账号级偏好开启后，所有 Key 的 effective 都是 official_only
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO routing_prefs (user_id, route_source) VALUES ($1, 2)`, uid); err != nil {
		t.Fatal(err)
	}
	l = decode[listT](t, f.call("GET", "/api/console/buy/keys", nil, ck, "").Body)
	for _, it := range l.Items {
		if it.EffectiveRouteSource != enum.RouteSource(enum.RouteOfficialOnly) || it.AccountRouteSource != enum.RouteSource(enum.RouteOfficialOnly) {
			t.Fatalf("effective: %+v", it)
		}
	}
	// 停用 / 启用（幂等）
	for i := 0; i < 2; i++ {
		r = f.call("POST", "/api/console/buy/keys/"+id+"/disable", nil, ck, csrf)
		if decode[KeyDTO](t, r.Body).Status != enum.KeyStatus(enum.KeyDisabled) {
			t.Fatalf("disable: %s", r.Body)
		}
	}
	l = decode[listT](t, f.call("GET", "/api/console/buy/keys?status=disabled", nil, ck, "").Body)
	if l.Total != 1 {
		t.Fatalf("disabled filter %d", l.Total)
	}
	r = f.call("POST", "/api/console/buy/keys/"+id+"/enable", nil, ck, csrf)
	if decode[KeyDTO](t, r.Body).Status != enum.KeyStatus(enum.KeyEnabled) {
		t.Fatalf("enable: %s", r.Body)
	}
	// 平台停用（内容安全）：买家不能自己重新启用，运营解除后才行；风控事件的 AdminDisable 不加锁
	pk, _ := ids.Parse(ids.APIKey, id)
	lockTx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, changed, err := PlatformLock(f.ctx, lockTx, pk, "内容安全复核确认违规（命中记录 csh_test）"); err != nil || !changed {
		t.Fatalf("lock: %v %v", changed, err)
	}
	if err := lockTx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.call("POST", "/api/console/buy/keys/"+id+"/enable", nil, ck, csrf); r.Status != 403 || !strings.Contains(r.Body, "平台停用") {
		t.Fatalf("locked enable: %d %s", r.Status, r.Body)
	}
	locked := false
	for _, it := range decode[listT](t, f.call("GET", "/api/console/buy/keys?status=disabled", nil, ck, "").Body).Items {
		locked = locked || (it.ID == id && it.PlatformLocked)
	}
	if !locked {
		t.Fatal("platform_locked 应为 true")
	}
	unTx, _ := f.pool.Begin(f.ctx)
	if _, changed, err := PlatformUnlock(f.ctx, unTx, pk, "复核后解除"); err != nil || !changed {
		t.Fatalf("unlock: %v %v", changed, err)
	}
	if err := unTx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r = f.call("POST", "/api/console/buy/keys/"+id+"/enable", nil, ck, csrf)
	if decode[KeyDTO](t, r.Body).Status != enum.KeyStatus(enum.KeyEnabled) {
		t.Fatalf("enable after unlock: %s", r.Body)
	}
	// 重置：ID、已用额度保留，旧哈希失效
	kid, _ := ids.Parse(ids.APIKey, id)
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_keys SET quota_used = 777 WHERE id = $1`, kid); err != nil {
		t.Fatal(err)
	}
	var ver0 int64
	_ = f.pool.QueryRow(f.ctx, `SELECT version FROM api_keys WHERE id = $1`, kid).Scan(&ver0)
	r = f.call("POST", "/api/console/buy/keys/"+id+"/rotate", nil, ck, csrf)
	rc := decode[CreatedDTO](t, r.Body)
	if r.Status != 201 || rc.ID != id || rc.QuotaUsedMicros != 777 || rc.Secret == nil || *rc.Secret == *created[0].Secret {
		t.Fatalf("rotate: %d %s", r.Status, r.Body)
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM api_keys WHERE key_hash = $1`, Hash(*created[0].Secret)).Scan(&n)
	if n != 0 {
		t.Fatal("old hash still present")
	}
	var ver1 int64
	_ = f.pool.QueryRow(f.ctx, `SELECT version FROM api_keys WHERE id = $1`, kid).Scan(&ver1)
	if ver1 <= ver0 {
		t.Fatal("version not bumped")
	}
	// 删除：204，之后 404、列表不含
	if r := f.call("DELETE", "/api/console/buy/keys/"+id, nil, ck, csrf); r.Status != 204 {
		t.Fatalf("delete: %d", r.Status)
	}
	for _, p := range []string{"/disable", "/enable", "/rotate"} {
		if r := f.call("POST", "/api/console/buy/keys/"+id+p, nil, ck, csrf); r.Status != 404 {
			t.Fatalf("after delete %s: %d", p, r.Status)
		}
	}
	if r := f.call("DELETE", "/api/console/buy/keys/"+id, nil, ck, csrf); r.Status != 404 {
		t.Fatalf("double delete: %d", r.Status)
	}
	l = decode[listT](t, f.call("GET", "/api/console/buy/keys", nil, ck, "").Body)
	if l.Total != 2 || l.KeyCount != 2 {
		t.Fatalf("after delete list %+v", l)
	}
	if r := f.call("POST", "/api/console/buy/keys/bad_id/disable", nil, ck, csrf); r.Status != 404 {
		t.Fatalf("bad id: %d", r.Status)
	}
}

func TestKeyLimitUnderConcurrency(t *testing.T) {
	f := newTfx(t)
	_, ck, csrf := f.user()
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "first", "disclosure_ack": true}, ck, csrf); r.Status != 201 {
		t.Fatal(r.Body)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": fmt.Sprintf("k%d", i)}, ck, csrf)
			mu.Lock()
			codes[r.Status]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if codes[201] != MaxKeysPerUser-1 || codes[409] != 25-(MaxKeysPerUser-1) {
		t.Fatalf("codes %v", codes)
	}
	// 删除一个之后又能建
	l := decode[struct {
		Items []KeyDTO `json:"items"`
	}](t, f.call("GET", "/api/console/buy/keys", nil, ck, "").Body)
	if r := f.call("DELETE", "/api/console/buy/keys/"+l.Items[0].ID, nil, ck, csrf); r.Status != 204 {
		t.Fatal(r.Status)
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "again"}, ck, csrf); r.Status != 201 {
		t.Fatalf("after delete: %d", r.Status)
	}
}

func TestIdempotency(t *testing.T) {
	f := newTfx(t)
	_, ck, csrf := f.user()
	ik := "idem-" + ids.RandomToken(6)
	body := map[string]any{"name": "a", "disclosure_ack": true}
	r1 := f.call("POST", "/api/console/buy/keys", body, ck, csrf, "Idempotency-Key", ik)
	r2 := f.call("POST", "/api/console/buy/keys", body, ck, csrf, "Idempotency-Key", ik)
	c1, c2 := decode[CreatedDTO](t, r1.Body), decode[CreatedDTO](t, r2.Body)
	if r1.Status != 201 || r2.Status != 200 || c1.ID != c2.ID || c1.Secret == nil || c2.Secret != nil {
		t.Fatalf("replay: %d %s / %d %s", r1.Status, r1.Body, r2.Status, r2.Body)
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "b"}, ck, csrf, "Idempotency-Key", ik); r.Status != 409 || r.code() != "idempotency_conflict" {
		t.Fatalf("conflict: %d %s", r.Status, r.Body)
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM api_keys`).Scan(&n)
	if n != 1 {
		t.Fatalf("keys %d", n)
	}
	// 失败的请求不占用幂等键
	ik2 := "idem-" + ids.RandomToken(6)
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": ""}, ck, csrf, "Idempotency-Key", ik2); r.Status != 400 {
		t.Fatal(r.Status)
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "ok"}, ck, csrf, "Idempotency-Key", ik2); r.Status != 201 {
		t.Fatalf("retry after failure: %d %s", r.Status, r.Body)
	}
	// 并发同键只建一把
	ik3 := "idem-" + ids.RandomToken(6)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.call("POST", "/api/console/buy/keys", map[string]any{"name": "c"}, ck, csrf, "Idempotency-Key", ik3)
		}()
	}
	wg.Wait()
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM api_keys WHERE name = 'c'`).Scan(&n)
	if n != 1 {
		t.Fatalf("concurrent idempotent creates: %d", n)
	}
}

func TestQuickBuyKey(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	if r := f.call("POST", "/api/console/hall/quick-buy/key", nil, ck, csrf); r.Status != 400 || !strings.Contains(r.Body, "disclosure_ack") {
		t.Fatalf("quick needs ack: %d %s", r.Status, r.Body)
	}
	r := f.call("POST", "/api/console/hall/quick-buy/key", map[string]any{"disclosure_ack": true}, ck, csrf)
	c := decode[CreatedDTO](t, r.Body)
	if r.Status != 201 || c.Name != DefaultKeyName || c.CreatedVia != enum.KeyCreatedVia(enum.KeyViaQuickBuy) || c.QuotaLimitMicros != nil ||
		c.ModelScope != nil || c.ExpiresAt != nil || c.Secret == nil {
		t.Fatalf("quick: %d %s", r.Status, r.Body)
	}
	// 已确认过披露后，空请求体即可
	if r := f.call("POST", "/api/console/hall/quick-buy/key", nil, ck, csrf); r.Status != 201 {
		t.Fatalf("quick empty body: %d %s", r.Status, r.Body)
	}
	b, err := LatestUsable(f.ctx, f.pool, uid)
	if err != nil || b == nil || b.KeyPrefix != "sk-st-" {
		t.Fatalf("latest usable: %+v %v", b, err)
	}
	none, _ := LatestUsable(f.ctx, f.pool, ids.New())
	if none != nil {
		t.Fatal("no key expected")
	}
}

func TestAddQuotaUsedAndSyncHandlers(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	_ = uid
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "a", "disclosure_ack": true}, ck, csrf)
	kid, _ := ids.Parse(ids.APIKey, decode[CreatedDTO](t, r.Body).ID)
	if err := AddQuotaUsed(f.ctx, f.pool, kid, money.Micros(1500)); err != nil {
		t.Fatal(err)
	}
	if err := AddQuotaUsed(f.ctx, f.pool, kid, money.Micros(-5000)); err != nil {
		t.Fatal(err)
	}
	var used int64
	_ = f.pool.QueryRow(f.ctx, `SELECT quota_used FROM api_keys WHERE id = $1`, kid).Scan(&used)
	if used != 0 {
		t.Fatalf("floor at 0: %d", used)
	}
	// 并发累加不丢
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = AddQuotaUsed(f.ctx, f.pool, kid, 10) }()
	}
	wg.Wait()
	_ = f.pool.QueryRow(f.ctx, `SELECT quota_used FROM api_keys WHERE id = $1`, kid).Scan(&used)
	if used != 200 {
		t.Fatalf("concurrent add: %d", used)
	}
	hs := SyncHandlers(f.d)
	for _, k := range []string{outbox.KindKeyCreate, outbox.KindKeyBlock, outbox.KindKeyDelete} {
		if h := hs[k]; h == nil || h(f.ctx, outbox.Task{Kind: k}) != nil {
			t.Fatalf("handler %s", k)
		}
	}
	if r := f.call("GET", "/api/console/buy/keys", nil, nil, ""); r.Status != 401 {
		t.Fatalf("unauth: %d", r.Status)
	}
}
