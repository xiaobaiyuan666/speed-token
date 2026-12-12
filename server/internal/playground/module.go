// Package playground 是买家的 Playground：
// 控制台里多轮对话、系统提示、参数调节（temperature、top_p、max_tokens），选模型或「模型名@短码」指定挂牌，
// 流式显示，每轮显示 token 用量与费用；对比模式最多 3 栏并排、同一问题并行发出，比首字延迟、总耗时与费用。
//
// 本包负责：
//
//	接口（控制台，登录 + 写请求 CSRF）：
//	  GET  /api/console/playground/key      专用 Key 状态（是否开通、停用、额度、是否需要隐私披露确认）与限额
//	  POST /api/console/playground/key      开通：建 Playground 专用 Key（同建 Key 的实名闸门与首次隐私披露确认），幂等
//	  POST /api/console/playground/chat     发一轮：服务端用专用 Key 进程内调 /v1/chat/completions（流式），
//	                                        以 SSE 回给浏览器（事件 start / delta / done / error，见 chat.go）
//	  GET  /api/console/playground/charges  按请求 ID 查实际入账费用（用量入账后才有；前端先显示预估，再轮询换成实收）
//	表：playground_keys（迁移 20261122000301_playground.sql）
//	系统设置：playground_hourly_limit（每人每小时调用次数，默认 200）
//
// 安全设计与立即试调保持一致，无需修改网关。
//   - 平台只存 Key 的哈希，拿不到买家已有 Key 的明文。立即试调靠前端带上刚显示的明文；Playground 是常用页面，
//     不能要求买家每次粘贴 Key，也不能把任何 Key 明文发到浏览器。所以每个买家一把 created_via = playground 的专用 Key，
//     明文 = sk-st- + HMAC(ST_HASH_PEPPER, 'playground_key', 随机盐)，只在 api 进程内存里算出来用一次；
//     库里仍只存哈希（api_keys.key_hash）与盐（playground_keys.salt），浏览器只看到脱敏的 sk-st-****…xxxx。
//   - 调用走与外部调用同一个处理函数：本包拿到装配层的 mux，进程内调 POST /v1/chat/completions（不出网），
//     Key 鉴权、限速、单 Key 并发、余额预检与并发、模型范围、Key 额度、选路（含指定挂牌）、赠送余额只用于自营挂牌、
//     计费入账、用量记录全部照常；用量标签 X-ST-Tag = playground（买家在用量明细按标签筛选），追踪号 X-Request-Id = pg-…。
//   - 调用来源是平台自己：去掉买家浏览器的 IP（同）；设了 IP 白名单的专用 Key 直接说明用不了，不发请求。
//   - 控制台侧另有每人每小时 playground_hourly_limit 次、同时进行中最多 3 个的限制（Redis）。
//   - 向量 / 重排模型（models_catalog.kind 2、3）不进 Playground，前端显示说明，服务端 400。
package playground

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// Service 是本模块的处理函数集合。
type Service struct {
	Deps     *app.Deps
	DB       *pgxpool.Pool
	Redis    *redis.Client
	Settings *settings.Store
	Hasher   *crypto.Hasher
	// Inner 是进程内的推理入口（装配层的 mux：POST /v1/chat/completions 由 gateway 注册在上面）。测试里换成假网关。
	Inner http.Handler
	Now   func() time.Time
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	register(mux, d, &Service{Deps: d, DB: d.DB, Redis: d.Redis, Settings: d.Settings, Hasher: d.Hasher, Inner: mux, Now: time.Now})
}

func register(mux *http.ServeMux, d *app.Deps, s *Service) {
	r := app.NewRouter(mux, d)
	r.Console("GET /api/console/playground/key", httpx.Handle(s.handleKey))
	r.Console("POST /api/console/playground/key", httpx.Handle(s.handleEnable))
	r.Console("POST /api/console/playground/chat", httpx.Handle(s.handleChat))
	r.Console("GET /api/console/playground/charges", httpx.Handle(s.handleCharges))
}

// Jobs 返回本模块的定时任务（无）。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（无）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) settingInt(ctx context.Context, key string, def int64) int64 {
	if s.Settings == nil {
		return def
	}
	v, err := s.Settings.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}
