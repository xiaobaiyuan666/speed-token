package gateway

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/metrics"
)

// 网关指标。只在 api 进程注册（Collectors）。
// 热路径只用预先取好的子指标或 LabelCache（标签值都是代码里的有限枚举），不拼字符串、不分配。
// 只加埋点，不改计量与转发逻辑。

var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 8, 13, 20, 30, 60, 120}

var (
	ttft = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_gateway_ttft_seconds",
		Help:    "首字延迟：流式为第一个有内容的分片，非流式为收到引擎响应头（从网关收到请求起算，含网关重试）。",
		Buckets: latencyBuckets,
	}, []string{"protocol"})
	ttftChat     = ttft.WithLabelValues("chat")
	ttftMessages = ttft.WithLabelValues("messages")

	activeStreams = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "st_gateway_active_streams",
		Help: "正在向买家转发的流式响应数。",
	})

	engineOverhead = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "st_gateway_engine_overhead_seconds",
		Help: "引擎开销：网关收到请求到拿到引擎响应头的时长 − 上游耗时（引擎响应头 x-litellm-response-duration-ms − x-litellm-overhead-duration-ms）；" +
			"引擎没回这两个头时不记。只记成功的尝试。",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.15, 0.2, 0.3, 0.5, 1, 2, 5},
	})

	lineCooldownEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_gateway_line_cooldown_total",
		Help: "网关被动冷却事件：open 连续故障、limited 上游限流、bypass 有合规备选时避开、trial 恢复尝试、recovered 成功恢复、reopen 再次冷却、local 共享状态不可用、full 共享容量已满。trial_success 为试回成功、trial_failed 为试回失败、trial_released 为中立释放、relapse 为恢复后两分钟内复发。",
	}, []string{"event"})
	lineEvents = metrics.NewLabelCache(lineCooldownEvents)

	upstreamAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_gateway_upstream_attempts_total",
		Help: "网关向引擎发起的每次尝试（含网关重试）按结果：ok、timeout、conn_error、5xx、429、4xx、budget、engine_key、stream_error、client_closed。",
	}, []string{"result"})
	attemptsByResult = metrics.NewLabelCache(upstreamAttempts)

	rejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_gateway_rejected_total",
		Help: "网关在转发前拒绝的请求按原因（path_not_allowed、body_too_large、model_rejected、key_invalid …）；litellm_header 是带了 x-litellm-* 头的请求（头被丢弃、请求照常处理）。",
	}, []string{"reason"})
	rejectedByReason = metrics.NewLabelCache(rejected)

	engineKeyNotReady = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_gateway_engine_key_not_ready_total",
		Help: "买家的引擎 Key 未就绪（网关回 503）的次数。",
	})

	// 内容安全（safety.go）：标签只有有限枚举，不带正文、命中词与标签代码。
	csChecks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_content_safety_checks_total",
		Help: "内容安全检查按层（keyword 平台敏感词库 / guard 阿里云 AI 安全护栏）、方向（input / output）与结果（pass / hit / error）。" +
			"流式输出的词库层只记命中；护栏层每个分段记一次。",
	}, []string{"layer", "direction", "result"})
	csFallback = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_content_safety_fallback_total",
		Help: "护栏出错或超时后按失败策略的处理：blocked 拦截 / 中断，passed 放行（content_safety_fail_mode）。放行要告警。",
	}, []string{"direction", "action"})
	csCacheHits = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_content_safety_input_cache_hits_total",
		Help: "输入分片命中「已通过」缓存（Redis 里只有 HMAC）、不再送护栏的次数。",
	})
	csInputCapped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_content_safety_input_capped_total",
		Help: "输入未缓存部分超过 content_safety_input_max_chars、较早的消息没有送护栏的请求数。",
	})
	csRateLimited = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_content_safety_rate_limited_total",
		Help: "全平台送检名额（content_safety_qps_limit）拿不到、按服务不可用处理的次数。",
	})
	csMediaRejected = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_content_safety_media_rejected_total",
		Help: "content_safety_image_policy = reject 时因带图片或文件被拒绝的请求数。",
	})
	csHitWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_content_safety_hit_writes_total",
		Help: "命中记录后台写库结果：ok / error / dropped（写库并发已满被丢弃）/ escalate_error（命中已写入、重复命中升级失败，由任务补做）。",
	}, []string{"result"})
)

// Collectors 返回网关指标（装配层只在 api 注册）。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{ttft, activeStreams, engineOverhead, upstreamAttempts, lineCooldownEvents, rejected, engineKeyNotReady,
		csChecks, csFallback, csCacheHits, csInputCapped, csRateLimited, csMediaRejected, csHitWrites}
}

// rejectReasons 把网关自己的固定错误映射成指标原因；不在表里的按平台错误码（有限集合）。
var rejectReasons = map[*apiErr]string{
	errKeyMissing: "key_missing", errKeyInvalid: "key_invalid", errKeyDisabled: "key_disabled", errKeyExpired: "key_expired",
	errKeyBlocked: "key_blocked", errAccountBlocked: "account_blocked",
	errBodyTooLarge: "body_too_large", errBodyInvalid: "body_invalid", errModelMissing: "model_missing",
	errModelNotFound: "model_rejected", errListingNotFound: "model_rejected", errModelNotAllowed: "model_not_allowed",
	errSelfListing: "self_listing", errPrefConflict: "route_pref_conflict", errQuota: "key_quota",
	errBalance: "balance", errBalanceDebt: "balance_debt", errRefundSettling: "refund_settling", errBalanceInput: "balance_input",
	errGiftNoSelf: "gift_not_applicable", errGiftPinnedThird: "gift_not_applicable",
	errRateKey: "rate_key", errRateIP: "rate_ip", errRateBalance: "rate_balance",
	errNoOfficial: "no_official_listing", errNoNative: "no_native_listing", errNoListing: "no_listing", errOnlySelf: "only_self_listing",
	errListingBlocked: "listing_blocked", errAllBlocked: "all_blocked", errEngineKeyPending: "engine_key_not_ready",
	errUnavailable: "unavailable", errNotFoundPath: "path_not_allowed", errNoClean: "no_clean_listing", errNoCleanContext: "no_clean_listing",
	errNoSelfOnly: "no_self_listing", errPrefSelfConflict: "route_pref_conflict",
	errIPNotAllowed: "ip_not_allowed", errKeyConcurrency: "rate_key_concurrency", errCustomNone: "custom_route_unavailable",
	errRateKeyCustom: "rate_key_custom", errRateKeyTPM: "rate_key_tpm",
	errContentBlocked: "content_blocked", errContentCheckUnavailable: "content_check_unavailable",
}

func countRejected(e *apiErr) {
	if e == nil {
		return
	}
	reason, ok := rejectReasons[e]
	if !ok {
		switch e.Code {
		case httpx.CodeRequestTooLarge:
			reason = "body_too_large"
		case httpx.CodeModelNotFound:
			reason = "model_rejected"
		case httpx.CodeRoutePreferenceConflict:
			reason = "route_pref_conflict" // 项目、Key 级、请求头来源新建的冲突错误与 errPrefConflict 同一标签，不让指标分裂
		default:
			reason = string(e.Code) // 平台错误码，有限集合（如 max_tokens 不合法的 invalid_request）
		}
	}
	rejectedByReason.Inc(reason)
}

// countLiteLLMHeaders：客户端带了 x-litellm-* 请求头（网关一律丢弃），按安全探测计一次。
func countLiteLLMHeaders(h http.Header) {
	for k := range h {
		if len(k) >= 10 && strings.EqualFold(k[:10], "x-litellm-") {
			rejectedByReason.Inc("litellm_header")
			return
		}
	}
}

func observeTTFT(ct int16, ms int64) {
	o := ttftChat
	if ct == enum.CallMessages {
		o = ttftMessages
	}
	o.Observe(float64(ms) / 1000)
}

// attemptResult 是一次尝试的结果标签。override 非空时直接用（超时、引擎错误等在出错处判定的）。
func attemptResult(m *Meter, override string) string {
	switch {
	case override != "":
		return override
	case m.ClientDisconnect:
		return "client_closed"
	case m.StatusCode == http.StatusOK && m.ErrorCode == "":
		return "ok"
	case m.StatusCode == http.StatusOK:
		return "stream_error" // 已向买家写出 200 之后上游中途出错
	}
	return statusResult(m.StatusCode)
}

func statusResult(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "429"
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	}
	return "error"
}

// engineErrorResult 按引擎原始状态归类非 2xx 的引擎响应。
func engineErrorResult(engineStatus int, ge engine.GatewayError) string {
	switch {
	case ge.BudgetExceeded:
		return "budget"
	case ge.Alert:
		return "engine_key"
	}
	return statusResult(engineStatus)
}

// dialErrorResult 归类引擎请求本身失败（没拿到响应）。
func dialErrorResult(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "conn_error"
}

// observeEngineOverhead 记引擎开销：sinceStart 是网关收到请求到拿到这次尝试的引擎响应头的时长。
// 上游耗时 = x-litellm-response-duration-ms − x-litellm-overhead-duration-ms（引擎 v1.108.5 回这两个头；值为 "None" 或缺失时不记）。
func observeEngineOverhead(h http.Header, sinceStart time.Duration) {
	resp, ok1 := headerMs(h, hdrResponseMs)
	over, ok2 := headerMs(h, hdrOverheadMs)
	if !ok1 || !ok2 {
		return
	}
	upstream := resp - over
	if upstream < 0 {
		upstream = 0
	}
	v := sinceStart.Seconds() - upstream/1000
	if v < 0 {
		v = 0
	}
	engineOverhead.Observe(v)
}

// 规范化写法的头名：http.Header.Get 遇到非规范写法会先分配一个规范化副本。
const (
	hdrResponseMs = "X-Litellm-Response-Duration-Ms"
	hdrOverheadMs = "X-Litellm-Overhead-Duration-Ms"
)

func headerMs(h http.Header, k string) (float64, bool) {
	v := h.Get(k)
	if v == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, false
	}
	return f, true
}
