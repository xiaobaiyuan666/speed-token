package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

func TestBuildDeployment(t *testing.T) {
	d, err := Build(DeploymentSpec{
		ListingID: "lst_0000000000001", ModelCode: "gpt-4o", Protocol: enum.ProtocolOpenAI,
		UpstreamModel: "gpt-4o-2024-08-06", BaseURL: "https://relay.example.com/",
		Prices: money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 500_000, CacheWrite: 2_000_000},
		Weight: 10, RouteTier: enum.TierNormal, RPM: 60, TPM: 200000,
	})
	if err != nil {
		t.Fatal(err)
	}
	lp := d.LiteLLMParams
	if lp.Model != "openai/gpt-4o-2024-08-06" || lp.APIBase != "https://relay.example.com/v1" {
		t.Fatalf("prefix/base: %+v", lp)
	}
	if lp.InputCostPerToken != 0.000002 || lp.OutputCostPerToken != 0.000008 || lp.CacheReadInputTokenCost != 5e-7 {
		t.Fatalf("prices: %+v", lp)
	}
	if lp.Order != 1 || lp.Weight != 10 || lp.Timeout != 600 || lp.StreamTimeout != 60 {
		t.Fatalf("order/weight/timeouts: %+v", lp)
	}
	if d.ModelInfo.ID != "lst_0000000000001" || d.ModelName != "gpt-4o" {
		t.Fatal("ids")
	}
	// 价格字段即使为 0 也必须出现在 JSON 里（缺失时引擎可能按内置价计费）
	b, _ := json.Marshal(d)
	var m map[string]map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"input_cost_per_token", "output_cost_per_token", "cache_read_input_token_cost", "cache_creation_input_token_cost", "weight", "order"} {
		if _, ok := m["litellm_params"][k]; !ok {
			t.Errorf("litellm_params.%s missing", k)
		}
	}
	if _, ok := m["model_info"]["input_cost_per_token"]; ok {
		t.Error("price must not be in model_info")
	}

	v, err := Build(DeploymentSpec{ListingID: "lst_x", ModelCode: "claude-sonnet-4", Protocol: enum.ProtocolAnthropic,
		UpstreamModel: "claude-sonnet-4-20250514", BaseURL: "https://api.anthropic.com", Weight: 1, RouteTier: enum.TierFallback, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if v.ModelName != "__verify__/lst_x" || v.ModelInfo.ID != "v_lst_x" || v.LiteLLMParams.Model != "anthropic/claude-sonnet-4-20250514" ||
		v.LiteLLMParams.APIBase != "https://api.anthropic.com" || v.LiteLLMParams.Order != 2 {
		t.Fatalf("verify deployment: %+v", v)
	}
	if a, _ := Build(DeploymentSpec{ListingID: "lst_y", ModelCode: "claude-sonnet-4", Protocol: enum.ProtocolAnthropic,
		UpstreamModel: "u", BaseURL: "https://relay.example.com/v1/", Weight: 1, RouteTier: 1}); a.LiteLLMParams.APIBase != "https://relay.example.com" {
		t.Fatalf("anthropic api_base not stripped of /v1: %q", a.LiteLLMParams.APIBase)
	}
	if _, err := Build(DeploymentSpec{ListingID: "x", ModelCode: "m", UpstreamModel: "u", BaseURL: "b", Protocol: 1, Weight: 0, RouteTier: 1}); err == nil {
		t.Fatal("weight 0 accepted")
	}
}

func TestVerifyDeploymentMismatch(t *testing.T) {
	d, _ := Build(DeploymentSpec{ListingID: "lst_a", ModelCode: "m", Protocol: enum.ProtocolOpenAI, UpstreamModel: "u",
		BaseURL: "https://h", Prices: money.Prices{In: 2_500_000, Out: 10_000_000}, Weight: 3, RouteTier: 1})
	got := &DeploymentInfo{ModelName: "m", ModelInfo: map[string]any{"id": "lst_a"}, LiteLLMParams: map[string]any{
		"input_cost_per_token": 2.5e-6, "output_cost_per_token": 1e-5, "cache_read_input_token_cost": 0.0,
		"cache_creation_input_token_cost": 0.0, "weight": 3.0, "order": 1.0, "api_base": "https://h/v1",
	}}
	if err := VerifyDeployment(d, got); err != nil {
		t.Fatalf("should match: %v", err)
	}
	got.LiteLLMParams["output_cost_per_token"] = 0.0
	delete(got.LiteLLMParams, "order")
	err := VerifyDeployment(d, got)
	var me *MismatchError
	if !errors.As(err, &me) || len(me.Fields) != 2 {
		t.Fatalf("want 2 mismatches, got %v", err)
	}
}

// 资产配了卖家出站代理：api_base 改走 egress 反代，路径保留上游 base 的路径；回读 api_base 不一致不放行。
func TestBuildEgressReverse(t *testing.T) {
	spec := DeploymentSpec{ListingID: "lst_p", ModelCode: "gpt-4o", Protocol: enum.ProtocolOpenAI, UpstreamModel: "gpt-4o",
		BaseURL: "https://relay.example.com:8443/api", Weight: 1, RouteTier: enum.TierNormal, EgressBase: "http://egress:4751/x/ast_abc/f"}
	d, err := Build(spec)
	if err != nil {
		t.Fatal(err)
	}
	if d.LiteLLMParams.APIBase != "http://egress:4751/x/ast_abc/f/api/v1" {
		t.Fatalf("openai via egress: %q", d.LiteLLMParams.APIBase)
	}
	// 验真 deployment 走待生效槽位
	spec.Verify, spec.EgressBase = true, "http://egress:4751/x/ast_abc/p/"
	if v, _ := Build(spec); v.LiteLLMParams.APIBase != "http://egress:4751/x/ast_abc/p/api/v1" || v.ModelInfo.ID != "v_lst_p" {
		t.Fatalf("verify via egress: %+v", v)
	}
	// anthropic：去掉 /v1 后路径为空，api_base 就是反代前缀（LiteLLM 自己补 /v1/messages）
	a, err := Build(DeploymentSpec{ListingID: "lst_q", ModelCode: "claude-sonnet-4", Protocol: enum.ProtocolAnthropic, UpstreamModel: "u",
		BaseURL: "https://api.anthropic.com/v1", Weight: 1, RouteTier: 1, EgressBase: "http://egress:4751/x/ast_abc/f"})
	if err != nil || a.LiteLLMParams.APIBase != "http://egress:4751/x/ast_abc/f" {
		t.Fatalf("anthropic via egress: %q %v", a.LiteLLMParams.APIBase, err)
	}
	// 反代地址不合规（不是 /x/ 前缀、不是 http(s)）拒绝，不会把上游地址写错
	for _, bad := range []string{"egress:4751/x/a/f", "ftp://egress/x/a/f", "http://egress:4751/"} {
		spec.EgressBase = bad
		if _, err := Build(spec); err == nil {
			t.Fatalf("bad egress base %q accepted", bad)
		}
	}
	// 回读校验 api_base：引擎里还是直连地址（换代理没写进去）→ 不一致
	got := &DeploymentInfo{ModelName: "gpt-4o", ModelInfo: map[string]any{"id": "lst_p"}, LiteLLMParams: map[string]any{
		"input_cost_per_token": 0.0, "output_cost_per_token": 0.0, "cache_read_input_token_cost": 0.0,
		"cache_creation_input_token_cost": 0.0, "weight": 1.0, "order": 1.0, "api_base": "https://relay.example.com:8443/api/v1",
	}}
	var me *MismatchError
	if err := VerifyDeployment(d, got); !errors.As(err, &me) || len(me.Fields) != 1 || !strings.Contains(me.Fields[0], "api_base") {
		t.Fatalf("api_base mismatch not caught: %v", err)
	}
	got.LiteLLMParams["api_base"] = "http://egress:4751/x/ast_abc/f/api/v1/"
	if err := VerifyDeployment(d, got); err != nil {
		t.Fatalf("trailing slash must match: %v", err)
	}
	delete(got.LiteLLMParams, "api_base")
	if err := VerifyDeployment(d, got); err == nil {
		t.Fatal("missing api_base must not pass")
	}
}

func TestParseErrorAndBudget(t *testing.T) {
	body := []byte(`{"error":{"message":"ExceededBudget: User=u over budget. Spend=0.0, Budget=0.0","type":"budget_exceeded","param":null,"code":"422"}}`)
	e := ParseError(422, body)
	if !IsBudgetExceeded(e) || e.Code != "422" {
		t.Fatalf("%+v", e)
	}
	if IsBudgetExceeded(ParseError(429, body)) {
		t.Fatal("429 is not budget")
	}
	d := ParseError(400, []byte(`{"detail":{"error":"User not found"}}`))
	if d.Message != "User not found" {
		t.Fatalf("%+v", d)
	}
	if ParseError(502, []byte("<html>bad gateway</html>")).Message == "" {
		t.Fatal("raw body")
	}
}

// 用假引擎核对请求外形：/user/new 带 max_budget 0 与 auto_create_key false；/key/generate 不带 models、max_budget。
func TestRequestShapes(t *testing.T) {
	var seen = map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mk" {
			w.WriteHeader(401)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		seen[r.URL.Path] = m
		switch r.URL.Path {
		case "/user/info":
			if seen["/user/new"] == nil {
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"detail":{"error":"User not found"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"user_id":"usr_1","user_info":{"user_id":"usr_1","max_budget":0.0,"spend":0.0,"budget_duration":null}}`))
		case "/user/new":
			_, _ = w.Write([]byte(`{"user_id":"usr_1","key":""}`))
		case "/key/generate":
			_, _ = w.Write([]byte(`{"key":"sk-st-abc","token":"hashed"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "mk")
	ctx := context.Background()
	if _, err := c.EnsureUser(ctx, "usr_1"); err != nil {
		t.Fatal(err)
	}
	un := seen["/user/new"]
	if un["max_budget"] != 0.0 || un["auto_create_key"] != false || un["budget_duration"] != nil {
		t.Fatalf("/user/new body %v", un)
	}
	k, err := c.KeyGenerate(ctx, "sk-st-abc", "usr_1", map[string]string{"st_key_id": "key_1"})
	if err != nil || k.Token != "hashed" {
		t.Fatal(k, err)
	}
	kg := seen["/key/generate"]
	for _, f := range []string{"models", "max_budget", "team_id", "budget_duration"} {
		if _, ok := kg[f]; ok {
			t.Errorf("/key/generate must not send %s", f)
		}
	}
	if _, err := c.KeyGenerate(ctx, "sk-other", "usr_1", nil); err == nil {
		t.Fatal("non sk-st- key accepted")
	}
	if err := c.KeyUpdate(ctx, "sk-st-abc", map[string]any{"models": []string{"x"}}); err == nil {
		t.Fatal("models update must be rejected")
	}
	if err := c.UserSetBudget(ctx, "usr_1", 1.5); err != nil {
		t.Fatal(err)
	}
	if seen["/user/update"]["max_budget"] != 1.5 || seen["/user/update"]["spend"] != nil {
		t.Fatalf("/user/update %v", seen["/user/update"])
	}
	if err := New(srv.URL, "").ModelBlock(ctx, "x"); !errors.Is(err, ErrNoMasterKey) {
		t.Fatal("no master key should fail")
	}
}
