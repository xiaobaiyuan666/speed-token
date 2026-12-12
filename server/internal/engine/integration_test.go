//go:build integration

// 集成测试：连本机 LiteLLM（默认 127.0.0.1:14000）和假上游 mockupstream 实跑。
//
//	cd server && go test -tags integration -run Integration -v ./internal/engine/
//
// 读取 server/.env（ST_ENGINE_BASE_URL、ST_ENGINE_MASTER_KEY、ST_ENGINE_SPENDLOG_DSN）。
// 假上游在容器网络里的地址默认 http://mockupstream:9100，可用 ST_TEST_MOCK_UPSTREAM 覆盖。
// 测试建的模型组、用户、Key 都带随机后缀，结束时删除。
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

func chat(t *testing.T, base, key, model, callID string) (int, []byte, http.Header) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hello"}}})
	req, _ := http.NewRequest("POST", base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if callID != "" {
		req.Header.Set("x-litellm-call-id", callID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func TestIntegrationEngine(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" {
		t.Skip("ST_ENGINE_MASTER_KEY not set")
	}
	upstream := os.Getenv("ST_TEST_MOCK_UPSTREAM")
	if upstream == "" {
		upstream = "http://mockupstream:9100"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := c.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}

	run := strings.ToLower(ids.RandomToken(4))
	listingID := ids.Format(ids.Listing, ids.New())
	userID := ids.Format(ids.User, ids.New())
	modelCode := "st-it-gpt-4o-" + run
	key := KeyPrefix + "it" + ids.RandomToken(16)

	t.Cleanup(func() {
		cctx := context.Background()
		_ = c.KeyDelete(cctx, key)
		_ = c.ModelDelete(cctx, listingID)
		_ = c.UserDelete(cctx, userID)
	})

	spec := DeploymentSpec{
		ListingID: listingID, ModelCode: modelCode, Protocol: enum.ProtocolOpenAI, UpstreamModel: "mock-gpt-4o",
		BaseURL: upstream, APIKey: "sk-mock-upstream",
		Prices: money.Prices{In: 2_500_000, Out: 10_000_000, CacheRead: 1_250_000, CacheWrite: 2_500_000},
		Weight: 10, RouteTier: enum.TierNormal, RPM: 60, TPM: 200_000,
	}

	// 1. 注册 + 回读（价格写 litellm_params，model_info.id = listing ID）
	d, err := Build(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertDeployment(ctx, d); err != nil {
		t.Fatalf("create: %v", err)
	}
	info, err := c.ModelInfo(ctx, listingID)
	if err != nil {
		t.Fatal(err)
	}
	if info.LiteLLMParams["api_key"] != nil {
		t.Errorf("api_key echoed back: %v", info.LiteLLMParams["api_key"])
	}

	// 2. 改价 + 改权重：走 PATCH /model/{id}/update，再回读
	spec.Prices.Out = 12_000_000
	spec.Weight = 5
	d2, _ := Build(spec)
	if err := c.UpsertDeployment(ctx, d2); err != nil {
		t.Fatalf("update: %v", err)
	}

	// 3. 用户：max_budget 0、auto_create_key false，回读；重复调用幂等
	u, err := c.EnsureUser(ctx, userID)
	if err != nil {
		t.Fatalf("ensure user: %v", err)
	}
	if u.MaxBudget == nil || *u.MaxBudget != 0 {
		t.Fatalf("max_budget %v", u.MaxBudget)
	}
	if _, err := c.EnsureUser(ctx, userID); err != nil {
		t.Fatalf("ensure user again: %v", err)
	}

	// 4. Key：业务层生成，models 留空
	gk, err := c.KeyGenerate(ctx, key, userID, map[string]string{"st_key_id": "key_it"})
	if err != nil {
		t.Fatalf("key generate: %v", err)
	}
	if gk.Token == "" {
		t.Error("engine key hash (token) empty")
	}
	if err := c.KeyUpdate(ctx, key, map[string]any{"metadata": map[string]string{"st_key_id": "key_it2"}}); err != nil {
		t.Fatalf("key update: %v", err)
	}

	// 5. 预算 0 时调用被拒：422 budget_exceeded
	code, body, _ := chat(t, cfg.EngineBaseURL, key, modelCode, "")
	if !IsBudgetExceeded(ParseError(code, body)) {
		t.Fatalf("want 422 budget_exceeded, got %d %s", code, body)
	}

	// 6. 提高熔断额度后调用成功；x-litellm-call-id 原样生效
	if err := c.UserSetBudget(ctx, userID, 1.0); err != nil {
		t.Fatal(err)
	}
	callID := ids.NewRequestID()
	var hdr http.Header
	deadline := time.Now().Add(20 * time.Second)
	for {
		code, body, hdr = chat(t, cfg.EngineBaseURL, key, modelCode, callID)
		if code == 200 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
		callID = ids.NewRequestID()
	}
	if code != 200 {
		t.Fatalf("chat after budget: %d %s", code, body)
	}
	if hdr.Get("x-litellm-call-id") != callID || hdr.Get("x-litellm-model-id") != listingID {
		t.Errorf("headers call-id=%s model-id=%s", hdr.Get("x-litellm-call-id"), hdr.Get("x-litellm-model-id"))
	}
	var resp struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(body, &resp)

	// 7. block / unblock
	if err := c.ModelBlock(ctx, listingID); err != nil {
		t.Fatalf("block: %v", err)
	}
	if err := c.ModelUnblock(ctx, listingID); err != nil {
		t.Fatalf("unblock: %v", err)
	}

	// 8. SpendLogs 按 call id 查到，引擎成本与业务公式一致
	if cfg.EngineSpendLogDSN == "" {
		t.Log("ST_ENGINE_SPENDLOG_DSN not set, skip SpendLogs")
	} else {
		sl, err := OpenSpendLogs(ctx, cfg.EngineSpendLogDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer sl.Close()
		var rows []SpendLog
		for i := 0; i < 40 && len(rows) == 0; i++ {
			rows, err = sl.ByCallIDs(ctx, []string{callID})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) == 0 {
				time.Sleep(time.Second)
			}
		}
		if len(rows) != 1 {
			t.Fatalf("spendlog rows for %s: %d", callID, len(rows))
		}
		r := rows[0]
		if r.ModelID != listingID || r.User != userID || r.CallID != callID {
			t.Errorf("spendlog %+v", r)
		}
		want, _ := money.Cost(money.Tokens{In: r.PromptTokens, Out: r.CompletionTokens}, spec.Prices)
		got, _ := money.FromEngine(r.Spend)
		if got != want {
			t.Errorf("engine cost %d micros, business formula %d (tokens %d/%d)", got, want, r.PromptTokens, r.CompletionTokens)
		}
		if _, err := sl.pool.Exec(ctx, `UPDATE "LiteLLM_SpendLogs" SET spend = spend WHERE false`); err == nil {
			t.Error("spendlog connection is not read-only")
		}
		wm, err := sl.Watermark(ctx)
		if err != nil || wm.IsZero() {
			t.Errorf("watermark %v %v", wm, err)
		}
	}

	// 9. 删除：Key、deployment；删除后回读不存在；重复删除幂等
	if err := c.KeyDelete(ctx, key); err != nil {
		t.Fatalf("key delete: %v", err)
	}
	if err := c.ModelDelete(ctx, listingID); err != nil {
		t.Fatalf("model delete: %v", err)
	}
	if _, err := c.ModelInfo(ctx, listingID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := c.ModelDelete(ctx, listingID); err != nil {
		t.Fatalf("delete twice: %v", err)
	}
}
