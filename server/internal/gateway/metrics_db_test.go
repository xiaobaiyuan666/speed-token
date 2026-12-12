package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/metrics"
)

// 网关埋点的端到端核对（假引擎 + 开发库）：成功、流式、上游 5xx、白名单外路径、x-litellm 头、模型被拒、引擎 Key 未就绪。
// 指标是包级变量，与其他测试共享，只比较增量。
func TestGatewayMetricsEndToEnd(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-met-ok", "ok")
	w.simpleModel("m-met-500", "e500")
	_, secret, _ := w.buyerKey(rich, keySpec{})

	ok0, e5, ttftChat0, ttftMsg0 := attemptCount("ok"), attemptCount("5xx"), histCount(t, "chat"), histCount(t, "messages")
	over0 := histSnapshot(t).count
	path0, hdr0, model0, nr0 := rejectedCount("path_not_allowed"), rejectedCount("litellm_header"), rejectedCount("model_rejected"),
		testutil.ToFloat64(engineKeyNotReady)

	hdr := bearer(secret)
	hdr["x-litellm-tags"] = "probe"
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-met-ok", nil), hdr); r.Status != 200 {
		t.Fatalf("ok: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-met-ok", map[string]any{"stream": true}), bearer(secret)); r.Status != 200 {
		t.Fatalf("stream: %d", r.Status)
	}
	if r := w.do("POST", "/v1/messages", msgBody("m-met-ok", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("messages: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-met-500", nil), bearer(secret)); r.Status != 502 {
		t.Fatalf("e500: %d", r.Status)
	}
	if r := w.do("POST", "/v1/audio/speech", `{}`, bearer(secret)); r.Status != 404 {
		t.Fatalf("whitelist: %d", r.Status)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("no-such-model", nil), bearer(secret)); r.Status != 404 {
		t.Fatalf("model: %d", r.Status)
	}
	uid := w.user()
	w.wallet(uid, rich, 0)
	nk, _ := w.key(uid, keySpec{})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-met-ok", nil), bearer(nk)); r.Status != 503 {
		t.Fatalf("not ready: %d", r.Status)
	}

	check := func(name string, got, want float64) {
		t.Helper()
		if got != want {
			t.Errorf("%s: delta %v, want %v", name, got, want)
		}
	}
	check("attempts ok", attemptCount("ok")-ok0, 3)
	check("attempts 5xx", attemptCount("5xx")-e5, 1)
	check("ttft chat", histCount(t, "chat")-ttftChat0, 2)
	check("ttft messages", histCount(t, "messages")-ttftMsg0, 1)
	check("engine overhead", float64(histSnapshot(t).count-over0), 3)
	check("path_not_allowed", rejectedCount("path_not_allowed")-path0, 1)
	check("litellm_header", rejectedCount("litellm_header")-hdr0, 1)
	check("model_rejected", rejectedCount("model_rejected")-model0, 1)
	check("engine key not ready", testutil.ToFloat64(engineKeyNotReady)-nr0, 1)
	if v := testutil.ToFloat64(activeStreams); v != 0 {
		t.Errorf("active streams after all requests done: %v", v)
	}
	// 标签里不出现 Key、用户、挂牌、模型名
	out := gatherText(t)
	for _, leak := range []string{secret, "usr_", "lst_", "m-met-ok", "no-such-model"} {
		if strings.Contains(out, leak) {
			t.Fatalf("label leaked %q", leak)
		}
	}
}

func histCount(t *testing.T, protocol string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(ttft)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "protocol" && lp.GetValue() == protocol {
					return float64(m.GetHistogram().GetSampleCount())
				}
			}
		}
	}
	return 0
}

func gatherText(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler(metrics.NewRegistry(Collectors()...)).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("gather %d", rec.Code)
	}
	return rec.Body.String()
}
