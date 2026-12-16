package market

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
)

func TestWatchAlertMath(t *testing.T) {
	for _, tc := range []struct {
		before, after int64
		pct           int
		want          bool
	}{
		{100, 99, 1, true}, {101, 100, 1, false}, {101, 99, 1, true}, {0, 0, 1, false}, {100, 101, 1, false},
		{501, 1, 100, false}, {501, 0, 100, true}, {math.MaxInt64, math.MaxInt64 / 2, 50, true},
		{math.MaxInt64, math.MaxInt64/2 + 1, 50, false},
	} {
		if got := meetsDrop(tc.before, tc.after, tc.pct); got != tc.want {
			t.Errorf("%+v got %v", tc, got)
		}
	}
	if watchPrice(0) != "¥0" || watchPrice(2_000_025) != "¥2.000025" {
		t.Fatal("显示精度丢失")
	}
	pref := watchPreferences{Supply: true, Drop: true, Percent: 1}
	old := watchPoint{Available: true, Minimum: 100, Weights: DefaultWeights}
	for _, next := range []watchPoint{{}, {Available: true}, {Available: true, Minimum: 50, Weights: Weights{In: 1, Out: 3}}} {
		if m := watchMessage(pref, "a", old, next); m.Kind != 0 {
			t.Fatalf("无可比价格或权重改变不应通知 %+v", m)
		}
	}
	// 平台采购的挂牌，平台和实际资产所有人均不能自购。
	offers := watchOffers{weights: DefaultWeights, byModel: map[string][]watchOffer{"m": {{seller: 1, owner: 2, clean: true, price: 100}}}}
	if offers.point("m", 1).Available || offers.point("m", 2).Available || !offers.point("m", 3).Available {
		t.Fatal("自营挂牌归属")
	}
}

type watchWorld struct {
	*world
	t   *testing.T
	ctx context.Context
}

func newWatchWorld(t *testing.T) watchWorld {
	w := build(t)
	return watchWorld{w, t, testfx.UserCtx(context.Background(), w.buyer)}
}

func (w watchWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.d.DB.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w watchWorld) change(uid int64, merge bool, codes ...string) {
	w.t.Helper()
	r := post(w.t, w.h.putWatchlist, testfx.UserCtx(context.Background(), uid), nil, map[string]any{"model_codes": codes, "merge": merge})
	if r.Code != 200 {
		w.t.Fatalf("watch %d: %s", r.Code, r.Raw)
	}
}

func (w watchWorld) prefs(supply, drop bool, pct int) {
	w.t.Helper()
	r := post(w.t, w.h.putWatchAlerts, w.ctx, nil, watchPreferences{Supply: supply, Drop: drop, Percent: pct})
	if r.Code != 200 || r.Body["supply_enabled"] != supply || r.Body["drop_enabled"] != drop || num(r.Body["drop_percent"]) != int64(pct) {
		w.t.Fatalf("set %d: %s", r.Code, r.Raw)
	}
}

func (w watchWorld) run() {
	w.t.Helper()
	if err := w.agg.WatchAlertsJob(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

func (w watchWorld) count(uid int64, kind notify.Kind, want int) {
	w.t.Helper()
	var n int
	if err := w.d.DB.QueryRow(w.ctx, `SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2`, uid, int16(kind)).Scan(&n); err != nil || n != want {
		w.t.Fatalf("%s count=%d want=%d err=%v", kind.Code(), n, want, err)
	}
}

func TestWatchAlertSettings(t *testing.T) {
	w := newWatchWorld(t)
	get := func(ctx context.Context) resp { return call(t, w.h.getWatchAlerts, ctx, "/", nil, nil) }
	if get(context.Background()).Code != 401 || post(t, w.h.putWatchAlerts, context.Background(), nil, map[string]any{}).Code != 401 {
		t.Fatal("guest")
	}
	d := get(w.ctx)
	if d.Code != 200 || d.Body["supply_enabled"] != true || d.Body["drop_enabled"] != true || num(d.Body["drop_percent"]) != 1 {
		t.Fatal(d.Raw)
	}
	for _, bad := range []map[string]any{
		{"supply_enabled": false, "drop_percent": 1},
		{"drop_enabled": true, "drop_percent": 5},
		{"drop_enabled": true, "supply_enabled": true, "drop_percent": 0},
		{"drop_enabled": false, "supply_enabled": true, "drop_percent": 101},
		{"drop_enabled": false, "supply_enabled": true, "drop_percent": 1.1},
	} {
		if r := post(t, w.h.putWatchAlerts, w.ctx, nil, bad); r.Code != 400 {
			t.Fatalf("invalid %d: %s", r.Code, r.Raw)
		}
	}
	w.prefs(false, true, 8)
	w.change(w.buyer, true, "gpt-4o")
	if p := get(w.ctx); p.Body["supply_enabled"] != false || num(p.Body["drop_percent"]) != 8 {
		t.Fatal(p.Raw)
	}
	if get(testfx.UserCtx(context.Background(), w.s1)).Body["supply_enabled"] != true {
		t.Fatal("account isolation")
	}
	for _, job := range Jobs(w.d) {
		if job.Name == "market.watch_alerts" && job.Proc == app.ProcWorker && job.Every == time.Minute && job.Run != nil {
			return
		}
	}
	t.Fatal("missing worker")
}

func TestWatchAlertSupply(t *testing.T) {
	w := newWatchWorld(t)
	w.change(w.buyer, false, "qwen-max")
	w.change(w.s1, false, "qwen-max")
	asset := testfx.Asset(t, w.d.DB, w.s1, "测试", "new.example.com", false)
	id, _ := testfx.Listing(t, w.d.DB, asset, testfx.ListingOpt{Model: "qwen-max", PriceIn: 2_000_000, PriceOut: 6_000_000, PriceFrom: w.now.Add(time.Minute)})
	w.run() // 未来价格
	w.d.Clock.(*clock.Fake).Advance(time.Minute)
	w.exec(`UPDATE listings SET verify_status=$2 WHERE id=$1`, id, enum.VerifyRechecking)
	w.run()
	w.exec(`UPDATE listings SET verify_status=$2,overhead_bearer=$3 WHERE id=$1`, id, enum.VerifyVerified, enum.OverheadBuyer)
	w.exec(`UPDATE models_catalog SET status=$1 WHERE model_code='qwen-max'`, enum.CatalogDisabled)
	w.run()
	w.count(w.buyer, notify.KindWatchSupply, 0)
	w.exec(`UPDATE models_catalog SET status=$1 WHERE model_code='qwen-max'`, enum.CatalogEnabled)
	// 合并不覆盖未处理的恢复，改变降幅只重建价格基准。
	w.change(w.buyer, true, "gpt-4o")
	w.prefs(true, true, 10)
	w.run()
	w.run()
	w.count(w.buyer, notify.KindWatchSupply, 1)
	w.count(w.s1, notify.KindWatchSupply, 0)
	w.exec(`UPDATE listings SET overhead_bearer=$2 WHERE id=$1`, id, enum.OverheadSeller)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
	w.exec(`UPDATE listing_prices SET canceled_at=now() WHERE listing_id=$1`, id)
	w.run()
	w.exec(`UPDATE listing_prices SET canceled_at=NULL WHERE listing_id=$1`, id)
	w.run()
	w.count(w.buyer, notify.KindWatchSupply, 2)
	w.change(w.buyer, false, "gpt-4o")
	w.exec(`UPDATE listing_prices SET price_in=1000,price_out=1000 WHERE listing_id=$1`, id)
	w.run()
	w.change(w.buyer, true, "qwen-max")
	w.run()
	w.count(w.buyer, notify.KindWatchSupply, 2)
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
}

func TestWatchAlertPrice(t *testing.T) {
	w := newWatchWorld(t)
	w.change(w.buyer, false, "gpt-4o")
	w.change(w.s1, false, "gpt-4o")
	w.prefs(false, true, 10)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
	set := func(price int64) {
		w.exec(`UPDATE listing_prices SET price_in=$2,price_out=$2 WHERE listing_id=$1`, w.lA, price)
	}
	set(28_000_000) // 30 → 28，低于门槛，下一次按 28 计算
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
	set(25_200_000)
	w.prefs(true, true, 10)
	w.run()
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 1)
	w.count(w.s1, notify.KindWatchPriceDrop, 0)
	var body, target string
	if err := w.d.DB.QueryRow(w.ctx, `SELECT body,target FROM messages WHERE user_id=$1 AND kind=$2`, w.buyer, int16(notify.KindWatchPriceDrop)).Scan(&body, &target); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "¥28 降至 ¥25.2") || target != "/hall/gpt-4o?view=market" {
		t.Fatal(body, target)
	}
	w.prefs(false, false, 10)
	set(10_000_000)
	w.run()
	w.prefs(true, true, 5)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 1)
	set(5_000_000)
	w.prefs(true, true, 6)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 1)
	// B 的预告已经生效，即使 current_price_id 还没有切换也必须按新价处理。
	w.d.Clock.(*clock.Fake).Advance(time.Hour)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 2)
	w.count(w.s1, notify.KindWatchPriceDrop, 1)
	w.count(w.buyer, notify.KindWatchSupply, 0)
}

func TestWatchAlertRetryAndConcurrency(t *testing.T) {
	w := newWatchWorld(t)
	w.change(w.buyer, false, "gpt-4o")
	w.exec(`UPDATE listing_prices SET price_in=100,price_out=100 WHERE listing_id=$1`, w.lA)
	// 模拟事务中断，发信与基准都须回滚。
	w.exec(`ALTER TABLE user_watchlists ADD CONSTRAINT reject_snapshot CHECK(false) NOT VALID`)
	if err := w.agg.WatchAlertsJob(w.ctx); err == nil {
		t.Fatal("expected snapshot error")
	}
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
	w.exec(`ALTER TABLE user_watchlists DROP CONSTRAINT reject_snapshot`)
	done := make(chan error, 4)
	for i := 0; i < cap(done); i++ {
		go func() { done <- w.agg.WatchAlertsJob(w.ctx) }()
	}
	for i := 0; i < cap(done); i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	w.count(w.buyer, notify.KindWatchPriceDrop, 1)
	w.exec(`UPDATE users SET status=$2 WHERE id=$1`, w.buyer, enum.UserDisabled)
	w.exec(`UPDATE listing_prices SET price_in=0,price_out=0 WHERE listing_id=$1`, w.lA)
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 1)
}

func TestWatchAlertExistingWatchlists(t *testing.T) {
	w := newWatchWorld(t)
	w.exec(`INSERT INTO users(id,phone) SELECT i,'13980'||lpad(i::text,6,'0') FROM generate_series(1,$1::int)i`, watchBatchSize+1)
	w.exec(`INSERT INTO user_watchlists(user_id,model_codes) SELECT i,ARRAY['gpt-4o'] FROM generate_series(1,$1::int)i`, watchBatchSize+1)
	w.run()
	w.count(1, notify.KindWatchSupply, 0)
	w.count(watchBatchSize+1, notify.KindWatchSupply, 0)
	w.exec(`UPDATE listing_prices SET price_in=100,price_out=100 WHERE listing_id=$1`, w.lA)
	w.run()
	w.run()
	w.count(1, notify.KindWatchPriceDrop, 1)
	w.count(watchBatchSize+1, notify.KindWatchPriceDrop, 1)
}

func TestWatchAlertIncrementalSync(t *testing.T) {
	w := newWatchWorld(t)
	w.change(w.buyer, false, "gpt-4o")
	// 两台设备从相同列表出发，一台新增 qwen-max，另一台取消 gpt-4o。
	w.change(w.buyer, true, "qwen-max")
	bad := post(t, w.h.putWatchlist, w.ctx, nil, map[string]any{"remove_codes": []string{"qwen-max"}})
	if bad.Code != 400 {
		t.Fatalf("未指定合并不应清空自选: %s", bad.Raw)
	}
	for i := 0; i < 2; i++ {
		r := post(t, w.h.putWatchlist, w.ctx, nil, watchlistReq{Merge: true, RemoveCodes: []string{" gpt-4o "}})
		if r.Code != 200 {
			t.Fatal(r.Raw)
		}
		got := r.Body["model_codes"].([]any)
		if len(got) != 1 || got[0] != "qwen-max" {
			t.Fatal(got)
		}
	}
	w.exec(`UPDATE listing_prices SET price_in=100,price_out=100 WHERE listing_id=$1`, w.lA)
	asset := testfx.Asset(t, w.d.DB, w.s1, "测试", "added.example.com", false)
	testfx.Listing(t, w.d.DB, asset, testfx.ListingOpt{Model: "qwen-max", PriceIn: 2_000_000, PriceOut: 6_000_000})
	w.run()
	w.count(w.buyer, notify.KindWatchPriceDrop, 0)
	w.count(w.buyer, notify.KindWatchSupply, 1)
	w.change(w.buyer, false)
	w.run()
	var n int
	if err := w.d.DB.QueryRow(w.ctx, `SELECT count(*) FROM user_watchlists WHERE user_id=$1 AND cardinality(model_codes)=0 AND alert_snapshot->'models'='{}'::jsonb`, w.buyer).Scan(&n); err != nil || n != 1 {
		t.Fatalf("清空自选后历史基准未清除 %v", err)
	}
}
