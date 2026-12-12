package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// ---- 假 Sub2API（只读接口） ----

type fakeKey struct {
	billingStatus int // 0 = 200
	usageStatus   int
	resolved      string
	effective     string // 空 = 同 resolved
	peakEnabled   bool
	peak          string
	schema        int
	mode          string
	balance       string
	quotaLimit    string
	quotaRem      string
	todayCost     string
	todayActual   string
	egressDenied  bool
	billingCalls  int
	usageCalls    int
	auth          string
}

var fake = struct {
	mu   sync.Mutex
	keys map[string]*fakeKey
}{keys: map[string]*fakeKey{}}

func setFake(key string, f func(*fakeKey)) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	k := fake.keys[key]
	if k == nil {
		k = &fakeKey{resolved: "1", schema: 1, mode: "unrestricted", balance: "100", todayCost: "0", todayActual: "0"}
		fake.keys[key] = k
	}
	f(k)
}

func getFake(key string) fakeKey {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return *fake.keys[key]
}

func fakeHandler(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	fake.mu.Lock()
	k := fake.keys[key]
	if k == nil {
		fake.mu.Unlock()
		http.Error(w, "not found", 404)
		return
	}
	k.auth = r.Header.Get("Authorization")
	if k.egressDenied {
		fake.mu.Unlock()
		w.Header().Set("X-St-Egress-Reason", "upstream_not_allowed")
		w.WriteHeader(403)
		return
	}
	var out map[string]any
	status := 200
	switch r.URL.Path {
	case "/v1/sub2api/billing":
		k.billingCalls++
		if k.billingStatus != 0 {
			status = k.billingStatus
			break
		}
		eff := k.effective
		if eff == "" {
			eff = k.resolved
		}
		out = map[string]any{"object": "sub2api.key_billing", "schema_version": k.schema, "group_rate_multiplier": json.Number(k.resolved),
			"resolved_rate_multiplier": json.Number(k.resolved), "effective_rate_multiplier": json.Number(eff), "peak_rate_enabled": k.peakEnabled,
			"timezone": "Asia/Shanghai", "group_name": "上游原文分组名"}
		if k.peak != "" {
			out["peak_rate_multiplier"] = json.Number(k.peak)
		}
	case "/v1/usage":
		k.usageCalls++
		if k.usageStatus != 0 {
			status = k.usageStatus
			break
		}
		out = map[string]any{"mode": k.mode, "balance": json.Number(k.balance), "remaining": json.Number(k.balance),
			"usage": map[string]any{"today": map[string]any{"cost": json.Number(k.todayCost), "actual_cost": json.Number(k.todayActual)}}}
		if k.mode == "quota_limited" {
			out["quota"] = map[string]any{"limit": json.Number(k.quotaLimit), "remaining": json.Number(k.quotaRem)}
		}
	default:
		status = 404
	}
	fake.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if out != nil {
		_ = json.NewEncoder(w).Encode(out)
	}
}

func TestMain(m *testing.M) {
	srv := httptest.NewServer(http.HandlerFunc(fakeHandler))
	// 开发白名单：http://sub2.test:9100 改拨到假上游（asset 包只在第一次用时读这个环境变量）
	os.Setenv(asset.DevUpstreamEnv, "sub2.test:9100="+srv.Listener.Addr().String())
	code := m.Run()
	srv.Close()
	os.Exit(code)
}

// ---- 测试环境 ----

type env struct {
	t                 *testing.T
	k                 *testkit.Kit
	ctx               context.Context
	seller            int64
	pid, aid, lid     int64
	key               string
	model             string
	basisIn, basisOut int64
}

// newEnv 建一个上游平台、一个分组资产（Key 真加密，base_url 指向假上游）和一个在售挂牌。
func newEnv(t *testing.T, mode int16, keyName string) *env {
	k := testkit.New(t)
	// 固定在北京时间上午，避免跨日
	k.Clock.Set(time.Date(2026, 11, 23, 2, 0, 0, 0, time.UTC))
	ctx := context.Background()
	now := k.Clock.Now()
	k.PlatformFee(6_000, 6_000, now.Add(-time.Hour))
	e := &env{t: t, k: k, ctx: ctx, key: keyName, model: "sync-sonnet-" + ids.Encode(ids.New())[8:], basisIn: 3_000_000, basisOut: 15_000_000}
	k.Model(e.model, "Anthropic", 10_000_000, 50_000_000)
	k.Exec(`UPDATE models_catalog SET cost_basis_usd_in = $2, cost_basis_usd_out = $3, cost_basis_usd_cache_read = 300000, cost_basis_usd_cache_write = 3750000,
		cost_basis_source = 'test', cost_basis_date = '2026-11-20' WHERE model_code = $1`, e.model, e.basisIn, e.basisOut)
	seller := k.Seller(enum.KYCEnterprise)
	e.seller = seller.ID
	f := k.Listing(seller.ID, "sub2.test", e.model, enum.ListingListed, 5_000_000, 25_000_000, now.Add(-30*24*time.Hour))
	e.aid, e.lid = f.AssetID, f.ListingID
	sealed, err := k.D.Encrypter.SealFor(ctx, crypto.PurposeUpstreamKey, []byte(keyName), asset.KeyAAD(e.aid))
	if err != nil {
		t.Fatal(err)
	}
	e.pid = ids.New()
	consent := any(now.Add(-time.Hour))
	if mode == enum.SyncOff {
		consent = nil
	}
	k.Exec(`INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, base_port, platform_type, status, recharge_fx_ppm, markup_ppm,
		sync_consent_at, sync_mode) VALUES ($1, $2, 'DemoCloud', 'http://sub2.test:9100', 'sub2.test', 9100, 1, 2, 1000000, 100000, $3, $4)`,
		e.pid, seller.ID, consent, mode)
	k.Exec(`UPDATE assets SET base_url = 'http://sub2.test:9100/v1', base_host = 'sub2.test', base_port = 9100, api_key_cipher = $2, dek_wrapped = $3, kek_version = $4,
		platform_id = $5, group_name = 'Max', cost_mult_ppm = 1300000, cost_source = 2 WHERE id = $1`,
		e.aid, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion, e.pid)
	k.Exec(`UPDATE supplier_platforms SET balance_key_asset_id = $2 WHERE id = $1`, e.pid, e.aid)
	k.Setting("upstream_sync_interval_sec", "60")
	k.Setting("upstream_follow_down_stable_sec", "60")
	k.Setting("upstream_follow_down_stable_reads", "2")
	setFake(keyName, func(f *fakeKey) { f.resolved = "1.3" })
	return e
}

func (e *env) poll() {
	e.t.Helper()
	if err := RunSyncPoll(e.ctx, e.k.D); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) eval() {
	e.t.Helper()
	if err := RunCostEval(e.ctx, e.k.D); err != nil {
		e.t.Fatal(err)
	}
}

// step 推进时钟到下一次读取到期，读一次、评估一次。
func (e *env) step() {
	e.t.Helper()
	e.k.Clock.Advance(2 * time.Minute)
	e.poll()
	e.eval()
}

func (e *env) count(sql string, args ...any) int { e.t.Helper(); return e.k.Count(sql, args...) }

// target 是按 mult 算出的目标价（与 pricing.LoadUpstreamCost 同一套算法）。
func (e *env) target(mult int64) upcost.Price4 {
	e.t.Helper()
	u, err := pricing.LoadUpstreamCost(e.ctx, e.k.D.DB, e.lid, e.k.Clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	u.MultPPM, u.PeakPPM = mult, upcost.Unit
	u.Recompute()
	in, ok := pricing.SuggestedInput(u)
	if !ok {
		e.t.Fatal("no target")
	}
	return price4Of(in)
}

func (e *env) latest() *change {
	e.t.Helper()
	c, err := latestChange(e.ctx, e.k.D.DB, e.aid, false)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) followEntry() resultEntry {
	e.t.Helper()
	c := e.latest()
	if c == nil {
		e.t.Fatal("no change")
	}
	r, ok := c.Results.follow(ids.Format(ids.Listing, e.lid))
	if !ok {
		e.t.Fatalf("no follow entry: %+v", c.Results)
	}
	return r
}

func (e *env) prices() (cur pricing.Version, sch *pricing.Version) {
	e.t.Helper()
	v, err := pricing.PriceAt(e.ctx, e.k.D.DB, e.lid, e.k.Clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := pricing.Scheduled(e.ctx, e.k.D.DB, e.lid, e.k.Clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return *v, s
}

// ---- 1. 脚本：倍率 1.3 → 1.2（降价，稳定期后自动提交）→ 1.3（涨价立即提交）→ 1.4（额度用完排队）→ 恢复额度后提交 → 1.5（7 天内第 4 次转卖家确认） ----

func TestScriptedAutoFollow(t *testing.T) {
	e := newEnv(t, enum.SyncAuto, "sk-g1-max")
	k := e.k
	k.Setting("price_change_daily_max", "2")
	now := k.Clock.Now()

	// 第 1 轮：读到 1.3，与导入公布值相同 → 不写变动记录，成本来源改为倍率接口
	e.poll()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_state = 1 AND sync_obs_mult_ppm = 1300000 AND sync_obs_peak_ppm = 1000000 AND sync_obs_same_reads = 1`, e.aid); n != 1 {
		t.Fatal("first read")
	}
	if f := getFake(e.key); f.billingCalls != 1 || f.usageCalls != 1 || f.auth != "Bearer "+e.key {
		t.Fatalf("calls %+v", f)
	}
	// 解密审计：每个 Key 每个北京日一条
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_id = $1 AND after->>'use' = 'price_sync' AND (after->>'prev_day_count')::int = 0`,
		ids.Format(ids.Asset, e.aid)); n != 1 {
		t.Fatalf("decrypt audit %d", n)
	}
	// 余额：指定 Key、unrestricted → 写平台余额（纳美元）
	if n := e.count(`SELECT count(*) FROM supplier_platforms WHERE id = $1 AND balance_nano = 100000000000 AND balance_checked_at IS NOT NULL AND sync_caps = 3`, e.pid); n != 1 {
		t.Fatal("balance / caps")
	}
	e.eval()
	if n := e.count(`SELECT count(*) FROM upstream_cost_changes WHERE asset_id = $1`, e.aid); n != 0 {
		t.Fatalf("no change expected, got %d", n)
	}
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND cost_source = 3 AND cost_checked_at IS NOT NULL`, e.aid); n != 1 {
		t.Fatal("cost source")
	}
	// 未到期不再读
	e.poll()
	if f := getFake(e.key); f.billingCalls != 1 {
		t.Fatalf("not due must not read: %d", f.billingCalls)
	}

	// 第 2 轮：上游降到 1.2 → 写变动记录（降价，稳定期内只记等待）
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.2" })
	e.step()
	c := e.latest()
	if c == nil || c.Source != enum.CostSourceBillingAPI || *c.OldMult != 1_300_000 || c.NewMult != 1_200_000 || c.Anomaly || c.FollowDue == nil {
		t.Fatalf("change %+v", c)
	}
	if r := e.followEntry(); r.Action != actNotified || !r.Waiting {
		t.Fatalf("decrease must wait: %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 37 AND dedupe_key = $2 AND body LIKE '%由 1.3 变为 1.2%'`,
		e.seller, "cost:"+ids.Format(ids.Asset, e.aid)+":"+ids.Format(ids.UpstreamCostChange, c.ID)); n != 1 {
		t.Fatal("change message")
	}
	// 消息与记录里不出现上游原文
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND body LIKE '%上游原文%'`, e.seller); n != 0 {
		t.Fatal("upstream text leaked")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'upstream_cost.change' AND object_id = $1 AND after->>'change_id' = $2 AND after->'new'->>'mult' = '1.2'`,
		ids.Format(ids.Asset, e.aid), ids.Format(ids.UpstreamCostChange, c.ID)); n != 1 {
		t.Fatal("change audit")
	}
	cur, _ := e.prices()
	if cur.Prices.In != 5_000_000 {
		t.Fatal("must not reprice before stable")
	}

	// 第 3 轮：稳定期（60 秒、2 次相同读取）满 → 自动降价，下一个整分钟生效
	want := e.target(1_200_000)
	e.step()
	r := e.followEntry()
	if r.Action != actRepriced || r.PriceID == nil {
		t.Fatalf("decrease follow %+v", r)
	}
	_, sch := e.prices()
	if sch == nil || int64(sch.Prices.In) != want.In || int64(sch.Prices.Out) != want.Out || sch.ChangeKind != pricing.ChangeDecrease || sch.CreatedBy != nil {
		t.Fatalf("decrease version %+v want %+v", sch, want)
	}
	// 降价缓存价不上调
	if int64(sch.Prices.CacheRead) > 5_000_000 || int64(sch.Prices.CacheWrite) > 5_000_000 {
		t.Fatalf("cache raised on decrease %+v", sch.Prices)
	}
	if n := e.count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing_price.upstream_follow' AND object_id = $1 AND outcome = 1 AND basis->>'upstream_change_id' = $2`,
		ids.Format(ids.Listing, e.lid), ids.Format(ids.UpstreamCostChange, c.ID)); n != 1 {
		t.Fatal("auto action")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change' AND object_id = $1 AND auto_rule = 'listing_price.upstream_follow'
		AND after->>'upstream_change_id' = $2`, ids.Format(ids.Listing, e.lid), ids.Format(ids.UpstreamCostChange, c.ID)); n != 1 {
		t.Fatal("price change audit with upstream_change_id")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 37 AND title LIKE '已按上游成本自动调价%'`, e.seller); n != 1 {
		t.Fatal("follow message")
	}
	if n := e.count(`SELECT count(*) FROM upstream_cost_changes WHERE id = $1 AND outcome = $2`, c.ID, enum.CostOutcomeRepriced); n != 1 {
		t.Fatal("outcome repriced")
	}
	// 再评估一轮：已处理，不重复提交
	e.step()
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 1 {
		t.Fatalf("idempotent %d", n)
	}

	// 第 4 轮：上游涨回 1.3 → 涨价立即提交（公示 72 小时）
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.3" })
	want13 := e.target(1_300_000)
	e.step()
	c13 := e.latest()
	if c13.ID == c.ID || c13.FollowDue != nil || c13.Anomaly {
		t.Fatalf("increase change %+v", c13)
	}
	if r := e.followEntry(); r.Action != actRepriced {
		t.Fatalf("increase follow %+v", r)
	}
	_, sch = e.prices()
	if sch == nil || sch.ChangeKind != pricing.ChangeIncrease || int64(sch.Prices.In) != want13.In || !sch.EffectiveFrom.Equal(k.Clock.Now().Add(72*time.Hour)) {
		t.Fatalf("increase version %+v", sch)
	}

	// 第 5 轮：1.4 → 次数用完（每日 2 次）→ 排队
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.4" })
	e.step()
	if r := e.followEntry(); r.Action != actQueued {
		t.Fatalf("queued %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND cost_follow_pending->>'change_id' = $2`, e.lid, ids.Format(ids.UpstreamCostChange, e.latest().ID)); n != 1 {
		t.Fatal("cost_follow_pending")
	}
	if n := e.count(`SELECT count(*) FROM upstream_cost_changes WHERE id = $1 AND outcome = $2`, e.latest().ID, enum.CostOutcomeNeedSeller); n != 1 {
		t.Fatal("queued outcome")
	}

	// 额度恢复（25 小时后）：按最新目标价撤销原涨价重提（目标高于待生效价）
	want14 := e.target(1_400_000)
	k.Clock.Advance(25 * time.Hour)
	// listing_prices.created_at 用库时间：把已提交的改价挪到 24 小时之前（模拟额度恢复）
	k.Exec(`UPDATE listing_prices SET created_at = $2 WHERE listing_id = $1 AND change_kind > 0`, e.lid, k.Clock.Now().Add(-25*time.Hour))
	e.poll()
	e.eval()
	if r := e.followEntry(); r.Action != actRepriced {
		t.Fatalf("queue drained %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND cost_follow_pending IS NULL`, e.lid); n != 1 {
		t.Fatal("pending not cleared")
	}
	_, sch = e.prices()
	if sch == nil || int64(sch.Prices.In) != want14.In {
		t.Fatalf("replace %+v want %d", sch, want14.In)
	}

	// 第 6 轮：1.5 → 7 天内第 4 次 → 转卖家确认（Escalate），不提交
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.5" })
	e.step()
	if r := e.followEntry(); r.Action != actNeedSeller {
		t.Fatalf("repeat escalate %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing_price.upstream_follow' AND object_id = $1 AND outcome = 2`, ids.Format(ids.Listing, e.lid)); n != 1 {
		t.Fatal("escalate")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 37 AND title LIKE '自动调价待确认%'`, e.seller); n != 1 {
		t.Fatal("need seller message")
	}
	// 同一天解密审计仍然只有一条，次数累计
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_id = $1`, ids.Format(ids.Asset, e.aid)); n != 2 {
		// 25 小时跨了一个北京日：两条（第二条带前一天的次数）
		t.Fatalf("decrypt audits %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_id = $1 AND (after->>'prev_day_count')::int >= 5`, ids.Format(ids.Asset, e.aid)); n != 1 {
		t.Fatal("prev_day_count")
	}
	_ = now
}

// ---- 2. 降幅异常、低于下限、规则、仅提醒 ----

func TestFollowGuards(t *testing.T) {
	e := newEnv(t, enum.SyncAuto, "sk-g2-guard")
	k := e.k
	e.poll()
	e.eval()
	// 降幅超过 50%：标记异常，不自动改价
	setFake(e.key, func(f *fakeKey) { f.resolved = "0.5" })
	e.step()
	c := e.latest()
	if !c.Anomaly {
		t.Fatal("anomaly")
	}
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND cost_anomaly_change_id = $2`, e.aid, c.ID); n != 1 {
		t.Fatal("anomaly id")
	}
	if r := e.followEntry(); r.Action != actSkippedAnom {
		t.Fatalf("anomaly skipped %+v", r)
	}
	e.step()
	e.step()
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 0 {
		t.Fatal("anomaly must not reprice")
	}
	// 卖家确认异常后：降价目标（0.5 → 输入约 1.66 元）低于模型下限 2 元 → 转卖家确认
	k.Exec(`UPDATE upstream_cost_changes SET anomaly_ack_at = $2 WHERE id = $1`, c.ID, k.Clock.Now())
	e.step()
	if r := e.followEntry(); r.Action != actNeedSeller || !strings.Contains(r.Note, "下限") {
		t.Fatalf("below floor %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 0 {
		t.Fatal("below floor must not reprice")
	}

	// 规则：只提醒
	k.Exec(`INSERT INTO listing_price_rules (listing_id, seller_id, mode, ratio_ppm, floor_in, floor_out, enabled, created_at, updated_at)
		VALUES ($1, $2, 1, 950000, 100, 100, true, now(), now())`, e.lid, e.seller)
	setFake(e.key, func(f *fakeKey) { f.resolved = "0.8" })
	e.step()
	if r := e.followEntry(); r.Action != actSkippedRule {
		t.Fatalf("rule %+v", r)
	}
}

func TestNotifyOnlyAndSyncStates(t *testing.T) {
	e := newEnv(t, enum.SyncNotify, "sk-g3-notify")
	k := e.k
	e.poll()
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.6" })
	e.step()
	if r := e.followEntry(); r.Action != actNotified {
		t.Fatalf("notify only %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 0 {
		t.Fatal("notify mode must not reprice")
	}
	var sugg string
	if err := k.D.DB.QueryRow(e.ctx, `SELECT suggestions::text FROM upstream_cost_changes WHERE id = $1`, e.latest().ID).Scan(&sugg); err != nil ||
		!strings.Contains(sugg, `"target"`) || !strings.Contains(sugg, ids.Format(ids.Listing, e.lid)) {
		t.Fatalf("suggestions %s %v", sugg, err)
	}

	// 峰时：effective = resolved × peak → 记 peak；结构对不上 → shape_changed 并提醒
	setFake(e.key, func(f *fakeKey) { f.resolved, f.peakEnabled, f.peak, f.effective = "1.6", true, "1.5", "2.4" })
	e.step()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_obs_peak_ppm = 1500000 AND sync_state = 1`, e.aid); n != 1 {
		t.Fatal("peak")
	}
	setFake(e.key, func(f *fakeKey) { f.effective = "3.0" })
	e.step()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_state = 4 AND sync_obs_peak_ppm = 1500000`, e.aid); n != 1 {
		t.Fatal("inconsistent → shape_changed, value discarded")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 37 AND dedupe_key LIKE 'sync:%:4:%'`, e.seller); n != 1 {
		t.Fatal("sync state message")
	}

	// 出站侧拒绝 → 未读取
	k.Exec(`UPDATE assets SET sync_unsupported_until = NULL WHERE id = $1`, e.aid)
	setFake(e.key, func(f *fakeKey) { f.egressDenied = true })
	e.step()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_state = 2`, e.aid); n != 1 {
		t.Fatal("egress → not_read")
	}

	// 404 → 不支持，拼接路径（base 带 /v1）7 天后再探测
	setFake(e.key, func(f *fakeKey) { f.egressDenied, f.billingStatus = false, 404 })
	e.step()
	var until time.Time
	if err := k.D.DB.QueryRow(e.ctx, `SELECT sync_unsupported_until FROM assets WHERE id = $1 AND sync_state = 3`, e.aid).Scan(&until); err != nil ||
		until.Sub(k.Clock.Now()) < 6*24*time.Hour {
		t.Fatalf("unsupported until %v %v", until, err)
	}
	calls := getFake(e.key).billingCalls
	e.step()
	if getFake(e.key).billingCalls != calls {
		t.Fatal("unsupported: billing must not be re-read before until")
	}

	// 方式 A：Key 不属于假上游（billing、usage 都 404）
	if u, con := asset.UpstreamReadURL("https://a.example.com/api/v1", "/v1/usage"); u != "https://a.example.com/v1/usage" || !con {
		t.Fatalf("constructed url %s %v", u, con)
	}
	if u, con := asset.UpstreamReadURL("https://a.example.com:8443/v1/", "/v1/sub2api/billing"); u != "https://a.example.com:8443/v1/sub2api/billing" || con {
		t.Fatalf("plain url %s %v", u, con)
	}
}

// ---- 3. 今日增量比值（没有倍率接口时）----

func TestTodayRatio(t *testing.T) {
	e := newEnv(t, enum.SyncNotify, "sk-g4-ratio")
	setFake(e.key, func(f *fakeKey) { f.billingStatus, f.todayCost, f.todayActual = 404, "1.00", "1.30" })
	e.poll()
	if n := e.count(`SELECT count(*) FROM supplier_platforms WHERE id = $1 AND sync_caps = 2`, e.pid); n != 1 {
		t.Fatal("caps usage only")
	}
	for _, v := range [][2]string{{"1.10", "1.45"}, {"1.20", "1.60"}} {
		setFake(e.key, func(f *fakeKey) { f.todayCost, f.todayActual = v[0], v[1] })
		e.step()
	}
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_ratio_dev_windows = 2`, e.aid); n != 1 {
		t.Fatal("dev windows")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 37 AND dedupe_key LIKE 'ratio:%'`, e.seller); n != 1 {
		t.Fatal("ratio message")
	}
	// 计数变小 → 重取基线、清窗口
	setFake(e.key, func(f *fakeKey) { f.todayCost, f.todayActual = "0.10", "0.13" })
	e.step()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND sync_ratio_dev_windows = 0 AND sync_today_cost_nano = 100000000`, e.aid); n != 1 {
		t.Fatal("rebaseline")
	}
	if n := e.count(`SELECT count(*) FROM upstream_cost_changes WHERE asset_id = $1`, e.aid); n != 0 {
		t.Fatal("ratio must not change cost")
	}
}

// ---- 4. 亏损提醒、暂停、买家通知、滞回恢复 ----

func TestLossPauseResume(t *testing.T) {
	e := newEnv(t, enum.SyncNotify, "sk-g5-loss")
	k := e.k
	now := k.Clock.Now()
	// 成本来自倍率接口 2.0：输入成本 6 元 > 售价 5 元的净收入
	k.Exec(`UPDATE assets SET cost_mult_ppm = 2000000, cost_source = 3 WHERE id = $1`, e.aid)
	k.Exec(`UPDATE supplier_platforms SET pause_on_loss = true WHERE id = $1`, e.pid)
	buyer := k.User()
	k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, request_time, source)
		VALUES ($1, $2, $3, $4, $5, $6, 1, 1, 1, $7, 1)`, ids.New(), "req_"+ids.Encode(ids.New()), buyer.ID, e.seller, e.lid, e.model, now.Add(-time.Hour))
	pinned := k.User()
	k.Exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail, custom_routes) VALUES ($1, $2, 'k', $3, 'sk', 'tail',
		jsonb_build_array(jsonb_build_object('model', $4::text, 'fallback', 'none', 'targets', jsonb_build_array(jsonb_build_object('listing_id', $5::bigint, 'priority', 1, 'weight', 1)))))`,
		ids.New(), pinned.ID, []byte("h"+ids.Encode(ids.New())), e.model, e.lid)

	// 全站只有这一个在售挂牌：只提醒，不暂停
	e.eval()
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2`, e.lid, enum.ListingListed); n != 1 {
		t.Fatal("last listing must not pause")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 39 AND body LIKE '%没有其他在售挂牌%'`, e.seller); n != 1 {
		t.Fatal("loss alert")
	}
	other := k.Seller(enum.KYCEnterprise)
	k.Listing(other.ID, "other.example.com", e.model, enum.ListingListed, 9_000_000, 40_000_000, now.Add(-time.Hour))
	e.eval()
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND pause_reason = 'upstream_cost' AND paused_by = $3`, e.lid, enum.ListingPaused, enum.PausedBySystem); n != 1 {
		t.Fatal("paused")
	}
	if n := e.count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing.upstream_cost_pause' AND object_id = $1 AND outcome = 1`, ids.Format(ids.Listing, e.lid)); n != 1 {
		t.Fatal("pause action")
	}
	if n := e.count(`SELECT count(*) FROM risk_events WHERE subject_type = 3 AND subject_id = $1`, e.lid); n != 0 {
		t.Fatal("no risk event")
	}
	// 卖家可自己恢复（resume 检查放行）
	l, _ := asset.GetListing(e.ctx, k.D.DB, e.lid, false)
	if l.PauseReason == nil || *l.PauseReason != enum.PauseUpstreamCost {
		t.Fatal("reason")
	}

	// 暂停满 1 小时：通知近 7 天调用过的买家与指定了该挂牌的买家（各一条），重复评估不重发
	k.Clock.Advance(61 * time.Minute)
	e.eval()
	e.eval()
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id IN ($1, $2) AND kind = 77 AND title LIKE '在用挂牌暂停服务%'`, buyer.ID, pinned.ID); n != 2 {
		t.Fatalf("buyer notices %d", n)
	}

	// 卖家涨价（直接生效）：首次满足恢复条件只记时刻，30 分钟后仍满足才恢复
	k.Exec(`UPDATE listing_prices SET effective_to = $2 WHERE listing_id = $1 AND effective_to IS NULL`, e.lid, k.Clock.Now())
	k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, change_kind)
		VALUES ($1, $2, 20000000, 50000000, 20000000, 20000000, $3, 2)`, ids.New(), e.lid, k.Clock.Now())
	e.eval()
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND upstream_resume_ok_at IS NOT NULL`, e.lid, enum.ListingPaused); n != 1 {
		t.Fatal("resume hysteresis start")
	}
	// 卖出能力冻结期间：滞回条件满足也不自动恢复
	k.Exec(`UPDATE users SET can_sell = false WHERE id = $1`, e.seller)
	k.Clock.Advance(31 * time.Minute)
	e.eval()
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2`, e.lid, enum.ListingPaused); n != 1 {
		t.Fatal("frozen seller must not be resumed")
	}
	k.Exec(`UPDATE users SET can_sell = true WHERE id = $1`, e.seller)
	e.eval()
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND upstream_resume_ok_at IS NULL`, e.lid, enum.ListingListed); n != 1 {
		t.Fatal("resumed")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.system_resume' AND object_id = $1`, ids.Format(ids.Listing, e.lid)); n < 1 {
		t.Fatal("resume audit")
	}
}

// ---- 5. 余额与额度提醒 ----

func TestBalanceAlerts(t *testing.T) {
	e := newEnv(t, enum.SyncNotify, "sk-g6-bal")
	k := e.k
	k.Exec(`UPDATE supplier_platforms SET balance_nano = 1000000000, balance_alert_nano = 5000000000 WHERE id = $1`, e.pid)
	k.Exec(`UPDATE assets SET quota_limit_nano = 10000000000, quota_remaining_nano = 500000000 WHERE id = $1`, e.aid)
	e.eval()
	e.eval()
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 38 AND dedupe_key LIKE 'bal:%:line:%'`, e.seller); n != 1 {
		t.Fatal("line alert once")
	}
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 38 AND dedupe_key LIKE 'bal:%:quota:ast_%'`, e.seller); n != 1 {
		t.Fatal("quota alert")
	}
	// 用量额度模式：写分组额度
	setFake(e.key, func(f *fakeKey) { f.mode, f.quotaLimit, f.quotaRem = "quota_limited", "20", "1.5" })
	e.step()
	if n := e.count(`SELECT count(*) FROM assets WHERE id = $1 AND quota_limit_nano = 20000000000 AND quota_remaining_nano = 1500000000`, e.aid); n != 1 {
		t.Fatal("quota written")
	}
	// 预计可用时长：近 24 小时用量折合成本高于余额
	k.Exec(`INSERT INTO usage_hourly (bucket_start, user_id, listing_id, seller_id, model_code, in_tokens, out_tokens) VALUES ($1, 1, $2, $3, $4, 1000000000, 0)`,
		k.Clock.Now().Truncate(time.Hour), e.lid, e.seller, e.model)
	e.eval()
	if n := e.count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 38 AND dedupe_key LIKE 'bal:%:hours:%'`, e.seller); n != 1 {
		t.Fatal("hours alert")
	}
}

// ---- 纯函数 ----

func TestParseBilling(t *testing.T) {
	cases := []struct {
		body string
		ok   bool
		res  int64
		peak int64
	}{
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.2,"peak_rate_enabled":false}`, true, 1_200_000, 1_000_000},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.2,"peak_rate_enabled":true,"peak_rate_multiplier":1.5}`, true, 1_200_000, 1_500_000},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.8,"peak_rate_enabled":true,"peak_rate_multiplier":1.5}`, true, 1_200_000, 1_500_000},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.8,"peak_rate_enabled":false}`, false, 0, 0},
		{`{"object":"sub2api.key_billing","schema_version":2,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.2,"peak_rate_enabled":false}`, false, 0, 0},
		{`{"object":"x","schema_version":1,"resolved_rate_multiplier":1.2,"effective_rate_multiplier":1.2,"peak_rate_enabled":false}`, false, 0, 0},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":0,"effective_rate_multiplier":0,"peak_rate_enabled":false}`, false, 0, 0},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":101,"effective_rate_multiplier":101,"peak_rate_enabled":false}`, false, 0, 0},
		{`{"object":"sub2api.key_billing","schema_version":1,"resolved_rate_multiplier":"abc","effective_rate_multiplier":1,"peak_rate_enabled":false}`, false, 0, 0},
		{`not json`, false, 0, 0},
	}
	for i, c := range cases {
		res, peak, _, ok := parseBilling([]byte(c.body))
		if ok != c.ok || (ok && (res != c.res || peak != c.peak)) {
			t.Fatalf("case %d: ok=%v res=%d peak=%d", i, ok, res, peak)
		}
	}
}

func TestResultsOutcome(t *testing.T) {
	var r results
	if r.outcome() != enum.CostOutcomeNotified {
		t.Fatal("empty")
	}
	r.set(resultEntry{ListingID: "a", Action: actRepriced})
	if r.outcome() != enum.CostOutcomeRepriced {
		t.Fatal("repriced")
	}
	r.set(resultEntry{ListingID: "b", Action: actNeedSeller})
	if r.outcome() != enum.CostOutcomePartial {
		t.Fatal("partial")
	}
	// 同一挂牌的跟随结论替换，亏损处置另记一项
	r.set(resultEntry{ListingID: "a", Action: actPaused})
	r.set(resultEntry{ListingID: "a", Action: actKeptPending})
	if len(r) != 3 {
		t.Fatalf("entries %+v", r)
	}
	if e, _ := r.follow("a"); e.Action != actKeptPending {
		t.Fatal("follow entry")
	}
	if (resultEntry{Action: actQueued}).retryable() != true || (resultEntry{Action: actRepriced}).retryable() {
		t.Fatal("retryable")
	}
	if ratioPPM(5, 100) != 50_000 || ratioPPM(1, 0) != 0 {
		t.Fatal("ratioPPM")
	}
	if usdText(1_234_567_890) != "1.2345" {
		t.Fatal(usdText(1_234_567_890))
	}
}

// ---- 6. 自动跟随只跟真实改价；卖家定的价不被改回；升降混合看下限；冻结改记暂停原因 ----

// TestFollowOnlyRealChange：导入时改过的价格（source 2 变动记录、之后读到同一倍率）不被代调；
// 已是目标价的挂牌记终结结论，之后卖家手动涨价不被撤销；上游改价后卖家自己改过价的不代调。
func TestFollowOnlyRealChange(t *testing.T) {
	e := newEnv(t, enum.SyncAuto, "sk-g6-real")
	k := e.k
	// 导入时公布 1.3 的变动记录（7 天前，降价稳定期早已过）；挂牌价 5 / 25 与建议价不同
	k.Exec(`INSERT INTO upstream_cost_changes (id, asset_id, platform_id, seller_id, source, new_mult_ppm, new_peak_ppm, outcome, detected_at, confirmed_at, updated_at)
		VALUES ($1, $2, $3, $4, 2, 1300000, 1000000, 1, $5, $5, $5)`, ids.New(), e.aid, e.pid, e.seller, k.Clock.Now().Add(-7*24*time.Hour))
	for i := 0; i < 4; i++ {
		e.step()
	}
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 0 {
		t.Fatalf("import price must not be repriced without an upstream change: %d", n)
	}

	// 挂牌价恰为 1.2 的目标价 → 上游 1.3 → 1.2：记「已是目标价」（终结）
	t12 := e.target(1_200_000)
	k.Exec(`UPDATE listing_prices SET price_in = $2, price_out = $3, price_cache_read = $4, price_cache_write = $5 WHERE listing_id = $1`,
		e.lid, t12.In, t12.Out, t12.CacheRead, t12.CacheWrite)
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.2" })
	e.step()
	if r := e.followEntry(); r.Action != actNotified || r.Waiting || !strings.Contains(r.Note, "目标价") {
		t.Fatalf("at target %+v", r)
	}
	// 卖家手动涨价（公示中）：之后几轮不被同一次变动撤销
	e.submit(pricing.PriceInput{In: t12.In + 1_000_000, Out: t12.Out})
	for i := 0; i < 3; i++ {
		e.step()
	}
	_, sch := e.prices()
	if sch == nil || int64(sch.Prices.In) != t12.In+1_000_000 || sch.CreatedBy == nil {
		t.Fatalf("manual raise cancelled: %+v", sch)
	}
}

// TestFollowSellerPricedAfter：上游降价后、稳定期内卖家自己改了价 → 本次不代调。
func TestFollowSellerPricedAfter(t *testing.T) {
	e := newEnv(t, enum.SyncAuto, "sk-g9-after")
	e.poll()
	e.eval()
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.2" })
	e.step()
	if r := e.followEntry(); !r.Waiting {
		t.Fatalf("decrease waits %+v", r)
	}
	e.submit(pricing.PriceInput{In: 4_900_000, Out: 24_000_000})
	e.step()
	e.step()
	if r := e.followEntry(); r.Action != actNotified || r.Waiting || !strings.Contains(r.Note, "定过价") {
		t.Fatalf("seller priced after change %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0 AND created_by IS NULL`, e.lid); n != 0 {
		t.Fatal("must not auto reprice after seller change")
	}
}

// submit 以卖家身份改价。
func (e *env) submit(in pricing.PriceInput) {
	e.t.Helper()
	err := db.InTx(e.ctx, e.k.D.DB, func(tx pgx.Tx) error {
		_, err := pricing.SubmitChange(e.ctx, tx, e.k.D, e.lid, pricing.SubmitBy{Seller: e.seller}, in, e.k.Clock.Now())
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// TestFollowMixedFloor：升降混合（输出升、输入降）且输入降到下限以下 → 卖家确认，不立即提交。
func TestFollowMixedFloor(t *testing.T) {
	e := newEnv(t, enum.SyncAuto, "sk-g7-mixed")
	k := e.k
	e.poll()
	e.eval()
	// 下限 = 参考价 × 60%：输入 6 元、输出 30 元；当前价输入 6 元、输出 10 元
	k.Exec(`UPDATE models_catalog SET floor_ratio_ppm = 600000 WHERE model_code = $1`, e.model)
	k.Exec(`UPDATE listing_prices SET price_in = 6000000, price_out = 10000000, price_cache_read = 6000000, price_cache_write = 6000000 WHERE listing_id = $1`, e.lid)
	t14 := e.target(1_400_000)
	if !(t14.In < 6_000_000 && t14.Out > 10_000_000) {
		t.Fatalf("fixture not mixed: %+v", t14)
	}
	setFake(e.key, func(f *fakeKey) { f.resolved = "1.4" })
	e.step()
	if r := e.followEntry(); r.Action != actNeedSeller || !strings.Contains(r.Note, "下限") {
		t.Fatalf("mixed below floor %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, e.lid); n != 0 {
		t.Fatal("mixed below floor must not reprice")
	}
}

// TestFrozenSellerRewritesUpstreamPause：卖家被冻结时，上游成本暂停中的挂牌改记为 seller_frozen。
func TestFrozenSellerRewritesUpstreamPause(t *testing.T) {
	e := newEnv(t, enum.SyncNotify, "sk-g8-frozen")
	k := e.k
	err := db.InTx(e.ctx, k.D.DB, func(tx pgx.Tx) error {
		if ok, err := asset.PauseUpstreamCost(e.ctx, tx, e.lid, "test", k.Clock.Now()); err != nil || !ok {
			t.Fatalf("pause %v %v", ok, err)
		}
		_, err := asset.PauseSeller(e.ctx, tx, e.seller, enum.PauseSellerFrozen)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND pause_reason = $3`, e.lid, enum.ListingPaused, enum.PauseSellerFrozen); n != 1 {
		t.Fatal("upstream_cost pause must become seller_frozen")
	}
}

// 降价稳定时长可以设成 0（只看稳定读取次数）；其余阈值 ≤ 0 仍按默认值。
func TestLoadParamsStableSecZero(t *testing.T) {
	k := testkit.New(t)
	ctx := context.Background()
	k.Exec(`INSERT INTO system_settings (key, value) VALUES ('upstream_follow_down_stable_sec', '0'), ('upstream_follow_down_stable_reads', '0')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	p := loadParams(ctx, settings.New(k.D.DB))
	if p.stableSec != 0 || p.stableReads != 12 {
		t.Fatalf("params %+v", p)
	}
	k.Exec(`UPDATE system_settings SET value = '-5' WHERE key = 'upstream_follow_down_stable_sec'`)
	if p := loadParams(ctx, settings.New(k.D.DB)); p.stableSec != 21600 {
		t.Fatalf("negative %+v", p)
	}
}
