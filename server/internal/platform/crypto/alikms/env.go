package alikms

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	stcrypto "speedtoken/server/internal/platform/crypto"
)

// EnvKeyVars 是每个用途的主密钥 ID 对应的环境变量。
var EnvKeyVars = map[stcrypto.Purpose]string{
	stcrypto.PurposeUpstreamKey:    "ST_KMS_KEY_UPSTREAM_KEY",
	stcrypto.PurposeEngineUserKey:  "ST_KMS_KEY_ENGINE_USER_KEY",
	stcrypto.PurposeTOTPSecret:     "ST_KMS_KEY_TOTP_SECRET",
	stcrypto.PurposeIDNo:           "ST_KMS_KEY_ID_NO",
	stcrypto.PurposeAccountNo:      "ST_KMS_KEY_ACCOUNT_NO",
	stcrypto.PurposeVerifyQuestion: "ST_KMS_KEY_VERIFY_QUESTION",
	stcrypto.PurposeContentHit:     "ST_KMS_KEY_CONTENT_HIT",
	stcrypto.PurposeChannelSecret:  "ST_KMS_KEY_CHANNEL_SECRET", // 可暂缺（不设时后台渠道密钥保存失败、渠道回落到环境变量）
}

// ConfigFromEnv 读 ST_KMS_*（「配置项」）。env 一般传 os.Getenv（与 aliyun.Env 同型）。
// 七把主密钥都必须配：每个进程都要能加密全部用途。AllowUnwrap、Hooks 不从环境变量读，由装配层按进程写死。
// AccessKey Secret：ST_KMS_ACCESS_KEY_SECRET_FILE（docker secret 文件）优先于 ST_KMS_ACCESS_KEY_SECRET。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	cfg := Config{
		Region:      get("ST_KMS_REGION"),
		Endpoint:    get("ST_KMS_ENDPOINT"),
		CAFile:      get("ST_KMS_CA_FILE"),
		AccessKeyID: get("ST_KMS_ACCESS_KEY_ID"),
		Proxy:       get("ST_EGRESS_BIZ_PROXY"),
		KeyIDs:      map[stcrypto.Purpose]string{},
	}
	// 缺的、读不了的一次列全（文件读失败不提前返回，否则后面缺的变量要等下一轮才报）
	var missing []string
	var errs []error
	if cfg.Region == "" {
		missing = append(missing, "ST_KMS_REGION")
	}
	if cfg.Endpoint == "" {
		missing = append(missing, "ST_KMS_ENDPOINT")
	}
	if cfg.AccessKeyID == "" {
		missing = append(missing, "ST_KMS_ACCESS_KEY_ID")
	}
	if f := get("ST_KMS_ACCESS_KEY_SECRET_FILE"); f != "" {
		if b, err := os.ReadFile(f); err != nil {
			errs = append(errs, fmt.Errorf("alikms: 读 ST_KMS_ACCESS_KEY_SECRET_FILE 失败: %w", err))
		} else if cfg.AccessKeySecret = strings.TrimSpace(string(b)); cfg.AccessKeySecret == "" {
			errs = append(errs, errors.New("alikms: ST_KMS_ACCESS_KEY_SECRET_FILE 指向的文件是空的"))
		}
	} else if cfg.AccessKeySecret = get("ST_KMS_ACCESS_KEY_SECRET"); cfg.AccessKeySecret == "" {
		missing = append(missing, "ST_KMS_ACCESS_KEY_SECRET[_FILE]")
	}
	// 实例 CA 在这里就读一遍（New 还会再读），和其他缺项一起报，不用等别的配置补齐后才在 New 里报出来
	if cfg.CAFile != "" {
		if b, err := os.ReadFile(cfg.CAFile); err != nil {
			errs = append(errs, fmt.Errorf("alikms: 读 ST_KMS_CA_FILE 失败: %w", err))
		} else if !x509.NewCertPool().AppendCertsFromPEM(b) {
			errs = append(errs, errors.New("alikms: ST_KMS_CA_FILE 里没有 PEM 证书"))
		}
	}
	for _, p := range stcrypto.KnownPurposes {
		name, ok := EnvKeyVars[p]
		if !ok {
			return Config{}, fmt.Errorf("alikms: 用途 %s 没有对应的环境变量（新增用途要补 EnvKeyVars）", p)
		}
		v := get(name)
		if v == "" {
			if !stcrypto.IsOptionalPurpose(p) {
				missing = append(missing, name)
			}
			continue
		}
		cfg.KeyIDs[p] = v
	}
	if len(missing) > 0 {
		errs = append([]error{errors.New("alikms: 缺少配置 " + strings.Join(missing, "、"))}, errs...)
	}
	// 每个用途必须是不同的主密钥（New 也会查，这里报错时直接点出环境变量名）。
	seen := map[string]string{}
	for _, p := range stcrypto.KnownPurposes {
		name, id := EnvKeyVars[p], cfg.KeyIDs[p]
		if id == "" {
			continue
		}
		if prev, dup := seen[id]; dup {
			errs = append(errs, fmt.Errorf("alikms: %s 与 %s 填了同一把主密钥，每个用途必须用不同的主密钥", prev, name))
			continue
		}
		seen[id] = name
	}
	if v := get("ST_KMS_TIMEOUT_MS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 100 || n > 60000 {
			errs = append(errs, errors.New("alikms: ST_KMS_TIMEOUT_MS 要在 100～60000 之间"))
		} else {
			cfg.Timeout = time.Duration(n) * time.Millisecond
		}
	}
	if v := get("ST_KMS_DECRYPT_QPS"); v != "" {
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || n <= 0 || n > 10000 {
			errs = append(errs, errors.New("alikms: ST_KMS_DECRYPT_QPS 要在 (0, 10000] 之间"))
		} else {
			cfg.DecryptQPS = n
		}
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}
