//go:build integration

// 集成测试：本机 LiteLLM 1.108.5（127.0.0.1:14000）+ 假上游 mockupstream 实跑验真。
//
//	cd server && go test -tags integration -run Integration -v ./internal/verification/
//
// 测试扮演 worker：用 master key 注册验真 deployment（engine.Build Verify=true，api_base = 容器内的 mockupstream），
// 并建一个有预算的内部验真用户和 Key；探针经 EngineProber 走引擎。地址复查（直连、不跟随重定向）连宿主机映射的 127.0.0.1:19100。
// 覆盖：正常、+inflate（计量偏差）、+fixedid（响应 ID 重复）、+e500、+redirect、+overheadN（附加提示词：V17 实测、变更不提前写生效值、变大暂停）。
package verification

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// mockTokens 复刻 mockupstream 的计数（每 4 个字符 1 token + 1，按消息 content 的 JSON 编码计），用来登记「官方基线」。
func mockTokens(content string) int64 {
	b, _ := json.Marshal(content)
	return int64(len([]rune(string(b))))/4 + 1
}

// rewriteToMock 把直连请求改发到宿主机映射的 mockupstream（https://relay.example.com/... → http://127.0.0.1:19100/...）。
type rewriteToMock struct{ base *url.URL }

func (r rewriteToMock) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.base.Scheme, r.base.Host
	req.Host = r.base.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestIntegrationVerification(t *testing.T) {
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
	hostMock := os.Getenv("ST_TEST_MOCK_UPSTREAM_HOST")
	if hostMock == "" {
		hostMock = "http://127.0.0.1:19100"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	c := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := c.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	pool := dbtest.New(t)

	// 内部验真账号：专用 user + 有限预算 + Key
	verifyUser := ids.Format(ids.User, ids.New())
	verifyKey := engine.KeyPrefix + "vit" + ids.RandomToken(16)
	if _, err := c.EnsureUser(ctx, verifyUser); err != nil {
		t.Fatal(err)
	}
	if err := c.UserSetBudget(ctx, verifyUser, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := c.KeyGenerate(ctx, verifyKey, verifyUser, map[string]string{"purpose": "verification-it"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.KeyDelete(context.Background(), verifyKey)
		_ = c.UserDelete(context.Background(), verifyUser)
	})

	register := func(t *testing.T, f *fixture, upstreamModel string) {
		t.Helper()
		zero := 0
		d, err := engine.Build(engine.DeploymentSpec{ListingID: ids.Format(ids.Listing, f.listingID), ModelCode: f.model, Protocol: enum.ProtocolOpenAI,
			UpstreamModel: upstreamModel, BaseURL: upstream, APIKey: "sk-mock-upstream", Prices: f.prices, Weight: 1, RouteTier: enum.TierNormal,
			RPM: 1000, TPM: 1_000_000, TimeoutSec: 15, StreamTimeout: 15, MaxRetries: &zero, Verify: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ModelNew(ctx, d); err != nil {
			t.Fatalf("register verify deployment: %v", err)
		}
		t.Cleanup(func() {
			_ = c.ModelDelete(context.Background(), engine.VerifyDeploymentID(ids.Format(ids.Listing, f.listingID)))
		})
		mustExec(t, pool, `UPDATE listings SET upstream_model = $2 WHERE id = $1`, f.listingID, upstreamModel)
	}
	// 基线：按 mockupstream 的计数登记（模拟平台用官方端点采集）
	baseline := func(t *testing.T, model string) {
		t.Helper()
		tk := map[string]SampleCount{}
		for _, kind := range []int16{enum.QuestionTokenizer, enum.QuestionMeter} {
			for _, q := range builtin[kind] {
				tk[q.Ref] = SampleCount{In: mockTokens(q.Prompt)}
			}
		}
		b, _ := json.Marshal(tk)
		zero := int64(0)
		ap, _ := json.Marshal(AnswerProfile{ScoreMinPPM: &zero, IDPrefix: "chatcmpl-"})
		tps := 100000.0
		pr, _ := json.Marshal(PerfRange{TPSMax: &tps})
		mustExec(t, pool, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, answer_profile, perf_range, meter_coef)
			VALUES ($1, $2, 'mock-1', $3, $4, $5, '{"fit":{"status":"pending"}}')`,
			ids.New(), model, b, ap, pr)
	}
	newSvc := func(t *testing.T) *Service {
		s, _ := newTestService(t, pool, NewEngineProber(cfg.EngineBaseURL, verifyKey))
		s.OverrideParams = func(p *params) {
			p.RateProbeSeconds = 2
			p.IDUniquenessN = 3
		}
		s.RunTimeout = 4 * time.Minute
		return s
	}
	verify := func(t *testing.T, suffix string) (*fixture, *reportRow) {
		t.Helper()
		f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
		register(t, f, "mock-gpt-4o"+suffix)
		baseline(t, f.model)
		s := newSvc(t)
		// 与上架流程一致，先用模拟上游的分词样本拟合计数系数，再测附加量并校验模型身份。
		if n, err := s.FitBaselines(ctx); err != nil || n != 1 {
			t.Fatalf("fit mock baseline: n=%d err=%v", n, err)
		}
		id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
		if err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		r, err := getReport(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.MarshalIndent(adminView(r, nil).Groups, "", " ")
		t.Logf("%s: state=%s verdict=%v error=%v calls=%d tokens=%d cost=%d\n%s", suffix, r.State.Code(), r.Verdict, derefStr(r.ErrorCode),
			r.ProbeCalls, r.TokensUsed, r.CostMicros, clip(string(b), 6000))
		if r.State != StateFinished || r.Verdict == nil {
			t.Fatalf("report not finished: state %s error %v", r.State.Code(), derefStr(r.ErrorCode))
		}
		return f, r
	}

	t.Run("normal", func(t *testing.T) {
		f, r := verify(t, "")
		if *r.Verdict != enum.VerdictPass {
			t.Fatalf("verdict %d", *r.Verdict)
		}
		if st, _, vs, _ := f.listing(t); st != enum.ListingPendingReview || vs != enum.VerifyVerified {
			t.Fatalf("listing %d verify %d", st, vs)
		}
		// 引擎链路一致性：引擎 response_cost 与业务层按挂牌价算的一致
		var v11 CheckResult
		for _, ch := range r.Items.Groups[GroupMetering].Checks {
			if ch.Code == CheckEngineCost {
				v11 = ch
			}
		}
		if v11.Status != StPass {
			t.Fatalf("V11 %+v", v11)
		}
		if r.CostMicros <= 0 {
			t.Fatal("probe cost not recorded")
		}
	})
	t.Run("inflate", func(t *testing.T) {
		f, r := verify(t, "+inflate")
		if *r.Verdict != enum.VerdictFail || r.Items.Groups[GroupMetering].Reason != ReasonUsageInflated {
			t.Fatalf("verdict %d metering %+v", *r.Verdict, r.Items.Groups[GroupMetering])
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingRejected {
			t.Fatalf("listing %d", st)
		}
	})
	t.Run("fixedid", func(t *testing.T) {
		f, r := verify(t, "+fixedid")
		if *r.Verdict != enum.VerdictFail || r.Items.Groups[GroupMetering].Reason != ReasonDuplicateID {
			t.Fatalf("verdict %d metering %+v", *r.Verdict, r.Items.Groups[GroupMetering])
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingRejected {
			t.Fatalf("listing %d", st)
		}
	})
	t.Run("e500", func(t *testing.T) {
		f, r := verify(t, "+e500")
		if *r.Verdict != enum.VerdictFail || r.Items.Groups[GroupConnect].Status != StFail {
			t.Fatalf("verdict %d connect %+v", *r.Verdict, r.Items.Groups[GroupConnect])
		}
		// 给卖家的结果不含上游原文
		b, _ := json.Marshal(sellerView(r))
		if strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "mock upstream") {
			t.Fatalf("upstream text leaked: %s", b)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingRejected {
			t.Fatalf("listing %d", st)
		}
	})
	t.Run("overhead", func(t *testing.T) {
		// 附加提示词：假上游每次多报 22000 输入 token。V17 测出约 22000，V4/V5 扣减后不误判，写生效值与基线
		f, r := verify(t, "+overhead22000")
		if *r.Verdict != enum.VerdictPass {
			t.Fatalf("verdict %d metering %+v", *r.Verdict, r.Items.Groups[GroupMetering])
		}
		var x int64
		for _, ch := range r.Items.Groups[GroupMetering].Checks {
			if ch.Code == CheckOverhead {
				x = int64(ch.Metrics["overhead_input_tokens"].(float64))
			}
		}
		if x < 21990 || x > 22020 {
			t.Fatalf("V17 measured %d", x)
		}
		var in, base *int64
		_ = pool.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_baseline_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&in, &base)
		if in == nil || base == nil || *in != x || *base != x {
			t.Fatalf("listing overhead %v %v", in, base)
		}
		reRegister := func(suffix string) {
			_ = c.ModelDelete(ctx, engine.VerifyDeploymentID(ids.Format(ids.Listing, f.listingID)))
			register(t, f, "mock-gpt-4o"+suffix)
		}
		f.setStatus(t, enum.ListingListed, "", 0)
		s := newSvc(t)

		// 变更验真：待生效版本测得约 25000（未超 20%）→ 通过，但只写最近实测，生效值不动（F5）
		reRegister("+overhead25000")
		vid := ids.New()
		mustExec(t, pool, `INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, 2, '{}')`, vid, f.assetID)
		if _, err := StartChangeVerification(ctx, pool, f.listingID, vid, f.sellerID, ChangeKeyOrLimit); err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		var last *int64
		_ = pool.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_last_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&in, &last)
		if r := latestReport(t, pool, f.listingID); r.Verdict == nil || *r.Verdict != enum.VerdictPass {
			t.Fatalf("change verdict %v", r.Verdict)
		}
		if *in != x || last == nil || *last < 24990 || *last > 25020 {
			t.Fatalf("change wrote effective early: in=%d last=%v", *in, last)
		}

		// 计量抽检：附加量涨到约 30000（> 基线 ×1.2 且多出 ≥1000）→ 暂停 overhead，生效值不动
		reRegister("+overhead30000")
		if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		st, reason, _, _ := f.listing(t)
		_ = pool.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_last_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&in, &last)
		if st != enum.ListingPaused || reason != enum.PauseOverhead || *in != x || *last < 29990 {
			t.Fatalf("sampling: status %d reason %s in %d last %v", st, reason, *in, last)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		// 经引擎：引擎跟随了 302，连不上元数据地址 → 连通性失败、驳回
		f, r := verify(t, "+redirect")
		if *r.Verdict != enum.VerdictFail || r.Items.Groups[GroupConnect].Status != StFail {
			t.Fatalf("verdict %d connect %+v", *r.Verdict, r.Items.Groups[GroupConnect])
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingRejected {
			t.Fatalf("listing %d", st)
		}
		// 在售挂牌的每日地址复查：直连、不跟随重定向，3xx → 暂停 address
		g := newFixture(t, pool, enum.ListingListed, nil, nil)
		mustExec(t, pool, `UPDATE listings SET upstream_model = 'mock-gpt-4o+redirect' WHERE id = $1`, g.listingID)
		mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now()`) // 只复查 g
		s := newSvc(t)
		hb, _ := url.Parse(hostMock)
		s.DirectTransport = rewriteToMock{base: hb}
		if _, err := s.AddressRecheck(ctx); err != nil {
			t.Fatal(err)
		}
		st, reason, _, _ := g.listing(t)
		if st != enum.ListingPaused || reason != enum.PauseAddress {
			t.Fatalf("address recheck: %d %s", st, reason)
		}
		var result int16
		_ = pool.QueryRow(ctx, `SELECT result FROM verification_address_checks WHERE asset_id = $1`, g.assetID).Scan(&result)
		if result != addrRedirect {
			t.Fatalf("result %d", result)
		}
		// 正常上游的地址复查不暂停
		h := newFixture(t, pool, enum.ListingListed, nil, nil)
		mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now()`)
		if _, err := s.AddressRecheck(ctx); err != nil {
			t.Fatal(err)
		}
		if st, _, _, _ := h.listing(t); st != enum.ListingListed {
			t.Fatalf("normal upstream paused: %d", st)
		}
	})
}
