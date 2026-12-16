package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/contentsafety"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
)

// EngineKeys 取买家的引擎侧用户 Key（*engine.UserKeys 实现）。
type EngineKeys interface {
	Get(ctx context.Context, userID int64) (string, error)
}

type invalidator interface{ Invalidate(userID int64) }

// 默认值（示意；没有对应系统设置时用）。
const (
	defaultKeyRPM       = 600              // 每个 Key 的默认限速（「默认限速」，超限 429）
	defaultIPRPM        = 1200             // 每个调用 IP 的默认限速（「按 Key 和按 IP 两层限速」）
	defaultMaxOutput    = 16384            // 引擎预占的缺省输出量
	replayBudget        = 20 * time.Second // 网关层切换的首字节前总时间预算
	maxGatewayAttempts  = 3                // 受限选路：首次 + 最多 2 次重试
	defaultIdleTimeout  = 120 * time.Second
	snapshotTTL         = 2 * time.Second
	inflightTTLHeadroom = time.Minute
)

// Gateway 是推理网关。
type Gateway struct {
	db       *pgxpool.Pool
	rdb      *redis.Client
	settings *settings.Store
	hasher   *crypto.Hasher
	log      *slog.Logger
	keys     EngineKeys
	engine   string // LiteLLM 地址
	hc       *http.Client
	snaps    *snapStore
	lines    lineHealth
	lineIO   lineRedisGate
	meters   *meterSink
	rejs     *rejectionLog                    // 鉴权阶段被拒的拒绝日志
	clock    atomic.Pointer[func() time.Time] // 当前时间；测试经 setNow 替换（原子读写，后台刷写协程同时在读）

	// 内容安全（行为在 safety.go）：两层。kw 是词库层（nil 不查词库），mod 是护栏层（nil 不查；
	// guardOK=false 时护栏没配置，模式只能是 off，不调 mod）。enc 加密命中正文（crypto.PurposeContentHit），
	// hits 写 content_hits（正文只以密文落库，不进 Redis 与日志）。
	kw      *keyword.Checker
	mod     moderation.Checker
	guardOK bool
	guardFn func() bool // 护栏可在后台配置，不为 nil 时每次请求现判（Deps.GuardReady）
	enc     crypto.Encrypter
	hits    *contentsafety.Store
	csSlots chan struct{} // 命中记录后台写库的并发槽位（safety.go recordHit）

	tMax        time.Duration
	maxBody     int64
	idleTimeout time.Duration

	// ProtocolFallback 为 false 时 /v1/messages 不回落到 openai 协议挂牌，没有 anthropic 挂牌返回 503 no_native_listing。
	ProtocolFallback bool

	// NoCacheAffinity 关掉缓存亲和（只给测试用：看分流比例、组内选路的测试里同一请求体会被粘住）
	NoCacheAffinity bool
}

// New 用 Deps 构造网关。只建对象，不起后台协程。
func New(d *app.Deps) *Gateway {
	g := &Gateway{
		db: d.DB, rdb: d.Redis, settings: d.Settings, hasher: d.Hasher, log: d.Log,
		tMax: 600 * time.Second, maxBody: 4 << 20, idleTimeout: defaultIdleTimeout, ProtocolFallback: true,
	}
	if g.log == nil {
		g.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.EngineKeys != nil {
		g.keys = d.EngineKeys
	}
	if d.Engine != nil {
		g.engine = d.Engine.BaseURL()
	} else if d.Config != nil {
		g.engine = d.Config.EngineBaseURL
	}
	if d.Config != nil {
		if d.Config.GatewayTMax > 0 {
			g.tMax = d.Config.GatewayTMax
		}
		if d.Config.GatewayMaxBodyMB > 0 {
			g.maxBody = int64(d.Config.GatewayMaxBodyMB) << 20
		}
	}
	g.hc = &http.Client{Transport: &http.Transport{
		Proxy:               nil, // 引擎在内网，不走任何代理
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        512,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true, // SSE 逐片透传，不要 gzip
		ForceAttemptHTTP2:   false,
	}}
	g.snaps = newSnapStore(d.DB, snapshotTTL)
	g.meters = &meterSink{db: d.DB, rdb: d.Redis, log: g.log}
	g.rejs = newRejectionLog(d.DB, func() time.Time { return g.now() })
	g.kw, g.mod, g.guardOK, g.guardFn, g.enc = d.Keyword, d.Guard, d.GuardConfigured, d.GuardReady, d.Encrypter
	g.csSlots = make(chan struct{}, csWriteSlots)
	if d.DB != nil {
		g.hits = contentsafety.NewStore(d.DB, d.Settings)
	}
	return g
}

// setInt 读整数系统设置，缺失或出错时用默认值。
func (g *Gateway) setInt(ctx context.Context, key string, def int64) int64 {
	if g.settings == nil {
		return def
	}
	v, err := g.settings.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// ---- Redis 计数（限速、在途并发、Key 额度在途预占）。Redis 不可用时放行并记日志（不因缓存抖动全站不可用，3.2（5））。----

func (g *Gateway) rateOK(ctx context.Context, key string, limit int64) bool {
	if g.rdb == nil || limit <= 0 {
		return true
	}
	slot := strconv.FormatInt(g.now().Unix()/60, 10)
	n, err := redisx.CountWindow(ctx, g.rdb, redisx.Key("gw", "rpm", key, slot), 2*time.Minute)
	if err != nil {
		g.log.Warn("gateway: rate counter unavailable", "err", err)
		return true
	}
	return n <= limit
}

// 在途计数的 Redis 脚本（审查修正）：加、超限回滚、续期在一个脚本里做完；减到 0 才删，也在同一个脚本里，
// 不会把并发进来的别人的计数一起删掉。被拒的请求不续期。
var (
	counterAcquireScript = redis.NewScript(`
local before = ARGV[4]
if before ~= "0" then
  -- 按非负整数的十进制字符串比较，避免 Lua 浮点数在大额临界值上丢失精度。
  local held = redis.call("get", KEYS[1])
  if held and string.match(held, "^[1-9]%d*$") and
     (#held > #before or (#held == #before and held >= before)) then return 0 end
end
local n = redis.call("incrby", KEYS[1], ARGV[1])
local limit = tonumber(ARGV[2])
if limit > 0 and n > limit then
  if redis.call("decrby", KEYS[1], ARGV[1]) <= 0 then redis.call("del", KEYS[1]) end
  return 0
end
redis.call("pexpire", KEYS[1], ARGV[3])
return 1`)
	counterReleaseScript = redis.NewScript(`
if redis.call("decrby", KEYS[1], ARGV[1]) <= 0 then redis.call("del", KEYS[1]) end
return 1`)
	// 并发名额（ZSET，成员 = 本次请求的令牌，分数 = 取得时间毫秒）：先清掉超过 ttl 的旧成员（进程被杀、没来得及释放的），
	// 再加自己；超限把自己删掉。漏释放的名额最多占 ttl（tMax + 余量），与客户端是否持续重试无关。
	slotAcquireScript = redis.NewScript(`
local now = tonumber(ARGV[1])
redis.call("zremrangebyscore", KEYS[1], "-inf", now - tonumber(ARGV[3]))
redis.call("zadd", KEYS[1], now, ARGV[4])
local limit = tonumber(ARGV[2])
if limit > 0 and redis.call("zcard", KEYS[1]) > limit then
  redis.call("zrem", KEYS[1], ARGV[4])
  return 0
end
redis.call("pexpire", KEYS[1], ARGV[3])
return 1`)
	slotReleaseScript = redis.NewScript(`
redis.call("zrem", KEYS[1], ARGV[1])
if redis.call("zcard", KEYS[1]) == 0 then redis.call("del", KEYS[1]) end
return 1`)
)

func (g *Gateway) inflightTTL() time.Duration { return g.tMax + inflightTTLHeadroom }

// acquire 对计数键加 delta，超过 limit（limit ≤ 0 表示不限）时回滚并返回 false。返回释放函数。用于按金额累加的 Key 额度预留（keyres）。
func (g *Gateway) acquire(ctx context.Context, key string, delta, limit int64) (bool, func()) {
	return g.acquireCounter(ctx, key, delta, limit, 0)
}

// acquireCounter 可在同一个脚本内额外检查加之前的计数。beforeLimit > 0 时，
// 已达上限就拒绝，不续期；尚有余量则允许本次预估超过余量。
func (g *Gateway) acquireCounter(ctx context.Context, key string, delta, limit, beforeLimit int64) (bool, func()) {
	noop := func() {}
	if g.rdb == nil || delta <= 0 {
		return true, noop
	}
	k := redisx.Key("gw", key)
	ok, err := counterAcquireScript.Run(ctx, g.rdb, []string{k}, delta, limit, g.inflightTTL().Milliseconds(), beforeLimit).Int()
	if err != nil {
		g.log.Warn("gateway: inflight counter unavailable", "err", err)
		return true, noop
	}
	if ok == 0 {
		return false, noop
	}
	return true, func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		counterReleaseScript.Run(cctx, g.rdb, []string{k}, delta)
	}
}

// acquireSlot 取一个并发名额（账号级余额并发 inflight、单 Key 并发 keyconc）：limit ≤ 0 不限。返回释放函数。
// Redis 不可用时放行。
func (g *Gateway) acquireSlot(ctx context.Context, key string, limit int64) (bool, func()) {
	noop := func() {}
	if g.rdb == nil {
		return true, noop
	}
	k := redisx.Key("gw", key)
	tok := ids.NewRequestID()
	ok, err := slotAcquireScript.Run(ctx, g.rdb, []string{k}, g.now().UnixMilli(), limit, g.inflightTTL().Milliseconds(), tok).Int()
	if err != nil {
		g.log.Warn("gateway: inflight slots unavailable", "err", err)
		return true, noop
	}
	if ok == 0 {
		return false, noop
	}
	return true, func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		slotReleaseScript.Run(cctx, g.rdb, []string{k}, tok)
	}
}

// peekSlots 读并发名额当前占用数（不含已超过 ttl 的旧成员）。
func (g *Gateway) peekSlots(ctx context.Context, key string) int64 {
	if g.rdb == nil {
		return 0
	}
	lo := strconv.FormatInt(g.now().UnixMilli()-g.inflightTTL().Milliseconds(), 10)
	n, err := g.rdb.ZCount(ctx, redisx.Key("gw", key), "("+lo, "+inf").Result()
	if err != nil {
		return 0
	}
	return n
}

// peek 读计数键当前值。
func (g *Gateway) peek(ctx context.Context, key string) int64 {
	if g.rdb == nil {
		return 0
	}
	v, err := g.rdb.Get(ctx, redisx.Key("gw", key)).Int64()
	if err != nil {
		return 0
	}
	return v
}

func (g *Gateway) snapshot(ctx context.Context) (*snapshot, *apiErr) {
	sn, err := g.snaps.Get(ctx)
	if err != nil {
		g.log.Error("gateway: snapshot load failed", "err", err)
		return nil, errUnavailable
	}
	return sn, nil
}

// recordCallIP 采集调用 IP（identity_signals kind 5；只存 HMAC，由 account.RecordSignal 写）。
// 同一买家同一 IP 10 分钟内只写一次（Redis 去抖），异步执行，不影响转发。
func (g *Gateway) recordCallIP(userID int64, ip string) {
	if g.hasher == nil || g.rdb == nil || ip == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ok, err := g.rdb.SetNX(ctx, redisx.Key("gw", "sig", ids.Encode(userID), ip), 1, 10*time.Minute).Result()
		if err != nil || !ok {
			return
		}
		if err := account.RecordSignal(ctx, g.db, g.hasher, userID, enum.SignalCallIP, ip, g.now()); err != nil {
			g.log.Warn("gateway: record call ip failed", "err", err)
		}
	}()
}

// now 返回网关当前时间（默认 time.Now）。
func (g *Gateway) now() time.Time {
	if f := g.clock.Load(); f != nil {
		return (*f)()
	}
	return time.Now()
}

// setNow 替换时钟（测试用）。
func (g *Gateway) setNow(f func() time.Time) { g.clock.Store(&f) }
