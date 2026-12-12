package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// NotImplemented 是尚未实现的接口的占位处理函数：501 {"error":{"code":"not_implemented",...}}。
var NotImplemented http.Handler = http.HandlerFunc(httpx.NotImplemented)

// 后台角色组合。超管总能访问（auth.RequireStaff 内置）。
var (
	AnyStaff        []int16 // 全部角色
	Operator        = []int16{enum.RoleOperator}
	Finance         = []int16{enum.RoleFinance}
	SuperOnly       = []int16{enum.RoleSuper}
	OperatorFinance = []int16{enum.RoleOperator, enum.RoleFinance}
	OperatorSuper   = []int16{enum.RoleOperator} // 「运营、超管」：超管本来就放行
	FinanceSuper    = []int16{enum.RoleFinance}  // 「财务、超管」
)

// Router 按接口分组套上对应的中间件后注册到 mux。模块在 Register 里用它，不直接调 mux.Handle。
//
// 分组：
//
//	Public    公开接口（游客可访问；有登录会话时放进 context，用于「我的」标记）
//	Console   用户控制台：登录 + 写请求 CSRF
//	Seller    /api/console/sell/* 的写接口：Console + 卖出能力闸门（未实名 403 kyc_required，未签协议 403 seller_agreement_required）
//	Admin     管理端：后台登录 + 角色 + 写请求 CSRF
//	Callback  公网回调（支付、退款、实名渠道）：不做会话，验签在模块里
//	Gateway   /v1/* 推理接口：不做会话，Key 鉴权在 gateway 模块里
//	Internal  /internal/*：只在引擎网段可达
//	InternalSecret  /internal/* 且校验共享密钥头（LiteLLM 用量回调）
type Router struct {
	mux      *http.ServeMux
	internal *http.ServeMux
	d        *Deps
}

// NewRouter 创建路由助手。
func NewRouter(mux *http.ServeMux, d *Deps) *Router {
	in := d.InternalMux
	if in == nil {
		in = mux
	}
	return &Router{mux: mux, internal: in, d: d}
}

// Public 注册公开接口。
func (r *Router) Public(pattern string, h http.Handler) {
	r.mux.Handle(pattern, r.d.Sessions.OptionalUser(h))
}

// Console 注册用户控制台接口。
func (r *Router) Console(pattern string, h http.Handler) {
	r.mux.Handle(pattern, r.d.Sessions.RequireUser(bumpOnWriteShared(r.d, h)))
}

// Seller 注册「我的卖出」写接口：要求 can_sell = true。
func (r *Router) Seller(pattern string, h http.Handler) {
	r.mux.Handle(pattern, r.d.Sessions.RequireUser(RequireSeller(r.d)(bumpOnWriteShared(r.d, h))))
}

// Admin 注册管理端接口；roles 为空表示任意后台角色。
func (r *Router) Admin(pattern string, roles []int16, h http.Handler) {
	r.mux.Handle(pattern, r.d.Sessions.RequireStaff(roles...)(bumpOnWriteShared(r.d, h)))
}

// writeGen 是本进程「用户端 / 管理端写请求」的计数：短缓存（如员工待办）记下读取时的值，值变了就作废。
var writeGen atomic.Uint64

// WriteGeneration 返回当前写请求计数。
func WriteGeneration() uint64 { return writeGen.Load() }

// SharedWriteGenKey 是全部 api 实例共用的写请求计数（Redis 键）：生产有 api-a、api-b 两个实例，
// 写请求落在一台、随后的读落在另一台时，只看本进程计数的短缓存不会作废。写请求在本进程计数之外再给它 INCR，
// 短缓存同时比对它（SharedWriteGeneration）。测试可以换成带随机前缀的键。
var SharedWriteGenKey = "st:write_gen"

// sharedGenTimeout：计数只为作废短缓存，Redis 慢或不通时不拖住写请求（失败只是让另一台的缓存最多晚 ttl 作废）。
const sharedGenTimeout = 200 * time.Millisecond

func bumpSharedWriteGen(ctx context.Context, d *Deps) {
	if d == nil || d.Redis == nil {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedGenTimeout)
	defer cancel()
	_ = d.Redis.Incr(c, SharedWriteGenKey).Err()
}

// SharedWriteGeneration 返回全部 api 实例共用的写请求计数；ok=false 表示读不到（没有 Redis 或出错），调用方只按本进程计数判断。
func SharedWriteGeneration(ctx context.Context, d *Deps) (gen uint64, ok bool) {
	if d == nil || d.Redis == nil {
		return 0, false
	}
	c, cancel := context.WithTimeout(ctx, sharedGenTimeout)
	defer cancel()
	v, err := d.Redis.Get(c, SharedWriteGenKey).Result()
	if errors.Is(err, redis.Nil) {
		return 0, true
	}
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// bumpOnWrite：非 GET / HEAD 请求计数加一（成功失败都加，宁可多作废）。
// 在响应发出之前加（写操作已完成、第一次写响应头 / 响应体时），客户端收到响应后紧接着读待办不会读到旧缓存；
// 处理结束时再加一次，兜住没写响应、或写完响应后还有改动的情况。
func bumpOnWrite(h http.Handler) http.Handler { return bumpOnWriteShared(nil, h) }

// bumpOnWriteShared 同 bumpOnWrite，另在同样两个时刻给 Redis 里的共用计数加一（d 或 d.Redis 为 nil 时只加本进程计数）。
func bumpOnWriteShared(d *Deps, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet || req.Method == http.MethodHead {
			h.ServeHTTP(w, req)
			return
		}
		bw := &bumpWriter{ResponseWriter: w}
		if d != nil && d.Redis != nil {
			ctx := req.Context()
			bw.shared = func() { bumpSharedWriteGen(ctx, d) }
		}
		defer func() {
			writeGen.Add(1)
			if bw.shared != nil {
				bw.shared()
			}
		}()
		h.ServeHTTP(bw, req)
	})
}

// bumpWriter 在第一次写响应（WriteHeader / Write / Flush）之前把写计数加一。
type bumpWriter struct {
	http.ResponseWriter
	bumped bool
	shared func() // 共用计数（Redis）加一；nil 表示只有本进程计数
}

func (b *bumpWriter) bump() {
	if !b.bumped {
		b.bumped = true
		writeGen.Add(1)
		if b.shared != nil {
			b.shared()
		}
	}
}

func (b *bumpWriter) WriteHeader(code int) {
	b.bump()
	b.ResponseWriter.WriteHeader(code)
}

func (b *bumpWriter) Write(p []byte) (int, error) {
	b.bump()
	return b.ResponseWriter.Write(p)
}

// Flush 透传给底层（流式响应仍可用）；http.NewResponseController 通过 Unwrap 取底层。
func (b *bumpWriter) Flush() {
	b.bump()
	if f, ok := b.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (b *bumpWriter) Unwrap() http.ResponseWriter { return b.ResponseWriter }

// Callback 注册公网回调接口。
func (r *Router) Callback(pattern string, h http.Handler) { r.mux.Handle(pattern, h) }

// Gateway 注册 /v1/* 推理接口。
func (r *Router) Gateway(pattern string, h http.Handler) { r.mux.Handle(pattern, h) }

// Internal 注册内部接口。
func (r *Router) Internal(pattern string, h http.Handler) { r.internal.Handle(pattern, h) }

// InternalSecret 注册需要共享密钥头的内部接口（ST_ENGINE_CALLBACK_HEADER / ST_ENGINE_CALLBACK_TOKEN）。
func (r *Router) InternalSecret(pattern string, h http.Handler) {
	r.internal.Handle(pattern, auth.RequireSecretHeader(r.d.Config.EngineCallbackHeader, r.d.Config.EngineCallbackToken)(h))
}

// RequireSeller 是卖出能力闸门。必须放在 RequireUser 之后。
//   - users.can_sell = true 且卖出能力未冻结：放行
//   - 没有 APPROVED 的实名记录：403 kyc_required，next = "kyc"
//   - 已实名未签卖家协议：403 seller_agreement_required，next = "seller_agreement"
//   - 卖出能力被冻结：403 forbidden
//
// 例外接口（GET /sell/eligibility、POST /sell/agreements/sign）用 Console 注册，不经过这里。
func RequireSeller(d *Deps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uid, ok := auth.UserID(r.Context())
			if !ok {
				httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "请先登录"))
				return
			}
			var canSell, approved bool
			var sellerStatus int16
			err := d.DB.QueryRow(r.Context(), `
				SELECT u.can_sell,
				       EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = $2),
				       COALESCE((SELECT sp.status FROM seller_profiles sp WHERE sp.user_id = u.id), 0)
				FROM users u WHERE u.id = $1 AND u.status = $3`,
				uid, enum.KYCApproved, enum.UserActive).Scan(&canSell, &approved, &sellerStatus)
			if err != nil {
				httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "账号不可用"))
				return
			}
			switch {
			case sellerStatus == enum.SellerFrozen:
				httpx.WriteError(w, r, httpx.E(httpx.CodeForbidden, "卖出能力已被冻结"))
			case canSell:
				next.ServeHTTP(w, r)
			case !approved:
				httpx.WriteError(w, r, httpx.E(httpx.CodeKYCRequired, "开通卖出能力需要先完成实名认证").WithNext("kyc"))
			default:
				httpx.WriteError(w, r, httpx.E(httpx.CodeSellerAgreementRequired, "开通卖出能力需要先签署卖家协议").WithNext("seller_agreement"))
			}
		})
	}
}
