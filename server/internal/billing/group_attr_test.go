package billing

import (
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// （D-E）：智能路由整组失败（组内选路、引擎回 5xx / 429、没带 x-litellm-model-id）的归因。
//   - 有引擎失败回调：回调里每个挂牌各记一次失败，listing_id 写第一个，listing_attribution = 1。
//   - 没有回调：先等 GroupAttrGrace；过了还没有，归到网关给的首选挂牌（只计质量统计，listing_id 不写），listing_attribution = 2。
//   - 都不再当「拦截」。
func TestGroupFailureAttribution(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	other, _ := f.newListing(f.seller, "deepseek-chat", 2_000_000, 8_000_000, 500_000, 2_000_000)
	now := f.clk.Now()

	insGroupFail := func(status int, fallback int64, ended time.Time) string {
		rid := ids.NewRequestID()
		f.exec(`INSERT INTO request_meters (request_id, model_code, in_count, count_method, created_at, call_type, status_code, started_at, ended_at,
			user_id, base_request_id, attempt, error_code, group_failed, fallback_listing_id)
			VALUES ($1, 'deepseek-chat', 100, 1, $2, 1, $3, $2, $4, $5, $1, 0, 'upstream_error', true, $6)`,
			rid, ended.Add(-time.Second), status, ended, f.buyer, fallback)
		return rid
	}
	callback := func(rid string, listing int64, success bool) {
		b, _ := json.Marshal(engine.UsageEvent{Source: "callback", CallID: rid, ListingID: ids.Format(ids.Listing, listing), ModelGroup: "deepseek-chat",
			Success: success})
		f.exec(`INSERT INTO usage_events_raw (id, source, litellm_call_id, payload) VALUES ($1, $2, $3, $4)`, ids.New(), enum.EventCallback, rid, b)
	}
	stats := func(lst int64) (req, succ, e429 int64) {
		_ = f.pool.QueryRow(f.ctx, `SELECT COALESCE(sum(req_n), 0), COALESCE(sum(success_n), 0), COALESCE(sum(err_429_n), 0)
			FROM listing_stats_5m WHERE listing_id = $1`, lst).Scan(&req, &succ, &e429)
		return
	}
	type rec struct {
		listing *int64
		attr    *int16
		ids     []int64
		state   int16
	}
	record := func(rid string) rec {
		t.Helper()
		var r rec
		if err := f.pool.QueryRow(f.ctx, `SELECT listing_id, listing_attribution, attributed_listing_ids, billing_state FROM usage_records WHERE litellm_call_id = $1`, rid).
			Scan(&r.listing, &r.attr, &r.ids, &r.state); err != nil {
			t.Fatalf("record %s: %v", rid, err)
		}
		return r
	}

	// 1) 引擎回调说试过 other 和 f.listing（同一挂牌重复事件只算一次）；首选是 f.listing 但以回调为准
	cb := insGroupFail(502, f.listing, now)
	callback(cb, other, false)
	callback(cb, f.listing, false)
	callback(cb, other, false)
	callback(cb, f.selfLst, true) // 成功事件不算失败归因
	// 2) 没有回调、刚结束：先不入账，等回调
	wait := insGroupFail(500, f.listing, now)
	// 3) 没有回调、已超过等待时间：归到首选挂牌；429 计入 err_429_n
	late := insGroupFail(429, other, now.Add(-GroupAttrGrace-time.Second))

	n, err := f.svc.PollMeters(f.ctx, 100)
	if err != nil || n != 2 {
		t.Fatalf("poll %d %v", n, err)
	}
	r := record(cb)
	if r.listing == nil || *r.listing != other || r.attr == nil || *r.attr != AttrEngineCallback || len(r.ids) != 2 || r.ids[0] != other || r.ids[1] != f.listing {
		t.Fatalf("callback attribution: %+v", r)
	}
	if r.state != enum.BillingFailed {
		t.Fatalf("group failure is a failure, not blocked: %d", r.state)
	}
	r = record(late)
	if r.listing != nil || r.attr == nil || *r.attr != AttrPreferredFallback || len(r.ids) != 1 || r.ids[0] != other || r.state != enum.BillingFailed {
		t.Fatalf("fallback attribution: %+v", r)
	}
	if c := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1`, wait); c != 0 {
		t.Fatal("group failure without callback should wait for it")
	}
	// other：回调一次（502）+ 兜底一次（429）；f.listing：回调一次
	if req, succ, e429 := stats(other); req != 2 || succ != 0 || e429 != 1 {
		t.Fatalf("other stats %d %d %d", req, succ, e429)
	}
	if req, _, _ := stats(f.listing); req != 1 {
		t.Fatalf("listing stats %d", req)
	}

	// 回调到了：不必等满等待时间，下一轮就按回调入账
	callback(wait, f.listing, false)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll after callback %d %v", n, err)
	}
	if r := record(wait); r.listing == nil || *r.listing != f.listing || *r.attr != AttrEngineCallback {
		t.Fatalf("late callback: %+v", r)
	}
	if req, _, _ := stats(f.listing); req != 2 {
		t.Fatalf("listing stats after callback %d", req)
	}

	// 等待时间过了仍没有回调、网关也没给首选（候选为空不会发生，防御）：记失败、不归因，不当拦截
	orphan := insGroupFail(503, 0, now.Add(-time.Minute))
	f.exec(`UPDATE request_meters SET fallback_listing_id = NULL WHERE request_id = $1`, orphan)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll orphan %d %v", n, err)
	}
	if r := record(orphan); r.listing != nil || r.attr != nil || r.state != enum.BillingFailed {
		t.Fatalf("orphan: %+v", r)
	}

	// 管理端调用日志带归因来源与挂牌
	x, err := scanLog(f.pool.QueryRow(f.ctx, `SELECT `+logCols+logFrom+` WHERE u.litellm_call_id = $1`, late))
	if err != nil {
		t.Fatal(err)
	}
	a := attributionOf(x)
	if a == nil || a.Source != "preferred_fallback" || len(a.Listings) != 1 {
		t.Fatalf("admin attribution: %+v", a)
	}
}

func TestAttributeGroupFailureUnit(t *testing.T) {
	m := Meter{GroupFailed: true, FallbackListingID: 9}
	attributeGroupFailure(&m, nil)
	if m.ListingID != 0 || m.Attribution != AttrPreferredFallback || len(m.AttributedIDs) != 1 || m.AttributedIDs[0] != 9 {
		t.Fatalf("fallback: %+v", m)
	}
	m = Meter{GroupFailed: true, FallbackListingID: 9}
	attributeGroupFailure(&m, []int64{3, 4})
	if m.ListingID != 3 || m.Attribution != AttrEngineCallback || len(m.AttributedIDs) != 2 {
		t.Fatalf("callback: %+v", m)
	}
	// 已有直接归因（响应头 / 定向）的不动
	m = Meter{GroupFailed: true, ListingID: 7, FallbackListingID: 9}
	attributeGroupFailure(&m, []int64{3})
	if m.ListingID != 7 || m.Attribution != 0 {
		t.Fatalf("direct: %+v", m)
	}
}
