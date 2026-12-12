//go:build integration

package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 引擎侧用户 Key 全链路：ProvisionBuyer 建 user + 引擎 Key，api 侧 UserKeys 解密取 Key，
// 用它调 LiteLLM（非流式、流式），ReadResponseUsage / StreamUsage 读 usage；预算 0 时 TranslateError → 402。
func TestIntegrationBuyerEngineKey(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := c.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	pool := dbtest.New(t)

	kms, _ := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	worker, api := crypto.NewEnvelope(kms), crypto.NewScoped(kms, crypto.PurposeEngineUserKey)

	uid := ids.New()
	ext := ids.Format(ids.User, uid)
	listingID := ids.Format(ids.Listing, ids.New())
	modelCode := "st-it-uk-" + strings.ToLower(ids.RandomToken(4))
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, uid, "139"+ids.RandomToken(4)); err != nil {
		t.Fatal(err)
	}
	keys := NewUserKeys(pool, api, time.Minute)
	t.Cleanup(func() {
		cctx := context.Background()
		if k, err := keys.Get(cctx, uid); err == nil {
			_ = c.KeyDelete(cctx, k)
		}
		_ = c.ModelDelete(cctx, listingID)
		_ = c.UserDelete(cctx, ext)
	})

	d, _ := Build(DeploymentSpec{ListingID: listingID, ModelCode: modelCode, Protocol: enum.ProtocolOpenAI, UpstreamModel: "mock-gpt-4o",
		BaseURL: upstream, APIKey: "sk-mock-upstream", Prices: money.Prices{In: 2_500_000, Out: 10_000_000, CacheRead: 1_250_000, CacheWrite: 2_500_000},
		Weight: 10, RouteTier: enum.TierNormal, RPM: 60, TPM: 200_000})
	if err := c.UpsertDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}

	if err := ProvisionBuyer(ctx, c, pool, worker, uid); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if err := ProvisionBuyer(ctx, c, pool, worker, uid); err != nil {
		t.Fatalf("provision replay: %v", err)
	}
	key, err := keys.Get(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}

	post := func(stream bool) (*http.Response, string) {
		body, _ := json.Marshal(map[string]any{"model": modelCode, "stream": stream,
			"stream_options": map[string]any{"include_usage": true}, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
		req, _ := http.NewRequestWithContext(ctx, "POST", cfg.EngineBaseURL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		callID := ids.NewRequestID()
		req.Header.Set(c.CallIDHeader(), callID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp, callID
	}

	// 预算 0：422 budget_exceeded → 402 insufficient_balance，文案不含引擎原文
	resp, _ := post(false)
	g := c.TranslateError(resp)
	resp.Body.Close()
	if !g.BudgetExceeded || g.Code != httpx.CodeInsufficientBalance || strings.Contains(g.Message, ext) {
		t.Fatalf("budget: %+v", g)
	}

	if err := c.UserSetBudget(ctx, ext, 1.0); err != nil {
		t.Fatal(err)
	}
	var ok bool
	for i := 0; i < 20 && !ok; i++ {
		resp, callID := post(false)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			time.Sleep(time.Second)
			continue
		}
		ev, got := c.ReadResponseUsage(resp.Header, enum.CallChat, b, nil)
		if !got || ev.CallID != callID || ev.ListingID != listingID || ev.Usage.OutputTokens == 0 || ev.Usage.InputTokens == 0 {
			t.Fatalf("non-stream usage: %+v", ev)
		}
		ok = true
	}
	if !ok {
		t.Fatal("chat never succeeded after budget raise")
	}

	// 流式：最后的 usage 分片
	resp, _ = post(true)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream: %d %s", resp.StatusCode, b)
	}
	su := NewStreamUsage(enum.CallChat)
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") {
			su.Feed(SSEEvent{Data: []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))})
		}
	}
	resp.Body.Close()
	ev, got := c.ReadResponseUsage(resp.Header, enum.CallChat, nil, su)
	if !got || !ev.Stream || ev.Usage.OutputTokens == 0 {
		t.Fatalf("stream usage: %+v", ev)
	}
}
