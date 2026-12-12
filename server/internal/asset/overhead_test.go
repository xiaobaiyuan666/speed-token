package asset_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 附加提示词：overhead 暂停的状态机、卖家不能自行恢复、运营解除时基线 = 生效值 = 最近实测。
func TestOverheadPauseAndUnpauseResetsBaseline(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	ops := k.Staff(enum.RoleOperator)
	f := k.Listing(s.ID, "oh1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-30*24*time.Hour))
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 27000,
		overhead_min_tokens = 22000, overhead_median_tokens = 22000, overhead_last_min_tokens = 4100, overhead_last_median_tokens = 18300 WHERE id = $1`, f.ListingID)

	// verification 的暂停挂钩走 asset.Pause：overhead 是合法的系统暂停原因，验真状态为 suspended
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		return asset.Pause(ctx, tx, f.ListingID, enum.PausedBySystem, enum.PauseOverhead, "验真或抽检处置")
	}); err != nil {
		t.Fatal(err)
	}
	l, _ := asset.GetListing(ctx, k.D.DB, f.ListingID, false)
	if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != enum.PauseOverhead || l.VerifyStatus != enum.VerifySuspended {
		t.Fatalf("paused %+v", l)
	}
	// 附加量暂停的恢复条件改由 verification 判断（review_pause.go：回到正常范围，或卖家承担且稳定时认可新值；
	// 买家承担仍偏大、附加量不固定、30 天内第二次转人工）。asset 的 ResumeAfterVerification 只执行恢复动作，不再自己判原因，
	// 它由 verification 的 ResumeListing 挂钩在判定通过后调用——单次重测不恢复、两次通过间隔等条件见 verification 的测试。
	// 这里验证卖家不能自行恢复，运营解除时认可新基线。
	// 卖家不能自行恢复，提示提交说明材料
	r := s.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID)+"/resume", nil)
	if r.Status != 409 || r.Message() == "" || !strings.Contains(r.Message(), "附加提示词") || !strings.Contains(r.Message(), "自动重测") {
		t.Fatalf("seller resume %d %s", r.Status, r.Body)
	}
	// 运营解除：认可新的附加量
	if r := ops.Do("POST", "/api/admin/listings/"+ids.Format(ids.Listing, f.ListingID)+"/unpause", map[string]any{"reason": "中转站说明已核实"}); r.Status != 200 {
		t.Fatalf("unpause %d %s", r.Status, r.Body)
	}
	var in, base, last int64
	if err := k.D.DB.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_baseline_tokens, overhead_last_tokens FROM listings WHERE id = $1`, f.ListingID).
		Scan(&in, &base, &last); err != nil {
		t.Fatal(err)
	}
	if in != 27000 || base != 27000 || last != 27000 {
		t.Fatalf("after unpause in=%d base=%d last=%d", in, base, last)
	}
	// 生效 min / 中位数随最近实测一起认可
	var lo, med int64
	if err := k.D.DB.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens FROM listings WHERE id = $1`, f.ListingID).Scan(&lo, &med); err != nil ||
		lo != 4100 || med != 18300 {
		t.Fatalf("after unpause min=%d med=%d %v", lo, med, err)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_baseline_reset' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatalf("audit %d", n)
	}

	// 其他原因的运营解除不动附加量
	g := k.Listing(s.ID, "oh2.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, k.Clock.Now().Add(-30*24*time.Hour))
	k.Exec(`UPDATE listings SET pause_reason = 'metering', paused_by = 2, overhead_in_tokens = 100, overhead_baseline_tokens = 100, overhead_last_tokens = 5000 WHERE id = $1`, g.ListingID)
	if r := ops.Do("POST", "/api/admin/listings/"+ids.Format(ids.Listing, g.ListingID)+"/unpause", map[string]any{"reason": "复核正常"}); r.Status != 200 {
		t.Fatalf("unpause metering %d %s", r.Status, r.Body)
	}
	if err := k.D.DB.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_baseline_tokens FROM listings WHERE id = $1`, g.ListingID).Scan(&in, &base); err != nil {
		t.Fatal(err)
	}
	if in != 100 || base != 100 {
		t.Fatalf("metering unpause touched overhead in=%d base=%d", in, base)
	}
}

// F5：变更验真只写最近实测；生效值在版本切换（ApplyPendingChange）时随版本写，基线不动；变更没通过时生效值不变。
func TestChangeAppliesOverheadOnSwitch(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-old")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p, id := setupListed(t, k, s, base, "sk-old")
	l := lid(t, id)
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 22000 WHERE id = $1`, l)

	read := func() (in, baseTok, last int64, rep *int64) {
		t.Helper()
		if err := k.D.DB.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_baseline_tokens, overhead_last_tokens, overhead_report_id FROM listings WHERE id = $1`, l).
			Scan(&in, &baseTok, &last, &rep); err != nil {
			t.Fatal(err)
		}
		return
	}

	// 换 Key：变更验真测得 25000（verification 的 finalize 写报告 overhead_tokens 与 overhead_last_tokens）
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/rotate-key", map[string]any{"api_key": "sk-new-1"}); r.Status != 200 {
		t.Fatalf("rotate %d %s", r.Status, r.Body)
	}
	k.Exec(`UPDATE verification_reports SET overhead_tokens = 25000, overhead_min_tokens = 4000, overhead_median_tokens = 20000, overhead_cache_ppm = 800000
		WHERE listing_id = $1 AND state IN (1, 2)`, l)
	k.Exec(`UPDATE listings SET overhead_last_tokens = 25000 WHERE id = $1`, l)
	if in, _, _, _ := read(); in != 22000 {
		t.Fatalf("effective changed before switch: %d", in)
	}
	simulateVerdict(t, k, l, enum.VerdictPass, false)
	in, b, last, rep := read()
	if in != 25000 || last != 25000 || b != 22000 || rep == nil {
		t.Fatalf("after switch in=%d base=%d last=%d rep=%v", in, b, last, rep)
	}
	// 分布与缓存命中验真值随版本切换写
	var lo, med, cache, verify int64
	var src int16
	if err := k.D.DB.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens, overhead_cache_ppm, overhead_cache_verify_ppm, overhead_cache_source
		FROM listings WHERE id = $1`, l).Scan(&lo, &med, &cache, &verify, &src); err != nil || lo != 4000 || med != 20000 || cache != 800000 || verify != 800000 || src != 1 {
		t.Fatalf("after switch min=%d med=%d cache=%d/%d src=%d %v", lo, med, cache, verify, src, err)
	}

	// 改限速：变更验真测得 30000 且判不通过 → 丢弃待生效变更，生效值不变
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"rpm_limit": 120}); r.Status != 200 {
		t.Fatalf("patch %d %s", r.Status, r.Body)
	}
	k.Exec(`UPDATE verification_reports SET overhead_tokens = 30000 WHERE listing_id = $1 AND state IN (1, 2)`, l)
	simulateVerdict(t, k, l, enum.VerdictFail, false)
	if in, _, _, _ := read(); in != 25000 {
		t.Fatalf("failed change wrote effective: %d", in)
	}
}

// 承担方式：第 2 步写入（默认 seller、非法值 400、快照留痕），
// 在售挂牌 buyer→seller 立即生效，seller→buyer 要求实测值 > 0、写待生效值与公示期，目标等于当前方式时撤销公示。
func TestListingOverheadBearer(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-bearer-1")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-bearer-1")
	row := func(bearer string) map[string]any {
		m := map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}
		if bearer != "" {
			m["overhead_bearer"] = bearer
		}
		return m
	}
	put := func(bearer string) testkit.Resp {
		return s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{row(bearer)}})
	}
	if r := put("both"); r.Status != 400 {
		t.Fatalf("bad bearer %d %s", r.Status, r.Body)
	}
	// 不传按 seller
	r := put("")
	if r.Status != 200 {
		t.Fatalf("put %d %s", r.Status, r.Body)
	}
	ls := r.M(t)["listings"].([]any)
	if b := ls[0].(map[string]any)["overhead_bearer"]; b != "seller" {
		t.Fatalf("default bearer %v", b)
	}
	id := ls[0].(map[string]any)["id"].(string)
	l := lid(t, id)
	// 草稿改 buyer：直接写（上架验真会实测）
	if r := put("buyer"); r.Status != 200 {
		t.Fatalf("put buyer %d %s", r.Status, r.Body)
	}
	bearer := func() (b int16, pending *int16, at *time.Time) {
		t.Helper()
		if err := k.D.DB.QueryRow(ctx, `SELECT overhead_bearer, overhead_bearer_pending, overhead_bearer_effective_at FROM listings WHERE id = $1`, l).
			Scan(&b, &pending, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	if b, _, _ := bearer(); b != enum.OverheadBuyer {
		t.Fatalf("draft bearer %d", b)
	}
	// 提交：资产版本快照记下承担方式
	r = s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true})
	if r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM asset_versions WHERE asset_id = $1 AND snapshot->'listings'->0->>'overhead_bearer' = 'buyer'`, mustAsset(t, p.AssetID)); n != 1 {
		t.Fatalf("snapshot bearer %d", n)
	}
	// 验真中：没有实测值不能改为 buyer（已是 buyer，改 seller 直接生效）
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "seller"}); r.Status != 200 || r.M(t)["mode"] != "direct" {
		t.Fatalf("verifying → seller %d %s", r.Status, r.Body)
	}
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"}); r.Status != 409 || r.Code() != "overhead_not_measured" {
		t.Fatalf("verifying → buyer unmeasured %d %s", r.Status, r.Body)
	}
	simulateVerdict(t, k, l, enum.VerdictPass, false)
	ops := k.Staff(enum.RoleOperator)
	rv, _ := activeReview(t, k, l)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/approve", map[string]any{}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	}
	finishActivation(t, k, l)

	// 在售且未实测：seller→buyer 被拒
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"}); r.Status != 409 || r.Code() != "overhead_not_measured" {
		t.Fatalf("listed → buyer unmeasured %d %s", r.Status, r.Body)
	}
	k.Exec(`UPDATE listings SET overhead_in_tokens = 0, overhead_baseline_tokens = 0, overhead_last_tokens = 0 WHERE id = $1`, l)
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"}); r.Status != 409 || r.Code() != "overhead_not_measured" {
		t.Fatalf("listed → buyer measured 0 %d %s", r.Status, r.Body)
	}
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": ""}); r.Status != 400 {
		t.Fatalf("empty bearer %d %s", r.Status, r.Body)
	}
	// 实测 22000：seller→buyer 写待生效值，生效时间 = now + price_raise_notice_hours（72h）
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 22000 WHERE id = $1`, l)
	r = s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"})
	if r.Status != 200 || r.M(t)["mode"] != "scheduled" || r.M(t)["overhead_bearer_mode"] != "scheduled" {
		t.Fatalf("listed → buyer %d %s", r.Status, r.Body)
	}
	b, pending, at := bearer()
	want := k.Clock.Now().Add(72 * time.Hour) // 公示期默认 72 小时
	if b != enum.OverheadSeller || pending == nil || *pending != enum.OverheadBuyer || at == nil || !at.Equal(want) {
		t.Fatalf("scheduled b=%d pending=%v at=%v want %v", b, pending, at, want)
	}
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '附加提示词承担方式变更已登记'`, s.ID); n != 1 {
		t.Fatalf("notice %d", n)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_bearer_change' AND object_id = $1`, id); n != 2 {
		t.Fatalf("audit %d", n)
	}
	// DTO：卖家看到公示中的切换、实测值、每次固定成本（22000 × ¥12/M = ¥0.264 = 264000 微元）
	det := s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	if det["overhead_bearer"] != "seller" || det["overhead_bearer_pending"] != "buyer" || det["overhead_bearer_effective_at"] == nil ||
		det["overhead_tokens"].(float64) != 22000 || det["overhead_baseline_tokens"].(float64) != 22000 || det["overhead_cost_micros"].(float64) != 264000 {
		t.Fatalf("dto %v", det)
	}
	if det["overhead_cost_max_micros"].(float64) != 264000 || det["overhead_min_tokens"].(float64) != 22000 || det["overhead_unstable"] != false {
		t.Fatalf("dto dist %v", det)
	}
	// 分布 4100～22000（中位数 18000），附加部分 90% 命中缓存（缓存读价同输入价 ¥12/M 时折算不变）：
	// 每次约 = 18000 × 12 = ¥0.216；最高 = 22000 × 12 = ¥0.264；判不固定；来源 verification
	k.Exec(`UPDATE listings SET overhead_min_tokens = 4100, overhead_median_tokens = 18000, overhead_cache_ppm = 900000, overhead_cache_source = 1 WHERE id = $1`, l)
	det = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	if det["overhead_cost_micros"].(float64) != 216000 || det["overhead_cost_max_micros"].(float64) != 264000 || det["overhead_unstable"] != true ||
		det["overhead_median_tokens"].(float64) != 18000 || det["overhead_cache_hit_ppm"].(float64) != 900000 || det["overhead_cache_source"] != "verification" {
		t.Fatalf("dto dist %v", det)
	}
	// 重复提交同一目标：没有变化（不重置公示期）
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "buyer"}); r.Status != 400 {
		t.Fatalf("repeat %d %s", r.Status, r.Body)
	}
	// 管理端审核与挂牌详情同样带出
	if m := ops.Do("GET", "/api/admin/listings/"+id, nil); m.Status != 200 || !strings.Contains(string(m.Body), `"overhead_bearer_pending":"buyer"`) {
		t.Fatalf("admin listing %d %s", m.Status, m.Body)
	}
	// 改回 seller：撤销公示
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "seller"}); r.Status != 200 || r.M(t)["mode"] != "cancelled" {
		t.Fatalf("cancel %d %s", r.Status, r.Body)
	}
	if b, pending, at := bearer(); b != enum.OverheadSeller || pending != nil || at != nil {
		t.Fatalf("cancelled b=%d pending=%v at=%v", b, pending, at)
	}
	// buyer→seller 立即生效
	k.Exec(`UPDATE listings SET overhead_bearer = 2 WHERE id = $1`, l)
	if r := s.Do("PATCH", "/api/console/sell/listings/"+id, map[string]any{"overhead_bearer": "seller"}); r.Status != 200 || r.M(t)["mode"] != "direct" {
		t.Fatalf("buyer → seller %d %s", r.Status, r.Body)
	}
	if b, _, _ := bearer(); b != enum.OverheadSeller {
		t.Fatalf("buyer → seller b=%d", b)
	}
	// 在售挂牌在第 2 步里带上不同的承担方式：409（走修改配置）；不传承担方式视为不变
	if r := put("buyer"); r.Status != 409 {
		t.Fatalf("put listed different bearer %d %s", r.Status, r.Body)
	}
	if r := put(""); r.Status != 200 {
		t.Fatalf("put listed unchanged %d %s", r.Status, r.Body)
	}
}
