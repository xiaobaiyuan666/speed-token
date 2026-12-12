package project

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
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	_ "speedtoken/server/internal/webhook" // 设置 notify.EventHook：预警同时入队买家 Webhook
)

// 项目的增改查、归档规则、Key 移动、预算现状与预算预警。

// ---- 纯函数 ----

func TestThresholdsAndBudget(t *testing.T) {
	if th, err := NormalizeThresholds(nil); err != nil || fmt.Sprint(th) != "[800000 1000000]" {
		t.Fatalf("default %v %v", th, err)
	}
	if th, err := NormalizeThresholds([]int32{1_000_000, 500_000, 500_000}); err != nil || fmt.Sprint(th) != "[500000 1000000]" {
		t.Fatalf("sort dedupe %v %v", th, err)
	}
	for _, bad := range [][]int32{{0}, {1_000_001}, {123}, {10_000, 20_000, 30_000, 40_000, 50_000, 60_000}} {
		if _, err := NormalizeThresholds(bad); err == nil {
			t.Fatalf("%v should fail", bad)
		}
	}
	one := int64(1)
	if validBudget(keyquota.PeriodNone, nil) != nil || validBudget(keyquota.PeriodNone, &one) == nil ||
		validBudget(keyquota.PeriodDay, nil) == nil || validBudget(keyquota.PeriodDay, &one) != nil {
		t.Fatal("budget validation")
	}
	if Crossed(799_999, 1_000_000, DefaultAlertThresholds) != 0 || Crossed(800_000, 1_000_000, DefaultAlertThresholds) != 800_000 ||
		Crossed(2_000_000, 1_000_000, DefaultAlertThresholds) != fullPPM {
		t.Fatal("crossed")
	}
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, clock.Shanghai)
	lim := int64(10_000_000)
	b := budgetOf(&Project{Period: keyquota.PeriodMonth, Limit: &lim, Thresholds: DefaultAlertThresholds}, 2_500_000, now)
	if b.Period != "month" || *b.UsedPPM != 250_000 || *b.RemainingMicros != 7_500_000 ||
		!b.ResetAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, clock.Shanghai)) {
		t.Fatalf("budgetOf %+v", b)
	}
	if !usage7dStart(now).Equal(time.Date(2026, 11, 12, 0, 0, 0, 0, clock.Shanghai)) {
		t.Fatal("7 days")
	}
}

// ---- 数据库 ----

type tfx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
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
	d := &app.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool, Redis: rdb, Settings: settings.New(pool),
		Sessions: auth.NewManager(rdb, ur, sr, false)}
	mux := http.NewServeMux()
	Register(mux, d)
	f := &tfx{t: t, ctx: context.Background(), pool: pool, h: httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)}
	f.uid = f.user()
	rec := httptest.NewRecorder()
	s, err := d.Sessions.Create(f.ctx, rec, d.Sessions.User, f.uid, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Sessions.DestroyAll(context.Background(), d.Sessions.User, f.uid) })
	f.ck, f.csrf = rec.Result().Cookies(), s.CSRF
	return f
}

func (f *tfx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%v: %s", err, sql)
	}
}

func (f *tfx) user() int64 {
	id := ids.New()
	phone++
	f.exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, id, fmt.Sprintf("137%08d", phone))
	return id
}

func (f *tfx) key(uid int64, status int16) int64 {
	id := ids.New()
	f.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail, status) VALUES ($1, $2, 'k', $3, 'sk-st-', 'abcd', $4)`,
		id, uid, []byte(ids.RandomToken(16)), status)
	return id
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

func (f *tfx) usage(uid, kid int64, pid any, cost int64, at time.Time) {
	f.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, api_key_id, model_code, usage_source, call_type,
			billing_state, request_time, ended_at, source, buyer_cost, paid_by_cash_refundable, in_tokens, out_tokens, status_code, is_stream, project_id)
		VALUES ($1, $2, $3, $4, 'm', 1, 1, 1, $5, $5, 1, $6::bigint, $6::bigint, 1, 1, 200, false, $7)`,
		ids.New(), "req_"+ids.RandomToken(6), uid, kid, at, cost, pid)
	// 与入账事务一致：记到项目的有费用记录给 billed_seq 加一（预算预警的变化信号）
	if pid != nil && cost > 0 {
		f.exec(`INSERT INTO project_billed_seq (project_id, billed_seq) VALUES ($1, 1)
			ON CONFLICT (project_id) DO UPDATE SET billed_seq = project_billed_seq.billed_seq + 1`, pid)
	}
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}

func TestProjectCRUDAndKeys(t *testing.T) {
	f := newTfx(t)
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out,
		ref_price_cache_read, ref_price_cache_write, count_method) VALUES ('pm1', 'pm1', 'v', 1, 1, 1, 1, 1, 1) ON CONFLICT DO NOTHING`)

	// 校验
	for _, bad := range []map[string]any{{}, {"name": " "}, {"name": "x", "budget_period": "day"}, {"name": "x", "budget_period": "year", "budget_limit_micros": 1},
		{"name": "x", "budget_limit_micros": 5}, {"name": "x", "model_scope": []string{"nope"}}, {"name": "x", "foo": 1}} {
		if code, body := f.call("POST", "/api/console/buy/projects", bad); code != 400 {
			t.Fatalf("%v should be 400: %d %s", bad, code, body)
		}
	}
	code, body := f.call("POST", "/api/console/buy/projects", map[string]any{"name": "研发", "note": "后端组", "budget_period": "month",
		"budget_limit_micros": 10_000_000, "official_only": true, "model_scope": []string{"pm1"}})
	if code != 201 {
		t.Fatalf("create %d %s", code, body)
	}
	p := decode(t, body)
	pidStr := p["id"].(string)
	pid, _ := ids.Parse(ids.Project, pidStr)
	if !strings.HasPrefix(pidStr, "prj_") || p["official_only"] != true || p["budget"].(map[string]any)["period"] != "month" {
		t.Fatalf("create body %s", body)
	}
	if code, _ := f.call("POST", "/api/console/buy/projects", map[string]any{"name": "研发"}); code != 409 {
		t.Fatalf("dup name %d", code)
	}

	// Key 移进项目；别人的项目 / Key 不行
	k1, k2 := f.key(f.uid, enum.KeyEnabled), f.key(f.uid, enum.KeyDisabled)
	other := f.user()
	ok := f.key(other, enum.KeyEnabled)
	if code, body := f.call("POST", "/api/console/buy/projects/"+pidStr+"/keys", map[string]any{"key_ids": []string{ids.Format(ids.APIKey, k1), ids.Format(ids.APIKey, k2)}}); code != 200 || !strings.Contains(body, `"moved":2`) {
		t.Fatalf("add keys %d %s", code, body)
	}
	if code, _ := f.call("PUT", "/api/console/buy/keys/"+ids.Format(ids.APIKey, ok)+"/project", map[string]any{"project_id": pidStr}); code != 404 {
		t.Fatalf("other's key %d", code)
	}
	var auditN int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'api_key.move_project' AND object_id = $1`, ids.Format(ids.APIKey, k1)).Scan(&auditN)
	if auditN != 1 {
		t.Fatalf("move audit %d", auditN)
	}

	// 预算现状：本月记在项目名下的已计费费用（项目外的、上个月的不算）
	now := time.Now()
	ms, _ := keyquota.PeriodBounds(keyquota.PeriodMonth, now)
	f.usage(f.uid, k1, pid, 2_500_000, now.Add(-time.Second))
	f.usage(f.uid, k1, nil, 9_000_000, now.Add(-time.Second))
	f.usage(f.uid, k1, pid, 9_000_000, ms.Add(-time.Hour))
	code, body = f.call("GET", "/api/console/buy/projects/"+pidStr, nil)
	d := decode(t, body)
	b := d["budget"].(map[string]any)
	if code != 200 || b["used_micros"].(float64) != 2_500_000 || b["used_ppm"].(float64) != 250_000 || d["key_count"].(float64) != 2 ||
		d["enabled_key_count"].(float64) != 1 || len(d["keys"].([]any)) != 2 {
		t.Fatalf("detail %d %s", code, body)
	}
	code, body = f.call("GET", "/api/console/buy/projects", nil)
	l := decode(t, body)
	if code != 200 || len(l["items"].([]any)) != 1 || l["unassigned"].(map[string]any)["key_count"].(float64) != 0 {
		t.Fatalf("list %d %s", code, body)
	}

	// PATCH：改预算周期为不设时预算金额一并清掉
	code, body = f.call("PATCH", "/api/console/buy/projects/"+pidStr, map[string]any{"budget_period": "none", "self_only": true})
	if code != 200 || !strings.Contains(body, `"self_only":true`) || !strings.Contains(body, `"limit_micros":null`) {
		t.Fatalf("patch %d %s", code, body)
	}

	// 归档：还有启用中的 Key → 409；移出后可以归档；归档后不能放 Key 进来、不能修改
	if code, body := f.call("POST", "/api/console/buy/projects/"+pidStr+"/archive", nil); code != 409 || !strings.Contains(body, "1 把启用中") {
		t.Fatalf("archive with enabled key %d %s", code, body)
	}
	if code, body := f.call("PUT", "/api/console/buy/keys/"+ids.Format(ids.APIKey, k1)+"/project", map[string]any{"project_id": nil}); code != 200 || !strings.Contains(body, `"project_id":null`) {
		t.Fatalf("move out %d %s", code, body)
	}
	if code, body := f.call("POST", "/api/console/buy/projects/"+pidStr+"/archive", nil); code != 200 || !strings.Contains(body, `"archived":true`) {
		t.Fatalf("archive %d %s", code, body)
	}
	if code, _ := f.call("PUT", "/api/console/buy/keys/"+ids.Format(ids.APIKey, k1)+"/project", map[string]any{"project_id": pidStr}); code != 409 {
		t.Fatalf("move into archived %d", code)
	}
	if code, _ := f.call("PATCH", "/api/console/buy/projects/"+pidStr, map[string]any{"note": "x"}); code != 409 {
		t.Fatalf("patch archived %d", code)
	}
	// 归档后可以再建同名项目；取消归档遇到同名 → 409
	if code, _ := f.call("POST", "/api/console/buy/projects", map[string]any{"name": "研发"}); code != 201 {
		t.Fatalf("same name after archive %d", code)
	}
	if code, _ := f.call("POST", "/api/console/buy/projects/"+pidStr+"/unarchive", nil); code != 409 {
		t.Fatalf("unarchive dup %d", code)
	}
	code, body = f.call("GET", "/api/console/buy/projects?include_archived=true", nil)
	if code != 200 || len(decode(t, body)["items"].([]any)) != 2 {
		t.Fatalf("include archived %d %s", code, body)
	}
}

func TestProjectBudgetAlerts(t *testing.T) {
	f := newTfx(t)
	uid := f.uid
	pid := ids.New()
	f.exec(`INSERT INTO projects (id, user_id, name, budget_period, budget_limit_micros) VALUES ($1, $2, '预警项目', $3, 10000000)`, pid, uid, keyquota.PeriodDay)
	kid := f.key(uid, enum.KeyEnabled)
	f.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kid, pid)
	f.exec(`INSERT INTO buyer_webhooks (id, user_id, url, events, secret_salt, secret_tail)
		VALUES ($1, $2, 'https://hooks.example.com/p', '{project.budget_threshold}', $3, 'abcd')`, ids.New(), uid, make([]byte, 32))
	count := func(k notify.Kind) int {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, uid, k).Scan(&n)
		return n
	}
	hooks := func() int {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM webhook_deliveries WHERE user_id = $1 AND event = 'project.budget_threshold'`, uid).Scan(&n)
		return n
	}
	now := time.Now()
	// 70%：不发
	f.usage(uid, kid, pid, 7_000_000, now.Add(-time.Second))
	f.exec(`UPDATE api_keys SET quota_used = quota_used + 7000000 WHERE id = $1`, kid)
	if n, err := ScanBudgetAlerts(f.ctx, f.pool, now); err != nil || n != 0 {
		t.Fatalf("70%%: %d %v", n, err)
	}
	// 没有新用量：不重算
	if n, _ := ScanBudgetAlerts(f.ctx, f.pool, now); n != 0 {
		t.Fatal("no change")
	}
	// 85% → 80% 预警一条（站内信 + Webhook）
	f.usage(uid, kid, pid, 1_500_000, now.Add(-time.Second))
	f.exec(`UPDATE api_keys SET quota_used = quota_used + 1500000 WHERE id = $1`, kid)
	if n, err := ScanBudgetAlerts(f.ctx, f.pool, now); err != nil || n != 1 || count(notify.KindProjectBudgetLow) != 1 || hooks() != 1 {
		t.Fatalf("80%%: %d %v low=%d hooks=%d", n, err, count(notify.KindProjectBudgetLow), hooks())
	}
	// 再有用量但没越过新阈值：去重，不重复发
	f.usage(uid, kid, pid, 100_000, now.Add(-time.Second))
	f.exec(`UPDATE api_keys SET quota_used = quota_used + 100000 WHERE id = $1`, kid)
	if n, _ := ScanBudgetAlerts(f.ctx, f.pool, now); n != 0 {
		t.Fatal("dedupe 80%")
	}
	// 用满 → 用尽一条；payload 带 exhausted
	f.usage(uid, kid, pid, 2_000_000, now.Add(-time.Second))
	f.exec(`UPDATE api_keys SET quota_used = quota_used + 2000000 WHERE id = $1`, kid)
	if n, err := ScanBudgetAlerts(f.ctx, f.pool, now); err != nil || n != 1 || count(notify.KindProjectBudgetOut) != 1 || hooks() != 2 {
		t.Fatalf("100%%: %d %v", n, err)
	}
	var payload string
	_ = f.pool.QueryRow(f.ctx, `SELECT payload::text FROM webhook_deliveries WHERE user_id = $1 AND event = 'project.budget_threshold' ORDER BY created_at DESC LIMIT 1`, uid).Scan(&payload)
	if !strings.Contains(payload, `"exhausted": true`) && !strings.Contains(payload, `"exhausted":true`) {
		t.Fatalf("payload %s", payload)
	}
	if !strings.Contains(payload, ids.Format(ids.Project, pid)) {
		t.Fatalf("payload project id %s", payload)
	}
}

// Key 移出项目后才入账的用量（project_id 仍是原项目）也要触发原项目的预算预警重扫。
func TestProjectBudgetAlertAfterKeyLeft(t *testing.T) {
	f := newTfx(t)
	uid := f.uid
	pid := ids.New()
	f.exec(`INSERT INTO projects (id, user_id, name, budget_period, budget_limit_micros) VALUES ($1, $2, '迟到项目', $3, 10000000)`, pid, uid, keyquota.PeriodDay)
	kid := f.key(uid, enum.KeyEnabled)
	f.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kid, pid)
	now := time.Now()
	f.usage(uid, kid, pid, 5_000_000, now.Add(-time.Second))
	if n, err := ScanBudgetAlerts(f.ctx, f.pool, now); err != nil || n != 0 {
		t.Fatalf("50%%: %d %v", n, err)
	}
	// Key 移出项目，之后才入账的记录仍记在原项目
	f.exec(`UPDATE api_keys SET project_id = NULL WHERE id = $1`, kid)
	f.usage(uid, kid, pid, 4_000_000, now.Add(-time.Second))
	f.exec(`UPDATE api_keys SET quota_used = quota_used + 4000000 WHERE id = $1`, kid)
	var low int
	n, err := ScanBudgetAlerts(f.ctx, f.pool, now)
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, uid, notify.KindProjectBudgetLow).Scan(&low)
	if err != nil || n != 1 || low != 1 {
		t.Fatalf("late usage after key left: sent %d %v low=%d", n, err, low)
	}
}

// 放 Key 进项目与归档并发时，先锁后查归档；归档先提交则放入返回 409，项目里不会出现启用中的 Key。
func TestMoveKeyRacesArchive(t *testing.T) {
	f := newTfx(t)
	pid := ids.New()
	f.exec(`INSERT INTO projects (id, user_id, name) VALUES ($1, $2, '并发')`, pid, f.uid)
	kid := f.key(f.uid, enum.KeyEnabled)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, `UPDATE projects SET archived_at = now(), version = version + 1 WHERE id = $1`, pid); err != nil {
		t.Fatal(err)
	}
	type res struct {
		code int
		body string
	}
	done := make(chan res, 1)
	go func() {
		code, body := f.call("PUT", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/project", map[string]any{"project_id": ids.Format(ids.Project, pid)})
		done <- res{code, body}
	}()
	select {
	case r := <-done:
		t.Fatalf("move must wait for archive lock: %d %s", r.code, r.body)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.code != 409 {
		t.Fatalf("move into concurrently archived project %d %s", r.code, r.body)
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM api_keys WHERE project_id = $1`, pid).Scan(&n)
	if n != 0 {
		t.Fatalf("key moved into archived project: %d", n)
	}
}
