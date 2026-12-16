package gateway

import (
	"net/http"
	"strings"
	"testing"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/dispute"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 连接正常关闭未必意味着输出完成。发出任何内容后都不能再切换上游。
func TestStreamEndMissingTerminal(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-chat", "early-eof")
	w.simpleModel("m-choice", "choice-eof")
	w.simpleModel("m-short", "reason-only")
	w.simpleModel("m-few", "ok")
	w.model(modelSpec{Code: "m-native", MaxOutput: 4096})
	w.nativeListing("m-native", "early-eof")
	w.model(modelSpec{Code: "m-msg", MaxOutput: 4096})
	l := w.listing(listingSpec{Model: "m-msg", Seller: w.seller, Protocol: enum.ProtocolAnthropic})
	w.fe.add("m-msg", l, "early-eof")
	_, key, _ := w.buyerKey(rich, keySpec{})
	stream := map[string]any{"stream": true}
	for _, tc := range []struct {
		path    string
		body    map[string]any
		failure string
	}{
		{"/v1/chat/completions", chatBody("m-chat", stream), "upstream_error"},
		{"/v1/chat/completions", chatBody("m-choice", stream), "upstream_error"},
		{"/v1/chat/completions", chatBody("m-short", map[string]any{"stream": true, "n": 2}), "upstream_error"},
		{"/v1/chat/completions", chatBody("m-few", map[string]any{"stream": true, "n": 2}), "upstream_error"},
		{"/v1/messages", msgBody("m-msg", stream), "event: error"},
		{"/v1/responses", rspBody("m-chat", stream), "response.failed"},
		{"/v1/responses", rspBody("m-native", stream), "response.failed"},
	} {
		r := w.do("POST", tc.path, tc.body, bearer(key))
		if r.Status != 200 || !strings.Contains(r.Body, tc.failure) || strings.Contains(r.Body, "response.completed") || strings.Contains(r.Body, "[DONE]") {
			t.Errorf("%v: expected terminal failure, got %d %.100s", tc.body["model"], r.Status, r.Body)
		}
		ms := w.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["error_code"] != "upstream_error" || ms[0]["content_forwarded"] != true || num(ms[0]["status_code"]) != 200 {
			t.Errorf("%v: truncated stream misclassified", tc.body["model"])
		}
	}
}

func TestStreamEndBeforeFirstChunkAndExplicitStop(t *testing.T) {
	w := newWorld(t)
	const model = "m-empty"
	l := w.simpleModel(model, "empty-stream")
	stop := w.listing(listingSpec{Model: model, Seller: w.user()})
	w.fe.add(model, stop, "usage-eof")
	_, key, _ := w.buyerKey(rich, keySpec{})
	h := bearer(key)
	call := func(name string) resp {
		return w.do("POST", "/v1/chat/completions", chatBody(model+"@"+name, map[string]any{"stream": true}), h)
	}
	if r := call(l.Short); r.Status != 502 || len(w.fe.requests()) != 1 {
		t.Fatalf("empty SSE: %d %.120s", r.Status, r.Body)
	}
	h["X-ST-Fallback"] = "smart"
	r := call(l.Short)
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if r.Status != 200 || w.listingOf(r) != stop.Short || !strings.Contains(r.Body, "finish_reason") || strings.Contains(r.Body, "upstream_error") || len(ms) != 2 || num(ms[0]["status_code"]) != 502 || num(ms[1]["status_code"]) != 200 {
		t.Fatalf("empty stream fallback: %d %s %d %.120s", r.Status, w.listingOf(r), len(ms), r.Body)
	}
}

// 模拟上游未返回 usage 就断开，超时补录仍只入账一次，且买家能按同一请求号核对。
func TestStreamEndReconcilesOnce(t *testing.T) {
	w := newWorld(t)
	mux := http.NewServeMux()
	register(mux, w.d, w.g)
	dispute.Register(mux, w.d)
	w.h = httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)
	const model = "m-cut-bill"
	l := w.simpleModel(model, "early-eof")
	w.exec(`INSERT INTO seller_profiles (user_id,status,hold_days) VALUES ($1,2,8)`, w.seller)
	uid, key, _ := w.buyerKey(rich, keySpec{})
	ck, _ := w.session(uid)
	other := w.listing(listingSpec{Model: model, Seller: w.user()})
	w.fe.add(model, other, "ok")
	h := bearer(key)
	h["X-ST-Fallback"] = "smart"
	r := w.do("POST", "/v1/chat/completions", chatBody(model+"@"+l.Short, map[string]any{"stream": true}), h)
	if r.Status != 200 || !strings.Contains(r.Body, "upstream_error") || len(w.fe.requests()) != 1 {
		t.Fatal(r.Status, w.fe.models())
	}
	request := r.Header.Get("X-ST-Request-Id")
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	svc := billing.New(w.d)
	if n, err := svc.PollMeters(w.ctx, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	w.exec(`UPDATE usage_pending SET deadline=now()-interval '1 minute' WHERE call_id=$1`, request)
	for _, want := range []int{1, 0} {
		if n, err := svc.ProcessPending(w.ctx, 10); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	var n int
	var amount, balance int64
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*),coalesce(sum(buyer_cost),0) FROM usage_records WHERE user_id=$1 AND error_code='upstream_error' AND status_code=200 AND is_stream`, uid).Scan(&n, &amount); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT cash_refundable FROM wallets WHERE user_id=$1`, uid).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if n != 1 || amount <= 0 || balance != rich-amount {
		t.Fatal(n, amount, balance)
	}
	check := w.console("GET", "/api/console/buy/charge-checks", nil, ck, "")
	if check.Status != 200 || !strings.Contains(check.Body, request) || !strings.Contains(check.Body, "stream_interrupted") {
		t.Fatalf("review: %d %.400s", check.Status, check.Body)
	}
}
