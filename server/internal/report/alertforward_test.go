package report

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// Alertmanager → api /internal/alerts/{route}（Bearer 口令）→ 后台配置的值班群 / 财务群机器人。

type robotSink struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string][]string // path → 消息
}

func newRobotSink(t *testing.T) *robotSink {
	s := &robotSink{hits: map[string][]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.Unmarshal(b, &m)
		s.mu.Lock()
		s.hits[r.URL.Path] = append(s.hits[r.URL.Path], m.Text.Content)
		s.mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *robotSink) got(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits[path]...)
}

func amBody(status string, n int) []byte {
	var alerts []map[string]any
	for i := 0; i < n; i++ {
		alerts = append(alerts, map[string]any{"status": status, "labels": map[string]string{"alertname": "WalletInvariantBroken", "severity": "critical"},
			"annotations": map[string]string{"summary": "钱包不变量不成立，立即停止自动入账"}, "startsAt": time.Date(2026, 11, 21, 2, 3, 0, 0, time.UTC)})
	}
	b, _ := json.Marshal(map[string]any{"status": status, "alerts": alerts})
	return b
}

func TestAlertForwardToAdminRobots(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	k, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	env := crypto.NewEnvelope(k)
	set := settings.New(pool)
	st := chancfg.New(set, pool, env, env)
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{Env: "dev"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool,
		Settings: set, Channels: st}
	const tok = "0123456789abcdef0123456789abcdef"
	t.Setenv("ST_ALERT_FORWARD_TOKEN", tok)
	mux := http.NewServeMux()
	registerAlertForward(app.NewRouter(mux, d), d)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	post := func(route, auth string, body []byte) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/alerts/"+route, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// 口令不对一律 401
	for _, a := range []string{"", "Bearer ", "Bearer wrong", tok} {
		if code := post("ops", a, amBody("firing", 1)); code != http.StatusUnauthorized {
			t.Fatalf("口令 %q 应 401: %d", a, code)
		}
	}
	auth := "Bearer " + tok
	// 后台没配机器人：200（不让 Alertmanager 无限重试），不转发
	if code := post("ops", auth, amBody("firing", 1)); code != 200 {
		t.Fatalf("没配机器人应 200: %d", code)
	}
	sink := newRobotSink(t)
	sp, _ := chancfg.SpecOf(chancfg.Robots)
	ch, err := chancfg.Normalize(sp, chancfg.Change{Enabled: true, Values: map[string]string{"alert_kind": "wecom"},
		SetSecrets: map[string]string{"alert_url": sink.srv.URL + "/ops"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(ctx, pool, sp, ch, 1); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	if code := post("ops", auth, amBody("firing", 2)); code != 200 {
		t.Fatalf("转发应 200: %d", code)
	}
	if code := post("finance", auth, amBody("resolved", 1)); code != 200 { // 没配财务群：发到值班群
		t.Fatalf("%d", code)
	}
	got := sink.got("/ops")
	if len(got) != 2 || !strings.Contains(got[0], "2 条告警中") || !strings.Contains(got[0], "WalletInvariantBroken（critical）：钱包不变量不成立") ||
		!strings.Contains(got[0], "11-21 10:03") || !strings.Contains(got[1], "已恢复") {
		t.Fatalf("值班群消息: %q", got)
	}
	// 配了财务群：finance 路由改发财务群（改了不用重启）
	ch.Values["finance_kind"] = "wecom"
	ch.SetSecrets = map[string]string{"finance_url": sink.srv.URL + "/fin"}
	if err := st.Save(ctx, pool, sp, ch, 1); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	post("finance", auth, amBody("firing", 1))
	if len(sink.got("/fin")) != 1 || len(sink.got("/ops")) != 2 {
		t.Fatalf("财务群 %v 值班群 %v", sink.got("/fin"), sink.got("/ops"))
	}
	if code := post("nope", auth, amBody("firing", 1)); code != 404 {
		t.Fatalf("未知路由: %d", code)
	}
	// 机器人接口失败：502，Alertmanager 自己重试
	sink.srv.Close()
	if code := post("ops", auth, amBody("firing", 1)); code != http.StatusBadGateway {
		t.Fatalf("机器人失败应 502: %d", code)
	}
}

func TestAlertTextTruncates(t *testing.T) {
	var p amPayload
	_ = json.Unmarshal(amBody("firing", 200), &p)
	s := AlertText(p)
	if len(s) > maxRobotBytes+200 || !strings.Contains(s, "另有告警未列出") {
		t.Fatalf("应截断到企业微信上限以内: %d", len(s))
	}
}

// 员工通知机器人的加签密钥：后台填了用后台的，否则环境变量
func TestStaffRobotSecretPrecedence(t *testing.T) {
	if got := StaffRobotSecret(context.Background(), nil, "env"); got != "env" {
		t.Fatal(got)
	}
}

// 兜底邮件按收件地址去重：同一告警命中 ops、finance 两个路由时同一地址只发一封；发送失败释放后可重发；过期后可再发。
func TestAlertMailDedupe(t *testing.T) {
	var m mailDedupe
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	if !m.claim("a@example.com|x", now, alertMailDedupeTTL) {
		t.Fatal("第一次应发送")
	}
	if m.claim("a@example.com|x", now.Add(time.Second), alertMailDedupeTTL) {
		t.Fatal("同地址同内容在去重时长内不应再发")
	}
	if !m.claim("b@example.com|x", now, alertMailDedupeTTL) {
		t.Fatal("不同地址应各发一封")
	}
	m.release("b@example.com|x")
	if !m.claim("b@example.com|x", now, alertMailDedupeTTL) {
		t.Fatal("发送失败释放后应可重发")
	}
	if !m.claim("a@example.com|x", now.Add(alertMailDedupeTTL), alertMailDedupeTTL) {
		t.Fatal("过了去重时长应可再发")
	}
}

// 两个 api 实例各有一个 alertForwarder，共用 Redis 去重：ops、finance 两份推送落在不同实例也只发一封。
func TestAlertMailDedupeAcrossInstances(t *testing.T) {
	rdb := testfx.Redis(t)
	if rdb == nil {
		t.Skip("测试 Redis 连不上（ST_TEST_REDIS_URL，默认 127.0.0.1:16379/15）")
	}
	bg := context.Background()
	d := &app.Deps{Redis: rdb}
	now := func() time.Time { return time.Now() }
	a, b := &alertForwarder{d: d, now: now}, &alertForwarder{d: d, now: now}
	key := "ops@example.com\x00告警\x00" + ids.Encode(ids.New())
	t.Cleanup(func() { _ = rdb.Del(bg, alertMailRedisKey(key)).Err() })
	if !a.claimMail(bg, key) {
		t.Fatal("第一台应发送")
	}
	if b.claimMail(bg, key) {
		t.Fatal("另一台同地址同内容不应再发")
	}
	a.releaseMail(bg, key)
	if !b.claimMail(bg, key) {
		t.Fatal("发送失败释放后另一台应可重发")
	}
	if ttl := rdb.TTL(bg, alertMailRedisKey(key)).Val(); ttl <= 0 || ttl > alertMailDedupeTTL {
		t.Fatalf("去重键应带过期时间，ttl=%v", ttl)
	}
}
