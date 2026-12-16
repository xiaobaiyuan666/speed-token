package report

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestWatchOutcomes(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := context.Background()
	const endpoint = "/api/admin/market-supply/watch-outcomes"
	if call(t, f.h.adminWatchOutcomes, ctx, endpoint).Code != 401 || call(t, f.h.adminWatchOutcomes, testfx.StaffCtx(ctx, 7, enum.RoleFinance), endpoint).Code != 403 {
		t.Fatal("market permissions")
	}
	get := func(role int16) watchOutcomeReport {
		t.Helper()
		r := call(t, f.h.adminWatchOutcomes, testfx.StaffCtx(ctx, 7, role), endpoint)
		var out watchOutcomeReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || !out.AsOf.Equal(f.now) || !out.Cutoff.Equal(f.now.Add(-168*time.Hour)) || !out.From.Equal(f.now.Add(-37*24*time.Hour)) || out.Items == nil {
			t.Fatalf("report %d %s", r.Code, r.Raw)
		}
		for _, hidden := range []string{"user_id", "listing_id", "dedupe_key", "buyer_cost", "read_at", "request_id", "@private"} {
			if strings.Contains(r.Raw, hidden) {
				t.Fatalf("unexpected %s", hidden)
			}
		}
		return out
	}
	if len(get(enum.RoleSuper).Items) != 0 {
		t.Fatal("expected empty report")
	}
	const supply = notify.KindWatchSupply
	const drop = notify.KindWatchPriceDrop
	const day = 24 * time.Hour
	const code = "vendor/model:v2"
	b, c := testfx.User(t, p), testfx.User(t, p)
	notifyAt := func(uid int64, kind notify.Kind, model string, after time.Duration) {
		t.Helper()
		id := ids.New()
		// 与显示文案、已读状态和跳转地址无关。
		key := fmt.Sprintf("watch:%d:%s", id, model)
		if model == "" {
			key = "unrelated:1:model"
		}
		if _, err := p.Exec(ctx, `INSERT INTO messages(id,user_id,kind,title,body,created_at,read_at,dedupe_key)
        VALUES ($1,$2,$3,'@private','@private',$4,$5,$6)`, id, uid, int16(kind), f.now.Add(after), f.now, key); err != nil {
			t.Fatal(err)
		}
	}
	use := func(uid int64, model string, after time.Duration, key, cost int64) {
		t.Helper()
		testfx.UsageRecord(t, p, testfx.Usage{UserID: uid, KeyID: key, Model: model, ListingID: f.lA, SellerID: f.seller, At: f.now.Add(after), BuyerCost: cost, Income: cost})
	}
	// 一次扣费只落到最近一条同模型提醒。跨 Key 与跨模型各自去重。
	notifyAt(f.buyer, supply, code, -10*day)
	notifyAt(f.buyer, drop, code, -9*day)
	notifyAt(f.buyer, drop, code, -8*day)
	use(f.buyer, code, -8*day, f.key, 15)
	use(f.buyer, code, -8*day+time.Hour, f.key2, 30)
	notifyAt(f.buyer, supply, "gpt-4o", -8*day)
	use(f.buyer, "gpt-4o", -5*day, f.key, 25)
	// 恰好满 7 日的提醒计入完整窗口。其后收到的另一类提醒仍参与确定归属。
	notifyAt(b, supply, code, -7*day)
	notifyAt(b, drop, code, -3*time.Hour)
	use(b, code, -time.Hour, 0, 20)
	notifyAt(c, supply, code, -10*day)
	use(c, code, -3*day, 0, 12) // 恰好满 168 小时
	use(c, code, -11*day, 0, 11)
	use(c, "vendor/model", -9*day, 0, 11)
	use(c, code, -6*day, 0, 0)
	use(c, code, time.Hour, 0, 10)
	notifyAt(c, drop, "", -5*day)
	notifyAt(c, drop, "outside", -37*day)
	notifyAt(c, supply, "future", time.Hour)
	notifyAt(c, notify.Kind(90), "gpt-4o", -9*day)
	// 自买和自供代售即使产生扣费也不贡献人数。
	notifyAt(f.seller, drop, "gpt-4o", -2*day)
	use(f.seller, "gpt-4o", -day, 0, 18)
	asset := testfx.Asset(t, p, f.seller, "自供", "my.example", false)
	id := testfx.UsageRecord(t, p, testfx.Usage{UserID: f.seller, SellerID: f.selfOp, ListingID: f.lB, Model: "gpt-4o", At: f.now.Add(-day), BuyerCost: 20, Income: 20})
	if _, err := p.Exec(ctx, `UPDATE usage_records SET asset_id=$1 WHERE id=$2`, asset, id); err != nil {
		t.Fatal(err)
	}
	out := get(enum.RoleOperator)
	check := func(observing bool, kind, model string, msg, n, buyers int64) {
		t.Helper()
		for _, r := range out.Items {
			if r.Observing == observing && r.Kind == kind && r.Model == model {
				if r.Messages != msg || r.Recipients != n || r.Buyers != buyers {
					t.Fatalf("got %+v, want %d/%d/%d", r, msg, n, buyers)
				}
				return
			}
		}
		t.Fatalf("missing %v %s %s: %+v", observing, kind, model, out)
	}
	check(false, "all", "", 6, 3, 1)
	check(false, "all", code, 5, 3, 1)
	check(false, "watch_supply", code, 3, 3, 0)
	check(false, "watch_supply", "", 4, 3, 1)
	check(false, "watch_price_drop", code, 2, 1, 1)
	check(true, "all", "", 2, 2, 1)
	check(true, "watch_price_drop", "gpt-4o", 1, 1, 0)
	check(true, "watch_price_drop", code, 1, 1, 1)
}
