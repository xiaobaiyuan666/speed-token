// Package httpx 是 HTTP 层的公共件：JSON 读写、统一错误体、请求 ID、访问日志、panic 恢复、通用中间件。
//
// 统一错误体：{"error":{"code":"...","message":"...","request_id":"..."}}，见 errors.go。
// 不设置任何 CORS 头（CORS 关闭）：前端与 API 同源部署，跨域请求一律被浏览器拦截。
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// HandlerFunc 是返回错误的处理函数；错误由 Handle 统一写出。
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// Handle 把 HandlerFunc 适配成 http.Handler。
func Handle(h HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			WriteError(w, r, err)
		}
	})
}

// NotImplemented 是尚未实现的接口的占位处理函数：501 not_implemented。
func NotImplemented(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, E(CodeNotImplemented, "接口尚未实现"))
}

// ---- 请求上下文 ----

type ctxKey int

const metaKey ctxKey = iota

// Meta 是每个请求的元数据，审计和日志从这里取。
type Meta struct {
	RequestID string
	ClientIP  string
	UserAgent string
	Start     time.Time
	// ActorType/ActorID 由鉴权中间件填写，访问日志和审计使用
	ActorType string
	ActorID   int64
}

// MetaFrom 取请求元数据；不在 HTTP 请求里时返回空值。
func MetaFrom(ctx context.Context) *Meta {
	if m, ok := ctx.Value(metaKey).(*Meta); ok {
		return m
	}
	return &Meta{}
}

// RequestID 返回当前请求 ID。
func RequestID(ctx context.Context) string { return MetaFrom(ctx).RequestID }

// WithMeta 把元数据放进 context（测试或后台任务构造上下文用）。
func WithMeta(ctx context.Context, m *Meta) context.Context {
	return context.WithValue(ctx, metaKey, m)
}

// ---- JSON ----

// WriteJSON 写 JSON 响应。
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// OK 写 200 JSON。
func OK(w http.ResponseWriter, v any) { WriteJSON(w, http.StatusOK, v) }

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      Code   `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	Next      string `json:"next,omitempty"`
}

// WriteError 写统一错误体。5xx 和带内部原因的错误记日志；对外只给 code、message、request_id。
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	e := AsError(err)
	status := e.HTTPStatus()
	rid := RequestID(r.Context())
	if status >= 500 || e.Cause != nil {
		slog.ErrorContext(r.Context(), "request error", "request_id", rid, "code", e.Code, "status", status, "err", err)
	}
	if e.Code == CodeTooManyRequests || e.Code == CodeRateLimitExceeded {
		if w.Header().Get("Retry-After") == "" {
			w.Header().Set("Retry-After", "1")
		}
	}
	WriteJSON(w, status, errorBody{Error: errorDetail{Code: e.Code, Message: e.Message, RequestID: rid, Next: e.Next}})
}

// DefaultMaxBody 是控制台、管理端 JSON 请求体的默认上限。
const DefaultMaxBody = 1 << 20

// ReadJSON 读取 JSON 请求体到 v：限制大小、拒绝未知字段、拒绝多余内容。错误统一为 400 invalid_request 或 413。
func ReadJSON(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBody
	}
	ct := r.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		return BadRequest("Content-Type 必须是 application/json")
	}
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			return E(CodeRequestTooLarge, fmt.Sprintf("请求体超过 %d 字节", maxBytes))
		case errors.Is(err, io.EOF):
			return BadRequest("请求体为空")
		default:
			return Wrap(CodeInvalidRequest, "请求体不是合法的 JSON 或字段不符："+err.Error(), nil)
		}
	}
	if dec.More() {
		return BadRequest("请求体只能包含一个 JSON 对象")
	}
	return nil
}

// ---- 列表与幂等 ----

// Page 是分页参数（page、page_size）。
type Page struct {
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
}

// Offset 返回 SQL OFFSET。
func (p Page) Offset() int { return (p.Page - 1) * p.PageSize }

// ParsePage 解析分页参数：page 从 1 开始，page_size 默认 20、最大 100。
func ParsePage(r *http.Request) (Page, error) {
	p := Page{Page: 1, PageSize: 20}
	q := r.URL.Query()
	if s := q.Get("page"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return p, BadRequest("page 必须是正整数")
		}
		p.Page = n
	}
	if s := q.Get("page_size"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			return p, BadRequest("page_size 取 1–100")
		}
		p.PageSize = n
	}
	return p, nil
}

// List 是列表响应的统一外形（README「API 的 JSON 约定」）：{"items":[…],"total":n,"page":p,"page_size":s}。
// items 与 total 是契约，page、page_size 回显请求。用 NewList 构造，保证空列表编码为 [] 而不是 null。
type List[T any] struct {
	Items    []T   `json:"items"`
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	PageSize int   `json:"page_size"`
}

// NewList 构造列表响应；items 为 nil 时换成空切片。
func NewList[T any](items []T, total int64, p Page) List[T] {
	if items == nil {
		items = []T{}
	}
	return List[T]{Items: items, Total: total, Page: p.Page, PageSize: p.PageSize}
}

// IdempotencyKey 读取 Idempotency-Key 请求头；required 为真时缺失返回 400。
func IdempotencyKey(r *http.Request, required bool) (string, error) {
	k := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if k == "" && required {
		return "", BadRequest("缺少 Idempotency-Key 请求头")
	}
	if len(k) > 128 {
		return "", BadRequest("Idempotency-Key 过长")
	}
	return k, nil
}

// PathID 按前缀解析路径参数里的对外 ID（如 {id} = lst_xxx）；格式不对按 404 处理。
func PathID(r *http.Request, name string, kind ids.Kind) (int64, error) {
	v := r.PathValue(name)
	id, err := ids.Parse(kind, v)
	if err != nil {
		return 0, NotFound("ID 不存在")
	}
	return id, nil
}

// ---- 中间件 ----

// Middleware 是标准中间件。
type Middleware func(http.Handler) http.Handler

// Chain 按书写顺序套中间件：Chain(h, a, b) 等价于 a(b(h))。
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// RequestMeta 生成请求 ID（不信任客户端传入的同名头）、记录客户端 IP，并在响应头写 X-ST-Request-Id。
func RequestMeta(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := &Meta{
			RequestID: ids.NewRequestID(),
			ClientIP:  clientIP(r),
			UserAgent: truncate(r.UserAgent(), 512),
			Start:     time.Now(),
		}
		w.Header().Set("X-ST-Request-Id", m.RequestID)
		next.ServeHTTP(w, r.WithContext(WithMeta(r.Context(), m)))
	})
}

// trustedProxies 是可信反向代理的网段（ST_TRUSTED_PROXIES）。nil 时沿用默认：直连方是本机或内网地址即视为边界层 Nginx。
var trustedProxies atomic.Pointer[[]netip.Prefix]

// SetTrustedProxies 设置可信反向代理网段（进程启动时调用一次）；传空切片恢复默认（本机 + 内网）。
// 只有直连方在这些网段内时才读 X-Real-IP；X-Forwarded-For 一律不读（客户端可以任意伪造，边界层 Nginx 用 $remote_addr 覆盖 X-Real-IP）。
func SetTrustedProxies(p []netip.Prefix) {
	if len(p) == 0 {
		trustedProxies.Store(nil)
		return
	}
	cp := append([]netip.Prefix(nil), p...)
	trustedProxies.Store(&cp)
}

func trustedPeer(a netip.Addr) bool {
	if p := trustedProxies.Load(); p != nil {
		for _, n := range *p {
			if n.Contains(a) {
				return true
			}
		}
		return false
	}
	return a.IsLoopback() || a.IsPrivate()
}

// ParseIPPrefix 把「IP」或「IP/前缀长度」解析成规范网段（IPv4 映射的 IPv6 地址折回 IPv4，主机位清零）。
// 网关的 IP 白名单与 ST_TRUSTED_PROXIES 共用。
func ParseIPPrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Prefix{}, errors.New("空地址")
	}
	if !strings.Contains(s, "/") {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("%q 不是合法的 IP 地址", s)
		}
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q 不是合法的 CIDR 网段", s)
	}
	a, bits := p.Addr(), p.Bits()
	if a.Is4In6() && bits >= 96 {
		a, bits = a.Unmap(), bits-96
	}
	return netip.PrefixFrom(a, bits).Masked(), nil
}

// clientIP 只在直连方是可信反向代理（默认本机或内网，即边界层 Nginx）时信任 X-Real-IP；X-Forwarded-For 不读。
// 返回值是规范形式（IPv4 映射的 IPv6 折回 IPv4），网关 IP 白名单按它判断。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.WithZone("").Unmap()
	if trustedPeer(addr) {
		if xr := strings.TrimSpace(r.Header.Get("X-Real-IP")); xr != "" {
			if a, err := netip.ParseAddr(xr); err == nil {
				return a.WithZone("").Unmap().String()
			}
		}
	}
	return addr.String()
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// statusWriter 记录状态码与字节数；实现 Unwrap 以便 http.ResponseController 拿到底层 Flusher。
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Flush 透传给底层（流式响应需要）。
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessLog 记访问日志：方法、路径（不含查询串）、状态、耗时、字节数、请求 ID、操作者。从不记录请求体和响应体。
func AccessLog(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			m := MetaFrom(r.Context())
			if sw.status == 0 {
				sw.status = http.StatusOK
			}
			attrs := []any{
				"method", r.Method, "path", r.URL.Path, "status", sw.status,
				"dur_ms", time.Since(m.Start).Milliseconds(), "bytes", sw.bytes,
				"request_id", m.RequestID, "ip", m.ClientIP,
			}
			if m.ActorType != "" {
				attrs = append(attrs, "actor", m.ActorType, "actor_id", m.ActorID)
			}
			if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/internal/healthz") {
				log.Debug("http", attrs...)
				return
			}
			log.Info("http", attrs...)
		})
	}
}

// Observe 在请求结束后回调 fn(r, 状态码, 耗时)，给 Prometheus 指标用（platform/metrics）。
// 放在 Recover 外层、mux 之内的中间件不克隆请求，回调时 r.Pattern 已由 ServeMux 填好（路由模板，不是原始路径）。
// 外层已有 AccessLog 的 statusWriter 时直接复用，不再包一层。
func Observe(fn func(r *http.Request, status int, d time.Duration)) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw, ok := w.(*statusWriter)
			if !ok {
				sw = &statusWriter{ResponseWriter: w}
			}
			next.ServeHTTP(sw, r)
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			fn(r, status, time.Since(start))
		})
	}
}

// Recover 把 panic 转成 500，记录堆栈。
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler { //nolint:errorlint // 标准库约定，原样抛出
					panic(p)
				}
				slog.ErrorContext(r.Context(), "panic", "request_id", RequestID(r.Context()), "panic", p, "stack", string(debug.Stack()))
				WriteError(w, r, E(CodeInternal, "服务内部错误"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// SecurityHeaders 设置基础安全响应头；/api 下的响应不缓存。不设任何 CORS 头。
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// NotFoundHandler 是兜底路由：未登记的路径返回 404 not_found。
func NotFoundHandler(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, NotFound("接口不存在"))
}
