package asset_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review"
	"speedtoken/server/internal/verification"
)

// fakeUpstream 是一个最小的上游：/v1/models 校验 Key。
func fakeUpstream(t *testing.T, key string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir/v1/models" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+key) && !strings.HasPrefix(r.Header.Get("X-Api-Key"), key) {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"internal secret detail 10.0.0.8"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o-2024-08-06"},{"id":"my-custom-model"},{"id":"claude-sonnet-4-20250514"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newKit(t *testing.T) *testkit.Kit {
	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	k.Exec(`UPDATE models_catalog SET aliases = '{gpt-4o-2024-08-06}' WHERE model_code = 'gpt-4o'`)
	k.Model("claude-sonnet-4", "Anthropic", 21_600_000, 108_000_000)
	k.Exec(`UPDATE models_catalog SET aliases = '{claude-sonnet-4-20250514}' WHERE model_code = 'claude-sonnet-4'`)
	k.Model("nobase", "X", 1_000_000, 1_000_000)
	k.Exec(`UPDATE models_catalog SET baseline_version = NULL WHERE model_code = 'nobase'`)
	k.PlatformFee(80_000, 30_000, k.Clock.Now().Add(-time.Hour))
	return k
}

func devHost(t *testing.T, srv *httptest.Server) string {
	u := strings.TrimPrefix(srv.URL, "http://")
	asset.SetDevHosts(map[string]string{u: ""})
	t.Cleanup(func() { asset.SetDevHosts(nil) })
	return srv.URL
}

// simulateVerdict 模拟 verification 出结论（它的 runner 直接改 listings.status 后调 AfterVerdict）。
// 验真通过、没有例外的挂牌由系统直接上架；这里判断期间临时给同主机名记一条已解除的指纹暂停（近 30 天主机名被暂停，例外之一），
// 让挂牌留在人工队列，供测人工审核流程的用例使用。测系统上架的用 simulateVerdictAuto。
func simulateVerdict(t *testing.T, k *testkit.Kit, listingID int64, verdict int16, gray bool) {
	t.Helper()
	k.Exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason, created_at, lifted_at)
		SELECT COALESCE(max(id), 0) + 1, 1, $1, $2, now(), now() FROM gateway_blocklist`, listingID, holdReason)
	simulateVerdictAuto(t, k, listingID, verdict, gray)
	k.Exec(`DELETE FROM gateway_blocklist WHERE reason = $1`, holdReason) // 只在这一次判断里生效，不影响同主机名后面的挂牌
}

// holdReason 是 simulateVerdict 临时记的「近期指纹暂停」（已解除，网关只看未解除的，不受影响）。
const holdReason = "fingerprint: 测试保留人工审核"

// simulateVerdictAuto 同 simulateVerdict，但不保留人工审核（系统按例外清单判断）。
func simulateVerdictAuto(t *testing.T, k *testkit.Kit, listingID int64, verdict int16, gray bool) {
	t.Helper()
	simulateVerdictReason(t, k, listingID, verdict, gray, "usage_inflated")
}

// simulateVerdictReason 同 simulateVerdictAuto，可指定结论原因（verification.ReasonIdentity 等）。
func simulateVerdictReason(t *testing.T, k *testkit.Kit, listingID int64, verdict int16, gray bool, reason string) {
	t.Helper()
	ctx := context.Background()
	err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		var rid int64
		var trig int16
		var vid *int64
		if err := tx.QueryRow(ctx, `SELECT id, trigger, asset_version_id FROM verification_reports WHERE listing_id = $1 AND state IN (1, 2)`, listingID).Scan(&rid, &trig, &vid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE verification_reports SET state = 3, verdict = $2, gray_flag = $3, finished_at = now() WHERE id = $1`, rid, verdict, gray); err != nil {
			return err
		}
		var prev int16
		if err := tx.QueryRow(ctx, `SELECT status FROM listings WHERE id = $1`, listingID).Scan(&prev); err != nil {
			return err
		}
		next := prev
		if trig == enum.TriggerListing && prev == enum.ListingVerifying {
			next = enum.ListingPendingReview
			if verdict == enum.VerdictFail {
				next = enum.ListingRejected
			}
			if _, err := tx.Exec(ctx, `UPDATE listings SET status = $2 WHERE id = $1`, listingID, next); err != nil {
				return err
			}
		}
		return review.NewService(k.D).AfterVerdict(ctx, tx, verification.Outcome{ReportID: rid, ListingID: listingID, AssetVersionID: vid, Trigger: trig,
			Verdict: verdict, GrayFlag: gray, Reason: reason, ListingStatus: next, PrevStatus: prev})
	})
	if err != nil {
		t.Fatalf("simulate verdict: %v", err)
	}
}

// finishActivation 模拟 worker 完成上架同步（引擎实测见 integration 测试）。
func finishActivation(t *testing.T, k *testkit.Kit, listingID int64) {
	t.Helper()
	ctx := context.Background()
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		l, err := asset.GetListing(ctx, tx, listingID, true)
		if err != nil {
			return err
		}
		return asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingListed, ActorType: enum.ActorSystem, NoSync: true, Action: "listing.listed"})
	}); err != nil {
		t.Fatal(err)
	}
}

func lid(t *testing.T, s string) int64 {
	id, err := ids.Parse(ids.Listing, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type probeOut struct {
	AssetID   string `json:"asset_id"`
	TaskID    string `json:"task_id"`
	SourceTag string `json:"source_tag"`
	KeyMasked string `json:"key_masked"`
}

// quickAsset 走第一步并跑完发现任务。
func quickAsset(t *testing.T, k *testkit.Kit, c *testkit.Client, base, key string) probeOut {
	t.Helper()
	r := c.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": key})
	if r.Status != 200 {
		t.Fatalf("probe %d %s", r.Status, r.Body)
	}
	var p probeOut
	r.Decode(t, &p)
	if err := asset.RunDiscovery(context.Background(), k.D); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestQuickListingFlow(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-good-1234")
	base := devHost(t, srv)

	// 未开通卖出能力：第一步就被拒，不触发出站、不存 Key
	u := k.User()
	if r := u.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-good-1234"}); r.Status != 403 || r.Code() != "kyc_required" {
		t.Fatalf("gate %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM assets`) != 0 {
		t.Fatal("no asset for non-seller")
	}

	s := k.Seller(enum.KYCEnterprise)
	// 地址安全：IP 字面量、内网解析
	if r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": "https://10.0.0.1/v1", "api_key": "k"}); r.Status != 400 {
		t.Fatalf("ip literal %d", r.Status)
	}
	if r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": "http://api.example.com/v1", "api_key": "k"}); r.Status != 400 {
		t.Fatalf("http %d", r.Status)
	}

	p := quickAsset(t, k, s, base, "sk-good-1234")
	if p.SourceTag != "relay" || p.KeyMasked != "****1234" {
		t.Fatalf("probe out %+v", p)
	}
	// Key 只存密文；能用 upstream_key 用途解开（worker / probe 权限）
	aid, _ := ids.Parse(ids.Asset, p.AssetID)
	key, err := asset.OpenUpstreamKey(ctx, k.D.DB, k.D.Opener, aid, false)
	if err != nil || string(key) != "sk-good-1234" {
		t.Fatalf("decrypt %v", err)
	}
	// api 进程的 Scoped 解不开
	kms, _ := crypto.NewLocalKMS("x", crypto.GenerateKeyB64(), "")
	if _, err := asset.OpenUpstreamKey(ctx, k.D.DB, crypto.NewScoped(kms, crypto.PurposeEngineUserKey), aid, false); err == nil {
		t.Fatal("api must not decrypt upstream key")
	}
	r := s.Do("GET", "/api/console/sell/quick/probe/"+p.TaskID, nil)
	m := r.M(t)
	res, _ := m["result"].(map[string]any)
	if m["status"] != "done" || res["connectivity"] != "pass" || res["matched_count"].(float64) != 2 || res["model_count"].(float64) != 3 {
		t.Fatalf("discovery %s", r.Body)
	}
	if strings.Contains(string(r.Body), "10.0.0.8") {
		t.Fatal("upstream text leaked")
	}
	// 目录里没有的 my-custom-model 记进目录缺口（带卖家）
	if n := k.Count(`SELECT count(*) FROM catalog_gap_sellers WHERE name = 'my-custom-model' AND seller_id = $1`, s.ID); n != 1 {
		t.Fatalf("catalog gap %d", n)
	}
	// 别的卖家拿不到这个任务
	other := k.Seller(enum.KYCEnterprise)
	if r := other.Do("GET", "/api/console/sell/quick/probe/"+p.TaskID, nil); r.Status != 404 {
		t.Fatal("task isolation")
	}
	// 同一「主机名 + Key」不能挂在两个账号名下
	if r := other.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-good-1234"}); r.Status != 409 {
		t.Fatalf("dup host+key %d", r.Status)
	}

	// 第二步：校验
	put := "/api/console/sell/assets/" + p.AssetID + "/listings"
	bad := []map[string]any{
		{"model_code": "gpt-4o", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 19_000_000, "price_out_micros_per_m": 50_000_000}, // 超上限
		{"model_code": "unknown", "upstream_model": "x", "price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 1_000_000},
		{"model_code": "gpt-4o", "upstream_model": "a b", "price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 1_000_000},
		{"model_code": "gpt-4o", "upstream_model": "x", "price_in_micros_per_m": 0, "price_out_micros_per_m": 1_000_000},
	}
	for _, row := range bad {
		if r := s.Do("PUT", put, map[string]any{"listings": []any{row}}); r.Status != 400 {
			t.Fatalf("bad row %v: %d %s", row, r.Status, r.Body)
		}
	}
	rows := []any{
		map[string]any{"model_code": "gpt-4o-2024-08-06", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 12_600_000, "price_out_micros_per_m": 50_400_000},
		map[string]any{"model_code": "claude-sonnet-4", "upstream_model": "claude-sonnet-4-20250514", "price_in_micros_per_m": 15_000_000, "price_out_micros_per_m": 75_000_000,
			"cache_supported": false, "rpm_limit": 30},
	}
	r = s.Do("PUT", put, map[string]any{"listings": rows})
	if r.Status != 200 {
		t.Fatalf("put %d %s", r.Status, r.Body)
	}
	var detail asset.AssetDTO
	r.Decode(t, &detail)
	if len(detail.Listings) != 2 || detail.BaseURL != nil || detail.KeyMasked != "****1234" {
		t.Fatalf("detail %+v", detail)
	}
	var gpt, claude asset.ListingDTO
	for _, l := range detail.Listings {
		if l.ModelCode == "gpt-4o" {
			gpt = l
		} else {
			claude = l
		}
	}
	if gpt.Status != enum.ListingStatus(enum.ListingDraft) || gpt.ShortCode != nil || gpt.RPMLimit != 60 || claude.RPMLimit != 30 {
		t.Fatalf("drafts %+v %+v", gpt, claude)
	}
	if claude.Price == nil || claude.Price.CacheRead != 15_000_000 || claude.Price.CacheSupported {
		t.Fatalf("不支持缓存：缓存价存成输入价 %+v", claude.Price)
	}
	// 只留 gpt：未提交过的 claude 草稿被删除
	r = s.Do("PUT", put, map[string]any{"listings": rows[:1]})
	if r.Status != 200 || k.Count(`SELECT count(*) FROM listings WHERE asset_id = $1`, aid) != 1 {
		t.Fatalf("drop draft %d", r.Status)
	}
	r = s.Do("PUT", put, map[string]any{"listings": rows})
	r.Decode(t, &detail)
	for _, l := range detail.Listings {
		if l.ModelCode == "claude-sonnet-4" {
			claude = l
		}
	}

	// 第三步：必须勾选保证条款
	sub := "/api/console/sell/assets/" + p.AssetID + "/submit"
	if r := s.Do("POST", sub, map[string]any{"accept_terms": false}); r.Status != 400 {
		t.Fatal("terms required")
	}
	r = s.Do("POST", sub, map[string]any{"accept_terms": true, "terms_version": "v1"})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM listings WHERE asset_id = $1 AND status = $2`, aid, enum.ListingVerifying) != 2 ||
		k.Count(`SELECT count(*) FROM listing_reviews WHERE status = $1 AND type = $2`, enum.ReviewAwaitVerify, enum.ReviewNew) != 2 ||
		k.Count(`SELECT count(*) FROM verification_reports WHERE state = 1 AND trigger = 1`) != 2 ||
		k.Count(`SELECT count(*) FROM asset_versions WHERE asset_id = $1`, aid) != 1 {
		t.Fatal("submit side effects")
	}
	// 重复提交：没有草稿了
	if r := s.Do("POST", sub, map[string]any{"accept_terms": true}); r.Status != 409 {
		t.Fatalf("resubmit %d", r.Status)
	}

	// 验真：claude 失败 → 驳回；gpt 通过 → 待审核
	simulateVerdict(t, k, lid(t, claude.ID), enum.VerdictFail, false)
	simulateVerdict(t, k, lid(t, gpt.ID), enum.VerdictPass, false)
	if k.Count(`SELECT count(*) FROM listing_reviews WHERE listing_id = $1 AND status = $2`, lid(t, claude.ID), enum.ReviewRejected) != 1 {
		t.Fatal("rejected review")
	}

	ops := k.Staff(enum.RoleOperator)
	fin := k.Staff(enum.RoleFinance)
	if r := fin.Do("GET", "/api/admin/reviews", nil); r.Status != 403 {
		t.Fatal("finance cannot review")
	}
	r = ops.Do("GET", "/api/admin/reviews", nil)
	var list struct {
		Items []review.ReviewDTO `json:"items"`
		Total int                `json:"total"`
	}
	r.Decode(t, &list)
	if list.Total != 1 || list.Items[0].Listing.ID != gpt.ID || !list.Items[0].CanApprove || list.Items[0].Asset.BaseURL == nil {
		t.Fatalf("queue %s", r.Body)
	}
	tags := strings.Join(list.Items[0].RiskTags, ",")
	if !strings.Contains(tags, "first_listing") {
		t.Fatalf("risk tags %v", tags)
	}
	revID := list.Items[0].ID
	if r := ops.Do("POST", "/api/admin/reviews/"+revID+"/reject", map[string]any{}); r.Status != 400 {
		t.Fatal("reject needs opinion")
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+revID+"/approve", map[string]any{"opinion": "ok"}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+revID+"/approve", map[string]any{}); r.Status != 409 {
		t.Fatal("double approve")
	}
	l, _ := asset.GetListing(ctx, k.D.DB, lid(t, gpt.ID), false)
	if l.Status != enum.ListingPendingReview || l.ActivationRequestedAt == nil {
		t.Fatalf("activating %+v", l)
	}
	if k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND kind = 'deployment.upsert' AND object_version = $2`, gpt.ID, l.Version) != 1 {
		t.Fatal("approve must enqueue upsert with current version")
	}
	// 上架生效中不能撤回
	if r := s.Do("POST", "/api/console/sell/listings/"+gpt.ID+"/withdraw-review", nil); r.Status != 409 {
		t.Fatalf("withdraw while activating %d", r.Status)
	}
	finishActivation(t, k, l.ID)

	// 我的挂牌
	r = s.Do("GET", "/api/console/sell/listings?tab=live", nil)
	var my struct {
		Items []asset.ListingDTO `json:"items"`
		Total int                `json:"total"`
	}
	r.Decode(t, &my)
	if my.Total != 1 || my.Items[0].ShortCode == nil || !my.Items[0].IsMarketMin || my.Items[0].PriceRank != 1 || my.Items[0].PriceChangesLeft != 3 {
		t.Fatalf("my listings %s", r.Body)
	}
	r = s.Do("GET", "/api/console/sell/listings?tab=attention", nil)
	r.Decode(t, &my)
	if my.Total != 1 || my.Items[0].ModelCode != "claude-sonnet-4" {
		t.Fatalf("attention tab %s", r.Body)
	}

	// 卖家暂停 → 拦截名单；恢复 → 解除
	lp := "/api/console/sell/listings/" + gpt.ID
	if r := s.Do("POST", lp+"/pause", nil); r.Status != 200 {
		t.Fatalf("pause %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope = 1 AND scope_id = $1 AND lifted_at IS NULL`, l.ID) != 1 {
		t.Fatal("blocklist on pause")
	}
	if r := s.Do("POST", lp+"/pause", nil); r.Status != 409 {
		t.Fatal("pause twice")
	}
	if r := s.Do("POST", lp+"/resume", nil); r.Status != 200 {
		t.Fatalf("resume %d", r.Status)
	}
	runProbe(t, k) // 恢复前先连通检测，通过后由 probe 进程恢复
	if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope = 1 AND scope_id = $1 AND lifted_at IS NULL`, l.ID) != 0 {
		t.Fatal("blocklist lifted")
	}
	// 运营强制暂停：卖家不能恢复，运营解除需原因
	ap := "/api/admin/listings/" + gpt.ID
	if r := ops.Do("POST", ap+"/force-pause", map[string]any{}); r.Status != 400 {
		t.Fatal("reason required")
	}
	if r := ops.Do("POST", ap+"/force-pause", map[string]any{"reason": "抽查异常"}); r.Status != 200 {
		t.Fatalf("force pause %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", lp+"/resume", nil); r.Status != 409 {
		t.Fatal("seller cannot resume operator pause")
	}
	if r := ops.Do("POST", ap+"/unpause", map[string]any{"reason": "复核正常"}); r.Status != 200 {
		t.Fatalf("unpause %d", r.Status)
	}
	// 出站允许名单
	r = k.Anon().Do("GET", "/internal/egress/allowlist", nil)
	if r.Status != 200 || !strings.Contains(string(r.Body), strings.TrimPrefix(strings.Split(base, ":")[1], "//")) {
		t.Fatalf("allowlist %s", r.Body)
	}
	ver := r.M(t)["version"].(string)
	if r := k.Anon().Do("GET", "/internal/egress/allowlist?version="+ver, nil); r.Status != 304 {
		t.Fatalf("not modified %d", r.Status)
	}
	// 下架 → 已下架；重新编辑回到草稿；运营违规下架的不能
	if r := s.Do("POST", lp+"/delist", nil); r.Status != 200 {
		t.Fatalf("delist %d", r.Status)
	}
	if r := s.Do("PUT", put, map[string]any{"listings": rows[:1]}); r.Status != 200 {
		t.Fatalf("re-edit %d %s", r.Status, r.Body)
	}
	l, _ = asset.GetListing(ctx, k.D.DB, l.ID, false)
	if l.Status != enum.ListingDraft {
		t.Fatalf("re-edit status %d", l.Status)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE object_id = $1`, gpt.ID); n < 8 {
		t.Fatalf("audit trail %d", n)
	}
}

func TestDiscoveryFailures(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-right")
	// sk-wrong 不以 sk-right 开头 → 401
	base := devHost(t, srv)
	s := k.Seller(enum.KYCIndividual)
	p := quickAsset(t, k, s, base, "sk-wrong")
	r := s.Do("GET", "/api/console/sell/quick/probe/"+p.TaskID, nil)
	res := r.M(t)["result"].(map[string]any)
	if res["connectivity"] != "fail" || res["error_category"] != asset.ErrCatAuth || strings.Contains(string(r.Body), "secret") {
		t.Fatalf("auth fail %s", r.Body)
	}
	// 连通未通过不能提交
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code) VALUES ($1, $2, $3, 'gpt-4o', 'x', 1, 2, 'zz9999')`,
		ids.New(), mustAsset(t, p.AssetID), s.ID)
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true}); r.Status != 409 {
		t.Fatalf("submit after failed probe %d", r.Status)
	}
	// 重定向：判失败（地址不安全），不跟随
	p2 := quickAsset(t, k, s, base+"/redir", "sk-right")
	r = s.Do("GET", "/api/console/sell/quick/probe/"+p2.TaskID, nil)
	res = r.M(t)["result"].(map[string]any)
	if res["error_category"] != asset.ErrCatRedirect || res["address"] != "fail" {
		t.Fatalf("redirect %s", r.Body)
	}
}

func mustAsset(t *testing.T, s string) int64 {
	id, err := ids.Parse(ids.Asset, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// setupListed 走完整流程得到一个在售挂牌（gpt-4o）。
func setupListed(t *testing.T, k *testkit.Kit, s *testkit.Client, base, key string) (probeOut, string) {
	t.Helper()
	p := quickAsset(t, k, s, base, key)
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}}); r.Status != 200 {
		t.Fatalf("put %d %s", r.Status, r.Body)
	}
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	simulateVerdict(t, k, lid(t, id), enum.VerdictPass, false)
	ops := k.Staff(enum.RoleOperator)
	rv, _ := activeReview(t, k, lid(t, id))
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	finishActivation(t, k, lid(t, id))
	return p, id
}

func activeReview(t *testing.T, k *testkit.Kit, listingID int64) (string, int16) {
	t.Helper()
	var id int64
	var st int16
	if err := k.D.DB.QueryRow(context.Background(), `SELECT id, status FROM listing_reviews WHERE listing_id = $1 ORDER BY submitted_at DESC, id DESC LIMIT 1`, listingID).Scan(&id, &st); err != nil {
		t.Fatal(err)
	}
	return ids.Format(ids.ListingReview, id), st
}

func TestRequestInfoReuseAndWithdraw(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-k1")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-k1")
	put := "/api/console/sell/assets/" + p.AssetID + "/listings"
	row := map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}
	if r := s.Do("PUT", put, map[string]any{"listings": []any{row}}); r.Status != 200 {
		t.Fatal(r.Status)
	}
	sub := "/api/console/sell/assets/" + p.AssetID + "/submit"
	r := s.Do("POST", sub, map[string]any{"accept_terms": true})
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	l := lid(t, id)

	// 验真中撤回 → 草稿，验真取消
	if r := s.Do("POST", "/api/console/sell/listings/"+id+"/withdraw-review", nil); r.Status != 200 {
		t.Fatalf("withdraw %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND state = 4`, l) != 1 {
		t.Fatal("verification cancelled")
	}
	if _, st := activeReview(t, k, l); st != enum.ReviewWithdrawn {
		t.Fatal("review withdrawn")
	}
	// 再次提交 → 验真通过 → 运营要求补充 → 草稿「待补充」
	r = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("resubmit %d %s", r.Status, r.Body)
	}
	simulateVerdict(t, k, l, enum.VerdictPass, false)
	rv, _ := activeReview(t, k, l)
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/request-info", map[string]any{}); r.Status != 400 {
		t.Fatal("opinion required")
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/request-info", map[string]any{"opinion": "请补充说明"}); r.Status != 200 {
		t.Fatalf("request-info %d %s", r.Status, r.Body)
	}
	got, _ := asset.GetListing(context.Background(), k.D.DB, l, false)
	if got.Status != enum.ListingDraft {
		t.Fatal("back to draft")
	}
	r = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil)
	if !strings.Contains(string(r.Body), `"sub_status":"need_more"`) {
		t.Fatalf("need_more sub status %s", r.Body)
	}
	// 配置没变重提：复用报告，直接待审核，不再建验真
	before := k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1`, l)
	r = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r.Status != 200 || !strings.Contains(string(r.Body), `"reused_report":true`) {
		t.Fatalf("reuse %d %s", r.Status, r.Body)
	}
	got, _ = asset.GetListing(context.Background(), k.D.DB, l, false)
	if got.Status != enum.ListingPendingReview || k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1`, l) != before {
		t.Fatalf("reuse status %d", got.Status)
	}
	// 待审核撤回 → 草稿
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/withdraw-review", nil); r.Status != 200 {
		t.Fatalf("asset withdraw %d %s", r.Status, r.Body)
	}
	// 说明材料：没有进行中的审核也没有暂停 → 409
	if r := s.Do("POST", "/api/console/sell/listings/"+id+"/statements-of-fact", map[string]any{"text": "说明"}); r.Status != 409 {
		t.Fatalf("statement %d", r.Status)
	}
	// 提交后附到审核单
	_ = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r := s.Do("POST", "/api/console/sell/listings/"+id+"/statements-of-fact", map[string]any{"text": "货源说明", "file_keys": []string{"seller/a.pdf"}}); r.Status != 200 {
		t.Fatalf("statement %d %s", r.Status, r.Body)
	}
}

// 审查修正：以 seller 提交、实测附加量为 0 或没测出的挂牌，「待补充」后在草稿里改成 buyer 再重提，不复用旧报告，
// 重新跑完整上架验真（F6：buyer 必须有实测值 > 0 才能上架）；实测值 > 0 的 buyer 挂牌照常复用。
func TestRequestInfoBuyerWithoutOverheadNoReuse(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-ob")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-ob")
	row := map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{row}}); r.Status != 200 {
		t.Fatal(r.Status)
	}
	sub := "/api/console/sell/assets/" + p.AssetID + "/submit"
	r := s.Do("POST", sub, map[string]any{"accept_terms": true})
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	l := lid(t, id)
	ops := k.Staff(enum.RoleOperator)
	needMore := func() {
		t.Helper()
		simulateVerdict(t, k, l, enum.VerdictPass, false)
		rv, _ := activeReview(t, k, l)
		if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/request-info", map[string]any{"opinion": "请补充说明"}); r.Status != 200 {
			t.Fatalf("request-info %d %s", r.Status, r.Body)
		}
	}
	needMore()
	// 实测为 0（纯净）：草稿里改成 buyer
	k.Exec(`UPDATE listings SET overhead_in_tokens = 0, overhead_baseline_tokens = 0 WHERE id = $1`, l)
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"}); r.Status != 200 {
		t.Fatalf("patch bearer %d %s", r.Status, r.Body)
	}
	before := k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1`, l)
	r = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r.Status != 200 || strings.Contains(string(r.Body), `"reused_report":true`) {
		t.Fatalf("buyer without overhead must not reuse %d %s", r.Status, r.Body)
	}
	got, _ := asset.GetListing(context.Background(), k.D.DB, l, false)
	if got.Status != enum.ListingVerifying || k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1`, l) != before+1 {
		t.Fatalf("full verification status %d", got.Status)
	}
	// 实测值 > 0 的 buyer 挂牌：补充后重提照常复用
	needMore()
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000 WHERE id = $1`, l)
	r = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r.Status != 200 || !strings.Contains(string(r.Body), `"reused_report":true`) {
		t.Fatalf("buyer with overhead reuse %d %s", r.Status, r.Body)
	}
}

func TestGrayNeedsDecisionAndRejectFlow(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-g")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCIndividual)
	p := quickAsset(t, k, s, base, "sk-g")
	_ = s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 4_000_000}}}) // 低于下限
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	simulateVerdict(t, k, lid(t, id), enum.VerdictGray, true)
	ops := k.Staff(enum.RoleOperator)
	r = ops.Do("GET", "/api/admin/reviews?risk_tag=gray", nil)
	var list struct {
		Items []review.ReviewDTO `json:"items"`
	}
	r.Decode(t, &list)
	if len(list.Items) != 1 || list.Items[0].CanApprove {
		t.Fatalf("gray must be decided first %s", r.Body)
	}
	tags := strings.Join(list.Items[0].RiskTags, ",")
	for _, want := range []string{"gray", "low_price", "individual_seller", "first_listing"} {
		if !strings.Contains(tags, want) {
			t.Fatalf("missing tag %s in %s", want, tags)
		}
	}
	rv := list.Items[0].ID
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{"opinion": "x"}); r.Status != 409 {
		t.Fatalf("gray undecided approve %d", r.Status)
	}
	// verification 的灰区裁决放行后可以通过，但灰区与低价放行必填意见
	k.Exec(`UPDATE verification_reports SET decision = 2, decision_note = '复核通过', decided_by = 1 WHERE listing_id = $1`, lid(t, id))
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}); r.Status != 400 {
		t.Fatalf("opinion for gray/low price %d", r.Status)
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/reject", map[string]any{"opinion": "价格异常"}); r.Status != 200 {
		t.Fatalf("reject %d %s", r.Status, r.Body)
	}
	l, _ := asset.GetListing(context.Background(), k.D.DB, lid(t, id), false)
	if l.Status != enum.ListingRejected {
		t.Fatal("rejected")
	}
}

func TestConcurrentApprove(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-c")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-c")
	_ = s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}})
	// 并发提交：只有一个成功
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true}).Status
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		}
	}
	if ok != 1 || k.Count(`SELECT count(*) FROM listing_reviews`) != 1 {
		t.Fatalf("concurrent submit %v", codes)
	}
	var id int64
	_ = k.D.DB.QueryRow(context.Background(), `SELECT listing_id FROM listing_reviews`).Scan(&id)
	simulateVerdict(t, k, id, enum.VerdictPass, false)
	rv, _ := activeReview(t, k, id)
	o1, o2 := k.Staff(enum.RoleOperator), k.Staff(enum.RoleOperator)
	codes = make([]int, 2)
	for i, c := range []*testkit.Client{o1, o2} {
		wg.Add(1)
		go func(i int, c *testkit.Client) {
			defer wg.Done()
			codes[i] = c.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}).Status
		}(i, c)
	}
	wg.Wait()
	if !((codes[0] == 200 && codes[1] == 409) || (codes[0] == 409 && codes[1] == 200)) {
		t.Fatalf("concurrent approve %v", codes)
	}
	if k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND kind = 'deployment.upsert'`, ids.Format(ids.Listing, id)) != 2 { // submit + approve
		t.Fatal("single activation task")
	}
}

func TestAutoApprove(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-a")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	// 同一主机名已有人工审核通过的挂牌
	setupListed(t, k, s, base, "sk-a1")
	k.Exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES (1, 2, 'v1', 'k', now() - interval '60 days')`)
	k.Exec(`INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at) VALUES (1, 1, $1, now() - interval '30 days')`, s.ID)
	p := quickAsset(t, k, s, base, "sk-a2")
	_ = s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}})
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	simulateVerdictAuto(t, k, lid(t, id), enum.VerdictPass, false)
	l, _ := asset.GetListing(context.Background(), k.D.DB, lid(t, id), false)
	if l.ActivationRequestedAt == nil || !l.AutoApproved {
		t.Fatalf("auto approve %+v", l)
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'review.auto_approve' AND actor_type = 3`) != 1 {
		t.Fatal("auto approve audit by system")
	}
	// 卖家档案的「禁止免审」（seller_profiles.auto_approve = false）不再起作用，照样系统上架
	p3 := quickAsset(t, k, s, base, "sk-a3")
	_ = s.Do("PUT", "/api/console/sell/assets/"+p3.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}})
	r = s.Do("POST", "/api/console/sell/assets/"+p3.AssetID+"/submit", map[string]any{"accept_terms": true})
	id3 := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	k.Exec(`UPDATE seller_profiles SET auto_approve = false WHERE user_id = $1`, s.ID)
	simulateVerdictAuto(t, k, lid(t, id3), enum.VerdictPass, false)
	l3, _ := asset.GetListing(context.Background(), k.D.DB, lid(t, id3), false)
	if l3.ActivationRequestedAt == nil {
		t.Fatal("seller_profiles.auto_approve is ignored (D84)")
	}
}

// 审查修正：重新上架验真测出的附加量比原基线明显变大（基线 22000、实测 30000）时打风险标签 overhead_increased，
// 不适用免审；运营人工通过必须填意见，通过即认可新值（基线 = 生效值），审计 listing.overhead_baseline_reset。
func TestAutoApproveBlockedByOverheadIncrease(t *testing.T) {
	k := newKit(t)
	srv := fakeUpstream(t, "sk-oi")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	setupListed(t, k, s, base, "sk-oi1")
	k.Exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES (1, 2, 'v1', 'k', now() - interval '60 days')`)
	k.Exec(`INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at) VALUES (1, 1, $1, now() - interval '30 days')`, s.ID)
	p := quickAsset(t, k, s, base, "sk-oi2")
	_ = s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}})
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	id := r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string)
	l := lid(t, id)
	// V17 写回后的状态：生效值 = 最近实测 30000，基线仍是暂停前的 22000
	// 附加量由买家承担时，附加量明显变大仍转人工（卖家承担且稳定的由系统认可新值，见 review 的 decideRoute 单测）
	k.Exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 30000, overhead_last_tokens = 30000, overhead_baseline_tokens = 22000 WHERE id = $1`, l)
	simulateVerdictAuto(t, k, l, enum.VerdictPass, false)
	got, _ := asset.GetListing(context.Background(), k.D.DB, l, false)
	if got.ActivationRequestedAt != nil || got.AutoApproved {
		t.Fatalf("overhead increase must not auto approve %+v", got)
	}
	rv, _ := activeReview(t, k, l)
	if k.Count(`SELECT count(*) FROM listing_reviews WHERE id = $1 AND 'overhead_increased' = ANY (risk_tags)`, mustID(t, ids.ListingReview, rv)) != 1 {
		t.Fatal("risk tag overhead_increased")
	}
	// 例外进人工，判断记原因 overhead_increased（上架审核待办按原因分项）
	if k.Count(`SELECT count(*) FROM listing_reviews WHERE id = $1 AND auto_route->'reasons' ? 'overhead_increased' AND NOT (auto_route->>'approved')::boolean`, mustID(t, ids.ListingReview, rv)) != 1 {
		t.Fatal("auto route reason overhead_increased")
	}
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}); r.Status != 400 {
		t.Fatalf("opinion required %d %s", r.Status, r.Body)
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{"opinion": "已核实中转站调整了系统提示词"}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	got, _ = asset.GetListing(context.Background(), k.D.DB, l, false)
	if got.OverheadBaseline == nil || *got.OverheadBaseline != 30000 || got.OverheadIn == nil || *got.OverheadIn != 30000 {
		t.Fatalf("baseline %v in %v", got.OverheadBaseline, got.OverheadIn)
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_baseline_reset' AND object_id = $1`, id) != 1 {
		t.Fatal("baseline reset audit")
	}
}

func mustID(t *testing.T, kind ids.Kind, s string) int64 {
	t.Helper()
	v, err := ids.Parse(kind, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestChangeFlows(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-old")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p, id := setupListed(t, k, s, base, "sk-old")
	aid := mustAsset(t, p.AssetID)

	// 换 Key：在售挂牌保持 LISTED，新 Key 存 pending，建「换 Key」审核单与变更验真
	r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/rotate-key", map[string]any{"api_key": "sk-new-9999"})
	if r.Status != 200 || r.M(t)["mode"] != "pending" {
		t.Fatalf("rotate %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/rotate-key", map[string]any{"api_key": "sk-3"}); r.Status != 409 {
		t.Fatal("one pending change at a time")
	}
	a, _ := asset.GetAsset(ctx, k.D.DB, aid, false)
	if a.PendingKind == nil || a.KeyFingerprint == crypto.Fingerprint("sk-new-9999") {
		t.Fatal("old key keeps serving until verified")
	}
	pk, _ := asset.OpenUpstreamKey(ctx, k.D.DB, k.D.Opener, aid, true)
	if string(pk) != "sk-new-9999" {
		t.Fatal("pending key decrypts for verify deployment")
	}
	// 快速验真通过 → 自动切换（不需要人工）
	simulateVerdict(t, k, lid(t, id), enum.VerdictPass, false)
	a, _ = asset.GetAsset(ctx, k.D.DB, aid, false)
	if a.PendingKind != nil || a.KeyFingerprint != crypto.Fingerprint("sk-new-9999") {
		t.Fatalf("switched %+v", a)
	}
	key, _ := asset.OpenUpstreamKey(ctx, k.D.DB, k.D.Opener, aid, false)
	if string(key) != "sk-new-9999" {
		t.Fatal("new key live")
	}
	l, _ := asset.GetListing(ctx, k.D.DB, lid(t, id), false)
	if l.Status != enum.ListingListed {
		t.Fatal("listing stays listed")
	}

	// 改限速：验真失败 → 保留旧配置
	r = s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"rpm_limit": 120})
	if r.Status != 200 || r.M(t)["mode"] != "pending" {
		t.Fatalf("patch %d %s", r.Status, r.Body)
	}
	simulateVerdict(t, k, lid(t, id), enum.VerdictFail, false)
	l, _ = asset.GetListing(ctx, k.D.DB, lid(t, id), false)
	if l.RPM != 60 || l.PendingRPM != nil || l.Status != enum.ListingListed {
		t.Fatalf("failed change keeps old %+v", l)
	}

	// 换主机名：完整验真 + 人工审核，来源标签按新地址判定
	srv2 := fakeUpstream(t, "sk-new-9999")
	host2 := strings.TrimPrefix(srv2.URL, "http://")
	asset.SetDevHosts(map[string]string{strings.TrimPrefix(base, "http://"): "", host2: ""})
	r = s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/change-base-url", map[string]any{"base_url": srv2.URL})
	if r.Status != 200 {
		t.Fatalf("change url %d %s", r.Status, r.Body)
	}
	host1 := strings.Split(strings.TrimPrefix(base, "http://"), ":")[0]
	if host1 == strings.Split(host2, ":")[0] {
		// httptest 都是 127.0.0.1：主机名相同 → 只改端口按换 Key 处理（快速验真）
		if r.M(t)["full_review"] != false {
			t.Fatal("same host is quick")
		}
	}
	simulateVerdict(t, k, lid(t, id), enum.VerdictPass, false)
	a, _ = asset.GetAsset(ctx, k.D.DB, aid, false)
	if a.BaseURL != srv2.URL {
		t.Fatalf("base url switched: %s", a.BaseURL)
	}
	// 版本历史
	r = s.Do("GET", "/api/console/sell/assets/"+p.AssetID+"/versions", nil)
	if r.Status != 200 || strings.Contains(string(r.Body), "key_fingerprint") {
		t.Fatalf("versions %s", r.Body)
	}
	if n := int(r.M(t)["total"].(float64)); n != 4 {
		t.Fatalf("versions total %d", n)
	}
}

func TestHostChangeNeedsManualReview(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	asset.SetTestResolver(fakeDNS{"new.example.com": "93.184.216.34"})
	t.Cleanup(func() { asset.SetTestResolver(nil) })
	f := k.Listing(s.ID, "old.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	r := s.Do("POST", "/api/console/sell/assets/"+ids.Format(ids.Asset, f.AssetID)+"/change-base-url", map[string]any{"base_url": "https://new.example.com/v1"})
	if r.Status != 200 || r.M(t)["full_review"] != true {
		t.Fatalf("host change %d %s", r.Status, r.Body)
	}
	if k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND scope = 1 AND trigger = 5`, f.ListingID) != 1 {
		t.Fatal("full verification for host change")
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictPass, false)
	rv, st := activeReview(t, k, f.ListingID)
	if st != enum.ReviewPending {
		t.Fatalf("host change goes to manual review: %d", st)
	}
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/request-info", map[string]any{"opinion": "x"}); r.Status != 409 {
		t.Fatal("change reviews cannot request info")
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{"opinion": "ok"}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	a, _ := asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if a.BaseHost != "new.example.com" || a.PendingKind != nil {
		t.Fatalf("switched %+v", a)
	}
}

type fakeDNS map[string]string

func (f fakeDNS) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	ip, ok := f[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
}

func TestSellerFreezeAndJobs(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "f1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	b := k.Listing(s.ID, "f2.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	// 冻结：在售的暂停（seller_frozen），卖家自己暂停的改记为冻结
	err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		n, err := asset.PauseSeller(ctx, tx, s.ID, enum.PauseSellerFrozen)
		if n != 2 {
			t.Errorf("paused %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE users SET can_sell = false WHERE id = $1`, s.ID)
	if r := s.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, b.ListingID)+"/resume", nil); r.Status == 200 {
		t.Fatalf("frozen resume %d", r.Status)
	}
	k.Exec(`UPDATE users SET can_sell = true WHERE id = $1`, s.ID)
	err = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		n, err := asset.ResumeSeller(ctx, tx, s.ID, enum.PauseSellerFrozen)
		if n != 2 {
			t.Errorf("resumed %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// idle：已上架满 7 天、7 天无成功请求 → 暂停 idle
	k.Exec(`UPDATE listings SET status_changed_at = $2 WHERE id = $1`, a.ListingID, now.Add(-8*24*time.Hour))
	if err := asset.RunIdleCheck(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	l, _ := asset.GetListing(ctx, k.D.DB, a.ListingID, false)
	if l.Status != enum.ListingPaused || *l.PauseReason != enum.PauseIdle {
		t.Fatalf("idle %+v", l)
	}
	// 重新验真通过自动恢复
	_ = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		ok, err := asset.ResumeAfterVerification(ctx, tx, a.ListingID)
		if !ok {
			t.Error("resume after verify")
		}
		return err
	})
	// pause_timeout：暂停超过 30 天 → 下架
	k.Exec(`UPDATE listings SET status = 6, pause_reason = 'seller', paused_by = 1, paused_at = $2 WHERE id = $1`, b.ListingID, now.Add(-31*24*time.Hour))
	if err := asset.RunPauseTimeout(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	l, _ = asset.GetListing(ctx, k.D.DB, b.ListingID, false)
	if l.Status != enum.ListingDelisted {
		t.Fatalf("pause timeout %d", l.Status)
	}
	// price_cap：参考价下调 → 计时 → 超过宽限期暂停 → 改价回限价内自动恢复
	k.Exec(`UPDATE models_catalog SET ref_price_in = 10000000 WHERE model_code = 'gpt-4o'`)
	_ = asset.RunPriceCapCheck(ctx, k.D)
	l, _ = asset.GetListing(ctx, k.D.DB, a.ListingID, false)
	if l.PriceCapSince == nil || l.Status != enum.ListingListed {
		t.Fatalf("cap timer %+v", l)
	}
	k.Clock.Advance(8 * 24 * time.Hour)
	_ = asset.RunPriceCapCheck(ctx, k.D)
	l, _ = asset.GetListing(ctx, k.D.DB, a.ListingID, false)
	if l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePriceCap {
		t.Fatalf("price cap pause %+v", l)
	}
	k.Exec(`UPDATE models_catalog SET ref_price_in = 18000000 WHERE model_code = 'gpt-4o'`)
	_ = asset.RunPriceCapCheck(ctx, k.D)
	l, _ = asset.GetListing(ctx, k.D.DB, a.ListingID, false)
	if l.Status != enum.ListingListed || l.PriceCapSince != nil {
		t.Fatalf("price cap resume %+v", l)
	}
	// key_purge：全部下架满 7 天销毁密文
	k.Exec(`UPDATE listings SET delisted_at = $2 WHERE id = $1`, b.ListingID, k.Clock.Now().Add(-8*24*time.Hour))
	if err := asset.RunKeyPurge(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND key_destroyed_at IS NOT NULL AND length(api_key_cipher) = 0`, b.AssetID) != 1 {
		t.Fatal("key purged")
	}
	if k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND key_destroyed_at IS NULL`, a.AssetID) != 1 {
		t.Fatal("live asset keeps key")
	}
}

func TestAdminViews(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "v1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	ops := k.Staff(enum.RoleOperator)
	r := ops.Do("GET", "/api/admin/assets?q=v1.example", nil)
	if r.Status != 200 || !strings.Contains(string(r.Body), "https://v1.example.com") || strings.Contains(string(r.Body), "fp") && strings.Contains(string(r.Body), "api_key_cipher") {
		t.Fatalf("admin assets %s", r.Body)
	}
	r = ops.Do("GET", "/api/admin/listings?status=listed", nil)
	if r.Status != 200 || int(r.M(t)["total"].(float64)) != 1 {
		t.Fatalf("admin listings %s", r.Body)
	}
	if r := ops.Do("POST", "/api/admin/listings/"+ids.Format(ids.Listing, f.ListingID)+"/force-delist", map[string]any{"reason": "违规"}); r.Status != 200 {
		t.Fatalf("force delist %d", r.Status)
	}
	// 违规下架的卖家不能重新编辑
	if r := s.Do("PATCH", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID), map[string]any{"rpm_limit": 10}); r.Status != 409 {
		t.Fatalf("delisted patch %d", r.Status)
	}
	if r := s.Do("GET", "/api/console/sell/assets", nil); r.Status != 200 || !strings.Contains(string(r.Body), `"tab_counts"`) {
		t.Fatalf("my assets %s", r.Body)
	}
}

// 卖出能力冻结、账号禁用、实名失效期间，因其他系统原因暂停的挂牌不能被自动恢复或运营解除。
func TestFrozenSellerNoSystemResume(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	ops := k.Staff(enum.RoleOperator)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "z1.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	b := k.Listing(s.ID, "z2.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	c := k.Listing(s.ID, "z3.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	k.Exec(`UPDATE listings SET pause_reason = 'upstream_auth', paused_by = 2 WHERE id = $1`, a.ListingID)
	k.Exec(`UPDATE listings SET pause_reason = 'price_cap', paused_by = 2 WHERE id = $1`, b.ListingID)
	k.Exec(`UPDATE listings SET pause_reason = 'operator', paused_by = 3 WHERE id = $1`, c.ListingID)

	resumeVerify := func() bool {
		var ok bool
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			var err error
			ok, err = asset.ResumeAfterVerification(ctx, tx, a.ListingID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	status := func(id int64) int16 {
		l, err := asset.GetListing(ctx, k.D.DB, id, false)
		if err != nil {
			t.Fatal(err)
		}
		return l.Status
	}
	cases := []struct {
		name, freeze, thaw string
	}{
		{"seller_frozen", `UPDATE seller_profiles SET status = 4 WHERE user_id = $1`, `UPDATE seller_profiles SET status = 2 WHERE user_id = $1`},
		{"account_disabled", `UPDATE users SET status = 2 WHERE id = $1`, `UPDATE users SET status = 1 WHERE id = $1`},
		{"kyc_expired", `UPDATE users SET can_sell = false WHERE id = $1`, `UPDATE users SET can_sell = true WHERE id = $1`},
	}
	for _, tc := range cases {
		k.Exec(tc.freeze, s.ID)
		if resumeVerify() || status(a.ListingID) != enum.ListingPaused {
			t.Fatalf("%s: resumed after verification", tc.name)
		}
		if err := asset.RunPriceCapCheck(ctx, k.D); err != nil {
			t.Fatal(err)
		}
		if status(b.ListingID) != enum.ListingPaused {
			t.Fatalf("%s: price_cap auto resumed", tc.name)
		}
		if r := ops.Do("POST", "/api/admin/listings/"+ids.Format(ids.Listing, c.ListingID)+"/unpause", map[string]any{"reason": "复核正常"}); r.Status != 409 {
			t.Fatalf("%s: unpause %d %s", tc.name, r.Status, r.Body)
		}
		k.Exec(tc.thaw, s.ID)
	}
	// 卖家恢复正常后照常恢复
	if !resumeVerify() || status(a.ListingID) != enum.ListingListed {
		t.Fatal("resume after verification when seller ok")
	}
	if err := asset.RunPriceCapCheck(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if status(b.ListingID) != enum.ListingListed {
		t.Fatal("price_cap resume when seller ok")
	}
	if r := ops.Do("POST", "/api/admin/listings/"+ids.Format(ids.Listing, c.ListingID)+"/unpause", map[string]any{"reason": "复核正常"}); r.Status != 200 {
		t.Fatalf("unpause %d %s", r.Status, r.Body)
	}
}

// 冻结 / 禁用暂停的挂牌：解冻、启用不自动恢复；卖出能力恢复后卖家可自行恢复、运营可解除暂停。
func TestFrozenListingsResumeAfterRestore(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	ops := k.Staff(enum.RoleOperator)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "r1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	b := k.Listing(s.ID, "r2.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	// 卖家恢复要先过连通检测：a 接到一个真实可连的上游
	probeable(t, k, a.AssetID, devHost(t, fakeUpstream(t, "sk-frozen-1")), "sk-frozen-1")
	pause := func(reason string) {
		t.Helper()
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			_, err := asset.PauseSeller(ctx, tx, s.ID, reason)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id int64) (int16, string) {
		t.Helper()
		l, err := asset.GetListing(ctx, k.D.DB, id, false)
		if err != nil {
			t.Fatal(err)
		}
		r := ""
		if l.PauseReason != nil {
			r = *l.PauseReason
		}
		return l.Status, r
	}
	lpA := "/api/console/sell/listings/" + ids.Format(ids.Listing, a.ListingID)
	apB := "/api/admin/listings/" + ids.Format(ids.Listing, b.ListingID)

	// 卖出能力冻结期间：运营不能解除，卖家不能恢复
	k.Exec(`UPDATE users SET can_sell = false WHERE id = $1`, s.ID)
	pause(enum.PauseSellerFrozen)
	if r := ops.Do("POST", apB+"/unpause", map[string]any{"reason": "复核"}); r.Status != 409 {
		t.Fatalf("unpause while frozen %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", lpA+"/resume", nil); r.Status == 200 {
		t.Fatal("seller resume while frozen")
	}
	// 解冻（can_sell 恢复）：挂牌仍暂停（不自动恢复），卖家可自行恢复、运营可解除
	k.Exec(`UPDATE users SET can_sell = true WHERE id = $1`, s.ID)
	if st, r := status(a.ListingID); st != enum.ListingPaused || r != enum.PauseSellerFrozen {
		t.Fatalf("still paused %d %s", st, r)
	}
	if r := s.Do("POST", lpA+"/resume", nil); r.Status != 200 {
		t.Fatalf("seller resume after unfreeze %d %s", r.Status, r.Body)
	}
	runProbe(t, k)
	if r := ops.Do("POST", apB+"/unpause", map[string]any{"reason": "已解冻"}); r.Status != 200 {
		t.Fatalf("unpause after unfreeze %d %s", r.Status, r.Body)
	}
	for _, id := range []int64{a.ListingID, b.ListingID} {
		if st, _ := status(id); st != enum.ListingListed {
			t.Fatalf("listing %d status %d", id, st)
		}
	}
	if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope = 1 AND scope_id IN ($1, $2) AND lifted_at IS NULL`, a.ListingID, b.ListingID) != 0 {
		t.Fatal("blocklist lifted")
	}

	// 整号禁用期间：运营不能解除；启用后可解除
	k.Exec(`UPDATE users SET status = $2 WHERE id = $1`, s.ID, enum.UserDisabled)
	pause(enum.PauseAccountDisabled)
	if r := ops.Do("POST", apB+"/unpause", map[string]any{"reason": "复核"}); r.Status != 409 {
		t.Fatalf("unpause while disabled %d %s", r.Status, r.Body)
	}
	k.Exec(`UPDATE users SET status = $2 WHERE id = $1`, s.ID, enum.UserActive)
	if r := ops.Do("POST", apB+"/unpause", map[string]any{"reason": "已启用"}); r.Status != 200 {
		t.Fatalf("unpause after enable %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", lpA+"/resume", nil); r.Status != 200 {
		t.Fatalf("seller resume after enable %d %s", r.Status, r.Body)
	}
	runProbe(t, k)
	if st, _ := status(a.ListingID); st != enum.ListingListed {
		t.Fatalf("a status %d", st)
	}
}
