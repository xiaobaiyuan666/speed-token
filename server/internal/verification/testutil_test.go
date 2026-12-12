package verification

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/tokencount"
)

// ---- 测试替身 ----

// stubResolver 把任何主机名解析到给定地址。
type stubResolver struct{ addrs []netip.Addr }

func (s stubResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return s.addrs, nil
}

var publicResolver = stubResolver{addrs: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}

// readyChannel：验真 deployment 总是就绪（不经 worker），记录请求与释放。
type readyChannel struct {
	mu       sync.Mutex
	requests []int64
	releases []int64
	pending  bool
	failed   bool
}

func (c *readyChannel) Request(_ context.Context, _ db.Querier, _, rep int64) error {
	c.mu.Lock()
	c.requests = append(c.requests, rep)
	c.mu.Unlock()
	return nil
}
func (c *readyChannel) Status(context.Context, db.Querier, int64, int64) (ChannelStatus, error) {
	switch {
	case c.pending:
		return ChannelPending, nil
	case c.failed:
		return ChannelFailed, nil
	}
	return ChannelReady, nil
}
func (c *readyChannel) Release(_ context.Context, _ db.Querier, _, rep int64) error {
	c.mu.Lock()
	c.releases = append(c.releases, rep)
	c.mu.Unlock()
	return nil
}

// fakeProber 模拟引擎 + 上游（行为与 mockupstream 的后缀对应）。
type fakeProber struct {
	mu        sync.Mutex
	prices    money.Prices
	inflate   bool   // 上报 3 倍 usage
	fixedID   bool   // 响应 ID 固定
	status    int    // 非 0：返回该错误状态
	reason    string // 与 status 配合
	noCost    bool   // 不返回引擎成本头
	ttft      time.Duration
	answer    func(req ProbeRequest) string
	echoPass  bool  // 回答里复述长上下文口令
	adText    bool  // 回答夹带联系方式（V10 灰区）
	failAfter int   // >0：第 N 次之后全部失败（连通类）
	overhead  int64 // 每次固定多报的输入 token（对应 mockupstream 的 +overheadN 后缀，模拟中转站注入的附加提示词）
	// overheadFn 非空时按请求内容决定附加量（gpt-6-astra 一类按内容跳档）；cachePPM 是附加部分报成缓存读的比例
	overheadFn func(req ProbeRequest) int64
	cachePPM   int64
	coldFirst  bool // 第一次调用附加部分不命中缓存（之后按 cachePPM），模拟冷缓存 → 热缓存
	seq        int
	calls      []ProbeRequest
}

func promptText(req ProbeRequest) string {
	var sb strings.Builder
	sb.WriteString(req.System)
	for _, m := range req.Messages {
		if s, ok := m.Content.(string); ok {
			sb.WriteString(s)
		}
	}
	return sb.String()
}

func (f *fakeProber) Call(_ context.Context, req ProbeRequest) ProbeResult {
	f.mu.Lock()
	f.seq++
	n := f.seq
	f.calls = append(f.calls, req)
	oh := f.overhead
	if f.overheadFn != nil {
		oh = f.overheadFn(req)
	}
	cacheRead := oh * f.cachePPM / 1_000_000
	if f.coldFirst && n == 1 {
		cacheRead = 0
	}
	f.mu.Unlock()
	res := ProbeResult{CallID: ids.NewRequestID(), Status: 200}
	if f.status != 0 || (f.failAfter > 0 && n > f.failAfter) {
		st := f.status
		if st == 0 {
			st = 500
		}
		res.Status, res.Reason = st, f.reason
		if res.Reason == "" {
			res.Reason = classify(st, "", "")
		}
		res.Duration = 5 * time.Millisecond
		return res
	}
	text := "OK"
	if f.answer != nil {
		text = f.answer(req)
	}
	p := promptText(req)
	if f.echoPass {
		if i := strings.Index(p, "passphrase: "); i >= 0 {
			text = strings.TrimSuffix(strings.Fields(p[i+len("passphrase: "):])[0], ".")
		}
	}
	if f.adText {
		text += " 加微信 abc123 获取更多"
	}
	// 「官方」计数与平台计数同口径（默认系数，验真与网关同一个计数器），附加量 = 上游 − 平台计数 正好是 oh
	in := countProbeIn(tokencount.Coef{}, req)
	out := countOut(tokencount.Coef{}, text)
	if f.inflate {
		in, out = in*3, out*3
	}
	in += oh
	res.OK = true
	res.Text = text
	res.Usage = engine.Usage{InputTokens: in - cacheRead, CacheReadTokens: cacheRead, OutputTokens: out}
	res.HasUsage = true
	res.RespID = fmt.Sprintf("chatcmpl-fake-%06d", n)
	if f.fixedID {
		res.RespID = "chatcmpl-fake-fixed"
	}
	res.Object, res.FinishReason = "chat.completion", "stop"
	if req.Responses {
		res.Object, res.FinishReason = "response", "completed" // 假上游原生支持 /v1/responses
	}
	res.TTFT = f.ttft
	if res.TTFT == 0 {
		res.TTFT = 20 * time.Millisecond
	}
	res.Duration = res.TTFT + 100*time.Millisecond
	if req.Stream {
		res.Done, res.Chunks = true, 5
		res.Object = "chat.completion.chunk"
	}
	if len(req.Tools) > 0 {
		res.ToolCalls, res.ToolArgs = 1, []string{`{"city":"Paris"}`}
	}
	if !req.Stream && !f.noCost {
		c, _ := money.Cost(res.Usage.Tokens(), f.prices)
		res.EngineCost, res.HasCost = c, true
	}
	return res
}

func (f *fakeProber) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq
}

// ---- 夹具 ----

type fixture struct {
	pool      *pgxpool.Pool
	sellerID  int64
	assetID   int64
	listingID int64
	priceID   int64
	model     string
	prices    money.Prices
}

var testPrices = money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 2_000_000, CacheWrite: 2_000_000}

func testKMS(t testing.TB) *crypto.Envelope {
	t.Helper()
	k, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	return crypto.NewEnvelope(k)
}

// newFixture 建一个卖家、一个资产、一个挂牌（指定状态）与当前价格。caps 为空时目录不声明能力。
func newFixture(t testing.TB, pool *pgxpool.Pool, status int16, caps map[string]bool, ctxLen *int) *fixture {
	t.Helper()
	f := &fixture{pool: pool, sellerID: ids.New(), assetID: ids.New(), listingID: ids.New(), priceID: ids.New(), prices: testPrices}
	f.model = "st-test-" + strings.ToLower(ids.RandomToken(5))
	capb, _ := json.Marshal(caps)
	if caps == nil {
		capb = []byte(`{}`)
	}
	mustExec(t, pool, `INSERT INTO users (id, phone, can_sell) VALUES ($1, $2, true)`, f.sellerID, "+86139"+fmt.Sprint(f.sellerID%100000000))
	mustExec(t, pool, `INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
		count_method, capabilities, context_length) VALUES ($1, $1, 'openai', 2, 2500000, 10000000, 2500000, 2500000, 1, $2, $3)`, f.model, capb, ctxLen)
	mustExec(t, pool, `INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, 'A', 'https://relay.example.com', 'relay.example.com', '\x00', '\x00', 'v1', $3)`, f.assetID, f.sellerID, ids.RandomToken(10))
	var listedAt any
	if status == enum.ListingListed || status == enum.ListingPaused {
		listedAt = time.Now().Add(-48 * time.Hour)
	}
	mustExec(t, pool, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, listed_at, rpm_limit, engine_state,
		pause_reason, paused_by) VALUES ($1, $2, $3, $4, 'mock-gpt-4o', 1, 2, $5, $6, $7, 20, 2, $8, $9)`,
		f.listingID, f.assetID, f.sellerID, f.model, ids.ShortCode(), status, listedAt, pauseFor6(status), pausedBy6(status))
	mustExec(t, pool, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, $3, $4, $5, $6, now() - interval '3 days')`, f.priceID, f.listingID, int64(testPrices.In), int64(testPrices.Out), int64(testPrices.CacheRead), int64(testPrices.CacheWrite))
	mustExec(t, pool, `UPDATE listings SET current_price_id = $2 WHERE id = $1`, f.listingID, f.priceID)
	return f
}

func pauseFor6(status int16) any {
	if status == enum.ListingPaused {
		return enum.PauseUnavailable
	}
	return nil
}

func pausedBy6(status int16) any {
	if status == enum.ListingPaused {
		return enum.PausedBySystem
	}
	return nil
}

func mustExec(t testing.TB, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", strings.Fields(sql)[0]+" "+strings.Fields(sql)[2], err)
	}
}

func newTestService(t testing.TB, pool *pgxpool.Pool, prober Prober) (*Service, *readyChannel) {
	t.Helper()
	env := testKMS(t)
	ch := &readyChannel{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s := &Service{DB: pool, Settings: settings.New(pool), Clock: clock.Real{}, Log: log, Opener: env, Sealer: env, Prober: prober, Channel: ch,
		Resolver: publicResolver, LeaseFor: time.Minute, RunTimeout: time.Minute}
	s.OverrideParams = func(p *params) {
		p.RateProbeSeconds = 1
		p.IDUniquenessN = 3
	}
	return s, ch
}

// setStatus 直接改挂牌状态（模拟 asset 的迁移）。
func (f *fixture) setStatus(t testing.TB, status int16, pauseReason string, pausedBy int16) {
	t.Helper()
	var pr, pb any
	if pauseReason != "" {
		pr, pb = pauseReason, pausedBy
	}
	mustExec(t, f.pool, `UPDATE listings SET status = $2, pause_reason = $3, paused_by = $4 WHERE id = $1`, f.listingID, status, pr, pb)
}

func (f *fixture) listing(t testing.TB) (status int16, pauseReason string, verifyStatus int16, lastReport *int64) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT status, COALESCE(pause_reason, ''), verify_status, last_report_id FROM listings WHERE id = $1`, f.listingID).
		Scan(&status, &pauseReason, &verifyStatus, &lastReport); err != nil {
		t.Fatal(err)
	}
	return
}

// runAll 领取并执行直到没有到期报告。
func runAll(t testing.TB, s *Service) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		n, err := s.RunQueue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.Wait()
		if n == 0 {
			// 还可能有刚请求通道、2 秒后到期的报告
			var due int
			_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM verification_reports WHERE state IN (1, 2)`).Scan(&due)
			if due == 0 {
				return
			}
			mustExec(t, s.DB, `UPDATE verification_reports SET not_before = now() WHERE state = 1 AND not_before > now() AND not_before < now() + interval '10 seconds'`)
		}
	}
}

// baselineForFake 登记一份与 fakeProber 计数一致的基线（内置题目）。
func baselineForFake(t testing.TB, pool *pgxpool.Pool, model string, scoreMin int64, tpsMax float64) {
	t.Helper()
	tk := map[string]SampleCount{}
	for _, kind := range []int16{enum.QuestionTokenizer, enum.QuestionMeter} {
		for _, q := range builtin[kind] {
			tk[q.Ref] = SampleCount{In: countProbeIn(tokencount.Coef{}, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}})}
		}
	}
	b, _ := json.Marshal(tk)
	ap, _ := json.Marshal(AnswerProfile{ScoreMinPPM: &scoreMin})
	pr, _ := json.Marshal(PerfRange{TPSMax: &tpsMax})
	mustExec(t, pool, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, answer_profile, perf_range) VALUES ($1, $2, 'b1', $3, $4, $5)`,
		ids.New(), model, b, ap, pr)
}

func latestReport(t testing.TB, pool *pgxpool.Pool, listingID int64) *reportRow {
	t.Helper()
	r, err := scanReport(pool.QueryRow(context.Background(), `SELECT `+reportCols+` FROM verification_reports r WHERE r.listing_id = $1 ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, listingID))
	if err != nil {
		t.Fatal(err)
	}
	return r
}
