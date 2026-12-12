// Package app 定义模块共用的依赖容器 Deps、路由助手 Router、定时任务 Job 与模块契约 Module。
//
// 不循环依赖的做法：
//   - app 只依赖 platform/* 和 engine，不 import 任何业务模块。
//   - 业务模块 import app，导出 Register(mux, d)、Jobs(d)、SyncHandlers(d) 三个函数。
//   - 装配在子包 app/wiring（routes.go），它 import 全部业务模块并逐个调用 Register；cmd 只 import wiring。
//
// 模块之间需要互相调用时，被调用方在自己的包里导出函数或接口，调用方直接 import 被调用方
// （只能单向；出现环时把共用的部分下沉到 platform，并在 README 记录）。
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
)

// Process 是进程类型（一个二进制按启动参数分 api、worker、probe）。
type Process string

const (
	ProcAPI    Process = "api"
	ProcWorker Process = "worker"
	ProcProbe  Process = "probe"
)

// Deps 是各模块共用的依赖。字段按进程权限填充：
//
//	字段          api   worker  probe
//	Engine 管理    ×      ✓       ×     （master key 只在 worker；api 的 Engine 只能用 BaseURL 转发推理）
//	Decrypter      ×      ✓       ✓     （api 只有 Encrypter）
//	Opener         ✓*     ✓       ✓     （*api 只能解 engine_user_key、totp_secret、content_hit；卖家上游 Key 仍只有 worker、probe 能解）
//	Guard/Keyword  ✓      ✓       ✓     （内容安全两层检查；只有 api 的网关真正调用）
//	EngineKeys     ✓      ✓       ×     （买家在引擎里的 Key，网关调 LiteLLM 用）
//	SpendLogs      ×      ✓       ×
//	VerifyKey      ×      ×       ✓
//
// 审计写 audit.Write(ctx, tx, …)，引擎同步任务入队 outbox.Enqueue(ctx, tx, …)，都是包函数，与业务写放同一事务。
type Deps struct {
	Process  Process
	Config   *config.Config
	Log      *slog.Logger
	Clock    clock.Clock
	DB       *pgxpool.Pool
	Redis    *redis.Client
	Settings *settings.Store

	Engine    *engine.Client    // 所有进程都有；只有 worker 的带 master key
	SpendLogs *engine.SpendLogs // 只有 worker；未配置 ST_ENGINE_SPENDLOG_DSN 时为 nil

	Encrypter crypto.Encrypter     // 所有进程；新密文一律 SealFor(用途, …)
	Decrypter crypto.Decrypter     // worker、probe；api 为 nil
	Opener    crypto.PurposeOpener // 所有进程；按用途解密，api 只允许 engine_user_key、totp_secret、content_hit
	Hasher    *crypto.Hasher       // 证件号、账户号查重哈希

	EngineKeys *engine.UserKeys // api、worker：网关取买家的引擎 Key（带缓存）；probe 为 nil

	Sessions *auth.Manager // 用户与后台会话
	Codes    *auth.Codes   // 手机验证码（开发环境固定 000000，不发短信；生产 api 经阿里云短信发送）

	// 第三方渠道（README「开发替身」；生产见 cmd/speedtoken prod.go）
	Pay     *paychan.Registry // 支付渠道；开发环境微信、支付宝都走 mockpay；生产 api、worker 是 wechatpay + alipay，probe 为空
	Storage storage.Store     // 对象存储；开发环境 storage.LocalDir（Config.FileDir）；生产 api、probe 是阿里云 OSS，worker 为 nil
	// AuditStorage 是审计根文件（audit/roots/*）的存储：生产设了 ST_AUDIT_ROOT_BUCKET 时是
	// 单独的 OSS 桶（合规保留策略 WORM），否则与 Storage 相同；开发环境同 Storage。nil 时用 Storage（不经 cmd 装配的测试）。
	AuditStorage storage.Store
	KYC          kycprovider.Verifier // 实名核验；开发环境 kycprovider.ManualOnly（只走人工审核）
	// KYCFace 是个人实名的支付宝刷脸核验：生产按后台「支付宝身份验证」渠道动态构造（api、worker）；
	// 开发环境 ST_DEV_KYC_FACE=1 时用 kycprovider.FakeFace，否则 nil（个人实名照旧走 KYC）。nil 或 Live=false 时不走刷脸。
	KYCFace kycprovider.FaceVerifier
	// InvoiceCheck 是采购发票查验渠道：开发环境 invoicecheck.Fake；生产按 ST_INVOICE_VERIFY_PROVIDER，
	// 渠道接入前 chinatax / vendor / 未配置都不发请求、一律「服务不可用」（财务人工查验）。nil 表示不查验（只有不经 cmd 装配的测试）。
	InvoiceCheck invoicecheck.Verifier
	// AccountVerify 是收款账户核验渠道：开发环境 accountverify.Fake；生产渠道接入前 accountverify.Unconfigured
	// （不发请求、一律「服务不可用」，财务人工核验）。nil 表示不核验（只有不经 cmd 装配的测试）。
	AccountVerify accountverify.Verifier
	// 内容安全两层检查：
	//   Keyword 是第一层平台敏感词库（content_safety_words，每 60 秒重新加载），始终开、不会失败；nil 表示不查词库（只有不经 cmd 装配的测试）。
	//   Guard 是第二层阿里云 AI 安全护栏（按次收费）：开发环境按 ST_MODERATION_PROVIDER（空或 fake = moderation.Fake，none = Unconfigured）；
	//   生产 api 配了 ST_MODERATION_* 就是 moderation/aliguard，没配是 Unconfigured（照常启动，preflight 只给 WARN）。
	//   配置好的护栏由装配层套上 moderation.WithCallCounter（每次成功调用在 Redis 按日计数）。nil 表示不检查（只有不经 cmd 装配的测试）。
	//   GuardConfigured 为 false 时护栏模式只能是 off（管理端拒绝改成 sample / always，网关也不调 Guard）。
	Keyword         *keyword.Checker
	Guard           moderation.Checker
	GuardConfigured bool
	// GuardReady 不为 nil 时动态判断护栏可不可用（护栏也能在后台配置，改了不用重启）；为 nil 时看 GuardConfigured。
	// 一律经 GuardOK() 读。
	GuardReady func() bool

	// Channels 是后台「系统设置 › 渠道与站点」里配置的渠道：短信、在线支付、护栏、邮件、告警与员工通知机器人。
	// api、worker 能解开其中的密钥（channel_secret）；probe 解不开（不用这些渠道）。nil 表示不读后台配置（只有不经 cmd 装配的测试）。
	Channels *chancfg.Store

	// InternalMux 不为空时，/internal/* 路由注册到它（单独端口，只在引擎网段可达）；为空时与主路由同一个 mux（开发环境）。
	InternalMux *http.ServeMux
}

// GuardOK 报告第二层护栏现在可不可用（没配时护栏模式只能是 off，网关不调 Guard）。
func (d *Deps) GuardOK() bool {
	if d == nil {
		return false
	}
	if d.GuardReady != nil {
		return d.GuardReady()
	}
	return d.GuardConfigured
}

// Job 是一个定时任务。Run 为 nil 表示「已登记、尚未实现」，worker 启动时打印并跳过。
type Job struct {
	Name  string        // 全局唯一，建议 <模块>.<任务>，同时用作单实例锁名
	Proc  Process       // 在哪个进程跑：worker（默认）或 probe
	Every time.Duration // 执行间隔
	Run   func(ctx context.Context) error
	// Doc 写明这个任务做什么、对应文档章节，便于在启动日志里核对
	Doc string
}

// Module 是一个业务模块在装配层的入口。
type Module struct {
	Name         string
	Register     func(mux *http.ServeMux, d *Deps)
	Jobs         func(d *Deps) []Job
	SyncHandlers func(d *Deps) map[string]outbox.Handler // 引擎同步任务的处理函数，只在 worker 调用
}
