package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func sub2Server(t *testing.T) *httptest.Server {
	t.Helper()
	sub2.mu.Lock()
	sub2.reset()
	sub2.mu.Unlock()
	mux := http.NewServeMux()
	registerSub2(mux)
	mux.HandleFunc("GET /v1/models", models)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// call 发请求并返回状态码与原始响应体（数字保持原文，用 UseNumber 解析）。
func call(t *testing.T, s *httptest.Server, method, path string, hdr map[string]string, body string) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.UseNumber()
	_ = dec.Decode(&out)
	return resp.StatusCode, out, buf.String()
}

func bearer(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

func TestSub2PlatformAPIs(t *testing.T) {
	s := sub2Server(t)
	st, out, _ := call(t, s, "GET", "/api/v1/settings/public", nil, "")
	if st != 200 || out["code"] != json.Number("0") || out["data"].(map[string]any)["site_name"] != "Mock Sub2API" {
		t.Fatalf("settings/public %d %v", st, out)
	}
	if st, _, _ := call(t, s, "GET", "/api/v1/groups/available", bearer("wrong"), ""); st != 401 {
		t.Fatalf("groups without token: %d", st)
	}
	st, out, raw := call(t, s, "GET", "/api/v1/groups/available", bearer("mock-sub2-access-x"), "")
	gs, _ := out["data"].([]any)
	if st != 200 || len(gs) != 3 {
		t.Fatalf("groups %d %s", st, raw)
	}
	g1 := gs[0].(map[string]any)
	if g1["id"] != json.Number("1") || g1["platform"] != "anthropic" || g1["rate_multiplier"] != json.Number("1.3") {
		t.Fatalf("group 1 %v", g1)
	}
	if gs[1].(map[string]any)["rate_multiplier"] != json.Number("0.15") || gs[2].(map[string]any)["platform"] != "gemini" {
		t.Fatalf("groups %s", raw)
	}
	if st, _, _ := call(t, s, "POST", "/api/v1/keys", bearer("nope"), `{"name":"x","group_id":1}`); st != 401 {
		t.Fatalf("keys without token: %d", st)
	}
	if st, _, _ := call(t, s, "POST", "/api/v1/keys", bearer("mock-sub2-access"), `{"name":"x","group_id":9}`); st != 400 {
		t.Fatalf("keys unknown group: %d", st)
	}
	st, out, raw = call(t, s, "POST", "/api/v1/keys", bearer("mock-sub2-access"), `{"name":"SpeedToken-Max","group_id":2}`)
	d, _ := out["data"].(map[string]any)
	key, _ := d["key"].(string)
	if st != 200 || !strings.HasPrefix(key, "sk-mock-sub2-g2-") || d["group_id"] != json.Number("2") || d["name"] != "SpeedToken-Max" {
		t.Fatalf("create key %d %s", st, raw)
	}
	// 建出的 Key 能读 billing，倍率是分组 2 的
	st, out, _ = call(t, s, "GET", "/v1/sub2api/billing", bearer(key), "")
	if st != 200 || out["effective_rate_multiplier"] != json.Number("0.15") || out["user_rate_multiplier"] != nil {
		t.Fatalf("billing for new key %d %v", st, out)
	}
	// 分组 Key 的 /v1/models 只列本分组协议的模型
	_, out, _ = call(t, s, "GET", "/v1/models", bearer(key), "")
	if ms := out["data"].([]any); len(ms) != 1 || ms[0].(map[string]any)["id"] != "mock-gpt-4o" {
		t.Fatalf("models for group 2 key %v", out)
	}
	_, out, _ = call(t, s, "GET", "/v1/models", bearer("sk-mock-plain"), "")
	if ms := out["data"].([]any); len(ms) < 2 {
		t.Fatalf("models for plain key %v", out)
	}
}

func TestSub2BillingAndUsage(t *testing.T) {
	s := sub2Server(t)
	k1 := "sk-mock-sub2-g1-000001"
	st, out, raw := call(t, s, "GET", "/v1/sub2api/billing", map[string]string{"x-api-key": k1}, "")
	if st != 200 || out["object"] != "sub2api.key_billing" || out["schema_version"] != json.Number("1") {
		t.Fatalf("billing %d %s", st, raw)
	}
	// 分组 1：公布 1.3，个人倍率 1.2 → 生效 1.2
	for k, v := range map[string]string{"group_rate_multiplier": "1.3", "user_rate_multiplier": "1.2", "resolved_rate_multiplier": "1.2", "effective_rate_multiplier": "1.2"} {
		if out[k] != json.Number(v) {
			t.Errorf("%s = %v, want %s", k, out[k], v)
		}
	}
	if out["peak_rate_enabled"] != false || out["timezone"] != "Asia/Shanghai" || out["observed_at"] == nil {
		t.Fatalf("billing %s", raw)
	}
	if st, _, _ := call(t, s, "GET", "/v1/sub2api/billing", bearer("sk-mock-plain-key"), ""); st != 404 {
		t.Fatalf("non-group key billing: %d", st)
	}
	if st, _, _ := call(t, s, "GET", "/v1/usage", bearer("sk-mock-plain-key"), ""); st != 404 {
		t.Fatalf("non-group key usage: %d", st)
	}
	if _, out, _ := call(t, s, "GET", "/v1/sub2api/billing", bearer("sk-mock-sub2-g1-badshape-1"), ""); out["schema_version"] != json.Number("2") {
		t.Fatalf("badshape: %v", out)
	}
	st, out, raw = call(t, s, "GET", "/v1/usage", bearer(k1), "")
	today := out["usage"].(map[string]any)["today"].(map[string]any)
	if st != 200 || out["mode"] != "unrestricted" || out["balance"] != json.Number("12.5") || out["remaining"] != json.Number("12.5") ||
		today["cost"] != json.Number("1.0") || today["actual_cost"] != json.Number("1.2") || out["quota"] != nil {
		t.Fatalf("usage %d %s", st, raw)
	}

	// 运行时改倍率：分组 1 有个人倍率 → resolved 改个人倍率，公布值不变
	st, _, raw = call(t, s, "POST", "/_sub2/state", nil, `{"group_id":1,"resolved":"1.3"}`)
	if st != 200 {
		t.Fatalf("state %d %s", st, raw)
	}
	_, out, _ = call(t, s, "GET", "/v1/sub2api/billing", bearer(k1), "")
	if out["resolved_rate_multiplier"] != json.Number("1.3") || out["group_rate_multiplier"] != json.Number("1.3") || out["user_rate_multiplier"] != json.Number("1.3") {
		t.Fatalf("after resolved 1.3: %v", out)
	}
	// 峰时倍率：生效 = 1.3 × 1.5 = 1.95（十进制精确）
	call(t, s, "POST", "/_sub2/state", nil, `{"group_id":1,"peak_enabled":true,"peak":"1.5"}`)
	_, out, _ = call(t, s, "GET", "/v1/sub2api/billing", bearer(k1), "")
	if out["peak_rate_enabled"] != true || out["peak_rate_multiplier"] != json.Number("1.5") || out["effective_rate_multiplier"] != json.Number("1.95") {
		t.Fatalf("peak: %v", out)
	}
	// 分组 2 没有个人倍率 → resolved 改分组倍率（groups/available 也跟着变）
	call(t, s, "POST", "/_sub2/state", nil, `{"group_id":2,"resolved":"3.0"}`)
	_, out, _ = call(t, s, "GET", "/api/v1/groups/available", bearer("mock-sub2-access"), "")
	if out["data"].([]any)[1].(map[string]any)["rate_multiplier"] != json.Number("3.0") {
		t.Fatalf("group 2 rate after state: %v", out)
	}
	// 去掉个人倍率
	call(t, s, "POST", "/_sub2/state", nil, `{"group_id":1,"user_rate":"","peak_enabled":false}`)
	_, out, _ = call(t, s, "GET", "/v1/sub2api/billing", bearer(k1), "")
	if out["user_rate_multiplier"] != nil || out["effective_rate_multiplier"] != json.Number("1.3") {
		t.Fatalf("after clearing user rate: %v", out)
	}
	// 余额（用户级）与额度模式
	call(t, s, "POST", "/_sub2/state", nil, `{"balance":"1.0"}`)
	call(t, s, "POST", "/_sub2/state", nil, `{"group_id":2,"mode":"quota_limited","quota_limit":"10","quota_used":"9.25","today_cost":"0.5","today_actual":"0.075"}`)
	_, out, raw = call(t, s, "GET", "/v1/usage", bearer("sk-mock-sub2-g2-000003"), "")
	q, _ := out["quota"].(map[string]any)
	if out["balance"] != json.Number("1.0") || out["mode"] != "quota_limited" || q["limit"] != json.Number("10") || q["used"] != json.Number("9.25") ||
		q["remaining"] != json.Number("0.75") || out["remaining"] != json.Number("0.75") {
		t.Fatalf("quota usage %s", raw)
	}
	// 模拟 billing 出错
	call(t, s, "POST", "/_sub2/state", nil, `{"group_id":2,"billing_http":502}`)
	if st, _, _ := call(t, s, "GET", "/v1/sub2api/billing", bearer("sk-mock-sub2-g2-000003"), ""); st != 502 {
		t.Fatalf("billing_http: %d", st)
	}
	// 非法输入：数字必须是字符串、分组字段要 group_id、未知字段报错
	for _, body := range []string{`{"group_id":1,"resolved":1.3}`, `{"resolved":"1.3"}`, `{"group_id":1,"resolved":"1e3"}`, `{"group_id":7,"resolved":"1"}`,
		`{"group_id":1,"mode":"x"}`, `{"group_id":1,"bogus":"1"}`} {
		if st, _, _ := call(t, s, "POST", "/_sub2/state", nil, body); st != 400 {
			t.Errorf("state %s → %d, want 400", body, st)
		}
	}
	// 状态与调用计数可读；reset 复位
	_, out, _ = call(t, s, "GET", "/_sub2/state", nil, "")
	g1 := out["groups"].([]any)[0].(map[string]any)["group"].(map[string]any)
	if g1["billing_calls"] == json.Number("0") {
		t.Fatalf("billing calls not counted: %v", g1)
	}
	call(t, s, "POST", "/_sub2/reset", nil, "")
	_, out, _ = call(t, s, "GET", "/v1/sub2api/billing", bearer(k1), "")
	if out["effective_rate_multiplier"] != json.Number("1.2") {
		t.Fatalf("after reset: %v", out)
	}
}

func TestDecimalHelpers(t *testing.T) {
	for _, c := range [][3]string{{"1.3", "1.5", "1.95"}, {"0.15", "2", "0.3"}, {"1.2", "1", "1.2"}, {"100", "0.01", "1"}} {
		if got := decMul(c[0], c[1]); got != c[2] {
			t.Errorf("decMul(%s,%s) = %s, want %s", c[0], c[1], got, c[2])
		}
	}
	if got := decSub("10", "9.25"); got != "0.75" {
		t.Errorf("decSub = %s", got)
	}
	if got := decSub("1", "1"); got != "0" {
		t.Errorf("decSub zero = %s", got)
	}
}
