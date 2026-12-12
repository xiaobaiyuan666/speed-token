package verification

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
)

// Service 是验真编排。api 进程只用它的读写库能力（接口），probe 进程用它执行探针。
type Service struct {
	DB       *pgxpool.Pool
	Redis    *redis.Client
	Settings *settings.Store
	Clock    clock.Clock
	Log      *slog.Logger
	Opener   crypto.PurposeOpener // probe：解题目、解卖家 Key（地址复查）
	Sealer   crypto.Encrypter     // api：登记题目时加密
	Storage  storage.Store        // 证据包

	Prober   Prober  // probe：经引擎发探针；api 为 nil
	Channel  Channel // 验真 deployment 的注册与删除
	Resolver Resolver
	// DirectTransport 是直连卖家地址（地址复查）的 RoundTripper；nil 时用默认实现（不跟随重定向、经上游出站代理）
	DirectTransport http.RoundTripper
	EgressProxy     string
	PlatformIPs     string
	PlatformHosts   []string // 平台自己的域名（config.PlatformHostnames），上游地址不能用
	// DevHosts 是开发环境上游白名单（非生产环境从 ST_DEV_UPSTREAM_HOSTS 读，默认 mockupstream:9100）
	DevHosts map[string]string
	// RequireEgressProxy 为 true（非开发环境）时，未配 EgressProxy 就拒绝直连卖家地址（S3）
	RequireEgressProxy bool
	// ProxyPolicy 是卖家出站代理地址的准入规则（V0-2 与每日复查再查一次代理地址）
	ProxyPolicy proxyaddr.Policy
	// ReverseBase 是 egress 反代地址（ST_EGRESS_REVERSE_BASE_LOCAL）：配了代理的资产，每日复查的直连请求经它走卖家代理
	ReverseBase string

	// 并发：后台执行验真、自测的上限
	MaxRuns int
	// LeaseFor 是执行中报告的租约
	LeaseFor time.Duration
	// RunTimeout 是单次验真的上限
	RunTimeout time.Duration
	// RefreshModel 是 market 的即时重算（挂牌进出在售后调用）；nil 时不调用
	RefreshModel func(ctx context.Context, modelCode string) error
	// OverrideParams 非空时替换系统设置（测试用）
	OverrideParams func(p *params)

	mu       sync.Mutex
	inflight map[int64]bool
	sem      chan struct{}
	wg       sync.WaitGroup
}

// NewService 由 Deps 构造。
func NewService(d *app.Deps) *Service {
	s := &Service{
		DB: d.DB, Redis: d.Redis, Settings: d.Settings, Clock: d.Clock, Log: d.Log, Opener: d.Opener, Sealer: d.Encrypter,
		Storage: d.Storage, Channel: OutboxChannel{},
	}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if d.DB != nil {
		s.RefreshModel = market.New(d).RefreshModel
	}
	if d.Config != nil {
		s.EgressProxy = d.Config.EgressUpstreamProxy
		// 「平台自己」含入口 / 负载均衡 IP 与平台域名，不只出口 IP
		s.PlatformIPs = d.Config.PlatformIPList()
		s.PlatformHosts = d.Config.PlatformHostnames()
		s.RequireEgressProxy = !d.Config.IsDev()
		s.ReverseBase = d.Config.EgressReverseBaseLocal
		s.ProxyPolicy.PlatformIPs = ParsePlatformIPs(d.Config.EgressPublicIPs + "," + d.Config.PlatformIngressIPs)
		if d.Config.IsDev() {
			s.DevHosts = devHostsFromEnv()
			s.ProxyPolicy.DevHosts = proxyaddr.ParseDevHosts(d.Config.DevProxyHosts)
		}
		if d.Process == app.ProcProbe && d.Engine != nil {
			s.Prober = NewEngineProber(d.Engine.BaseURL(), d.Config.VerifyInternalKey)
		}
	}
	return s
}

func (s *Service) init() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight == nil {
		s.inflight = map[int64]bool{}
	}
	if s.sem == nil {
		n := s.MaxRuns
		if n <= 0 {
			n = 4
		}
		s.sem = make(chan struct{}, n)
	}
	if s.LeaseFor <= 0 {
		s.LeaseFor = 10 * time.Minute
	}
	if s.RunTimeout <= 0 {
		s.RunTimeout = 20 * time.Minute
	}
	if s.Channel == nil {
		s.Channel = OutboxChannel{}
	}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
}

func (s *Service) params(ctx context.Context) params {
	p := loadParams(ctx, s.Settings)
	if s.OverrideParams != nil {
		s.OverrideParams(&p)
	}
	return p
}

func (s *Service) now() time.Time { return s.Clock.Now() }

// Wait 等后台执行完（测试用）。
func (s *Service) Wait() { s.wg.Wait() }

// beijingDayStart 返回北京时间当日零点（UTC）。
func beijingDayStart(t time.Time) time.Time {
	b := t.In(clock.Shanghai)
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, clock.Shanghai).UTC()
}
