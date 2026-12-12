//go:build integration

// 集成测试：连本机 LiteLLM（ST_ENGINE_BASE_URL，默认 127.0.0.1:14000）和假上游 mockupstream 实跑 listing 的引擎同步与第一步发现。
//
//	cd server && go test -tags integration -run Integration -v ./internal/asset/
//
// 资产地址用开发白名单里的 http://mockupstream:9100（引擎在容器网络里访问它）；probe 的直连发现改拨宿主机 127.0.0.1:19100。
package asset_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review"
)

func engineChat(t *testing.T, base, key, model string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hello"}}})
	req, _ := http.NewRequest("POST", base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// drain 跑完 outbox 里能领取的任务（worker 的 Runner + 本模块处理函数）。
func drain(t *testing.T, k *testkit.Kit) {
	t.Helper()
	r := &outbox.Runner{Pool: k.D.DB, Handlers: asset.SyncHandlers(k.D), Log: k.D.Log, BaseBackoff: 10 * time.Millisecond}
	for i := 0; i < 20; i++ {
		n, err := r.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func failedTasks(t *testing.T, k *testkit.Kit) string {
	rows, _ := k.D.DB.Query(context.Background(), `SELECT kind, object_id, status, COALESCE(last_error, '') FROM engine_sync_tasks WHERE status NOT IN (2, 4)`)
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var kind, obj, e string
		var st int16
		_ = rows.Scan(&kind, &obj, &st, &e)
		sb.WriteString(kind + " " + obj + " " + e + "\n")
	}
	return sb.String()
}

func TestIntegrationListingEngineSync(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" {
		t.Skip("ST_ENGINE_MASTER_KEY not set")
	}
	ec := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := ec.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	asset.SetDevHosts(nil) // 用默认白名单 mockupstream:9100=127.0.0.1:19100
	old := asset.PollInterval
	asset.PollInterval = time.Second
	t.Cleanup(func() { asset.PollInterval = old })

	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	k.D.Engine = ec
	k.D.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	run := strings.ToLower(ids.RandomToken(4))
	model := "st-it-lst-" + run
	k.Model(model, "OpenAI", 20_000_000, 80_000_000)
	k.PlatformFee(80_000, 30_000, k.Clock.Now().Add(-time.Hour))
	s := k.Seller(enum.KYCEnterprise)

	// 第一步：probe 直连发现（宿主机拨 127.0.0.1:19100）
	r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": "http://mockupstream:9100", "api_key": "sk-mock-" + run})
	if r.Status != 200 {
		t.Fatalf("probe %d %s", r.Status, r.Body)
	}
	var p probeOut
	r.Decode(t, &p)
	if err := asset.RunDiscovery(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+p.TaskID, nil)
	res, _ := r.M(t)["result"].(map[string]any)
	if res["connectivity"] != "pass" || !strings.Contains(string(r.Body), "mock-gpt-4o") {
		t.Fatalf("discovery against mockupstream: %s", r.Body)
	}

	// 第二、三步
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": model, "upstream_model": "mock-gpt-4o", "price_in_micros_per_m": 2_500_000, "price_out_micros_per_m": 10_000_000,
			"price_cache_read_micros_per_m": 1_250_000}}}); r.Status != 200 {
		t.Fatalf("put %d %s", r.Status, r.Body)
	}
	r = s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	lst := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	lidv := lid(t, lst)
	t.Cleanup(func() {
		_ = ec.ModelDelete(context.Background(), lst)
		_ = ec.ModelDelete(context.Background(), engine.VerifyDeploymentID(lst))
	})
	drain(t, k)

	// 验真通道：verification 以 v_lst_…、版本 = 报告 ID 入队；这里直接入队一条
	var reportID int64
	_ = k.D.DB.QueryRow(ctx, `SELECT id FROM verification_reports WHERE listing_id = $1`, lidv).Scan(&reportID)
	if _, err := outbox.Enqueue(ctx, k.D.DB, outbox.Task{Kind: outbox.KindDeploymentUpsert, ObjectID: engine.VerifyDeploymentID(lst), ObjectVersion: reportID}); err != nil {
		t.Fatal(err)
	}
	drain(t, k)
	vi, err := ec.ModelInfo(ctx, engine.VerifyDeploymentID(lst))
	if err != nil || vi.ModelName != engine.VerifyModelName(lst) {
		t.Fatalf("verify deployment: %v %+v\n%s", err, vi, failedTasks(t, k))
	}
	if _, err := outbox.Enqueue(ctx, k.D.DB, outbox.Task{Kind: outbox.KindDeploymentDelete, ObjectID: engine.VerifyDeploymentID(lst), ObjectVersion: reportID}); err != nil {
		t.Fatal(err)
	}
	drain(t, k)
	if _, err := ec.ModelInfo(ctx, engine.VerifyDeploymentID(lst)); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("verify deployment deleted: %v", err)
	}

	// 验真通过 → 审核通过 → worker 注册正式 deployment、回读一致后置 LISTED
	simulateVerdict(t, k, lidv, enum.VerdictPass, false)
	rv, _ := activeReview(t, k, lidv)
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{"opinion": "低价放行，进入观察期"}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	drain(t, k)
	l, _ := asset.GetListing(ctx, k.D.DB, lidv, false)
	if l.Status != enum.ListingListed || l.EngineState != enum.EngineActive || l.EngineSyncedVersion != l.Version {
		t.Fatalf("listed after engine sync: %+v\n%s", l, failedTasks(t, k))
	}
	info, err := ec.ModelInfo(ctx, lst)
	if err != nil || info.ModelName != model {
		t.Fatalf("formal deployment %v %+v", err, info)
	}
	if v, _ := info.LiteLLMParams["input_cost_per_token"].(float64); v != money.EnginePerToken(2_500_000) {
		t.Fatalf("price readback %v", info.LiteLLMParams["input_cost_per_token"])
	}
	if code := engineChat(t, cfg.EngineBaseURL, cfg.EngineMasterKey, lst); code != 200 {
		t.Fatalf("chat via listing id: %d", code)
	}

	// 暂停 → 引擎屏蔽（网关拦截名单先生效）；恢复 → 解除屏蔽
	if r := s.Do("POST", "/api/console/sell/listings/"+lst+"/pause", nil); r.Status != 200 {
		t.Fatal(r.Status)
	}
	drain(t, k)
	l, _ = asset.GetListing(ctx, k.D.DB, lidv, false)
	if l.EngineState != enum.EngineBlocked {
		t.Fatalf("blocked state %d\n%s", l.EngineState, failedTasks(t, k))
	}
	if code := engineChat(t, cfg.EngineBaseURL, cfg.EngineMasterKey, lst); code == 200 {
		t.Fatal("blocked deployment must not serve")
	}
	if r := s.Do("POST", "/api/console/sell/listings/"+lst+"/resume", nil); r.Status != 200 {
		t.Fatal(r.Status)
	}
	if err := asset.RunDiscovery(ctx, k.D); err != nil { // 恢复前连通检测
		t.Fatal(err)
	}
	drain(t, k)
	if code := engineChat(t, cfg.EngineBaseURL, cfg.EngineMasterKey, lst); code != 200 {
		t.Fatalf("unblocked chat %d", code)
	}

	// 降价：下一个整分钟生效 → apply_scheduled 入队 → worker 写 litellm_params 并回读
	if r := s.Do("POST", "/api/console/sell/listings/"+lst+"/price-changes", map[string]any{"price_in_micros_per_m": 2_000_000, "price_out_micros_per_m": 9_000_000,
		"price_cache_read_micros_per_m": 1_000_000}); r.Status != 200 {
		t.Fatalf("price change %d %s", r.Status, r.Body)
	}
	k.Clock.Advance(2 * time.Minute)
	if err := pricing.RunApplyScheduled(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	drain(t, k)
	info, _ = ec.ModelInfo(ctx, lst)
	if v, _ := info.LiteLLMParams["output_cost_per_token"].(float64); v != money.EnginePerToken(9_000_000) {
		t.Fatalf("new price in engine %v\n%s", info.LiteLLMParams["output_cost_per_token"], failedTasks(t, k))
	}

	// 换 Key：快速验真通过后切换，worker 用新 Key 更新 deployment
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/rotate-key", map[string]any{"api_key": "sk-mock-new-" + run}); r.Status != 200 {
		t.Fatalf("rotate %d %s", r.Status, r.Body)
	}
	simulateVerdict(t, k, lidv, enum.VerdictPass, false)
	drain(t, k)
	if code := engineChat(t, cfg.EngineBaseURL, cfg.EngineMasterKey, lst); code != 200 {
		t.Fatalf("after key rotation %d\n%s", code, failedTasks(t, k))
	}

	// 下架：先屏蔽，等一个轮询周期后删除
	if r := s.Do("POST", "/api/console/sell/listings/"+lst+"/delist", nil); r.Status != 200 {
		t.Fatal(r.Status)
	}
	drain(t, k)
	if _, err := ec.ModelInfo(ctx, lst); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("deployment deleted after delist: %v\n%s", err, failedTasks(t, k))
	}
	if s := failedTasks(t, k); s != "" {
		t.Fatalf("unfinished tasks:\n%s", s)
	}
}
