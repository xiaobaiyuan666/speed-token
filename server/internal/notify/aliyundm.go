package notify

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 阿里云邮件推送 DirectMail（SingleSendMail，RPC 签名 V1 / HMAC-SHA1）适配器。
// 生产 worker 配置 ST_EMAIL_PROVIDER=aliyun 时启用；开发、测试不构造它，单测用 httptest 假服务端验证签名与参数，不对外发请求。
//
// 环境变量：
//   ST_EMAIL_ACCOUNT_NAME          控制台配置的发信地址（如 notice@mail.example.com），必填
//   ST_EMAIL_FROM_ALIAS            发信人昵称，默认 SpeedToken
//   ST_EMAIL_ACCESS_KEY_ID         必填
//   ST_EMAIL_ACCESS_KEY_SECRET[_FILE]  必填（_FILE 优先；只放 worker）
//   ST_EMAIL_ENDPOINT              默认 https://dm.aliyuncs.com（只接受 https；测试可传 httptest 地址）
//   ST_EMAIL_TIMEOUT_MS            默认 5000，上限 30000
//   ST_EGRESS_BIZ_PROXY            业务出站代理（与短信相同），空表示直连

// AliyunDMConfig 是 DirectMail 配置。String / 日志不输出密钥。
type AliyunDMConfig struct {
	Endpoint        string
	AccountName     string
	FromAlias       string
	AccessKeyID     string
	AccessKeySecret string
	Timeout         time.Duration
	Proxy           string
	HTTPClient      *http.Client // 测试注入；为空时按 Proxy / Timeout 构造
}

func (c AliyunDMConfig) String() string {
	sec := ""
	if c.AccessKeySecret != "" {
		sec = "[REDACTED]"
	}
	return fmt.Sprintf("AliyunDMConfig{Endpoint:%s AccountName:%s AccessKeyID:%s AccessKeySecret:%s}", c.Endpoint, c.AccountName, c.AccessKeyID, sec)
}

var emailAddrRe = regexp.MustCompile(`^[^@\s]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)

// AliyunDMConfigFromEnv 从环境变量读配置。
func AliyunDMConfigFromEnv(env func(string) string) (AliyunDMConfig, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	c := AliyunDMConfig{
		Endpoint:    get("ST_EMAIL_ENDPOINT"),
		AccountName: get("ST_EMAIL_ACCOUNT_NAME"),
		FromAlias:   get("ST_EMAIL_FROM_ALIAS"),
		AccessKeyID: get("ST_EMAIL_ACCESS_KEY_ID"),
		Proxy:       get("ST_EGRESS_BIZ_PROXY"),
		Timeout:     5 * time.Second,
	}
	if f := get("ST_EMAIL_ACCESS_KEY_SECRET_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return c, errors.New("notify: 读取 ST_EMAIL_ACCESS_KEY_SECRET_FILE 失败")
		}
		c.AccessKeySecret = strings.TrimSpace(string(b))
	} else {
		c.AccessKeySecret = get("ST_EMAIL_ACCESS_KEY_SECRET")
	}
	if v := get("ST_EMAIL_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			return c, fmt.Errorf("notify: ST_EMAIL_TIMEOUT_MS=%q 不是正整数", v)
		}
		c.Timeout = time.Duration(ms) * time.Millisecond
	}
	return c, c.validate()
}

func (c *AliyunDMConfig) validate() error {
	if c.Endpoint == "" {
		c.Endpoint = "https://dm.aliyuncs.com"
	}
	if c.FromAlias == "" {
		c.FromAlias = "SpeedToken"
	}
	if c.Timeout <= 0 {
		c.Timeout = 5 * time.Second
	}
	var errs []error
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && c.HTTPClient == nil) {
		errs = append(errs, errors.New("ST_EMAIL_ENDPOINT 必须是 https://host"))
	}
	if !emailAddrRe.MatchString(c.AccountName) {
		errs = append(errs, errors.New("ST_EMAIL_ACCOUNT_NAME 必须是发信地址"))
	}
	if c.AccessKeyID == "" || c.AccessKeySecret == "" {
		errs = append(errs, errors.New("ST_EMAIL_ACCESS_KEY_ID 与 ST_EMAIL_ACCESS_KEY_SECRET[_FILE] 必填"))
	}
	if c.Timeout > 30*time.Second {
		errs = append(errs, errors.New("ST_EMAIL_TIMEOUT_MS 不能超过 30000"))
	}
	if len(errs) > 0 {
		return fmt.Errorf("notify: 阿里云邮件推送配置不完整: %w", errors.Join(errs...))
	}
	return nil
}

// AliyunDM 是 DirectMail 发件适配器。
type AliyunDM struct {
	cfg AliyunDMConfig
	hc  *http.Client
	now func() time.Time
}

// NewAliyunDM 校验配置并构造适配器（不发请求）。
func NewAliyunDM(cfg AliyunDMConfig) (*AliyunDM, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		tr := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: cfg.Timeout}).DialContext,
			TLSHandshakeTimeout: cfg.Timeout, ResponseHeaderTimeout: cfg.Timeout, MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second}
		if cfg.Proxy != "" {
			pu, err := url.Parse(cfg.Proxy)
			if err != nil || pu.Host == "" {
				return nil, errors.New("notify: 出站代理地址无法解析")
			}
			tr.Proxy = http.ProxyURL(pu)
		}
		hc = &http.Client{Transport: tr, Timeout: cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &AliyunDM{cfg: cfg, hc: hc, now: time.Now}, nil
}

func (a *AliyunDM) Name() string { return "aliyun" }

// popEscape 是阿里云 RPC 签名要求的百分号编码（RFC 3986：空格 %20、* → %2A、~ 不编码）。
func popEscape(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	e = strings.ReplaceAll(e, "*", "%2A")
	e = strings.ReplaceAll(e, "%7E", "~")
	return e
}

// popSign 计算 RPC V1 签名：StringToSign = METHOD & %2F & escape(排序后的 k=v&…)，HMAC-SHA1(secret + "&")。
func popSign(method string, params map[string]string, secret string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, popEscape(k)+"="+popEscape(params[k]))
	}
	sts := method + "&" + popEscape("/") + "&" + popEscape(strings.Join(parts, "&"))
	m := hmac.New(sha1.New, []byte(secret+"&"))
	m.Write([]byte(sts))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func (a *AliyunDM) SendEmail(ctx context.Context, msg EmailMsg) (string, error) {
	if !emailAddrRe.MatchString(msg.To) {
		return "", ErrEmailPermanent{errors.New("收件地址格式不对")}
	}
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	params := map[string]string{
		"Action": "SingleSendMail", "Version": "2015-11-23", "Format": "JSON", "RegionId": "cn-hangzhou",
		"AccessKeyId": a.cfg.AccessKeyID, "SignatureMethod": "HMAC-SHA1", "SignatureVersion": "1.0",
		"SignatureNonce": hex.EncodeToString(nonce), "Timestamp": a.now().UTC().Format("2006-01-02T15:04:05Z"),
		"AccountName": a.cfg.AccountName, "FromAlias": a.cfg.FromAlias, "AddressType": "1", "ReplyToAddress": "false",
		"ToAddress": msg.To, "Subject": msg.Subject, "TextBody": msg.Text,
		"ClickTrace": "0",
	}
	params["Signature"] = popSign(http.MethodPost, params, a.cfg.AccessKeySecret)
	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimRight(a.cfg.Endpoint, "/")+"/", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "speedtoken-notify")
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", errors.New("邮件推送请求失败（网络或超时）")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		RequestID string `json:"RequestId"`
		EnvID     string `json:"EnvId"`
		Code      string `json:"Code"`
		Message   string `json:"Message"`
	}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode/100 == 2 && out.Code == "" {
		if out.EnvID != "" {
			return out.EnvID, nil
		}
		return out.RequestID, nil
	}
	e := fmt.Errorf("邮件推送返回 HTTP %d %s", resp.StatusCode, clip(out.Code, 80))
	// 4xx（参数、地址、权限）不重试；429 与 5xx 重试
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && !strings.Contains(out.Code, "Throttling") {
		return "", ErrEmailPermanent{e}
	}
	return "", e
}
