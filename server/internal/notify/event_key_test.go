package notify

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/db"
)

// （实施细则 2.8）：EventKey 非空时站内信按 DedupeKey 合并，Webhook 按 EventKey 每次照发；新增的 37～39 是卖出侧事件。
func TestEventKeyAndUpstreamKinds(t *testing.T) {
	e := newEnv(t)
	uid, _ := e.user("13900000837")
	type call struct{ event, key string }
	var calls []call
	old := EventHook
	EventHook = func(_ context.Context, _ db.Querier, _ int64, event, key string, _ map[string]any) error {
		calls = append(calls, call{event, key})
		return nil
	}
	defer func() { EventHook = old }()
	send := func(ev string) int64 {
		id, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: KindListingRaiseBuyer, Title: "t", Body: "b", DedupeKey: "raise:lst_x:1",
			Event: "listing.price_raise", EventKey: ev})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if send("raise:prc_1") == 0 || send("raise:prc_2") != 0 {
		t.Fatal("message must merge by dedupe key")
	}
	if len(calls) != 2 || calls[0].key != "listing_price_raise:raise:prc_1" || calls[1].key != "listing_price_raise:raise:prc_2" {
		t.Fatalf("event calls %+v", calls)
	}
	// 没有 EventKey 时去重命中不推（原行为）
	if _, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: KindListingRaiseBuyer, Title: "t", Body: "b", DedupeKey: "raise:lst_x:1", Event: "listing.price_raise"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("no event key must not push on dedupe hit: %d", len(calls))
	}
	for _, k := range []Kind{KindUpstreamCost, KindUpstreamBalance, KindUpstreamLoss} {
		if !k.Valid() || k.Side() != SideSell {
			t.Fatalf("kind %d", k)
		}
	}
	if KindUpstreamCost.Code() != "upstream_cost_change" || KindUpstreamBalance.Code() != "upstream_balance_low" || KindUpstreamLoss.Code() != "upstream_cost_loss" {
		t.Fatal("codes")
	}
}
