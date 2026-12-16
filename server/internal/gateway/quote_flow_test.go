package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/playground"
)

// 从公开报价进入在线体验，经过真实控制台鉴权、进程内网关和 SSE 转发。只替换外部模型引擎。
func TestQuoteMarketToPlayground(t *testing.T) {
	w := newWorld(t)
	mux := http.NewServeMux()
	register(mux, w.d, w.g)
	market.Register(mux, w.d)
	playground.Register(mux, w.d)
	w.h = httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)
	w.g.snaps.ttl = time.Hour
	const model = "m-quote-flow"
	l := w.simpleModel(model, "ok")
	w.exec(`INSERT INTO seller_profiles (user_id,status,hold_days) VALUES ($1,2,8)`, w.seller)
	uid, _, _ := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	r := w.console("POST", "/api/console/playground/key", map[string]bool{"disclosure_ack": true}, ck, csrf)
	if r.Status != 200 {
		t.Fatalf("enable: %d %s", r.Status, r.Body)
	}
	quote := func() string {
		t.Helper()
		r := w.console("GET", "/api/market/models/"+model+"/quotes", nil, ck, "")
		var body struct {
			Items []market.Quote `json:"items"`
		}
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &body) != nil || len(body.Items) != 1 || body.Items[0].PriceID == "" {
			t.Fatalf("market: %d %s", r.Status, r.Body)
		}
		return body.Items[0].PriceID
	}
	ask := func(version string) string {
		t.Helper()
		r := w.console("POST", "/api/console/playground/chat", map[string]any{
			"model": model + "@" + l.Short, "expected_price_id": version, "messages": []map[string]string{{"role": "user", "content": "test"}},
		}, ck, csrf)
		if r.Status != 200 {
			t.Fatalf("chat: %d %s", r.Status, r.Body)
		}
		return r.Body
	}
	old := quote()
	updated := ids.Format(ids.ListingPrice, w.switchPrice(l, time.Now().Add(-time.Second), 4_000_000, 8_000_000))
	if body := ask(old); !strings.Contains(body, `"code":"quote_changed"`) || !strings.Contains(body, `"status":409`) || len(w.fe.requests()) != 0 {
		t.Fatal(body, w.fe.models())
	}
	// 用户查看单条挂牌时使旧缓存失效，随后重新核价。
	if r := w.console("GET", "/api/market/listings/"+l.Short, nil, ck, ""); r.Status != 200 {
		t.Fatal(r.Status, r.Body)
	}
	if current := quote(); current != updated {
		t.Fatal(current, updated)
	}
	if body := ask(updated); !strings.Contains(body, "event: done") || !strings.Contains(body, `"est_cost_micros":208`) || len(w.fe.requests()) != 1 {
		t.Fatal(body, w.fe.models())
	}
	// 旧价拒绝和新价转发分别留痕，只应有一笔扣费。再次拉取计量也不能重复扣。
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	svc := billing.New(w.d)
	for _, want := range []int{2, 0} {
		if n, err := svc.PollMeters(w.ctx, 10); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	var n int
	var amount, pid, balance int64
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*),sum(buyer_cost),min(price_id) FROM usage_records WHERE user_id=$1 AND buyer_cost>0`, uid).Scan(&n, &amount, &pid); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT cash_refundable FROM wallets WHERE user_id=$1`, uid).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if n != 1 || amount != 208 || ids.Format(ids.ListingPrice, pid) != updated || balance != rich-amount {
		t.Fatal(n, amount, pid, balance)
	}
}
