// Package gateway 是 /v1/* 推理网关。
//
// 本包负责：
//
//	接口（「我的买入」）：
//	  POST /v1/chat/completions（OpenAI 风格错误体）
//	  POST /v1/messages（Anthropic 风格错误体；接受 x-api-key，与 Authorization 不一致时以 Authorization 为准）
//	  POST /v1/messages/count_tokens（本地计数应答，不转发、不计费）
//	  POST /v1/responses（OpenAI Responses API，原生挂牌直通，否则转成 chat/completions，见 responses.go）
//	  POST /v1/embeddings、POST /v1/rerank（只接对应类型的目录模型，只计输入 token，见 embed.go）
//	  GET  /v1/models（只列 Key 可用范围内、有 LISTED 挂牌的目录模型，不含只有本人挂牌的模型）
//	  GET  /v1/credits、/v1/usage、/v1/generation（Key 自查余额与额度、用量、单次请求明细，keyinfo.go）
//	  /v1/ 下其他路径一律 404 不转发
//	  POST /api/console/buy/keys/{id}/check（买家自助验证，用自己的 Key 发 3 道有标准答案的题，按正常计费）
//	  POST /api/console/buy/keys/try（立即试调，进程内调一次 /v1/chat/completions，按正常计费）
//	  GET、PUT /api/console/buy/routing（账号级「只用官方直连」、「允许附加提示词的挂牌」；PUT 部分更新；
//	        另含路由偏好补齐：排除卖家、单价上限、排序、只用不留存 / 不训练）
//	  GET  /api/console/buy/routing/sellers（最近 30 天用过的卖家，供「排除卖家」挑选）
//	表：routing_prefs、request_meters（网关先写 Redis 流，worker 批量落表）、gateway_rejections（鉴权阶段被拒、已认出 Key 的拒绝日志，异步写）
//	任务：gateway.route_stats_flush（Redis 路由份额计数 → listing_route_daily，每分钟）、gateway.rejection_cleanup（拒绝日志保留 190 天）、gateway.meter_flush（Redis 计量流 → request_meters）、gateway.meter_cleanup（删除超过保留期的 request_meters 分区，不短于 67 天）
//
// 链路（proxy.go）：Key 鉴权（含 IP 白名单）→ 限速（Key 自定义 RPM 取更严）→ 单 Key 并发→ 请求体 → 余额预检 →
// model 解析与 Key 范围 → Key 额度（总额度 + 周期额度，keyquota.go）→ 平台计数后 Key 自定义 TPM 准入 → 输出上限 →
// 平台计数 → 候选集（排除本人、拦截名单、只用官方直连、附加提示词偏好与上下文、协议匹配、赠金限定）→
// 低余额压上限、预估输入成本（含 buyer 挂牌每次固定成本）、余额并发 →
// 买家的引擎 Key → 转发（组名 / 挂牌 ID，受限选路与指定挂牌由网关重试）→ 错误改写、读 usage、数输出 → 写 request_meters。
//
// 鉴权不用 Router 的会话中间件：Key 预检（哈希、状态、过期、额度、拦截名单）在本包。
// 给其他模块的导出：Meter、FlushMeters、CleanupMeters、CompareMeter / LoadMeterTolerance（billing 计量比对）、AccountRouteSource、AccountRoutingPrefs。
package gateway

import (
	"context"
	"net/http"
	"os"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) { register(mux, d, New(d)) }

func register(mux *http.ServeMux, d *app.Deps, g *Gateway) {
	r := app.NewRouter(mux, d)

	r.Gateway("POST /v1/chat/completions", g.inferenceHandler(enum.CallChat))
	r.Gateway("POST /v1/messages", g.inferenceHandler(enum.CallMessages))
	r.Gateway("POST /v1/messages/count_tokens", http.HandlerFunc(g.countTokens))
	r.Gateway("POST /v1/responses", g.inferenceHandler(enum.CallResponses))
	r.Gateway("POST /v1/embeddings", g.inferenceHandler(enum.CallEmbeddings)) // 向量（embed.go）
	r.Gateway("POST /v1/rerank", g.inferenceHandler(enum.CallRerank))         // 重排（embed.go）
	r.Gateway("GET /v1/models", http.HandlerFunc(g.listModels))
	// 用 API Key 鉴权的只读查询（余额与额度、用量、单次请求明细；不计量、不受模型范围限制，见 keyinfo.go）
	r.Gateway("GET /v1/credits", http.HandlerFunc(g.getCredits))
	r.Gateway("GET /v1/usage", http.HandlerFunc(g.getUsage))
	r.Gateway("GET /v1/generation", http.HandlerFunc(g.getGeneration))
	// 路径白名单：其余 /v1/* 一律 404、不转发
	r.Gateway("/v1/", http.HandlerFunc(g.notWhitelisted))

	r.Admin("GET /api/admin/market-supply/recovery", app.Operator, httpx.Handle(g.recoveryReport))
	r.Console("GET /api/console/buy/routing", httpx.Handle(g.getRouting))
	r.Console("PUT /api/console/buy/routing", httpx.Handle(g.putRouting))
	r.Console("GET /api/console/buy/routing/sellers", httpx.Handle(g.getRoutingSellers))
	// 立即试调：用买家刚拿到的明文 Key 进程内调一次 /v1/chat/completions，按正常计费
	r.Console("POST /api/console/buy/keys/try", httpx.Handle(g.tryKey))
	// 按 Key ID 代为试调（刷新后没有明文也能测）
	r.Console("GET /api/console/buy/keys/{id}/route-preview", httpx.Handle(g.routePreview))
	r.Console("POST /api/console/buy/keys/{id}/try", httpx.Handle(g.tryKeyByID))
	r.Console("POST /api/console/buy/keys/{id}/check", httpx.Handle(g.checkKeyByID))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	consumer, _ := os.Hostname()
	if consumer == "" {
		consumer = "worker"
	}
	return []app.Job{
		{Name: "gateway.meter_flush", Proc: app.ProcWorker, Every: 2 * time.Second, Doc: "Redis 计量流批量落 request_meters（5.5）",
			Run: func(ctx context.Context) error {
				_, err := FlushMeters(ctx, d.DB, d.Redis, consumer)
				return err
			}},
		{Name: "gateway.route_stats_flush", Proc: app.ProcWorker, Every: time.Minute, Doc: "Redis 路由份额计数累加进 listing_route_daily",
			Run: func(ctx context.Context) error {
				_, err := FlushRouteStats(ctx, d.DB, d.Redis, time.Now())
				return err
			}},
		{Name: "gateway.rejection_cleanup", Proc: app.ProcWorker, Every: time.Hour, Doc: "删除超过 190 天的拒绝日志 gateway_rejections",
			Run: func(ctx context.Context) error {
				_, err := CleanupRejections(ctx, d.DB, time.Now())
				return err
			}},
		{Name: "gateway.meter_cleanup", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "删除超过保留期（≥ 67 天，A04）的 request_meters 分区",
			Run: func(ctx context.Context) error {
				dropped, err := CleanupMeters(ctx, d.DB, MeterRetentionDays(ctx, d.Settings), time.Now())
				if len(dropped) > 0 && d.Log != nil {
					d.Log.Info("gateway: request_meters partitions dropped", "partitions", dropped)
				}
				return err
			}},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
