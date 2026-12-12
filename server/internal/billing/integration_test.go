//go:build integration

// 集成测试：本机 LiteLLM 1.108.5（127.0.0.1:14000）+ 假上游 mockupstream + LiteLLM 库 SpendLogs（15433）实跑。
//
//	cd server && go test -tags integration -run Integration -v ./internal/billing/
//
// 覆盖：网关读到的 usage 入账、SpendLogs 增量对账比对（不应有差异）与补录（网关记录丢失的请求）、
// user.budget 同步写引擎 max_budget 并回读、引擎按 max_budget 熔断（422 budget_exceeded）。
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/wallet"
)

func itChat(t *testing.T, base, key, model, callID string) (int, []byte, http.Header) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hello billing"}}})
	req, _ := http.NewRequest("POST", base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(engine.HeaderCallID, callID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func TestIntegrationBillingWithEngine(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" || cfg.EngineSpendLogDSN == "" {
		t.Skip("ST_ENGINE_MASTER_KEY / ST_ENGINE_SPENDLOG_DSN not set")
	}
	upstream := os.Getenv("ST_TEST_MOCK_UPSTREAM")
	if upstream == "" {
		upstream = "http://mockupstream:9100"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := c.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	spend, err := engine.OpenSpendLogs(ctx, cfg.EngineSpendLogDSN)
	if err != nil {
		t.Skipf("spendlogs not reachable: %v", err)
	}
	defer spend.Close()

	f := newFixture(t)
	run := strings.ToLower(ids.RandomToken(4))
	listingID := ids.Format(ids.Listing, f.listing)
	userID := ids.Format(ids.User, f.buyer)
	modelGroup := "st-it-bill-" + run
	key := engine.KeyPrefix + "itb" + ids.RandomToken(16)
	t.Cleanup(func() {
		cctx := context.Background()
		_ = c.KeyDelete(cctx, key)
		_ = c.ModelDelete(cctx, listingID)
		_ = c.UserDelete(cctx, userID)
	})
	d, err := engine.Build(engine.DeploymentSpec{ListingID: listingID, ModelCode: modelGroup, Protocol: enum.ProtocolOpenAI,
		UpstreamModel: "mock-gpt-4o", BaseURL: upstream, APIKey: "sk-mock-upstream",
		Prices: money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 500_000, CacheWrite: 2_000_000},
		Weight: 1, RouteTier: enum.TierNormal, RPM: 600, TPM: 2_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnsureUser(ctx, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.KeyGenerate(ctx, key, userID, nil); err != nil {
		t.Fatal(err)
	}

	// 1. 熔断：新用户 max_budget = 0，引擎拒绝
	if st, _, _ := itChat(t, cfg.EngineBaseURL, key, modelGroup, ids.NewRequestID()); st != 422 {
		t.Fatalf("budget 0 should be rejected, got %d", st)
	}

	// 2. 充值 10 元 → user.budget 同步写 max_budget = C + D 并回读
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	h := wallet.BudgetHandler(f.pool, c, nil)
	if err := h(ctx, outbox.Task{Kind: outbox.KindUserBudget, ObjectID: userID, ObjectVersion: 2}); err != nil {
		t.Fatalf("budget sync: %v", err)
	}
	info, err := c.UserInfo(ctx, userID)
	if err != nil || info.MaxBudget == nil || *info.MaxBudget != 10 {
		t.Fatalf("engine max_budget %v %v", info, err)
	}
	time.Sleep(2 * time.Second) // 引擎鉴权缓存

	// 3. 网关记录：读响应 usage 与引擎成本头，入账
	callA, callB := ids.NewRequestID(), ids.NewRequestID()
	start := time.Now().UTC()
	st, body, hdr := itChat(t, cfg.EngineBaseURL, key, modelGroup, callA)
	if st != 200 {
		t.Fatalf("chat A: %d %s", st, body)
	}
	ev, ok := c.ReadResponseUsage(hdr, enum.CallChat, body, nil)
	if !ok || ev.ListingID != listingID {
		t.Fatalf("usage A: %+v", ev)
	}
	end := time.Now().UTC()
	in, out := ev.Usage.InputTotal(), ev.Usage.OutputTokens
	m := Meter{RequestID: callA, UserID: f.buyer, ListingID: f.listing, CallType: enum.CallChat, StatusCode: 200, UsageSeen: true,
		Usage: ev.Usage, MeterIn: &in, MeterOut: &out, CountMethod: enum.CountTokenizer, ContentForwarded: true,
		StartedAt: start, EndedAt: end, EngineCostRaw: ev.EngineCost}
	if err := f.svc.SubmitMeters(ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	wantCost, _ := money.Cost(ev.Usage.Tokens(), money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 500_000, CacheWrite: 2_000_000})
	if got := f.scalar(`SELECT buyer_cost FROM usage_records WHERE litellm_call_id = $1`, callA); got != int64(wantCost) {
		t.Fatalf("buyer_cost %d want %d", got, wantCost)
	}
	// 引擎成本与业务金额一致 → drift 0
	if w := f.wallet(f.buyer); w.EngineDrift != 0 {
		t.Logf("drift %d (engine cost %q)", w.EngineDrift, ev.EngineCost)
	}

	// 4. 第二次调用：网关记录「丢失」（不提交），只能靠 SpendLogs 补录
	if st, body, _ := itChat(t, cfg.EngineBaseURL, key, modelGroup, callB); st != 200 {
		t.Fatalf("chat B: %d %s", st, body)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		logs, err := spend.ByCallIDs(ctx, []string{callA, callB})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SpendLogs rows: %d", len(logs))
		}
		time.Sleep(2 * time.Second)
	}
	f.svc.Spend = spend
	f.clk.Set(time.Now().UTC().Add(OrphanGrace + time.Minute))
	runID, err := f.svc.startRun(ctx, enum.ReconcileIncremental, start.Add(-time.Minute), time.Now().UTC().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	stats, err := f.svc.scanWindow(ctx, runID, start.Add(-time.Minute), time.Now().UTC().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.finishRun(ctx, runID, stats); err != nil {
		t.Fatal(err)
	}
	if stats.Scanned < 2 || stats.Backfilled != 1 || stats.Mismatched != 0 {
		t.Fatalf("stats %+v", stats)
	}
	var src int16
	var bIn, bOut int64
	if err := f.pool.QueryRow(ctx, `SELECT source, in_tokens + cache_read_tokens + cache_write_tokens, out_tokens FROM usage_records WHERE litellm_call_id = $1`, callB).
		Scan(&src, &bIn, &bOut); err != nil {
		t.Fatal(err)
	}
	if src != enum.RecordFromReconcile || bIn != in || bOut != out {
		t.Fatalf("backfill B: source %d tokens %d/%d want %d/%d", src, bIn, bOut, in, out)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind = 1`); n != 0 {
		t.Fatalf("unexpected token mismatch diffs: %d", n)
	}
	if wm, err := Watermark(ctx, f.pool); err != nil || wm.IsZero() {
		t.Fatalf("watermark %v %v", wm, err)
	}
}
