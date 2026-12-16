package gateway

import (
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestImmediatePause(t *testing.T) {
	w := newWorld(t)
	w.g.NoCacheAffinity = true
	w.g.snaps.ttl = time.Hour
	const model = "m-pause"
	first := w.simpleModel(model, "ok")
	w.simpleModel("m-backup", "ok")
	second := w.listing(listingSpec{Model: model, Seller: w.seller, Tier: enum.TierFallback})
	w.fe.add(model, second, "ok")
	_, secret, keyID := w.buyerKey(rich, keySpec{})
	call := func(name string, status int) {
		t.Helper()
		r := w.do("POST", "/v1/chat/completions", chatBody(name, nil), bearer(secret))
		if r.Status != status {
			t.Fatalf("model %s: %d %s", name, r.Status, r.Body)
		}
	}
	call(model, 200)
	if w.fe.last().Model != model {
		t.Fatal("expected group routing before pause")
	}
	// 走运营强制暂停的状态迁移，保留未过期的快照，不消费引擎同步任务。
	tx, err := w.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(w.ctx)
	l, err := asset.GetListing(w.ctx, tx, first.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := asset.Transition(w.ctx, tx, l, asset.Move{
		To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedByOperator,
		PauseReason: enum.PauseOperator, Action: "listing.force_pause",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	call(model+"@"+first.Short, 503)
	if len(w.fe.requests()) != 1 {
		t.Fatal("paused listing reached engine")
	}
	// 指定自定义路线，不允许回退时拒绝。允许回退时直达健康部署，跳过暂停不占第一次尝试。
	w.setRoutes(keyID, model, "none", rt{first, 1, 100})
	call(model, 503)
	w.setRoutes(keyID, model, "smart", rt{first, 1, 100})
	call(model, 200)
	if len(w.fe.requests()) != 2 || w.fe.last().Model != second.Ext {
		t.Fatal("expected one live custom fallback")
	}
	if ms := w.meters(w.fe.last().Header.Get("x-litellm-call-id")); len(ms) != 1 || num(ms[0]["attempt"]) != 0 {
		t.Fatalf("unexpected fallback attempts: %+v", ms)
	}
	w.exec(`UPDATE api_keys SET custom_routes = '[]' WHERE id = $1`, keyID)
	// 快照刷新前后都必须定向剩余挂牌。按组调用仍可能命中引擎中尚未同步的旧部署。
	for _, refresh := range []bool{false, true} {
		if refresh {
			w.g.snaps.Invalidate()
		}
		n := len(w.fe.requests())
		call(model, 200)
		if len(w.fe.requests()) != n+1 || w.fe.last().Model != second.Ext {
			t.Fatalf("expected only the live deployment, refresh=%t", refresh)
		}
	}
	w.exec(`UPDATE listings SET engine_state = $2 WHERE id = $1`, first.ID, enum.EngineBlocked)
	call(model, 200)
	if w.fe.last().Model != second.Ext {
		t.Fatal("engine replicas may still serve a paused deployment")
	}
	// 仅拦截名单变化，挂牌状态仍在售。
	w.exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason) VALUES ($1, $2, $3, 'test')`, ids.New(), enum.BlockListing, second.ID)
	call(model, 503)
	call(model+"@"+second.Short, 503)
	if len(w.fe.requests()) != 5 {
		t.Fatal("all blocked, engine must not be called")
	}
	w.setRoutesFB(keyID, model, []string{"m-backup"})
	call(model, 200)
	if len(w.fe.requests()) != 6 || w.fe.last().Model != "m-backup" {
		t.Fatal("expected configured backup model")
	}
}

func TestIndependentCallIDs(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-repeated-id", "ok")
	w.exec(`INSERT INTO seller_profiles (user_id, status, hold_days) VALUES ($1, 2, 8)`, w.seller)
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	h := bearer(secret)
	h["x-litellm-call-id"] = "req_shared"
	var calls []string
	for range 2 {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-repeated-id", nil), h)
		id := r.Header.Get("X-ST-Request-Id")
		if r.Status != 200 || id == "" || id == h["x-litellm-call-id"] || w.fe.last().Header.Get("x-litellm-call-id") != id {
			t.Fatalf("unexpected call %s, status %d", id, r.Status)
		}
		calls = append(calls, id)
	}
	if calls[0] == calls[1] {
		t.Fatal("independent requests must have different platform IDs")
	}
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	svc := billing.New(w.d)
	for _, want := range []int{2, 0} {
		if n, err := svc.PollMeters(w.ctx, 10); err != nil || n != want {
			t.Fatalf("poll: got %d, %v, want %d", n, err, want)
		}
	}
	var rows, distinct int
	var total, balance int64
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*), count(DISTINCT litellm_call_id), COALESCE(sum(buyer_cost),0)
		FROM usage_records WHERE user_id = $1 AND litellm_call_id = ANY($2) AND buyer_cost > 0`, uid, calls).
		Scan(&rows, &distinct, &total); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT cash_refundable FROM wallets WHERE user_id = $1`, uid).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || distinct != 2 || balance != rich-total {
		t.Fatalf("rows=%d, unique=%d, cost=%d, wallet delta=%d", rows, distinct, total, rich-balance)
	}
}
