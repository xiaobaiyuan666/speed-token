package wiring

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

func testDeps(t *testing.T) *app.Deps {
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
	return &app.Deps{
		Process: app.ProcAPI, Config: &config.Config{EngineCallbackHeader: "x-st-callback-secret", EngineCallbackToken: "s"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb,
		Sessions: auth.NewManager(rdb, ur, sr, false),
	}
}

func call(t *testing.T, h http.Handler, method, path string, cookies []*http.Cookie, csrf string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	if csrf != "" {
		r.Header.Set(auth.CSRFHeader, csrf)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body.Error.Code
}

func TestRoutesAndGates(t *testing.T) {
	d := testDeps(t)
	h := BuildHTTP(d, false).Public // 路由冲突会在这里 panic
	ctx := context.Background()

	if code, _ := call(t, h, "GET", "/healthz", nil, ""); code != 200 {
		t.Fatalf("healthz %d", code)
	}
	// 全站状态页已实现（游客可看）
	if code, ec := call(t, h, "GET", "/api/market/status", nil, ""); code != 200 {
		t.Fatalf("public status %d %s", code, ec)
	}

	// 用户会话
	if _, err := d.DB.Exec(ctx, `INSERT INTO users (id, phone) VALUES (42, '13800000042')`); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s, err := d.Sessions.Create(ctx, rec, d.Sessions.User, 42, 0)
	if err != nil {
		t.Fatal(err)
	}
	ck := rec.Result().Cookies()
	t.Cleanup(func() { _ = d.Sessions.DestroyAll(context.Background(), d.Sessions.User, 42) })

	// 用量明细导出已实现（GET，空数据也返回带表头的 CSV）
	if code, ec := call(t, h, "GET", "/api/console/buy/logs/export", ck, ""); code != 200 {
		t.Fatalf("console export %d %s", code, ec)
	}
	if code, ec := call(t, h, "POST", "/api/console/buy/keys", ck, ""); code != 403 || ec != "csrf_failed" {
		t.Fatalf("csrf %d %s", code, ec)
	}
	// 卖出闸门：未实名 → kyc_required
	if code, ec := call(t, h, "POST", "/api/console/sell/quick/probe", ck, s.CSRF); code != 403 || ec != "kyc_required" {
		t.Fatalf("seller gate (no kyc) %d %s", code, ec)
	}
	// 例外接口不经闸门
	if code, _ := call(t, h, "GET", "/api/console/sell/eligibility", ck, ""); code != 200 {
		t.Fatalf("eligibility %d", code)
	}
	// 已实名未签协议 → seller_agreement_required
	if _, err := d.DB.Exec(ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status)
		VALUES (1, 42, 1, '张三', '\x00', '1234', 'h', 3)`); err != nil {
		t.Fatal(err)
	}
	if code, ec := call(t, h, "POST", "/api/console/sell/quick/probe", ck, s.CSRF); code != 403 || ec != "seller_agreement_required" {
		t.Fatalf("seller gate (no agreement) %d %s", code, ec)
	}
	// can_sell → 放行（quick/probe 已实现，空请求体 400；model-requests 已实现，空请求体 400）
	if _, err := d.DB.Exec(ctx, `UPDATE users SET can_sell = true WHERE id = 42`); err != nil {
		t.Fatal(err)
	}
	if code, ec := call(t, h, "POST", "/api/console/sell/quick/probe", ck, s.CSRF); code == 403 || code == 401 {
		t.Fatalf("seller ok %d %s", code, ec)
	}
	if code, ec := call(t, h, "POST", "/api/console/sell/model-requests", ck, s.CSRF); code != 400 {
		t.Fatalf("seller model request %d %s", code, ec)
	}

	// 后台：运营不能访问财务接口，超管可以
	login := func(id int64, role int16) []*http.Cookie {
		rec := httptest.NewRecorder()
		if _, err := d.Sessions.Create(ctx, rec, d.Sessions.Staff, id, role); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Sessions.DestroyAll(context.Background(), d.Sessions.Staff, id) })
		return rec.Result().Cookies()
	}
	if code, ec := call(t, h, "GET", "/api/admin/settlement-requests", login(901, enum.RoleOperator), ""); code != 403 || ec != "forbidden" {
		t.Fatalf("operator on finance %d %s", code, ec)
	}
	super := login(902, enum.RoleSuper)
	if code, _ := call(t, h, "GET", "/api/admin/settlement-requests", super, ""); code != 200 {
		t.Fatalf("super %d", code)
	}
	if code, ec := call(t, h, "GET", "/api/admin/model-requests", super, ""); code != 501 || ec != "not_implemented" {
		t.Fatalf("admin stub %d %s", code, ec)
	}
	// 用户会话访问管理端
	if code, _ := call(t, h, "GET", "/api/admin/settings", ck, ""); code != 401 {
		t.Fatalf("user on admin %d", code)
	}
	// 内部回调需要共享密钥
	if code, _ := call(t, h, "POST", "/internal/litellm/usage", nil, ""); code != 401 {
		t.Fatalf("callback without secret %d", code)
	}
	if code, _ := call(t, h, "GET", "/api/does-not-exist", nil, ""); code != 404 {
		t.Fatalf("unknown %d", code)
	}
}

// ST_MODULES_OFF：列出的模块不注册定时任务，其余模块与底座任务照常；不认识的名字忽略。
func TestJobsModulesOff(t *testing.T) {
	all, err := Jobs(&app.Deps{Config: &config.Config{}}, app.ProcWorker)
	if err != nil {
		t.Fatal(err)
	}
	off := map[string]bool{"procurement": true, "bankfile": true, "accounting": true}
	d := &app.Deps{Config: &config.Config{ModulesOff: []string{"procurement", "bankfile", "accounting", "nosuch"}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	got, err := Jobs(d, app.ProcWorker)
	if err != nil {
		t.Fatal(err)
	}
	has := map[string]bool{}
	for _, j := range got {
		has[j.Name] = true
	}
	skipped := 0
	for _, j := range all {
		isOff := off[strings.SplitN(j.Name, ".", 2)[0]]
		if isOff {
			skipped++
		}
		if has[j.Name] == isOff {
			t.Errorf("job %s: registered=%v, module off=%v", j.Name, has[j.Name], isOff)
		}
	}
	if skipped == 0 || !has["core.ensure_partitions"] || len(got) != len(all)-skipped {
		t.Fatalf("skipped %d, got %d of %d", skipped, len(got), len(all))
	}
}

func TestJobsAndHandlers(t *testing.T) {
	d := &app.Deps{Config: &config.Config{}}
	w, err := Jobs(d, app.ProcWorker)
	if err != nil || len(w) == 0 {
		t.Fatalf("worker jobs %d %v", len(w), err)
	}
	p, err := Jobs(d, app.ProcProbe)
	if err != nil || len(p) == 0 {
		t.Fatalf("probe jobs %d %v", len(p), err)
	}
	_, owners, err := SyncHandlers(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"deployment.upsert", "deployment.block", "deployment.unblock", "deployment.delete",
		"user.create", "user.budget", "key.create", "key.block", "key.delete"} {
		if owners[k] == "" {
			t.Errorf("sync kind %s has no owner module", k)
		}
	}
}

// /internal/metrics：只在内部端口；route 标签是路由模板，原始路径里的 ID 不进标签；api 的 Registry 不含 worker 的指标。
func TestInternalMetrics(t *testing.T) {
	d := testDeps(t)
	hs := BuildHTTP(d, true)
	if code, _ := call(t, hs.Public, "GET", "/internal/metrics", nil, ""); code != 404 {
		t.Fatalf("metrics reachable on public port: %d", code)
	}
	for _, p := range []string{"/api/market/models/secret-model-a1", "/api/market/models/secret-model-b2", "/api/no/such/path-x9"} {
		call(t, hs.Public, "GET", p, nil, "")
	}
	rec := httptest.NewRecorder()
	hs.Internal.ServeHTTP(rec, httptest.NewRequest("GET", "/internal/metrics", nil))
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("metrics %d %s", rec.Code, body)
	}
	for _, want := range []string{`st_http_requests_total{code="404",method="GET",route="/api/market/models/{code}"}`,
		`route="other"`, "st_http_request_duration_seconds_bucket", "st_gateway_active_streams", "go_goroutines"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in:\n%s", want, body)
		}
	}
	for _, leak := range []string{"secret-model", "path-x9", "st_engine_users_unbounded", "st_job_last_success_timestamp_seconds"} {
		if strings.Contains(body, leak) {
			t.Fatalf("unexpected %q in api metrics", leak)
		}
	}
	// worker / probe 的 Registry：有任务新鲜度、预算核对，没有 HTTP 与网关指标
	for _, proc := range []app.Process{app.ProcWorker, app.ProcProbe} {
		mfs, err := MetricsRegistry(proc).Gather()
		if err != nil {
			t.Fatalf("%s gather: %v", proc, err)
		}
		for _, mf := range mfs {
			if n := mf.GetName(); strings.HasPrefix(n, "st_http_") || strings.HasPrefix(n, "st_gateway_") {
				t.Fatalf("%s registry has %s", proc, n)
			}
		}
	}
}
