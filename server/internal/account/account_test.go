package account

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/storage"
)

func TestValidators(t *testing.T) {
	for _, pw := range []string{"short1", "allletters", "12345678", "has space 1a"} {
		if ValidPassword(pw) == nil {
			t.Errorf("password %q should fail", pw)
		}
	}
	for _, pw := range []string{"abc12345", "密码password1", "Abc!@#$%"} {
		if err := ValidPassword(pw); err != nil {
			t.Errorf("password %q: %v", pw, err)
		}
	}
	for _, n := range []string{"张", "加我微信abc", "qq 123456", "tel 138 0013 8000", "a@b", "www.x.com", "十三个字的展示名字太长了吧"} {
		if ValidNickname(n) == nil {
			t.Errorf("nickname %q should fail", n)
		}
	}
	for _, n := range []string{"远航数据", "Bitgo Labs", "云上 AI"} {
		if err := ValidNickname(n); err != nil {
			t.Errorf("nickname %q: %v", n, err)
		}
	}
	if normalizeSignal(enum.SignalLoginIP, "::ffff:1.2.3.4") != "1.2.3.4" || normalizeSignal(enum.SignalLoginIP, "x") != "" {
		t.Fatal("ip normalize")
	}
}

// ---- 测试环境 ----

type env struct {
	t   *testing.T
	d   *app.Deps
	h   http.Handler
	ctx context.Context
	ua  string // 当前用户服务协议
	pv  string // 当前隐私政策
	ip  string // 本 env 的客户端 IP（每个 env 不同，避免按 IP 限频的 Redis 计数跨用例、跨运行累积）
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
	hasher, _ := crypto.NewHasher("test-pepper-0123456789")
	st, _ := storage.NewLocalDir(t.TempDir())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ur, sr := auth.DefaultRealms(720*time.Hour, 72*time.Hour, time.Hour, time.Hour)
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{}, Log: log, DB: pool, Redis: rdb,
		Sessions: auth.NewManager(rdb, ur, sr, false), Codes: auth.NewCodes(rdb, true, "000000", nil, log), Hasher: hasher, Storage: st}
	mux := http.NewServeMux()
	Register(mux, d)
	e := &env{t: t, d: d, h: httpx.Chain(mux, httpx.RequestMeta), ctx: context.Background(),
		ip: fmt.Sprintf("2001:db8::%x:%x", rand.IntN(0xffff), rand.IntN(0xffff))}
	ins := func(kind int16, ver string) string {
		id := ids.New()
		if _, err := pool.Exec(e.ctx, `INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES ($1, $2, $3, 'agreement/x.md', now() - interval '1 hour')`,
			id, kind, ver); err != nil {
			t.Fatal(err)
		}
		return ids.Format(ids.Agreement, id)
	}
	e.ua, e.pv = ins(enum.AgreementUserService, "v1"), ins(enum.AgreementPrivacy, "v1")
	ins(enum.AgreementSeller, "v1")
	return e
}

// randPhone 每次运行生成不同手机号（Redis 测试库里的验证码冷却键跨运行残留）。
func randPhone() string { return fmt.Sprintf("13%d%08d", 5+rand.IntN(5), rand.IntN(100000000)) }

type jar struct {
	cookies map[string]*http.Cookie
	device  string
}

func newJar() *jar { return &jar{cookies: map[string]*http.Cookie{}} }

func (j *jar) csrf() string {
	if c := j.cookies["st_csrf"]; c != nil {
		return c.Value
	}
	return ""
}

type resp struct {
	code int
	ec   string
	next string
	body []byte
}

func (e *env) do(j *jar, method, path string, body any, out any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	r.RemoteAddr = "[" + e.ip + "]:5555"
	r.Header.Set("User-Agent", "st-test/1.0")
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if j != nil {
		for _, c := range j.cookies {
			r.AddCookie(c)
		}
		if cs := j.csrf(); cs != "" {
			r.Header.Set(auth.CSRFHeader, cs)
		}
		if j.device != "" {
			r.Header.Set(DeviceHeader, j.device)
		}
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if j != nil {
		for _, c := range rec.Result().Cookies() {
			if c.MaxAge < 0 {
				delete(j.cookies, c.Name)
			} else {
				j.cookies[c.Name] = c
			}
		}
	}
	var eb struct {
		Error struct {
			Code string `json:"code"`
			Next string `json:"next"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("decode %s: %v (%s)", path, err, rec.Body.String())
		}
	}
	return resp{rec.Code, eb.Error.Code, eb.Error.Next, rec.Body.Bytes()}
}

func (e *env) register(phone, password string) (*jar, int64) {
	e.t.Helper()
	j := newJar()
	j.device = "dev-" + phone
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil); r.code != 200 {
		e.t.Fatalf("code %d %s", r.code, r.body)
	}
	var lr loginResp
	r := e.do(j, "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000", "password": password,
		"agreement_ids": []string{e.ua, e.pv}}, &lr)
	if r.code != 201 {
		e.t.Fatalf("register %d %s", r.code, r.body)
	}
	uid, _ := ids.Parse(ids.User, lr.UserID)
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.User, uid) })
	return j, uid
}

// ---- 用例 ----

func TestRegisterFlow(t *testing.T) {
	e := newEnv(t)
	phone := randPhone()
	j := newJar()
	j.device = "device-abc"

	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": "123", "purpose": "register"}, nil); r.code != 400 {
		t.Fatalf("bad phone %d", r.code)
	}
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "x"}, nil); r.code != 400 {
		t.Fatalf("bad purpose %d", r.code)
	}
	var cr map[string]int
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": "+86 " + phone, "purpose": "register"}, &cr); r.code != 200 || cr["resend_after"] != 60 {
		t.Fatalf("code %d", r.code)
	}
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil); r.code != 429 {
		t.Fatalf("cooldown %d", r.code)
	}
	reg := map[string]any{"phone": phone, "code": "000000", "password": "abc12345", "agreement_ids": []string{e.ua}}
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 {
		t.Fatalf("missing privacy %d", r.code)
	}
	reg["agreement_ids"] = []string{e.ua, e.pv, ids.Format(ids.Agreement, 999)}
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 {
		t.Fatalf("extra agreement %d", r.code)
	}
	reg["agreement_ids"] = []string{e.ua, e.pv}
	reg["code"] = "111111"
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 || r.ec != "invalid_request" {
		t.Fatalf("wrong code %d %s", r.code, r.ec)
	}
	reg["code"] = "000000"
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/register", reg, &lr); r.code != 201 {
		t.Fatalf("register %d %s", r.code, r.body)
	}
	uid, err := ids.Parse(ids.User, lr.UserID)
	if err != nil || time.Until(lr.ExpiresAt) > 25*time.Hour {
		t.Fatalf("login resp %+v", lr)
	}
	t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.User, uid) })

	// 同一事务写的东西都在
	var n int
	q := func(sql string) int {
		if err := e.d.DB.QueryRow(e.ctx, sql, uid).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	if q(`SELECT count(*) FROM seller_profiles WHERE user_id = $1 AND status = 0`) != 1 || q(`SELECT count(*) FROM wallets WHERE user_id = $1`) != 1 ||
		q(`SELECT count(*) FROM agreement_signatures WHERE user_id = $1 AND ip IS NOT NULL AND user_agent IS NOT NULL`) != 2 {
		t.Fatal("register side effects")
	}
	var task string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT object_id FROM engine_sync_tasks WHERE kind = 'user.create'`).Scan(&task); err != nil || task != lr.UserID {
		t.Fatalf("user.create task %s %v", task, err)
	}
	if q(`SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind IN (1, 2)`) != 2 {
		t.Fatalf("signals %d", n)
	}
	if q(`SELECT count(*) FROM audit_logs WHERE action = 'user.register' AND actor_id = $1`) != 1 {
		t.Fatal("audit")
	}
	// 会话可用
	var a accountDTO
	if r := e.do(j, "GET", "/api/console/account", nil, &a); r.code != 200 || a.ID != lr.UserID || a.KYCStatus != "none" || !a.HasPassword ||
		a.EngineReady || a.Phone != auth.MaskPhone(phone) || int16(a.Status) != enum.UserActive {
		t.Fatalf("account %d %+v", r.code, a)
	}
	// 同一主体换证被驳回、原实名仍生效（审查修正）：账号页按已实名显示，不按最新一条的「已驳回」
	kuid, _ := ids.Parse(ids.User, lr.UserID)
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, submitted_at)
		VALUES ($1, $3, 1, 'x', '\x00', '0000', $4, 3, now() - interval '2 day'), ($2, $3, 1, 'x', '\x00', '0000', $4, 4, now())`,
		ids.New(), ids.New(), kuid, "h-"+lr.UserID); err != nil {
		t.Fatal(err)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, &a); r.code != 200 || a.KYCStatus != "approved" {
		t.Fatalf("account kyc_status with active approved %+v", a)
	}
	// 自营卖家 /me 带 self_operated（卖家中心据此隐藏结算申请、收款账户、对账单等入口）
	if a.SelfOperated {
		t.Fatal("not self-operated yet")
	}
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO seller_profiles (user_id, status, is_self_operated) VALUES ($1, 3, true)
		ON CONFLICT (user_id) DO UPDATE SET is_self_operated = true`, kuid); err != nil {
		t.Fatal(err)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, &a); r.code != 200 || !a.SelfOperated {
		t.Fatalf("self_operated %+v", a)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE seller_profiles SET is_self_operated = false WHERE user_id = $1`, kuid); err != nil {
		t.Fatal(err)
	}
	if r := e.do(j, "GET", "/api/console/me", nil, &a); r.code != 200 || !strings.HasSuffix(a.APIBaseURL, "/v1") || a.DisclosureAcked {
		t.Fatalf("me %d %+v", r.code, a)
	}
	// 验证码不对时不暴露手机号是否已注册（先核对验证码，再查号）
	if r := e.do(newJar(), "POST", "/api/auth/register", reg, nil); r.code != 400 || r.next == "login" {
		t.Fatalf("dup w/o valid code must not reveal registration: %d %s %s", r.code, r.next, r.body)
	}
	// 重复注册（验证码对）→ 409 next=login（不消耗验证码）
	e.d.Redis.Del(e.ctx, "st:auth:code_cd:register:"+phone) // 跳过 60 秒冷却
	e.do(newJar(), "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil)
	if r := e.do(newJar(), "POST", "/api/auth/register", reg, nil); r.code != 409 || r.next != "login" {
		t.Fatalf("dup %d %s", r.code, r.next)
	}
	if r := e.do(newJar(), "POST", "/api/auth/register", reg, nil); r.code != 409 {
		t.Fatalf("dup again (code not consumed) %d", r.code)
	}
	// 退出：要 CSRF
	if r := e.do(&jar{cookies: map[string]*http.Cookie{"st_sid": j.cookies["st_sid"]}}, "POST", "/api/auth/logout", nil, nil); r.code != 403 {
		t.Fatalf("logout w/o csrf %d", r.code)
	}
	if r := e.do(j, "POST", "/api/auth/logout", nil, nil); r.code != 200 {
		t.Fatalf("logout %d", r.code)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 401 {
		t.Fatalf("after logout %d", r.code)
	}
}

func TestLoginFlows(t *testing.T) {
	e := newEnv(t)
	phone := randPhone()
	_, uid := e.register(phone, "abc12345")

	j := newJar()
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "abc12345", "remember": true}, &lr); r.code != 200 {
		t.Fatalf("login %d %s", r.code, r.body)
	}
	if d := time.Until(lr.ExpiresAt); d < 6*24*time.Hour || d > 7*24*time.Hour+time.Minute {
		t.Fatalf("remember ttl %v", d)
	}
	if r := e.do(j, "POST", "/api/auth/refresh", nil, &lr); r.code != 200 || lr.UserID != ids.Format(ids.User, uid) {
		t.Fatalf("refresh %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/refresh", nil, nil); r.code != 401 {
		t.Fatalf("refresh anon %d", r.code)
	}
	// 二选一
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone}, nil); r.code != 400 {
		t.Fatalf("neither %d", r.code)
	}
	// 验证码登录；未注册手机号：没发过验证码 → 400（先核对验证码），发过且对了 → 404 next=register
	other := randPhone()
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": other, "code": "000000"}, nil); r.code != 400 || r.next == "register" {
		t.Fatalf("code login unregistered w/o code %d %s", r.code, r.next)
	}
	e.do(newJar(), "POST", "/api/auth/code", map[string]any{"phone": other, "purpose": "login"}, nil)
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": other, "code": "000000"}, nil); r.code != 404 || r.next != "register" {
		t.Fatalf("code login unregistered %d %s", r.code, r.next)
	}
	cj := newJar()
	e.do(cj, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "login"}, nil)
	if r := e.do(cj, "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000000"}, nil); r.code != 200 {
		t.Fatalf("code login %d %s", r.code, r.body)
	}
	// 验证码用后即焚
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000000"}, nil); r.code != 400 {
		t.Fatalf("code reuse %d", r.code)
	}
	// 连续输错 5 次锁定，正确密码也进不去
	for i := 0; i < LoginMaxFails; i++ {
		if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "wrong1234"}, nil); r.code != 401 {
			t.Fatalf("wrong %d: %d", i, r.code)
		}
	}
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "abc12345"}, nil); r.code != 429 {
		t.Fatalf("locked %d", r.code)
	}
	// 重置密码解锁并注销全部会话
	if r := e.do(newJar(), "POST", "/api/auth/code", map[string]any{"phone": randPhone(), "purpose": "reset"}, nil); r.code != 200 {
		t.Fatalf("reset code for unknown phone should look ok %d", r.code)
	}
	e.do(newJar(), "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "reset"}, nil)
	if r := e.do(newJar(), "POST", "/api/auth/password/reset", map[string]any{"phone": phone, "code": "000000", "new_password": "short"}, nil); r.code != 400 {
		t.Fatalf("weak reset %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/password/reset", map[string]any{"phone": phone, "code": "000000", "new_password": "newpass99"}, nil); r.code != 200 {
		t.Fatalf("reset %d %s", r.code, r.body)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 401 {
		t.Fatalf("old session after reset %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "abc12345"}, nil); r.code != 401 {
		t.Fatalf("old password %d", r.code)
	}
	nj := newJar()
	if r := e.do(nj, "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "newpass99"}, nil); r.code != 200 {
		t.Fatalf("new password %d", r.code)
	}
	// 禁用账号（admin 调 SetStatus）→ 不能登录；已有会话被注销
	if err := db.InTx(e.ctx, e.d.DB, func(tx pgx.Tx) error {
		_, err := SetStatus(e.ctx, tx, uid, enum.UserDisabled, "风控", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r := e.do(nj, "POST", "/api/auth/refresh", nil, nil); r.code != 401 {
		t.Fatalf("refresh disabled %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "newpass99"}, nil); r.code != 403 {
		t.Fatalf("disabled login %d", r.code)
	}
	if _, err := SetStatus(e.ctx, e.d.DB, uid, enum.UserDisabled, "", time.Now()); err == nil {
		t.Fatal("reason required")
	}
	var kinds []int16
	rows, _ := e.d.DB.Query(e.ctx, `SELECT kind FROM messages WHERE user_id = $1`, uid)
	for rows.Next() {
		var k int16
		_ = rows.Scan(&k)
		kinds = append(kinds, k)
	}
	rows.Close()
	if len(kinds) != 1 || kinds[0] != 8 {
		t.Fatalf("disable message %v", kinds)
	}
}

func TestPatchAccountAndInvoice(t *testing.T) {
	e := newEnv(t)
	j, uid := e.register(randPhone(), "")
	var a accountDTO
	e.do(j, "GET", "/api/console/account", nil, &a)
	if a.HasPassword {
		t.Fatal("no password expected")
	}
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"nickname": "加我微信"}, nil); r.code != 400 {
		t.Fatalf("contact nickname %d", r.code)
	}
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"nickname": "远航数据", "email": "Ops@Example.com"}, &a); r.code != 200 ||
		*a.Nickname != "远航数据" || *a.Email != "ops@example.com" {
		t.Fatalf("patch %d %+v", r.code, a)
	}
	// 邮箱被别人占用 → 409
	j2, _ := e.register(randPhone(), "abc12345")
	if r := e.do(j2, "PATCH", "/api/console/account", map[string]any{"email": "ops@example.com"}, nil); r.code != 409 {
		t.Fatalf("email dup %d", r.code)
	}
	// 解绑邮箱
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"email": ""}, &a); r.code != 200 || a.Email != nil || a.Nickname == nil {
		t.Fatalf("unbind %+v", a)
	}
	// 首次设密码不需要原密码；之后改密码要原密码
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"new_password": "first123"}, &a); r.code != 200 || !a.HasPassword {
		t.Fatalf("first password %d", r.code)
	}
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"new_password": "second123", "old_password": "nope"}, nil); r.code != 400 {
		t.Fatalf("wrong old %d", r.code)
	}
	other := newJar()
	var lr loginResp
	var phone string
	_ = e.d.DB.QueryRow(e.ctx, `SELECT phone FROM users WHERE id = $1`, uid).Scan(&phone)
	e.do(other, "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "first123"}, &lr)
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"new_password": "second123", "old_password": "first123"}, nil); r.code != 200 {
		t.Fatalf("change %d %s", r.code, r.body)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 200 {
		t.Fatalf("current session kept %d", r.code)
	}
	if r := e.do(other, "GET", "/api/console/account", nil, nil); r.code != 401 {
		t.Fatalf("other session revoked %d", r.code)
	}

	// 开票信息
	var p *invoiceProfile
	if r := e.do(j, "GET", "/api/console/account/invoice-profile", nil, &p); r.code != 200 || p != nil {
		t.Fatalf("empty invoice %d", r.code)
	}
	inv := map[string]any{"title": "北京远航数据科技有限公司", "tax_no": "91110000ma01abcd2x", "address": "", "phone": "010-12345678",
		"bank_name": "", "bank_account": "", "email": "fp@example.com"}
	if r := e.do(j, "PUT", "/api/console/account/invoice-profile", inv, &p); r.code != 200 || p.TaxNo != "91110000MA01ABCD2X" || p.Address != "" {
		t.Fatalf("put invoice %d %s", r.code, r.body)
	}
	inv["tax_no"] = "bad"
	if r := e.do(j, "PUT", "/api/console/account/invoice-profile", inv, nil); r.code != 400 {
		t.Fatalf("bad tax %d", r.code)
	}
	// 没有生效实名 → 默认值为 null、不提示不一致；企业实名通过后带出全称与代码，填的不一样只提示
	var def map[string]any
	if r := e.do(j, "GET", "/api/console/account/invoice-profile/kyc-default", nil, &def); r.code != 200 || def != nil {
		t.Fatalf("no kyc default %d %v", r.code, def)
	}
	if len(p.KYCMismatch) != 0 {
		t.Fatalf("mismatch without kyc %v", p.KYCMismatch)
	}
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, submitted_at, decided_at, org_code)
		VALUES ($1, $2, 2, '北京远航数据科技有限公司', '\x00', 'CD2X', $3, 3, now(), now(), '91110000MA01ABCD2X')`, ids.New(), uid, e.d.Hasher.Hash("uscc", "91110000MA01ABCD2X")); err != nil {
		t.Fatal(err)
	}
	if r := e.do(j, "GET", "/api/console/account/invoice-profile/kyc-default", nil, &def); r.code != 200 || def["title"] != "北京远航数据科技有限公司" ||
		def["tax_no"] != "91110000MA01ABCD2X" || def["kind"] != "enterprise" {
		t.Fatalf("kyc default %d %v", r.code, def)
	}
	inv["tax_no"], inv["title"] = "91110000MA01ABCD3Y", "远航分公司"
	if r := e.do(j, "PUT", "/api/console/account/invoice-profile", inv, &p); r.code != 200 || len(p.KYCMismatch) != 2 {
		t.Fatalf("mismatch %d %v", r.code, p)
	}
	// 老记录没有明文代码：按哈希比
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE identity_verifications SET org_code = NULL WHERE user_id = $1`, uid); err != nil {
		t.Fatal(err)
	}
	inv["tax_no"], inv["title"] = "91110000ma01abcd2x", "北京远航数据科技有限公司"
	p = nil
	if r := e.do(j, "PUT", "/api/console/account/invoice-profile", inv, &p); r.code != 200 || len(p.KYCMismatch) != 0 {
		t.Fatalf("hash match %d %v", r.code, p)
	}
	var cnt int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'user.password_change'`).Scan(&cnt)
	if cnt != 2 {
		t.Fatalf("pw audit %d", cnt)
	}
}

func TestAgreementsAdminAndPublic(t *testing.T) {
	e := newEnv(t)
	staff := func(role int16) *jar {
		rec := httptest.NewRecorder()
		id := ids.New()
		if _, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.Staff, id, role); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.Staff, id) })
		j := newJar()
		for _, c := range rec.Result().Cookies() {
			j.cookies[c.Name] = c
		}
		// 后台 CSRF cookie 名不同
		j.cookies["st_csrf"] = &http.Cookie{Name: "x-ignore", Value: j.cookies["st_admin_csrf"].Value}
		return j
	}
	op, fin := staff(enum.RoleOperator), staff(enum.RoleFinance)
	if r := e.do(fin, "GET", "/api/admin/agreements", nil, nil); r.code != 403 {
		t.Fatalf("finance %d", r.code)
	}
	body := map[string]any{"kind": "user_service", "version": "v2", "content": "# 用户服务协议 v2\n\n正文\n\n{{clause.ai_content_label}}"}
	var ad adminAgreementDTO
	if r := e.do(op, "POST", "/api/admin/agreements", body, &ad); r.code != 201 || !ad.IsCurrent || !strings.HasPrefix(ad.ContentKey, "agreement/") {
		t.Fatalf("create %d %s", r.code, r.body)
	}
	if r := e.do(op, "POST", "/api/admin/agreements", body, nil); r.code != 409 {
		t.Fatalf("dup version %d", r.code)
	}
	for _, bad := range []map[string]any{
		{"kind": "nope", "version": "v3", "content": "x"},
		{"kind": "privacy", "version": "v 3", "content": "x"},
		{"kind": "privacy", "version": "v3"},
		{"kind": "privacy", "version": "v3", "content": "x", "content_key": "agreement/x.md"},
		{"kind": "privacy", "version": "v3", "content": "x", "effective_from": time.Now().Add(-time.Hour)},
		{"kind": "privacy", "version": "v3", "content_key": "kyc/none.png"},
		{"kind": "privacy", "version": "v3", "content": "隐私政策 v3（没写涉税信息报送告知）"}, // 缺必需条款占位
	} {
		if r := e.do(op, "POST", "/api/admin/agreements", bad, nil); r.code != 400 {
			t.Errorf("bad %v → %d %s", bad, r.code, r.body)
		}
	}
	// 未来生效的版本不影响当前
	future := map[string]any{"kind": "privacy", "version": "v9", "content": "隐私政策 v9\n\n{{clause.tax_reporting}}\n\n{{clause.content_safety}}", "effective_from": time.Now().Add(48 * time.Hour)}
	if r := e.do(op, "POST", "/api/admin/agreements", future, &ad); r.code != 201 || ad.IsCurrent {
		t.Fatalf("future %d", r.code)
	}
	var cur []agreementDTO
	if r := e.do(nil, "GET", "/api/agreements/current", nil, &cur); r.code != 200 || len(cur) != 3 {
		t.Fatalf("current %d %d", r.code, len(cur))
	}
	var us, pv agreementDTO
	for _, c := range cur {
		switch enum.AgreementKind(c.Kind).Code() {
		case "user_service":
			us = c
		case "privacy":
			pv = c
		}
		if c.Signed != nil {
			t.Fatal("anon signed should be null")
		}
	}
	if us.Version != "v2" || pv.Version != "v1" {
		t.Fatalf("current versions %s %s", us.Version, pv.Version)
	}
	r := e.do(nil, "GET", us.ContentURL, nil, nil)
	if r.code != 200 || !strings.Contains(string(r.body), "用户服务协议 v2") {
		t.Fatalf("content %d %s", r.code, r.body)
	}
	if r := e.do(nil, "GET", contentURL(ids.New()), nil, nil); r.code != 404 {
		t.Fatalf("missing content %d", r.code)
	}
	// 注册时必须签新版本
	phone := randPhone()
	j := newJar()
	e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil)
	if r := e.do(j, "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{e.ua, e.pv}}, nil); r.code != 400 {
		t.Fatalf("stale agreement %d", r.code)
	}
	if r := e.do(j, "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{us.ID, pv.ID}}, nil); r.code != 201 {
		t.Fatalf("register new %d %s", r.code, r.body)
	}
	if r := e.do(j, "GET", "/api/agreements/current", nil, &cur); r.code != 200 {
		t.Fatal("current logged")
	}
	for _, c := range cur {
		if c.Signed == nil || (*c.Signed != (c.ID == us.ID || c.ID == pv.ID)) {
			t.Fatalf("signed flag %+v", c)
		}
	}
	var list struct {
		Items []adminAgreementDTO `json:"items"`
		Total int64               `json:"total"`
	}
	if r := e.do(op, "GET", "/api/admin/agreements?kind=user_service", nil, &list); r.code != 200 || list.Total != 2 || list.Items[0].SignedCount != 1 {
		t.Fatalf("admin list %+v", list)
	}
}

// 同一手机号并发注册：只有一个成功。
func TestConcurrentRegister(t *testing.T) {
	e := newEnv(t)
	phone := randPhone()
	e.do(newJar(), "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil)
	// 验证码一次性，先手工把验证码放回去给每个并发请求（模拟同一验证码被重放的极端情况：只会有一个过验证码）
	var ok, other atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.do(newJar(), "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{e.ua, e.pv}}, nil)
			if r.code == 201 {
				ok.Add(1)
			} else {
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM users WHERE phone = $1`, phone).Scan(&n)
	if ok.Load() != 1 || n != 1 {
		t.Fatalf("ok=%d rows=%d", ok.Load(), n)
	}
	var tasks int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1`, outbox.KindUserCreate).Scan(&tasks)
	if tasks != 1 {
		t.Fatalf("tasks %d", tasks)
	}
}

// user.create 处理函数：对象不存在 / ID 不对 → Permanent；没有权限 → 普通错误（重试）。
func TestUserCreateHandlerGuards(t *testing.T) {
	e := newEnv(t)
	h := SyncHandlers(e.d)[outbox.KindUserCreate]
	if err := h(e.ctx, outbox.Task{ObjectID: "bad"}); err == nil || !isPermanent(err) {
		t.Fatalf("bad id %v", err)
	}
	if err := h(e.ctx, outbox.Task{ObjectID: ids.Format(ids.User, ids.New())}); err == nil || !isPermanent(err) {
		t.Fatalf("missing user %v", err)
	}
	_, uid := e.register(randPhone(), "abc12345")
	if err := h(e.ctx, outbox.Task{ObjectID: ids.Format(ids.User, uid)}); err == nil || isPermanent(err) {
		t.Fatalf("no engine perms should be retryable: %v", err)
	}
}

func isPermanent(err error) bool {
	return err != nil && fmt.Sprintf("%T", err) == fmt.Sprintf("%T", outbox.Permanent(fmt.Errorf("x")))
}

func TestRecordSignalUpsert(t *testing.T) {
	e := newEnv(t)
	_, uid := e.register(randPhone(), "abc12345")
	t0 := time.Now().Add(time.Hour)
	for i := 0; i < 3; i++ {
		if err := RecordSignal(e.ctx, e.d.DB, e.d.Hasher, uid, enum.SignalCallIP, "198.51.100.9", t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var last time.Time
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*), max(last_seen_at) FROM identity_signals WHERE user_id = $1 AND kind = 5`, uid).Scan(&n, &last)
	if n != 1 || last.Sub(t0) < 2*time.Minute-time.Second {
		t.Fatalf("upsert n=%d last=%v", n, last)
	}
	if err := RecordSignal(e.ctx, e.d.DB, nil, uid, enum.SignalCallIP, "1.1.1.1", t0); err != nil {
		t.Fatal("nil hasher should skip")
	}
}

// 会话还在但账号被禁用（例如注销会话失败或其他进程缓存到期前）：控制台读写一律拒绝，并注销会话。
// 不勾选「记住」的会话 expires_at 为 24 小时，refresh 返回的也是它。
func TestDisabledUserSessionRejected(t *testing.T) {
	e := newEnv(t)
	phone := randPhone()
	_, uid := e.register(phone, "abc12345")
	j := newJar()
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "abc12345"}, &lr); r.code != 200 {
		t.Fatalf("login %d %s", r.code, r.body)
	}
	if d := time.Until(lr.ExpiresAt); d < 23*time.Hour || d > 24*time.Hour+time.Minute {
		t.Fatalf("default ttl %v", d)
	}
	var rr loginResp
	if r := e.do(j, "POST", "/api/auth/refresh", nil, &rr); r.code != 200 || !rr.ExpiresAt.Equal(lr.ExpiresAt) {
		t.Fatalf("refresh %d %v vs %v", r.code, rr.ExpiresAt, lr.ExpiresAt)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 200 {
		t.Fatalf("account %d", r.code)
	}
	// 只改 users.status，不调 DestroySessions；清本进程缓存模拟缓存到期
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE users SET status = $2 WHERE id = $1`, uid, enum.UserDisabled); err != nil {
		t.Fatal(err)
	}
	e.d.Sessions.ForgetUser(uid)
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"nickname": "x"}, nil); r.code != 401 {
		t.Fatalf("disabled write %d", r.code)
	}
	// 会话已被注销：恢复后旧会话也不能再用
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE users SET status = $2 WHERE id = $1`, uid, enum.UserActive); err != nil {
		t.Fatal(err)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 401 {
		t.Fatalf("revoked session %d", r.code)
	}
}

// 验证码登录遇到未注册手机号，当前页勾协议、用同一个验证码完成注册，不设密码也行。
func TestRegisterWithLoginCode(t *testing.T) {
	e := newEnv(t)
	phone := randPhone()
	j := newJar()
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "login"}, nil); r.code != 200 {
		t.Fatalf("send login code %d", r.code)
	}
	// 审查修正：验证码错了留在登录页报错，不引去注册；对了才 next=register，且验证码不作废
	if r := e.do(j, "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000001"}, nil); r.code != 400 || r.next == "register" {
		t.Fatalf("login unregistered wrong code %d %s", r.code, r.next)
	}
	if r := e.do(j, "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000000"}, nil); r.code != 404 || r.next != "register" {
		t.Fatalf("login unregistered %d %s", r.code, r.next)
	}
	reg := map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{e.ua, e.pv}, "code_purpose": "x"}
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 {
		t.Fatalf("bad code_purpose %d", r.code)
	}
	// 按注册用途核验：没发过注册验证码 → 失败
	reg["code_purpose"] = "register"
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 {
		t.Fatalf("register purpose w/o register code %d %s", r.code, r.body)
	}
	reg["code_purpose"] = "login"
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/register", reg, &lr); r.code != 201 {
		t.Fatalf("register with login code %d %s", r.code, r.body)
	}
	uid, _ := ids.Parse(ids.User, lr.UserID)
	t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.User, uid) })
	var a accountDTO
	if r := e.do(j, "GET", "/api/console/account", nil, &a); r.code != 200 || a.HasPassword {
		t.Fatalf("account %d %+v", r.code, a)
	}
	var via string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT after->>'via' FROM audit_logs WHERE action = 'user.register' AND actor_id = $1`, uid).Scan(&via); err != nil || via != "login_code" {
		t.Fatalf("audit via %q %v", via, err)
	}
	// 验证码已用掉：再拿同一个码登录失败
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000000"}, nil); r.code == 200 {
		t.Fatal("code reused")
	}
	// 已注销账号：验证码登录与注册都照实说「已注销」，不再一边说未注册一边说已注册
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE users SET status = $2 WHERE id = $1`, uid, enum.UserClosed); err != nil {
		t.Fatal(err)
	}
	cj := newJar()
	e.d.Redis.Del(e.ctx, "st:auth:code_cd:login:"+phone) // 跳过 60 秒冷却
	e.do(cj, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "login"}, nil)
	if r := e.do(cj, "POST", "/api/auth/login", map[string]any{"phone": phone, "code": "000000"}, nil); r.code != 403 || r.next == "register" {
		t.Fatalf("closed login %d %s %s", r.code, r.next, r.body)
	}
	if r := e.do(cj, "POST", "/api/auth/register", reg, nil); r.code != 403 {
		t.Fatalf("closed register %d %s", r.code, r.body)
	}
}

func TestRegistrationIPWindow(t *testing.T) {
	e := newEnv(t)
	e.setSetting("trial_credit_amount", "0")
	e.setSetting("reg_per_ip", "2")
	register := func() int {
		j, phone := newJar(), randPhone()
		if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil); r.code != 200 {
			return r.code
		}
		return e.do(j, "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{e.ua, e.pv}}, nil).code
	}
	results := make(chan int, 4)
	for range 4 {
		go func() { results <- register() }()
	}
	counts := map[int]int{}
	for range 4 {
		counts[<-results]++
	}
	if counts[201] != 2 || counts[429] != 2 {
		t.Fatalf("并发注册 %v", counts)
	}
	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind='user.create'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("创建账号任务 %d err=%v", n, err)
	}
	e.ip = "2001:db8:1::1"
	if got := register(); got != 201 {
		t.Fatalf("其他地址 %d", got)
	}
	e.setSetting("reg_per_ip", "0")
	for range 2 {
		if got := register(); got != 201 {
			t.Fatalf("关闭上限 %d", got)
		}
	}
}
