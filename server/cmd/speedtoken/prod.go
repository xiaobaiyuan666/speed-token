package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/app/wiring"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/auth/alisms"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/crypto/alikms"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/aliguard"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/paychan/alipay"
	"speedtoken/server/internal/platform/paychan/wechatpay"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/internal/platform/storage/alioss"
)

// 生产环境（ST_ENV=prod）的云服务与支付渠道装配（docs/07 第 6 节）。开发环境不走这里：
// newDeps 在 IsDev 时照旧用 LocalKMS、本地目录存储、固定验证码、mockpay。
//
// 各进程拿到的东西（凭证由部署按进程分发，env/*.env；这里只构造本进程需要的部分，多余的变量不读）：
//
//	         KMS 允许解包的用途        对象存储                短信   支付渠道（微信、支付宝）
//	api      engine_user_key、totp_secret、      OSS 或本地目录（读写删）  可选   可选 下单、回调、退款
//	         content_hit、channel_secret
//	worker   全部 8 个去掉 content_hit            ×（不需要，RAM 不给）    ×      可选 查单、关单、查退款（与 api 同一组渠道）
//	probe    再去掉 channel_secret（6 个）        OSS 或本地目录（写证据包） ×      ×
//
// 短信、支付、护栏（以及 notify 的邮件、report 的机器人）另可在管理端「系统设置 › 渠道与站点」配置：
// 后台打开且配置能用的优先，否则用这里按环境变量构造的（见 channels.go 的 wireChannels）。
//
// 审计根文件（写、分桶）：ST_AUDIT_ROOT_BUCKET 指定单独的桶（开合规保留策略 WORM），
// 地域、Endpoint、前缀、AccessKey 复用 ST_OSS_*。probe 写（RAM 只给 PutObject <前缀>audit/roots/*），api 读（审计链校验比对根文件）。
// 未设时根文件退回写主文件桶，启动时打警告（主桶不能整体开 WORM）。
//	egress   不构造任何云凭证（egress.Run 不调 newDeps；scrubSecrets 另把这些变量从进程环境清掉）
//
// AllowUnwrap 由这里按进程写死、不做成环境变量：配错时只会少权限、不会放大权限。
//
// KMS 两种生产模式（ST_KMS_PROVIDER）：
//
//	local   本地密钥环（前期默认，不买云 KMS）：ST_KMS_KEYRING_DIR 指向本进程的密钥环目录（compose 只读挂到 /run/kms），
//	        里面是全部用途的公钥与本进程允许解包用途的私钥（deploy/prod/scripts/kms-keyring.sh 生成与分发）；
//	        多了不该有的私钥、缺了要用的私钥、权限过宽一律拒绝启动（crypto.LoadKeyring）。ST_KMS_KEY_* 等阿里云变量不读。
//	aliyun  阿里云 KMS（以后量大了再切）：ST_KMS_*，见 alikms.ConfigFromEnv；两种模式包裹格式不同，切换时用 Envelope.RewrapFor 迁移。
//
// 两种模式都不允许 ST_MASTER_KEY（单一主密钥只用于开发）。
//
// 精简上线：对象存储、短信、支付渠道都可以先不接。
//
//	对象存储 ST_STORAGE_PROVIDER（api、probe 必填）：
//	  local   本机目录 ST_STORAGE_DIR（绝对路径，宿主机 /data/speedtoken/files 读写挂进 api、probe）；目录不存在、不可写、
//	          组或其他用户可访问一律拒绝启动（storage.OpenProdDir）。下载照旧经 api 鉴权后读出，不由 Nginx 直出。
//	          审计根文件写同目录下的 _audit-roots 子目录（不是 WORM，启动 WARN）。ST_OSS_*、ST_AUDIT_ROOT_BUCKET 不读。
//	  aliyun  阿里云 OSS（ST_OSS_*、ST_AUDIT_ROOT_BUCKET），与原来相同。
//	短信 ST_SMS_PROVIDER（只有 api）：留空或 none = 不接，照常启动，发验证码一律 503 sms_unavailable（注册、验证码登录、
//	  找回密码暂时用不了；后台账号密码 + TOTP 登录不受影响）；aliyun = 阿里云短信。留空却设了其他 ST_SMS_* = 配了一半，拒绝启动。
//	支付（api、worker）：微信（ST_PAY_WECHAT_*）、支付宝（ST_PAY_ALIPAY_*）各自独立：一个变量都没设 = 不开通该渠道；
//	  设了任何一个就按完整配置校验，缺项拒绝启动（配了一半）。两个都不开通时照常启动，买家只能对公转账（启动 WARN）。

// prodConfig 是从环境变量读出、尚未构造客户端的生产配置。nil 表示本进程不需要该服务。
type prodConfig struct {
	// KMSProvider 是 ST_KMS_PROVIDER：kmsLocal（本地密钥环）或 kmsAliyun
	KMSProvider string
	// KeyringDir 是 ST_KMS_KEYRING_DIR（只在 local 时有效）
	KeyringDir string
	// KMS 是阿里云 KMS 配置（只在 aliyun 时有效）；AllowUnwrap 两种模式都按进程写死（local 时传给 crypto.LoadKeyring）
	KMS alikms.Config
	// StorageProvider 是 ST_STORAGE_PROVIDER：storageLocal 或 storageAliyun；只在 api、probe 有值
	StorageProvider string
	// StorageDir 是 ST_STORAGE_DIR（只在 local 时有效）
	StorageDir string
	OSS        *alioss.Config
	// AuditOSS 是审计根文件桶（ST_AUDIT_ROOT_BUCKET）：除 Bucket 外与 OSS 相同。nil = 未设，根文件写主桶
	AuditOSS *alioss.Config
	// SMS 为 nil 且 SMSOff 时 api 不接短信
	SMS    *alisms.Config
	SMSOff bool
	// Wechat、Alipay 为 nil = 该渠道不开通；PayOff 表示 api / worker 两个都没开通（buildProd 打 WARN）
	Wechat *wechatpay.Config
	Alipay *alipay.Config
	PayOff bool
	// Invoice 是采购发票查验渠道（只有 api 进程要）。Provider 为空 = 不接（一律服务不可用、财务人工查验）
	Invoice *invoicecheck.Config
	// KYC 是实名核验渠道（只有 api 进程要）。Provider 为空 = 不接（一律服务不可用、转人工审核）
	KYC *kycprovider.Config
	// Moderation 是阿里云 AI 安全护栏（第二层；只有 api）。ST_MODERATION_PROVIDER 为空或 none 时为 nil：
	// 不配护栏、照常启动（护栏只能关闭，只靠平台敏感词库）；aliyun 时缺项启动失败；fake 生产不允许。
	Moderation *moderation.Config
	// GuardOff 表示 api 没配护栏（buildProd 打 WARN）
	GuardOff bool
}

// prodChannels 是构造好的生产实现。
type prodChannels struct {
	KMS     crypto.KMS    // local：*crypto.LocalKMS（受限视图）；aliyun：*alikms.KMS
	Storage storage.Store // api、probe（OSS 或本地目录）；worker 为 nil
	// AuditStorage 是审计根文件存储：aliyun 且设了 ST_AUDIT_ROOT_BUCKET 时是单独的桶；
	// local 时是 ST_STORAGE_DIR/_audit-roots；nil 时装配层退回 Storage
	AuditStorage storage.Store
	SMS          auth.SMSSender        // 只有 api；没接短信时为 nil（发码返回 503 sms_unavailable）
	Pay          *paychan.Registry     // api、worker 注册配置了的微信 / 支付宝（可以一个都没有）；probe 为空注册表。生产一律不注册 mockpay
	Invoice      invoicecheck.Verifier // 只有 api；渠道接入前不发请求（chinatax / vendor / Unconfigured 都返回服务不可用）
	KYC          kycprovider.Verifier  // 只有 api；渠道接入前不发请求（vendor / Unconfigured 都返回服务不可用）
	// Guard 是阿里云 AI 安全护栏（第二层，只有 api）：组 1 在 loadProdConfig / buildProd 里按 ST_MODERATION_* 构造
	// （moderation.New，适配器 moderation/aliguard 由 import _ 编进来）。没配 ST_MODERATION_PROVIDER 时为 nil：照常启动，
	// 装配层用 moderation.Unconfigured、GuardConfigured=false（护栏只能关闭，preflight WARN）。
	Guard moderation.Checker
	// PayOff：环境变量里微信、支付宝都没配（api、worker）。只用于启动日志，实际是否可付以管理端渠道配置为准（logPayChannels）
	PayOff bool
	// SMSOff：环境变量没配短信（ST_SMS_PROVIDER 未设）。只用于启动日志，实际是否可发以管理端渠道配置为准（logSMSChannel）
	SMSOff bool
}

// payEnabledReader 读管理端渠道的启用开关（*chancfg.Store）。
type payEnabledReader interface {
	Enabled(ctx context.Context, code string) (bool, error)
}

// logPayChannels 在环境变量没配支付时，按管理端「系统设置 › 渠道与站点」的开关打一条准确的启动日志（就绪报告 C4）。
// 只看启用开关、不解密密钥；开关打开但配置有误时以首笔下单为准（管理端保存时已试构造客户端）。返回打出的级别，便于测试。
func logPayChannels(ctx context.Context, st payEnabledReader, envPayOff bool, log *slog.Logger) slog.Level {
	if !envPayOff {
		return slog.LevelInfo
	}
	if st == nil {
		log.Warn("在线支付渠道一个都没开通（环境变量 ST_PAY_WECHAT_*、ST_PAY_ALIPAY_* 都未设，本进程不读管理端渠道配置）：买家充值只能对公转账")
		return slog.LevelWarn
	}
	var on []string
	for _, c := range []struct{ code, name string }{{chancfg.Wechat, "微信支付"}, {chancfg.Alipay, "支付宝"}} {
		en, err := st.Enabled(ctx, c.code)
		if err != nil {
			log.Warn("环境变量 ST_PAY_WECHAT_*、ST_PAY_ALIPAY_* 都未设；读取管理端支付渠道开关失败，是否可在线支付以管理端「系统设置 › 渠道与站点」为准", "channel", c.code, "err", err)
			return slog.LevelWarn
		}
		if en {
			on = append(on, c.name)
		}
	}
	if len(on) == 0 {
		log.Warn("在线支付渠道一个都没开通（环境变量 ST_PAY_WECHAT_*、ST_PAY_ALIPAY_* 都未设，管理端「系统设置 › 渠道与站点」里微信支付、支付宝也都未启用）：买家充值只能对公转账；管理端启用后最多 30 秒生效，不用重启")
		return slog.LevelWarn
	}
	log.Info("在线支付使用管理端「系统设置 › 渠道与站点」的配置（环境变量 ST_PAY_* 未设）", "enabled", strings.Join(on, "、"))
	return slog.LevelInfo
}

// logSMSChannel 在环境变量没配短信时，按管理端「系统设置 › 渠道与站点」的短信开关打启动日志（原来只看环境变量，
// 管理端已开通时仍报「短信未接入」，会误导）。返回打出的级别，便于测试。
func logSMSChannel(ctx context.Context, st payEnabledReader, envSMSOff bool, log *slog.Logger) slog.Level {
	if !envSMSOff {
		return slog.LevelInfo
	}
	if st == nil {
		log.Warn("短信未接入（ST_SMS_PROVIDER 未设，本进程不读管理端渠道配置）：发验证码一律返回 503 sms_unavailable")
		return slog.LevelWarn
	}
	en, err := st.Enabled(ctx, chancfg.SMS)
	if err != nil {
		log.Warn("环境变量 ST_SMS_PROVIDER 未设；读取管理端短信开关失败，是否可发验证码以管理端「系统设置 › 渠道与站点」为准", "err", err)
		return slog.LevelWarn
	}
	if !en {
		log.Warn("短信未接入（环境变量 ST_SMS_PROVIDER 未设，管理端「系统设置 › 渠道与站点」里短信也未启用）：发验证码返回 503 sms_unavailable，买家暂时无法注册、用验证码登录或找回密码；后台账号登录不受影响；管理端启用后最多 30 秒生效，不用重启")
		return slog.LevelWarn
	}
	log.Info("短信使用管理端「系统设置 › 渠道与站点」的配置（环境变量 ST_SMS_PROVIDER 未设）")
	return slog.LevelInfo
}

// unwrapPurposes 是各进程允许解包的用途。未知进程返回 nil（不许解任何用途）。
func unwrapPurposes(proc app.Process) []crypto.Purpose {
	switch proc {
	case app.ProcAPI:
		return append([]crypto.Purpose(nil), apiUnwrapPurposes...)
	case app.ProcWorker:
		return backendUnwrapPurposes() // 不含 content_hit（只有 api 解）
	case app.ProcProbe:
		return probeUnwrapPurposes() // 另不含 channel_secret（probe 不用后台配置的渠道）
	}
	return nil
}

// KMS 模式（ST_KMS_PROVIDER）。
const (
	kmsLocal  = "local"
	kmsAliyun = "aliyun"
)

// 对象存储模式（ST_STORAGE_PROVIDER）。
const (
	storageLocal  = "local"
	storageAliyun = "aliyun"
)

// 短信与支付渠道「设没设」按下面这些变量判断：一个都没设 = 不开通；设了任何一个 = 要开通，按完整配置校验。
// ST_PAY_NOTIFY_BASE、ST_PAY_TIMEOUT_MS、ST_EGRESS_BIZ_PROXY 两个渠道共用，不算；ST_SMS_GLOBAL_DAILY_MAX 是限额设置，不算。
var (
	smsEnvVars = []string{"ST_SMS_ENDPOINT", "ST_SMS_SIGN_NAME", "ST_SMS_TEMPLATE_CODE", "ST_SMS_TEMPLATE_CODE_REGISTER",
		"ST_SMS_TEMPLATE_CODE_LOGIN", "ST_SMS_TEMPLATE_CODE_RESET", "ST_SMS_TEMPLATE_CODE_BIND", "ST_SMS_ACCESS_KEY_ID",
		"ST_SMS_ACCESS_KEY_SECRET", "ST_SMS_ACCESS_KEY_SECRET_FILE", "ST_SMS_TIMEOUT_MS"}
	wechatEnvVars = []string{wechatpay.EnvMchID, wechatpay.EnvAppID, wechatpay.EnvCertSerial, wechatpay.EnvPrivateKeyFile,
		wechatpay.EnvAPIv3Key, wechatpay.EnvAPIv3KeyFile, wechatpay.EnvPublicKeyID, wechatpay.EnvPublicKeyFile, wechatpay.EnvPlatformCertFiles}
	alipayEnvVars = []string{"ST_PAY_ALIPAY_APP_ID", "ST_PAY_ALIPAY_SELLER_ID", "ST_PAY_ALIPAY_PRIVATE_KEY_FILE", "ST_PAY_ALIPAY_PRIVATE_KEY",
		"ST_PAY_ALIPAY_APP_CERT_FILE", "ST_PAY_ALIPAY_PUBLIC_CERT_FILE", "ST_PAY_ALIPAY_ROOT_CERT_FILE", "ST_PAY_ALIPAY_RETURN_URL",
		"ST_PAY_ALIPAY_GATEWAY"}
)

// setVars 返回 names 里设了非空值的变量名。
func setVars(get func(string) string, names []string) []string {
	var out []string
	for _, k := range names {
		if get(k) != "" {
			out = append(out, k)
		}
	}
	return out
}

func needsStorage(proc app.Process) bool { return proc == app.ProcAPI || proc == app.ProcProbe }
func needsSMS(proc app.Process) bool     { return proc == app.ProcAPI }
func needsPay(proc app.Process) bool     { return proc == app.ProcAPI || proc == app.ProcWorker }
func needsInvoice(proc app.Process) bool { return proc == app.ProcAPI }

// needsModeration：只有 api（网关）调护栏；worker、probe 不读 ST_MODERATION_*。
func needsModeration(proc app.Process) bool { return proc == app.ProcAPI }

// loadProdConfig 读本进程需要的全部生产配置。缺的、错的一次列全（每条都点出变量名），不在这里发任何网络请求。
func loadProdConfig(env func(string) string, proc app.Process) (prodConfig, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	var pc prodConfig
	var errs []error
	if get("ST_MASTER_KEY") != "" || get("ST_MASTER_KEY_PREVIOUS") != "" {
		errs = append(errs, errors.New("生产环境不得设置 ST_MASTER_KEY / ST_MASTER_KEY_PREVIOUS（单一主密钥只用于开发；生产用本地密钥环 ST_KMS_PROVIDER=local 或云 KMS），请从 env 文件删除"))
	}
	switch p := strings.ToLower(get("ST_KMS_PROVIDER")); p {
	case kmsLocal:
		pc.KMSProvider = p
		switch dir := get("ST_KMS_KEYRING_DIR"); {
		case dir == "":
			errs = append(errs, errors.New("缺少环境变量 ST_KMS_KEYRING_DIR（ST_KMS_PROVIDER=local 时必填：本进程的本地密钥环目录，compose 挂在 /run/kms）"))
		case !filepath.IsAbs(dir):
			errs = append(errs, fmt.Errorf("ST_KMS_KEYRING_DIR 要用绝对路径: %q", dir))
		default:
			pc.KeyringDir = dir
		}
	case kmsAliyun:
		pc.KMSProvider = p
		kc, err := alikms.ConfigFromEnv(env)
		if err != nil {
			errs = append(errs, err)
		}
		pc.KMS = kc
	case "":
		errs = append(errs, errors.New("缺少环境变量 ST_KMS_PROVIDER（生产填 local（本地密钥环）或 aliyun（阿里云 KMS））"))
	default:
		errs = append(errs, fmt.Errorf("ST_KMS_PROVIDER=%q 不支持：生产填 local（本地密钥环）或 aliyun（阿里云 KMS）", p))
	}
	pc.KMS.AllowUnwrap = unwrapPurposes(proc)

	if needsStorage(proc) {
		switch p := strings.ToLower(get("ST_STORAGE_PROVIDER")); p {
		case storageLocal:
			pc.StorageProvider = p
			switch dir := get("ST_STORAGE_DIR"); {
			case dir == "":
				errs = append(errs, errors.New("缺少环境变量 ST_STORAGE_DIR（ST_STORAGE_PROVIDER=local 时必填：文件目录的容器内绝对路径，compose 挂在 /data/files）"))
			case !filepath.IsAbs(dir):
				errs = append(errs, fmt.Errorf("ST_STORAGE_DIR 要用绝对路径: %q", dir))
			default:
				pc.StorageDir = filepath.Clean(dir)
			}
		case storageAliyun:
			pc.StorageProvider = p
			if c, err := alioss.ConfigFromEnv(env); err != nil {
				errs = append(errs, err)
			} else {
				pc.OSS = &c
				if ac, err := auditOSSConfig(c, get("ST_AUDIT_ROOT_BUCKET")); err != nil {
					errs = append(errs, err)
				} else {
					pc.AuditOSS = ac
				}
			}
		case "":
			errs = append(errs, errors.New("缺少环境变量 ST_STORAGE_PROVIDER（生产填 local（本机目录）或 aliyun（阿里云 OSS））"))
		default:
			errs = append(errs, fmt.Errorf("ST_STORAGE_PROVIDER=%q 不支持：生产填 local（本机目录）或 aliyun（阿里云 OSS）", p))
		}
	}
	if needsSMS(proc) {
		switch p := strings.ToLower(get("ST_SMS_PROVIDER")); p {
		case "", "none":
			if set := setVars(get, smsEnvVars); len(set) > 0 {
				errs = append(errs, fmt.Errorf("短信只配了一半：ST_SMS_PROVIDER 未设（或为 none），却设了 %s；开通短信填 ST_SMS_PROVIDER=aliyun 并配全，不开通就把这些变量删掉或注释",
					strings.Join(set, "、")))
			} else {
				pc.SMSOff = true // 不接短信：照常启动，发码 503 sms_unavailable
			}
		default: // aliyun；其他取值由 alisms.ConfigFromEnv 拒绝
			if c, err := alisms.ConfigFromEnv(env); err != nil {
				errs = append(errs, err)
			} else {
				pc.SMS = &c
			}
		}
	}
	if needsPay(proc) {
		if set := setVars(get, wechatEnvVars); len(set) > 0 {
			if c, err := wechatpay.ConfigFromEnv(env); err != nil {
				errs = append(errs, fmt.Errorf("微信支付配置不完整（已设 %s；不开通微信支付就把 ST_PAY_WECHAT_* 全部删掉或注释）:\n%w", strings.Join(set, "、"), err))
			} else {
				pc.Wechat = &c
			}
		}
		if set := setVars(get, alipayEnvVars); len(set) > 0 {
			if c, err := alipay.ConfigFromEnv(env); err != nil {
				errs = append(errs, fmt.Errorf("支付宝配置不完整（已设 %s；不开通支付宝就把 ST_PAY_ALIPAY_* 全部删掉或注释）:\n%w", strings.Join(set, "、"), err))
			} else {
				pc.Alipay = &c
			}
		}
		pc.PayOff = pc.Wechat == nil && pc.Alipay == nil
	}
	if needsInvoice(proc) {
		if c, err := invoicecheck.ConfigFromEnv(env); err != nil {
			errs = append(errs, err)
		} else {
			pc.Invoice = &c
		}
		if c, err := kycprovider.ConfigFromEnv(env); err != nil {
			errs = append(errs, err)
		} else {
			pc.KYC = &c
		}
	}
	if needsModeration(proc) {
		switch p := strings.ToLower(get("ST_MODERATION_PROVIDER")); p {
		case "", moderation.ProviderNone:
			pc.GuardOff = true // 未配置护栏：照常启动，护栏模式只能是 off
		case moderation.ProviderFake:
			errs = append(errs, errors.New("ST_MODERATION_PROVIDER=fake 只用于开发：生产填 aliyun（阿里云 AI 安全护栏），不用护栏就留空"))
		default: // aliyun；其他取值由 ConfigFromEnv 拒绝
			if c, err := moderation.ConfigFromEnv(env); err != nil {
				errs = append(errs, err)
			} else {
				pc.Moderation = &c
			}
		}
	}
	if len(errs) > 0 {
		return prodConfig{}, errors.Join(errs...)
	}
	return pc, nil
}

// auditOSSConfig 由主桶配置派生审计根文件桶配置：只换 Bucket，其余（地域、Endpoint、前缀、
// SSE、AccessKey、代理）复用 ST_OSS_*。bucket 为空返回 nil（未分桶）；与主桶同名视为配错（主桶不能开 WORM，分桶就没有意义）。
func auditOSSConfig(main alioss.Config, bucket string) (*alioss.Config, error) {
	if bucket == "" {
		return nil, nil
	}
	if bucket == main.Bucket {
		return nil, fmt.Errorf("ST_AUDIT_ROOT_BUCKET 不能与 ST_OSS_BUCKET 相同（%q）：根文件要放在单独开了合规保留策略的桶里；不分桶就留空", bucket)
	}
	c := main
	c.Bucket = bucket
	return &c, nil
}

// buildProd 按配置构造客户端（New 都只做本地校验与初始化，不发网络请求）。
func buildProd(pc prodConfig, log *slog.Logger, clk clock.Clock) (*prodChannels, error) {
	if clk == nil {
		clk = clock.Real{}
	}
	out := &prodChannels{Pay: paychan.NewRegistry()}
	// st_kms_decrypt_total 两种模式都由信封层计（kms.decrypt 审计由调用方写），与 KMS 实现无关
	switch pc.KMSProvider {
	case kmsLocal:
		lk, err := crypto.LoadKeyring(pc.KeyringDir, pc.KMS.AllowUnwrap)
		if err != nil {
			return nil, fmt.Errorf("本地 KMS 密钥环（ST_KMS_KEYRING_DIR=%s）不可用:\n%w", pc.KeyringDir, err)
		}
		out.KMS = lk
		log.Info("KMS 用本地密钥环", "dir", pc.KeyringDir, "current", lk.CurrentVersion(), "unwrap", lk.UnwrapPurposes())
	case kmsAliyun:
		pc.KMS.Hooks.OnRequest = wiring.KMSRequestHook // OnDecrypt 不接
		k, err := alikms.New(pc.KMS)
		if err != nil {
			return nil, err
		}
		out.KMS = k
	default:
		return nil, fmt.Errorf("ST_KMS_PROVIDER=%q 不支持", pc.KMSProvider)
	}
	var err error
	if pc.StorageProvider == storageLocal {
		m, a, err := storage.OpenProdDir(pc.StorageDir)
		if err != nil {
			return nil, fmt.Errorf("本地文件存储（ST_STORAGE_PROVIDER=local）不可用: %w", err)
		}
		out.Storage, out.AuditStorage = m, a
		log.Info("文件存储用本机目录：下载经 api 鉴权后读出；该目录随数据库一起备份", "dir", m.Root())
		log.Warn("审计根文件写在本机子目录，不是 WORM：有服务器 root 权限的人能删改；防篡改只靠备份与异地副本，改用 OSS 并开合规保留的桶才能锁定",
			"dir", a.Root())
	}
	if pc.OSS != nil {
		if out.Storage, err = alioss.New(*pc.OSS); err != nil {
			return nil, err
		}
		if pc.AuditOSS != nil {
			if out.AuditStorage, err = alioss.New(*pc.AuditOSS); err != nil {
				return nil, fmt.Errorf("审计根文件桶（ST_AUDIT_ROOT_BUCKET）: %w", err)
			}
			log.Info("审计根文件写入单独的桶", "bucket", pc.AuditOSS.Bucket)
		} else {
			log.Warn("未设置 ST_AUDIT_ROOT_BUCKET：审计根文件写入主文件桶（不可 WORM 锁定）；上线前应另开桶并开合规保留策略",
				"bucket", pc.OSS.Bucket)
		}
	}
	// 环境变量没配短信不等于短信没开通：管理端「渠道与站点」的配置优先，连库后由 logSMSChannel 按管理端开关打日志
	out.SMSOff = pc.SMSOff
	if pc.SMS != nil {
		c := *pc.SMS
		c.Logger = log
		if out.SMS, err = alisms.New(c); err != nil {
			return nil, err
		}
	}
	if pc.Wechat != nil {
		c := *pc.Wechat
		c.Log, c.Now = log, clk.Now // 回调时间戳按注入时钟校验；验签失败计数、日志在适配器里（st_payment_callback_verify_failed_total）
		ch, err := wechatpay.New(c)
		if err != nil {
			return nil, err
		}
		out.Pay.Register(enum.ChannelWechat, ch)
	}
	if pc.Alipay != nil {
		ch, err := alipay.New(*pc.Alipay)
		if err != nil {
			return nil, err
		}
		out.Pay.Register(enum.ChannelAlipay, ch)
	}
	// 环境变量没配支付不等于在线支付没开通：管理端「系统设置 › 渠道与站点」的配置优先，
	// 连库后由 logPayChannels 按管理端开关打日志（就绪报告 C4）
	out.PayOff = pc.PayOff
	if pc.Invoice != nil {
		out.Invoice = invoicecheck.New(*pc.Invoice)
		log.Info("采购发票查验渠道", "config", *pc.Invoice, "adapter", out.Invoice.Name())
	}
	if pc.KYC != nil {
		out.KYC = kycprovider.New(*pc.KYC)
		log.Info("实名核验渠道", "config", *pc.KYC, "adapter", out.KYC.Name())
	}
	if pc.Moderation != nil {
		g, err := aliguard.NewWith(*pc.Moderation, aliguard.Options{Logger: log})
		if err != nil {
			return nil, fmt.Errorf("阿里云 AI 安全护栏（ST_MODERATION_*）: %w", err)
		}
		out.Guard = g
		log.Info("阿里云 AI 安全护栏已配置（护栏模式在管理端「风控 › 内容安全」切换，默认关闭）", "config", *pc.Moderation)
	} else if pc.GuardOff {
		log.Warn("阿里云 AI 安全护栏未配置，护栏只能关闭：内容安全只用平台敏感词库")
	}
	return out, nil
}

// applyCloudCrypto 按进程注入生产 KMS 的加解密能力（applyCrypto 的生产版）。api 的 KMS 对象本身已按 AllowUnwrap 拦下
// 名单外用途：云 KMS 不发请求、RAM 再拒一次；本地密钥环里根本没有名单外的私钥。这里再套一层 Scoped，口径与开发环境一致。
func applyCloudCrypto(d *app.Deps, k crypto.KMS, proc app.Process) {
	env := crypto.NewEnvelope(k)
	switch proc {
	case app.ProcWorker, app.ProcProbe:
		d.Encrypter, d.Decrypter, d.Opener = crypto.NewEncryptOnly(k), env, env
	default:
		scoped := crypto.NewScoped(k, apiUnwrapPurposes...)
		d.Encrypter, d.Decrypter, d.Opener = scoped, nil, scoped
	}
}

// cloudSecretEnv 是云服务、支付渠道的明文密钥变量（生产推荐用对应的 _FILE）：构造完客户端后所有进程都从环境清掉，
// egress 从不读它们（不构造 Deps），同样清掉。
var cloudSecretEnv = []string{
	"ST_KMS_ACCESS_KEY_SECRET", "ST_OSS_ACCESS_KEY_SECRET", "ST_SMS_ACCESS_KEY_SECRET",
	wechatpay.EnvAPIv3Key, "ST_PAY_ALIPAY_PRIVATE_KEY", "ST_INVOICE_VERIFY_APP_SECRET", "ST_KYC_APP_SECRET",
	"ST_MODERATION_ACCESS_KEY_SECRET",
}
