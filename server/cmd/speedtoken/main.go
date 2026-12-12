// Command speedtoken 是 SpeedToken 业务层的唯一二进制，按子命令分进程：
//
//	speedtoken api      业务与推理接口（ST_HTTP_ADDR，默认 127.0.0.1:18080；ST_INTERNAL_ADDR 非空时 /internal/* 单独监听）
//	speedtoken worker   入账、对账、结算、行情聚合、引擎同步（唯一持有 LiteLLM master key 的进程）
//	speedtoken probe    验真探针（持有内部验真 Key 与解密权限，不持有 master key）
//	speedtoken egress   上游出站代理（第二层；LiteLLM 与 probe 访问卖家上游的唯一出口；只持有卖家代理配置的封装私钥）
//	                    worker、probe、egress 另有健康与指标端口：ST_HEALTH_ADDR（默认 127.0.0.1:8090，/healthz、/metrics），
//	                    ST_METRICS_ADDR（只出 /metrics，生产绑 engine 网段固定 IP）；api 的指标在 /internal/metrics
//	speedtoken migrate  执行 migrations/（全新库走基线，已有库逐个补执行；可重复执行）
//	speedtoken seed     写入开发环境种子数据（生产环境拒绝执行）
//	speedtoken admin-create --username … --role super|ops|finance [--display-name …]
//	                    在服务器上建后台账号（生产初始化首个超管）：密码从标准输入读（终端不回显），首次登录须改密并绑定两步验证
//	speedtoken import-init --file … --requested-by … [--dry-run] | --approve <imp_…> --by <超管账号名>
//	                    发起数据导入（模型目录、官方端点、平台默认费率、协议与披露文案），超管在服务器上用 --approve 复核通过后生效
//	speedtoken sealbox-keygen [kid]  生成一对 egress 封装密钥，只打印到标准输出，由运维重定向到文件；不读配置、不写日志
//	speedtoken kms-keygen --out <目录> [--init] [--version vN] | --out <目录> --promote vN
//	speedtoken kms-verify --dir <完整密钥环>   # 标准输入给样例密文，校验离线密钥环副本能解开（backup/pg-restore-drill.sh 用）
//	                    生成本地 KMS 密钥环的一个新版本（每个用途一对 X25519 密钥，私钥文件 0400）：首次必须 --init；
//	                    目录里已有密钥环时只暂存新版本（轮换第一步，旧版本私钥保留），各进程重建后 --promote 切当前版本。
//	                    不读配置（只看 ST_BACKUP_DIR 拒绝放进备份目录）、不打印私钥；按进程分发用 deploy/prod/scripts/kms-keyring.sh layout
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/app/devseed"
	"speedtoken/server/internal/app/wiring"
	"speedtoken/server/internal/egress"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/metrics"
	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/netguard"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/sealbox"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/migrations"
)

const usage = `用法: speedtoken <api|worker|probe|egress|migrate|seed|admin-create|import-init|sealbox-keygen [kid]|kms-keygen --out <目录> [--init] [--version vN] | --promote vN|kms-verify --dir <完整密钥环>>`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	if cmd == "sealbox-keygen" {
		// 不加载配置与 .env、不建日志：密钥只出现在标准输出
		kid := ""
		if len(os.Args) > 2 {
			kid = os.Args[2]
		}
		if err := sealboxKeygen(os.Stdout, kid, time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "sealbox-keygen:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "kms-keygen" {
		// 同 sealbox-keygen：不加载配置与 .env、不建日志；私钥只写文件
		if err := kmsKeygen(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "kms-keygen:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "kms-verify" {
		// 恢复演练用离线密钥环副本解样例密文。不加载配置与 .env、不连库；只打印用途、版本与结果
		if err := kmsVerify(os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "kms-verify:", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "配置错误:", err)
		os.Exit(1)
	}
	log := newLogger(cfg)
	slog.SetDefault(log)
	ids.SetNode(cfg.NodeID)
	if cfg.DevFlag("ST_DEV_ALLOW_FAKE_IP") {
		netguard.SetDevAllowed([]netip.Prefix{netguard.FakeIPPrefix}) // asset、verification、egress 共用（platform/netguard）
	}
	for _, r := range cfg.DevRelaxations() {
		log.Warn("!!! 开发放宽项生效，禁止用于生产 !!!", "item", r)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "api":
		err = runAPI(ctx, cfg, log)
	case "worker":
		err = runWorker(ctx, cfg, log)
	case "probe":
		err = runProbe(ctx, cfg, log)
	case "egress":
		scrubSecrets(cfg, procEgress) // 代理不需要主密钥、master key、验真 Key；封装私钥由 egress.Run 读后自行清除
		err = egress.Run(ctx, cfg, log)
	case "migrate":
		err = runMigrate(ctx, cfg, log)
	case "seed":
		err = runSeed(ctx, cfg, log)
	case "admin-create", "import-init", "platform-seller", "managed-handoff":
		// 运维在终端里直接跑的命令：错误原样打到标准错误（导入校验会列出多条问题），不走 JSON 日志
		if cmd == "admin-create" {
			err = runAdminCreate(ctx, cfg, os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
		} else if cmd == "managed-handoff" {
			err = runManagedHandoff(ctx, cfg, os.Args[2:], os.Stdout)
		} else if cmd == "platform-seller" {
			err = runPlatformSeller(ctx, cfg, os.Args[2:], os.Stdout)
		} else {
			err = runImportInit(ctx, cfg, os.Args[2:], os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, cmd+":", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error(cmd+" exited", "err", err)
		os.Exit(1)
	}
}

func newLogger(cfg *config.Config) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.LogLevel))
	opts := &slog.HandlerOptions{Level: lvl}
	if cfg.IsDev() {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}

// newDeps 按进程权限构造依赖。
// devStack 是开发环境的替身（README「开发替身」）：LocalKMS、本地目录存储、mockpay。只看 cfg，不读 ST_KMS_* 等生产变量，
// 不连库（rdb 只交给 mockpay 记账，构造时不发请求），所以「开发行为不变」不带数据库也能测。
func devStack(cfg *config.Config, rdb *redisx.Client) (*crypto.LocalKMS, storage.Store, *paychan.Registry, error) {
	if err := cfg.Require("ST_MASTER_KEY", cfg.MasterKey); err != nil {
		return nil, nil, nil, err
	}
	k, err := crypto.NewLocalKMS(cfg.MasterKeyVersion, cfg.MasterKey, cfg.MasterKeyPrevious)
	if err != nil {
		return nil, nil, nil, err
	}
	dir, err := storage.NewLocalDir(cfg.FileDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("对象存储目录 %s: %w", cfg.FileDir, err)
	}
	mockSecret := hmac.New(sha256.New, []byte(cfg.HashPepper))
	mockSecret.Write([]byte("mockpay-callback-v1"))
	return k, dir, paychan.NewDevRegistry(paychan.NewMock(mockSecret.Sum(nil), rdb)), nil
}

func newDeps(ctx context.Context, cfg *config.Config, log *slog.Logger, proc app.Process) (*app.Deps, func(), error) {
	if err := cfg.Require("ST_DB_URL", cfg.DBURL, "ST_REDIS_URL", cfg.RedisURL, "ST_HASH_PEPPER", cfg.HashPepper); err != nil {
		return nil, nil, err
	}
	// 生产：先读齐 KMS、对象存储、短信、支付的配置（缺哪个变量一次列全），配置不全不连库就退出
	var prod *prodChannels
	if !cfg.IsDev() {
		pc, err := loadProdConfig(os.Getenv, proc)
		if err != nil {
			return nil, nil, fmt.Errorf("生产配置不完整（%s 进程）:\n%w", proc, err)
		}
		if prod, err = buildProd(pc, log, clock.Real{}); err != nil {
			return nil, nil, fmt.Errorf("生产渠道初始化失败（%s 进程）: %w", proc, err)
		}
	}
	// 生产里 api、worker、probe 在内部网络解析不了外部域名：地址安全检查经上游出站代理的 /_resolve 解析（netguard.EgressResolver）
	if !cfg.IsDev() && strings.TrimSpace(cfg.EgressUpstreamProxy) != "" {
		if er, err := netguard.NewEgressResolver(cfg.EgressUpstreamProxy); err == nil {
			netguard.SetDefaultResolver(er)
		} else {
			return nil, nil, err
		}
	}
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-"+string(proc))
	if err != nil {
		return nil, nil, err
	}
	rdb, err := redisx.Open(ctx, cfg.RedisURL)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	closers := []func(){pool.Close, func() { _ = rdb.Close() }}
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	hasher, err := crypto.NewHasher(cfg.HashPepper)
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	// KMS、对象存储、短信、支付：开发环境是替身（README「开发替身」），生产是 prodChannels（docs/07）
	var (
		localKMS *crypto.LocalKMS
		files    storage.Store
		sms      auth.SMSSender
		pay      *paychan.Registry
	)
	if prod == nil {
		if localKMS, files, pay, err = devStack(cfg, rdb); err != nil {
			cleanup()
			return nil, nil, err
		}
	} else {
		files, sms, pay = prod.Storage, prod.SMS, prod.Pay
	}
	// 审计根文件：生产设了 ST_AUDIT_ROOT_BUCKET 时写单独的 WORM 桶；开发环境与未设时同主存储（未设已在 buildProd 打警告）
	auditFiles := files
	if prod != nil && prod.AuditStorage != nil {
		auditFiles = prod.AuditStorage
	}

	// 生产 api 的短信发送器先看后台配置（dynSMS，wireChannels 接上），没打开再用环境变量的
	var dsms *dynSMS
	if prod != nil && proc == app.ProcAPI {
		dsms = &dynSMS{env: sms}
		sms = dsms
	}
	codes := auth.NewCodes(rdb, cfg.IsDev(), cfg.DevSMSCode, sms, log)
	codes.GlobalDailyMax = cfg.SMSGlobalDailyMax // 全平台验证码短信日预算
	userRealm, staffRealm := auth.DefaultRealms(cfg.UserSessionTTL, cfg.UserSessionIdle, cfg.StaffSessionTTL, cfg.StaffSessionIdle)
	d := &app.Deps{
		Process:  proc,
		Config:   cfg,
		Log:      log.With("proc", string(proc)),
		Clock:    clock.Real{},
		DB:       pool,
		Redis:    rdb,
		Settings: settings.New(pool),
		Hasher:   hasher,
		Sessions: auth.NewManager(rdb, userRealm, staffRealm, cfg.CookieSecure),
		Codes:    codes,
		Pay:      pay,
		Storage:  files,
		// AuditStorage：审计根文件
		AuditStorage: auditFiles,
	}
	// 实名核验：开发环境假实现（不发请求，按证件号第 15～17 位模拟）；生产按 ST_KYC_PROVIDER（接入前不发请求，
	// 一律服务不可用转人工）。自动核验没有开关，是否自动通过只看渠道是否接入。
	if prod == nil {
		d.KYC = kycprovider.Fake{}
	} else if prod.KYC != nil {
		d.KYC = prod.KYC
	} else {
		d.KYC = kycprovider.Unconfigured{}
	}
	// 开发环境默认不走刷脸（e2e 照旧按二要素假核验）；ST_DEV_KYC_FACE=1 时个人实名走开发假刷脸（/api/dev/kycface/{id} 点「通过」）。
	// 生产由 wireChannels 按后台「支付宝身份验证」渠道装上。
	if prod == nil && strings.TrimSpace(os.Getenv("ST_DEV_KYC_FACE")) == "1" {
		d.KYCFace = kycprovider.FakeFace{PublicBase: strings.TrimSpace(os.Getenv("ST_PUBLIC_WEB_BASE"))}
	}
	// 采购发票查验：开发环境假实现（不发请求，按号码尾号模拟）；生产按 ST_INVOICE_VERIFY_PROVIDER（接入前不发请求）
	if prod == nil {
		d.InvoiceCheck = invoicecheck.Fake{}
	} else if prod.Invoice != nil {
		d.InvoiceCheck = prod.Invoice
	} else {
		d.InvoiceCheck = invoicecheck.Unconfigured{}
	}
	// 内容安全（两层）：第一层词库所有进程都装（惰性加载，只有 api 的网关用到）；
	// 第二层护栏：开发环境按 ST_MODERATION_PROVIDER，留空或 fake 用假实现（不发请求，按特征串 ST-MODERATION-HIT / ST-GUARD-HIT 判命中），
	// none = 不接（护栏只能关闭），aliyun = 真实服务（要编进适配器）。生产由 prod.go 按 ST_MODERATION_* 构造，没配时 Unconfigured、照常启动。
	// 配置好的护栏套上调用计数（Redis 按日计数，管理端估算费用）。
	if d.DB != nil {
		d.Keyword = keyword.NewLoader(d.DB, d.Log)
	}
	if prod == nil {
		mc, err := moderation.ConfigFromEnv(os.Getenv)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		if mc.Provider == moderation.ProviderNone && strings.TrimSpace(os.Getenv("ST_MODERATION_PROVIDER")) == "" {
			mc.Provider = moderation.ProviderFake
		}
		if d.Guard, err = moderation.New(mc); err != nil {
			cleanup()
			return nil, nil, err
		}
		d.GuardConfigured = mc.Provider != moderation.ProviderNone
	} else if prod.Guard != nil {
		d.Guard, d.GuardConfigured = prod.Guard, true
	} else {
		d.Guard = moderation.Unconfigured{}
	}
	if d.GuardConfigured {
		d.Guard = moderation.WithCallCounter(d.Guard, d.Redis)
	}
	// 开发环境按账号尾号模拟收款核验。生产渠道未接入时，结算模块按户名、账户类型和付款失败记录决定自动通过或转财务。
	if prod == nil {
		d.AccountVerify = accountverify.Fake{}
	} else {
		d.AccountVerify = accountverify.Unconfigured{}
	}

	// 权限按进程分配：master key 只给 worker；完整解密只给 worker、probe；内部验真 Key 只给 probe。
	// api 只能按用途解开买家的引擎 Key与 TOTP 密钥，卖家上游 Key 等其他用途解不开（密码学隔离，见 applyCrypto）。
	if prod == nil {
		applyCrypto(d, localKMS, proc)
	} else {
		applyCloudCrypto(d, prod.KMS, proc)
	}
	// 后台「系统设置 › 渠道与站点」配置的渠道。api、worker 读得出其中的密钥（channel_secret）；probe 不接
	if proc == app.ProcAPI || proc == app.ProcWorker {
		d.Channels = chancfg.New(d.Settings, pool, d.Opener, d.Encrypter)
	}
	if prod != nil {
		wireChannels(d, d.Channels, dsms, prod.Guard, os.Getenv, d.Log)
		if proc == app.ProcAPI || proc == app.ProcWorker {
			var st payEnabledReader
			if d.Channels != nil {
				st = d.Channels
			}
			lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			logPayChannels(lctx, st, prod.PayOff, d.Log)
			if proc == app.ProcAPI {
				logSMSChannel(lctx, st, prod.SMSOff, d.Log)
			}
			cancel()
		}
	}
	masterKey := ""
	switch proc {
	case app.ProcWorker:
		masterKey = cfg.EngineMasterKey
		d.EngineKeys = engine.NewUserKeys(pool, d.Opener, 0)
		if cfg.EngineSpendLogDSN != "" {
			sl, err := engine.OpenSpendLogs(ctx, cfg.EngineSpendLogDSN)
			if err != nil {
				log.Warn("SpendLogs 连接失败，对账任务不可用", "err", err)
			} else {
				d.SpendLogs = sl
				closers = append(closers, sl.Close)
			}
		}
	case app.ProcProbe:
	default:
		d.EngineKeys = engine.NewUserKeys(pool, d.Opener, 0)
	}
	d.Engine = engine.New(cfg.EngineBaseURL, masterKey)
	scrubSecrets(cfg, proc)
	return d, cleanup, nil
}

// apiUnwrapPurposes 是 api 进程能解开的用途：买家的引擎 Key（网关调 LiteLLM）、TOTP 密钥
// （后台登录在 api 进程里校验两步验证码，必须解开 staff.totp_secret_enc，admin 模块），
// 以及内容安全命中正文（两人审批通过后在 api 进程里解密查看，写 kms.decrypt 审计，明文不进日志）。
// 另有后台填的渠道密钥（channel_secret：发短信、下单与回调验签、护栏、邮件、告警转发都在 api）。
var apiUnwrapPurposes = []crypto.Purpose{crypto.PurposeEngineUserKey, crypto.PurposeTOTPSecret, crypto.PurposeContentHit, crypto.PurposeChannelSecret}

// apiOnlyPurposes 是只有 api 能解的用途：worker、probe 加密照常（全部用途），但解不开（命中正文只在 api
// 两人审批后解；worker 的清理任务只置空、删行，probe 连着卖家上游、暴露面最大）。
var apiOnlyPurposes = []crypto.Purpose{crypto.PurposeContentHit}

// probeDenyPurposes 是 probe 解不开的用途：apiOnlyPurposes，加上后台填的渠道密钥（probe 不发短信、不收付款、
// 不发邮件和告警，连着卖家上游、暴露面最大，不给它渠道密钥）。worker 要查单、关单、退款、发邮件，能解渠道密钥。
var probeDenyPurposes = append([]crypto.Purpose{crypto.PurposeChannelSecret}, apiOnlyPurposes...)

// backendUnwrapPurposes 是 worker 能解的用途：全部已知用途去掉 apiOnlyPurposes。
func backendUnwrapPurposes() []crypto.Purpose { return purposesExcept(apiOnlyPurposes) }

// probeUnwrapPurposes 是 probe 能解的用途：全部已知用途去掉 probeDenyPurposes。
func probeUnwrapPurposes() []crypto.Purpose { return purposesExcept(probeDenyPurposes) }

func purposesExcept(deny []crypto.Purpose) []crypto.Purpose {
	var out []crypto.Purpose
	for _, p := range crypto.KnownPurposes {
		if !slices.Contains(deny, p) {
			out = append(out, p)
		}
	}
	return out
}

// applyCrypto 按进程注入加解密能力。worker、probe 拿完整 KMS（去掉 apiOnlyPurposes 的解包）；api 只拿受限视图（不含主密钥，只有 apiUnwrapPurposes
// 的解包私钥与全部用途的加密公钥），构造完立即清零完整 KMS 的主密钥，api 内存里不再有能解开卖家上游 Key 的密钥。
func applyCrypto(d *app.Deps, kms *crypto.LocalKMS, proc app.Process) {
	switch proc {
	case app.ProcWorker, app.ProcProbe:
		deny := apiOnlyPurposes
		if proc == app.ProcProbe {
			deny = probeDenyPurposes
		}
		env := crypto.NewEnvelope(crypto.DenyUnwrap(kms, deny...))
		d.Encrypter, d.Decrypter, d.Opener = crypto.NewEncryptOnly(kms), env, env
	default:
		restricted := kms.Restrict(apiUnwrapPurposes...)
		kms.Wipe()
		scoped := crypto.NewScoped(restricted, apiUnwrapPurposes...)
		d.Encrypter, d.Decrypter, d.Opener = scoped, nil, scoped
	}
}

// procEgress 是 egress 子命令（不构造 Deps，app 包里没有它的常量）。
const procEgress app.Process = "egress"

// sealboxKeygen 生成一对 egress 封装密钥并按 .env 行格式写到 w：ST_EGRESS_SEAL_KEYS（私钥，只给 egress）与
// ST_EGRESS_SEAL_PUBLIC（公钥，给 api）。kid 为空时用 e + UTC 日期时间。
func sealboxKeygen(w io.Writer, kid string, now time.Time) error {
	if kid == "" {
		kid = "e" + now.UTC().Format("200601021504")
	}
	priv, pub, err := sealbox.GenerateKey(kid)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "# egress 封装密钥 kid=%s；私钥只给 egress（换钥时新钥写在最前、旧钥用逗号接在后面保留），公钥给 api\n%s=%s\n%s=%s\n",
		kid, egress.EnvSealKeys, priv, "ST_EGRESS_SEAL_PUBLIC", pub)
	return err
}

// kmsKeygen：speedtoken kms-keygen --out <目录> [--init] [--version vN] | --out <目录> --promote vN。
// 首次用 --init 生成 v1；轮换不带 --init，只暂存新版本（current 不变），各进程带着新私钥重建后再 --promote 切 current。
// 只打印版本号、文件路径与后续步骤，不打印私钥。--out 不能在 ST_BACKUP_DIR 里（与 kms-keyring.sh 同一条规则）。
func kmsKeygen(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("kms-keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "密钥环目录（完整密钥环：全部用途的私钥，只在服务器上 root 0700 保存并离线备份）")
	ver := fs.String("version", "", "新版本号（留空：首版 v1，之后按 vN 递增）")
	initKR := fs.Bool("init", false, "首次生成（目录里还没有密钥环）；恢复服务器时不要用，先从离线备份恢复")
	promote := fs.String("promote", "", "把已暂存的版本设为当前版本（轮换第二步）")
	addPurpose := fs.Bool("add-purpose", false, "在当前版本里补生成新增的用途（如 channel_secret），不换版本、不动已有密钥")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数 %q", fs.Arg(0))
	}
	if *out == "" {
		return errors.New("--out 必填")
	}
	if bk := os.Getenv("ST_BACKUP_DIR"); bk != "" && pathInside(*out, bk) {
		return fmt.Errorf("--out %s 在备份目录 ST_BACKUP_DIR=%s 里：密钥会和数据库备份一起被异地同步，换到备份目录之外", *out, bk)
	}
	if *addPurpose {
		if *initKR || *ver != "" || *promote != "" {
			return errors.New("--add-purpose 不能和 --init、--version、--promote 一起用")
		}
		added, files, err := crypto.AddKeyringPurposes(*out)
		if err != nil {
			return err
		}
		if len(added) == 0 {
			_, err = fmt.Fprintln(stdout, "当前版本已有全部用途，不需要补。")
			return err
		}
		_, err = fmt.Fprintf(stdout, "已在当前版本补上用途 %v（权限 0400，已有密钥未改动）：\n  %s\n下一步：按进程分发并重建 api、worker、probe（deploy/prod/scripts/kms-keyring.sh layout），并重新离线备份整个 %s。\n",
			added, strings.Join(files, "\n  "), *out)
		return err
	}
	if *promote != "" {
		if *initKR || *ver != "" {
			return errors.New("--promote 不能和 --init、--version 一起用")
		}
		prev, err := crypto.PromoteKeyring(*out, *promote)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "当前版本已从 %s 切到 %s（%s）。按进程分发并重建 api、worker、probe 后按新版本加密（deploy/prod/scripts/kms-keyring.sh layout）。\n",
			prev, *promote, filepath.Join(*out, crypto.KeyringPubFile))
		return err
	}
	v, files, err := crypto.GenerateKeyring(*out, crypto.KeygenOptions{Version: *ver, Init: *initKR})
	if err != nil {
		return err
	}
	next := "按进程分发并重启 api、worker、probe（deploy/prod/scripts/kms-keyring.sh layout）"
	if !*initKR {
		next = fmt.Sprintf("新版本只是暂存（仍按旧版本加密）：按进程分发并重建 api、worker、probe，三个都起来后 speedtoken kms-keygen --out %s --promote %s，再分发、重建", *out, v)
	}
	_, err = fmt.Fprintf(stdout, "已生成本地 KMS 密钥环版本 %s（%d 个私钥，权限 0400；公钥环 %s）：\n  %s\n"+
		"下一步：离线备份整个 %s（丢了全部密文解不开；不要放进数据库备份）；%s。\n",
		v, len(files), filepath.Join(*out, crypto.KeyringPubFile), strings.Join(files, "\n  "), *out, next)
	return err
}

// pathInside 报告 p 是否在 parent 里（含相同；能解析符号链接时按解析后的路径比较）。
func pathInside(p, parent string) bool {
	abs := func(x string) string {
		a, err := filepath.Abs(x)
		if err != nil {
			a = filepath.Clean(x)
		}
		// p 可能还不存在：逐级向上找到存在的祖先再解析符号链接
		rest := ""
		for cur := a; ; {
			if r, err := filepath.EvalSymlinks(cur); err == nil {
				return filepath.Join(r, rest)
			}
			parentDir := filepath.Dir(cur)
			if parentDir == cur {
				return a
			}
			rest = filepath.Join(filepath.Base(cur), rest)
			cur = parentDir
		}
	}
	a, b := abs(p), abs(parent)
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, string(filepath.Separator))+string(filepath.Separator))
}

// scrubSecrets 在依赖构造完后清掉本进程不该持有的配置与环境变量（开发环境 .env 已被载入进程环境，一并清除）：
//   - 主密钥（ST_MASTER_KEY、ST_MASTER_KEY_PREVIOUS）：已在 KMS 对象里，所有进程都清；
//   - ST_HASH_PEPPER：已在 Hasher 与 mockpay 回调密钥里，所有进程都清；
//   - LiteLLM master key、SpendLogs DSN（LiteLLM 库凭据）：只留给 worker；
//   - 内部验真 Key：只留给 probe；
//   - egress 封装私钥（ST_EGRESS_SEAL_KEYS、ST_EGRESS_SEAL_KEYS_FILE）：只留给 egress（egress.Run 读完再清 ST_EGRESS_SEAL_KEYS）；
//   - 云服务与支付的明文密钥（cloudSecretEnv：KMS / OSS / 短信 AccessKey Secret、微信 APIv3 密钥、支付宝应用私钥）：
//     已在各客户端里，所有进程都清；egress 从不读它们。
func scrubSecrets(cfg *config.Config, proc app.Process) {
	cfg.MasterKey, cfg.MasterKeyPrevious, cfg.HashPepper = "", "", ""
	unset := append([]string{"ST_MASTER_KEY", "ST_MASTER_KEY_PREVIOUS", "ST_HASH_PEPPER"}, cloudSecretEnv...)
	if proc != procEgress {
		unset = append(unset, egress.EnvSealKeys, egress.EnvSealKeysFile)
	}
	if proc != app.ProcWorker {
		cfg.EngineMasterKey, cfg.EngineSpendLogDSN = "", ""
		unset = append(unset, "ST_ENGINE_MASTER_KEY", "ST_ENGINE_SPENDLOG_DSN")
	}
	if proc != app.ProcProbe {
		cfg.VerifyInternalKey = ""
		unset = append(unset, "ST_VERIFY_INTERNAL_KEY")
	}
	for _, k := range unset {
		_ = os.Unsetenv(k)
	}
}

func runAPI(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	d, cleanup, err := newDeps(ctx, cfg, log, app.ProcAPI)
	if err != nil {
		return err
	}
	defer cleanup()
	h := wiring.BuildHTTP(d, cfg.InternalAddr != "")

	servers := []*http.Server{newServer(cfg.HTTPAddr, h.Public)}
	if h.Internal != nil {
		servers = append(servers, newServer(cfg.InternalAddr, h.Internal))
	}
	errc := make(chan error, len(servers))
	for _, s := range servers {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			return fmt.Errorf("监听 %s: %w", s.Addr, err)
		}
		d.Log.Info("api listening", "addr", s.Addr)
		go func(s *http.Server, ln net.Listener) {
			if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(s, ln)
	}
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	// 等流式请求排空，上限 T_MAX
	d.Log.Info("api shutting down", "grace", cfg.GatewayTMax.String())
	sctx, cancel := context.WithTimeout(context.Background(), cfg.GatewayTMax)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	return nil
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       0, // 请求体大小由网关和 ReadJSON 限制
		WriteTimeout:      0, // 流式响应用 http.ResponseController 按分片续期（8.2）
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

func runWorker(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if cfg.EngineMasterKey == "" {
		log.Warn("ST_ENGINE_MASTER_KEY 为空：引擎同步任务会全部失败")
	}
	d, cleanup, err := newDeps(ctx, cfg, log, app.ProcWorker)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := startHealth(ctx, cfg, d); err != nil {
		return err
	}
	jobs, err := wiring.Jobs(d, app.ProcWorker)
	if err != nil {
		return err
	}
	handlers, owners, err := wiring.SyncHandlers(d)
	if err != nil {
		return err
	}
	for kind, owner := range owners {
		_, ok := handlers[kind]
		d.Log.Info("sync handler", "kind", kind, "owner", owner, "implemented", ok)
	}
	done := make(chan struct{})
	go func() { app.RunOutbox(ctx, d, handlers); close(done) }()
	app.RunJobs(ctx, d, jobs)
	<-done
	return nil
}

func runProbe(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	d, cleanup, err := newDeps(ctx, cfg, log, app.ProcProbe)
	if err != nil {
		return err
	}
	defer cleanup()
	if cfg.VerifyInternalKey == "" {
		d.Log.Warn("ST_VERIFY_INTERNAL_KEY 为空：探针无法经引擎验真 deployment 发请求")
	}
	if err := startHealth(ctx, cfg, d); err != nil {
		return err
	}
	jobs, err := wiring.Jobs(d, app.ProcProbe)
	if err != nil {
		return err
	}
	app.RunJobs(ctx, d, jobs)
	<-ctx.Done()
	return nil
}

// startHealth 给 worker、probe 起健康与指标端口：ST_HEALTH_ADDR（默认 127.0.0.1:8090，只绑容器回环）出 /healthz 与 /metrics，
// compose 用 wget 做健康检查；ST_METRICS_ADDR（生产绑 engine 网段固定 IP）只出 /metrics 给 Prometheus。
// /healthz 检查业务库与业务 Redis 可达（失败只回组件名）。生产监听失败即退出；开发环境同机跑 worker、probe 时端口可能冲突，只告警。
func startHealth(ctx context.Context, cfg *config.Config, d *app.Deps) error {
	_, err := metrics.StartHealth(ctx, metrics.HealthOptions{
		Process: string(d.Process), HealthAddr: cfg.HealthAddr, MetricsAddr: cfg.MetricsAddr,
		Gatherer: wiring.MetricsRegistry(d.Process), Log: d.Log, Check: depsHealth(d),
	})
	if err != nil && cfg.IsDev() {
		d.Log.Warn("健康 / 指标端口没有起来（开发环境继续运行；同机多进程请分别设置 ST_HEALTH_ADDR）", "err", err)
		return nil
	}
	return err
}

// depsHealth 检查业务库与 Redis；返回的错误只含组件名，不含连接串或驱动原文。
func depsHealth(d *app.Deps) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		var bad []string
		if d.DB == nil || d.DB.Ping(ctx) != nil {
			bad = append(bad, "db")
		}
		if d.Redis == nil || d.Redis.Ping(ctx).Err() != nil {
			bad = append(bad, "redis")
		}
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, ","))
		}
		return nil
	}
}

func runMigrate(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if err := cfg.Require("ST_DB_URL", cfg.DBURL); err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-migrate")
	if err != nil {
		return err
	}
	defer pool.Close()
	done, err := migrate.Up(ctx, pool, migrations.FS, log)
	if err != nil {
		return err
	}
	if len(done) == 0 {
		log.Info("migrate: 已是最新，无需执行")
	} else {
		log.Info("migrate: 完成", "applied", strings.Join(done, ","))
	}
	return nil
}

func runSeed(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if !cfg.IsDev() {
		return errors.New("seed 只用于开发环境（ST_ENV != prod）")
	}
	if err := cfg.Require("ST_DB_URL", cfg.DBURL); err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-seed")
	if err != nil {
		return err
	}
	defer pool.Close()
	files, err := storage.NewLocalDir(cfg.FileDir)
	if err != nil {
		return err
	}
	return devseed.Run(ctx, pool, devseed.Options{AdminUsername: "admin", AdminPassword: cfg.SeedAdminPassword, Store: files}, log)
}
