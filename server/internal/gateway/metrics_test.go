package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func rejectedCount(reason string) float64 {
	return testutil.ToFloat64(rejected.WithLabelValues(reason))
}
func attemptCount(result string) float64 {
	return testutil.ToFloat64(upstreamAttempts.WithLabelValues(result))
}

func TestRejectReasons(t *testing.T) {
	cases := []struct {
		e    *apiErr
		want string
	}{
		{errNotFoundPath, "path_not_allowed"},
		{errModelNotFound, "model_rejected"},
		{errListingNotFound, "model_rejected"},
		{newErr(httpx.CodeRequestTooLarge, "请求体超过 4 MB 上限"), "body_too_large"}, // readBody 动态生成的
		{newErr(httpx.CodeInvalidRequest, "max_tokens 必须是正整数"), "invalid_request"},
		{errKeyInvalid, "key_invalid"},
		{errEngineKeyPending, "engine_key_not_ready"},
		{newErr(httpx.CodeRoutePreferenceConflict, "该 API Key 的来源偏好为「只用官方直连挂牌」，但指定的是中转挂牌"), "route_pref_conflict"}, // Key 级 / 请求头 / 项目来源新建的
	}
	for _, c := range cases {
		before := rejectedCount(c.want)
		countRejected(c.e)
		if got := rejectedCount(c.want) - before; got != 1 {
			t.Errorf("%v → %s: delta %v", c.e, c.want, got)
		}
	}
	// 每个固定错误都有原因（新增错误时提醒补表）；原因不含空格，是枚举
	for e, r := range rejectReasons {
		if r == "" || e == nil {
			t.Fatalf("bad reason entry %v %q", e, r)
		}
	}
}

func TestLiteLLMHeaderProbeCounted(t *testing.T) {
	before := rejectedCount("litellm_header")
	h := http.Header{}
	h.Set("Authorization", "Bearer x")
	countLiteLLMHeaders(h)
	h.Set("X-Litellm-Tags", "a")
	h.Set("x-litellm-call-id", "b")
	countLiteLLMHeaders(h) // 一个请求只计一次
	if got := rejectedCount("litellm_header") - before; got != 1 {
		t.Fatalf("litellm_header delta %v", got)
	}
}

func TestAttemptResult(t *testing.T) {
	cases := []struct {
		m        Meter
		override string
		want     string
	}{
		{Meter{StatusCode: 200}, "", "ok"},
		{Meter{StatusCode: 200, ErrorCode: "upstream_error"}, "", "stream_error"},
		{Meter{StatusCode: 499, ClientDisconnect: true}, "", "client_closed"},
		{Meter{StatusCode: 502}, "", "5xx"},
		{Meter{StatusCode: 429}, "", "429"},
		{Meter{StatusCode: 400}, "", "4xx"},
		{Meter{StatusCode: 502}, "timeout", "timeout"},
	}
	for _, c := range cases {
		if got := attemptResult(&c.m, c.override); got != c.want {
			t.Errorf("%+v %q: got %s want %s", c.m, c.override, got, c.want)
		}
	}
	if engineErrorResult(422, engine.GatewayError{BudgetExceeded: true}) != "budget" ||
		engineErrorResult(401, engine.GatewayError{Alert: true}) != "engine_key" ||
		engineErrorResult(503, engine.GatewayError{}) != "5xx" || engineErrorResult(404, engine.GatewayError{}) != "4xx" {
		t.Fatal("engineErrorResult")
	}
	if dialErrorResult(context.DeadlineExceeded) != "timeout" || dialErrorResult(errors.New("refused")) != "conn_error" {
		t.Fatal("dialErrorResult")
	}
}

func TestEngineOverheadFromHeaders(t *testing.T) {
	sum := func() (uint64, float64) {
		m := histSnapshot(t)
		return m.count, m.sum
	}
	c0, s0 := sum()
	h := http.Header{}
	observeEngineOverhead(h, time.Second) // 没有计时头：不记
	h.Set("x-litellm-response-duration-ms", "None")
	h.Set("x-litellm-overhead-duration-ms", "None")
	observeEngineOverhead(h, time.Second) // 引擎回了 "None"：不记
	if c, _ := sum(); c != c0 {
		t.Fatalf("observed without timing headers")
	}
	h.Set("x-litellm-response-duration-ms", "900")
	h.Set("x-litellm-overhead-duration-ms", "30")
	observeEngineOverhead(h, time.Second) // 1000 − (900 − 30) = 130 毫秒
	c1, s1 := sum()
	if c1 != c0+1 || s1-s0 < 0.1299 || s1-s0 > 0.1301 {
		t.Fatalf("overhead: count %d→%d sum delta %v", c0, c1, s1-s0)
	}
}

type histVals struct {
	count uint64
	sum   float64
}

func histSnapshot(t *testing.T) histVals {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(engineOverhead)
	mfs, err := reg.Gather()
	if err != nil || len(mfs) != 1 {
		t.Fatalf("gather: %v %d", err, len(mfs))
	}
	h := mfs[0].GetMetric()[0].GetHistogram()
	return histVals{count: h.GetSampleCount(), sum: h.GetSampleSum()}
}

func TestTTFTProtocolLabel(t *testing.T) {
	observeTTFT(enum.CallMessages, 1500)
	observeTTFT(enum.CallChat, 200)
	if testutil.CollectAndCount(ttft) != 2 { // 只有 chat、messages 两条序列
		t.Fatalf("ttft series %d", testutil.CollectAndCount(ttft))
	}
}

// 每个推理请求在网关热路径上新增的指标开销（典型请求头、一次成功尝试、TTFT、引擎开销）。
func BenchmarkGatewayRequestMetrics(b *testing.B) {
	h := http.Header{}
	for _, k := range []string{"Authorization", "Content-Type", "Accept", "User-Agent", "X-Real-Ip", "X-Forwarded-For", "Anthropic-Version"} {
		h.Set(k, "v")
	}
	eh := http.Header{}
	eh.Set("x-litellm-response-duration-ms", "812.5")
	eh.Set("x-litellm-overhead-duration-ms", "3.1")
	m := &Meter{StatusCode: 200}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			countLiteLLMHeaders(h)
			observeEngineOverhead(eh, 830*time.Millisecond)
			attemptsByResult.Inc(attemptResult(m, ""))
			observeTTFT(enum.CallChat, 120)
		}
	})
}
