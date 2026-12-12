// Package metrics 是业务层的 Prometheus 指标底座。
//
//   - 每个进程一个 Registry（NewRegistry），只注册本进程会产出的指标：api 的 /internal/metrics、worker / probe / egress 的
//     健康端口 /metrics 各自只出自己的，避免别的进程的 gauge 以 0 出现在不相干的目标上。
//   - 标签一律是有限集合：路由模板（不是原始路径）、方法、状态码、枚举原因；不放 Key、用户 ID、IP、主机名、挂牌 ID。
//   - 热路径（网关每个请求）只做 map 查找 + 原子加：子指标按标签组合缓存（HTTP），网关侧预先取好（gateway/metrics.go）。
//
// 各业务包自己定义指标并导出 Collectors()，由装配层（app/wiring.MetricsRegistry）按进程注册。
package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewRegistry 建一个进程级 Registry：Go 运行时与进程指标 + 传入的业务指标。
func NewRegistry(cs ...prometheus.Collector) *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(cs...)
	return reg
}

// Handler 返回 Prometheus 文本格式的抓取接口。抓取出错时只返回 500，不把内部错误写进响应。
func Handler(g prometheus.Gatherer) http.Handler {
	return promhttp.HandlerFor(g, promhttp.HandlerOpts{ErrorHandling: promhttp.HTTPErrorOnError, MaxRequestsInFlight: 4, Timeout: 10 * time.Second})
}

// ---- 定时任务新鲜度（worker、probe）----

// JobLastSuccess 是每个定时任务最近一次成功完成的时刻（st_job_last_success_timestamp_seconds{task}）。
// 标签叫 task 不叫 job：job 是 Prometheus 的抓取目标标签，同名会被改写成 exported_job。
// task 取值是代码里登记的任务名（有限集合）。被别的副本持锁跳过的那一轮不算成功。
var JobLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "st_job_last_success_timestamp_seconds",
	Help: "定时任务最近一次成功完成的 Unix 时间（秒）；worker、probe 的存活信号。",
}, []string{"task"})

// JobInterval 是每个已调度任务的执行间隔（st_job_interval_seconds{task}），告警规则按它判断「多久没成功算停摆」。
var JobInterval = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "st_job_interval_seconds",
	Help: "已调度的定时任务的执行间隔（秒）。",
}, []string{"task"})

// JobCollectors 是任务新鲜度指标（worker、probe 注册）。
func JobCollectors() []prometheus.Collector {
	return []prometheus.Collector{JobLastSuccess, JobInterval}
}

// ---- HTTP（api）----

// httpBuckets 覆盖普通接口（毫秒级）到 /v1 流式（T_MAX 600 秒）。
var httpBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

var (
	httpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_http_requests_total",
		Help: "业务层 HTTP 请求数；route 是路由模板（未匹配的记 other），code 是响应状态码。",
	}, []string{"route", "method", "code"})
	httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_http_request_duration_seconds",
		Help:    "业务层 HTTP 请求耗时（流式请求是整条流的时长）。",
		Buckets: httpBuckets,
	}, []string{"route"})
)

// HTTPCollectors 是 HTTP 中间件产出的指标（只在 api 注册）。
func HTTPCollectors() []prometheus.Collector {
	return []prometheus.Collector{httpRequests, httpDuration}
}

type httpKey struct {
	pattern string
	method  string
	code    int
}

type httpChild struct {
	count prometheus.Counter
	dur   prometheus.Observer
}

// httpCache 按（路由模板, 方法标签, 状态码）缓存子指标：组合数受路由表约束，不随请求增长。
// 键里的方法必须是 methodLabel 归一后的值：net/http 接受任意 token 作方法，按原始方法做键会让每个新方法多一条永不回收的缓存。
var httpCache sync.Map // httpKey → *httpChild

// ObserveHTTP 是 httpx.Observe 的回调：记一次请求。
func ObserveHTTP(r *http.Request, status int, d time.Duration) {
	method := methodLabel(r.Method)
	k := httpKey{pattern: r.Pattern, method: method, code: status}
	c, ok := httpCache.Load(k)
	if !ok {
		route := RouteLabel(r.Pattern)
		c, _ = httpCache.LoadOrStore(k, &httpChild{
			count: httpRequests.WithLabelValues(route, method, strconv.Itoa(status)),
			dur:   httpDuration.WithLabelValues(route),
		})
	}
	hc := c.(*httpChild)
	hc.count.Inc()
	hc.dur.Observe(d.Seconds())
}

// RouteLabel 把 ServeMux 的模式（"GET /api/console/keys/{id}"）变成 route 标签（"/api/console/keys/{id}"）：
// 去掉方法与主机；兜底的 "/" 与空模式（405、重定向）记 other。
func RouteLabel(pattern string) string {
	p := pattern
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = strings.TrimSpace(p[i+1:])
	}
	if i := strings.IndexByte(p, '/'); i > 0 { // 带主机的模式 "host/path"
		p = p[i:]
	}
	if p == "" || p == "/" {
		return "other"
	}
	return p
}

func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return m
	}
	return "other"
}

// LabelCache 按单个标签值缓存 CounterVec 的子指标（标签值必须来自有限集合）。
type LabelCache struct {
	vec *prometheus.CounterVec
	m   sync.Map // string → prometheus.Counter
}

// NewLabelCache 包一层只有一个标签的 CounterVec。
func NewLabelCache(vec *prometheus.CounterVec) *LabelCache { return &LabelCache{vec: vec} }

// Inc 给标签值为 v 的子指标加一。
func (c *LabelCache) Inc(v string) {
	if x, ok := c.m.Load(v); ok {
		x.(prometheus.Counter).Inc()
		return
	}
	x, _ := c.m.LoadOrStore(v, c.vec.WithLabelValues(v))
	x.(prometheus.Counter).Inc()
}

// ---- worker / probe / egress 的健康端口 ----

// HealthOptions 配置健康端口（ST_HEALTH_ADDR）与可选的指标端口（ST_METRICS_ADDR）。
type HealthOptions struct {
	Process     string
	HealthAddr  string // /healthz 与 /metrics；默认只绑容器回环 127.0.0.1:8090，给 compose 的 wget 健康检查
	MetricsAddr string // 只有 /metrics；生产绑在 engine 网段的固定 IP 上给 Prometheus 抓取，空 = 不开
	Gatherer    prometheus.Gatherer
	Check       func(ctx context.Context) error // nil = 只要进程在就健康
	Log         *slog.Logger
}

// StartHealth 起监听并在后台服务，ctx 结束时关闭；返回实际监听地址（与 HealthAddr、MetricsAddr 同序，没开的不出现）。
// 监听失败返回错误（调用方决定是否致命），已起的监听会关掉。
func StartHealth(ctx context.Context, o HealthOptions) ([]net.Addr, error) {
	type srv struct {
		addr string
		h    http.Handler
	}
	var list []srv
	if o.HealthAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", healthHandler(o))
		mux.Handle("GET /metrics", Handler(o.Gatherer))
		list = append(list, srv{o.HealthAddr, mux})
	}
	if o.MetricsAddr != "" && (o.MetricsAddr != o.HealthAddr || strings.HasSuffix(o.MetricsAddr, ":0")) {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", Handler(o.Gatherer))
		list = append(list, srv{o.MetricsAddr, mux})
	}
	var lns []net.Listener
	for _, s := range list {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return nil, fmt.Errorf("metrics: 监听 %s: %w", s.addr, err)
		}
		lns = append(lns, ln)
	}
	for i, s := range list {
		hs := &http.Server{Handler: s.h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
			WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
		ln := lns[i]
		go func() {
			if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && o.Log != nil {
				o.Log.Error("health server stopped", "addr", ln.Addr().String(), "err", err)
			}
		}()
		go func() {
			<-ctx.Done()
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = hs.Shutdown(sctx)
		}()
		if o.Log != nil {
			o.Log.Info("health listening", "addr", ln.Addr().String(), "metrics_only", s.addr != o.HealthAddr)
		}
	}
	addrs := make([]net.Addr, len(lns))
	for i, l := range lns {
		addrs[i] = l.Addr()
	}
	return addrs, nil
}

func healthHandler(o HealthOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, body := http.StatusOK, map[string]string{"status": "ok", "process": o.Process}
		if o.Check != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			err := o.Check(ctx)
			cancel()
			if err != nil {
				// 约定 Check 的错误只含组件名（如 "db,redis"），不放驱动原文（可能带连接串片段）
				status, body["status"] = http.StatusServiceUnavailable, "unhealthy"
				body["failed"] = err.Error()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}
