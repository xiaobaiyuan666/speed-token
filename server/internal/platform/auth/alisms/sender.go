package alisms

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	openapiutil "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	dysms "github.com/alibabacloud-go/dysmsapi-20170525/v5/client"
	"github.com/alibabacloud-go/tea/dara"
	"github.com/alibabacloud-go/tea/tea"

	"speedtoken/server/internal/platform/auth"
)

// Sender 实现 auth.SMSSender。并发安全。
type Sender struct {
	cfg Config
	hc  *http.Client
	log *slog.Logger
}

var _ auth.SMSSender = (*Sender)(nil)

// New 校验配置并创建 Sender。不发任何网络请求。
func New(cfg Config) (*Sender, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := checkSDKDebug(os.Getenv("DEBUG")); err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		var err error
		if hc, err = newHTTPClient(cfg.Proxy, cfg.Timeout); err != nil {
			return nil, err
		}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	snd := &Sender{cfg: cfg, hc: hc, log: log}
	// 先建一次，尽早暴露配置问题；真正发送时每次新建（见 newClient）。
	if _, err := snd.newClient(); err != nil {
		return nil, err
	}
	return snd, nil
}

// newClient 每次发送新建一个 SDK 客户端。
// darabonba-openapi v2.2.2 的 Client 不是并发安全的：每次调用 GetRpcHeaders 都会写 client.Headers，
// Init 也会改写传入的 Config（-race 能稳定复现），所以不共享 Client 和 Config。
// 新建只做内存初始化（静态 AK 凭证、端点表），不发网络请求；连接复用靠共享的 http.Client。
func (s *Sender) newClient() (*dysms.Client, error) {
	ms := int(s.cfg.Timeout / time.Millisecond)
	oc := &openapiutil.Config{
		// 静态 AK：显式给出 AccessKeyId/Secret，SDK 就不会走默认凭证链（不会去读 ECS 元数据或 ~/.alibabacloud）。
		AccessKeyId:     dara.String(s.cfg.AccessKeyID),
		AccessKeySecret: dara.String(s.cfg.AccessKeySecret),
		Endpoint:        dara.String(s.cfg.Endpoint),
		Protocol:        dara.String("HTTPS"),
		RegionId:        dara.String("cn-hangzhou"),
		ConnectTimeout:  dara.Int(ms),
		ReadTimeout:     dara.Int(ms),
		// 不自动重试：SendSms 没有幂等键。
		RetryOptions: &dara.RetryOptions{Retryable: false},
		HttpClient:   httpDoer{s.hc},
		UserAgent:    dara.String("speedtoken-alisms"),
	}
	c, err := dysms.NewClient(oc)
	if err != nil {
		return nil, fmt.Errorf("alisms: 初始化 SDK 失败: %w", err)
	}
	return c, nil
}

// checkSDKDebug 拒绝在打开 SDK 调试日志时启动：DEBUG=dara/tea 会把带手机号和验证码的完整 URL 打到标准输出，
// DEBUG=credential 会打印凭证相关信息。
func checkSDKDebug(v string) error {
	for _, f := range strings.Split(v, ",") {
		switch strings.TrimSpace(f) {
		case "dara", "tea", "credential":
			return fmt.Errorf("alisms: 环境变量 DEBUG 含 %q，阿里云 SDK 会把手机号、验证码打进日志，拒绝启动", f)
		}
	}
	return nil
}

// httpDoer 让 SDK 用我们自己构造的 http.Client（固定出站代理、不读进程环境里的 HTTPS_PROXY）。
type httpDoer struct{ c *http.Client }

func (d httpDoer) Call(req *http.Request, _ *http.Transport) (*http.Response, error) {
	return d.c.Do(req)
}

// newHTTPClient 构造只走指定代理（或直连）的客户端。接入阶段可换成 aliyun.HTTPClient，行为相同。
func newHTTPClient(proxy string, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		Proxy:                 nil, // 不读 HTTPS_PROXY 等环境变量
		DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, errors.New("alisms: 出站代理地址无法解析")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

var codeRe = regexp.MustCompile(`^[0-9]{4,8}$`)

// SendCode 发送一条验证码短信。phone 必须是 auth.NormalizePhone 之后的 11 位号码。
// 每次调用最多向阿里云发一次请求；失败返回 *SendError。
func (s *Sender) SendCode(ctx context.Context, phone, code string, purpose auth.CodePurpose) error {
	return s.send(ctx, phone, code, purpose, "")
}

// SendNotice 仅使用单独审核的无变量通知模板。不能把业务消息或登录验证码当作模板内容发送。
func (s *Sender) SendNotice(ctx context.Context, phone, template string) error {
	if err := s.cfg.CheckNoticeTemplate(template); err != nil {
		return err
	}
	return s.send(ctx, phone, "", "notice", template)
}

func (s *Sender) send(ctx context.Context, phone, code string, purpose auth.CodePurpose, noticeTemplate string) (err error) {
	start := time.Now()
	outID := newOutID()
	masked := auth.MaskPhone(phone)
	redact := func(m string) string { return redactSecrets(m, phone, code) }

	defer func() {
		var kind error
		var se *SendError
		if errors.As(err, &se) {
			kind = se.Kind
		} else if err != nil {
			kind = ErrUnavailable
		}
		sendTotal.WithLabelValues(string(purpose), metricResult(kind)).Inc()
		sendSeconds.WithLabelValues(metricResult(kind)).Observe(time.Since(start).Seconds())
	}()

	// 本地预检：不合格的入参不发请求。
	if n, nerr := auth.NormalizePhone(phone); nerr != nil || n != phone {
		return &SendError{Kind: ErrInvalidPhone, Code: "local.phone", OutID: outID, Message: "手机号不是 11 位国内号码"}
	}
	if noticeTemplate == "" && !codeRe.MatchString(code) {
		s.log.Error("短信验证码格式不对（调用方 bug）", "purpose", purpose, "phone", masked, "out_id", outID)
		return &SendError{Kind: ErrConfig, Code: "local.code", OutID: outID, Message: "验证码必须是 4~8 位数字"}
	}
	if noticeTemplate == "" && !knownPurpose(purpose) {
		s.log.Error("短信用途未知（调用方 bug）", "purpose", purpose, "out_id", outID)
		return &SendError{Kind: ErrConfig, Code: "local.purpose", OutID: outID, Message: "未知用途"}
	}
	var param *string
	template := noticeTemplate
	if template == "" {
		raw, _ := json.Marshal(map[string]string{"code": code})
		param = dara.String(string(raw))
		template = s.cfg.templateFor(purpose)
	}

	req := &dysms.SendSmsRequest{
		PhoneNumbers:  dara.String(phone),
		SignName:      dara.String(s.cfg.SignName),
		TemplateCode:  dara.String(template),
		TemplateParam: param,
		OutId:         dara.String(outID),
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	client, err := s.newClient()
	if err != nil {
		return &SendError{Kind: ErrConfig, Code: "local.sdk_init", OutID: outID, Message: "SDK 初始化失败"}
	}
	resp, callErr := client.SendSmsWithContext(cctx, req, &dara.RuntimeOptions{})

	if callErr != nil {
		se := s.fromCallError(callErr, outID, redact)
		s.logFailure(se, purpose, masked, start)
		return se
	}
	if resp == nil || resp.Body == nil {
		se := &SendError{Kind: ErrUnavailable, Code: "net.empty_response", OutID: outID, MaybeSent: true, Message: "阿里云返回空响应"}
		s.logFailure(se, purpose, masked, start)
		return se
	}
	b := resp.Body
	status := 0
	if resp.StatusCode != nil {
		status = int(*resp.StatusCode)
	}
	if c := dara.StringValue(b.Code); c != "OK" {
		se := &SendError{
			Kind:       classifyCode(c, status),
			Code:       c,
			HTTPStatus: status,
			RequestID:  dara.StringValue(b.RequestId),
			OutID:      outID,
			Message:    redact(dara.StringValue(b.Message)),
		}
		if c == "" {
			se.Code, se.Kind, se.MaybeSent = "unknown", ErrUnavailable, true
		}
		s.logFailure(se, purpose, masked, start)
		return se
	}
	s.log.Info("短信已提交", "purpose", purpose, "phone", masked, "out_id", outID,
		"biz_id", dara.StringValue(b.BizId), "request_id", dara.StringValue(b.RequestId),
		"elapsed_ms", time.Since(start).Milliseconds())
	return nil
}

func (s *Sender) logFailure(se *SendError, purpose auth.CodePurpose, masked string, start time.Time) {
	attrs := []any{"purpose", purpose, "phone", masked, "kind", metricResult(se.Kind), "code", se.Code,
		"http_status", se.HTTPStatus, "request_id", se.RequestID, "out_id", se.OutID,
		"maybe_sent", se.MaybeSent, "message", se.Message, "elapsed_ms", time.Since(start).Milliseconds()}
	switch se.Kind {
	case ErrConfig:
		s.log.Error("短信发送失败：配置或账号问题，需要处理", attrs...)
	case ErrUnavailable:
		s.log.Warn("短信发送失败：服务暂不可用", attrs...)
	default:
		s.log.Info("短信发送被拒", attrs...)
	}
}

// fromCallError 处理 SDK 返回的错误：有 HTTP 响应的按 Code 映射，没有响应的按网络错误处理。
func (s *Sender) fromCallError(err error, outID string, redact func(string) string) *SendError {
	var sdkErr *tea.SDKError
	if errors.As(err, &sdkErr) && (sdkErr.StatusCode != nil || sdkErr.Code != nil) {
		status := 0
		if sdkErr.StatusCode != nil {
			status = *sdkErr.StatusCode
		}
		code := tea.StringValue(sdkErr.Code)
		if status == 0 && code == "" {
			return netError(err, outID, redact)
		}
		se := &SendError{Kind: classifyCode(code, status), Code: code, HTTPStatus: status, OutID: outID,
			Message: redact(tea.StringValue(sdkErr.Message))}
		if se.Code == "" {
			se.Code = fmt.Sprintf("http.%d", status)
		}
		se.RequestID = requestIDFromMessage(se.Message)
		// 5xx 时阿里云可能已处理请求。
		se.MaybeSent = status >= 500
		return se
	}
	// 拿到了 200 但响应体不是 JSON 等：请求已到达，可能已发出。
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		return &SendError{Kind: ErrUnavailable, Code: "net.bad_response", OutID: outID, MaybeSent: true, Message: "阿里云响应无法解析"}
	}
	return netError(err, outID, redact)
}

// SDK 的错误消息形如 "code: 400, xxx request id: ABC"。
func requestIDFromMessage(m string) string {
	const k = "request id: "
	if i := strings.LastIndex(m, k); i >= 0 {
		id := strings.TrimSpace(m[i+len(k):])
		if len(id) <= 64 {
			return id
		}
	}
	return ""
}

// redactSecrets 把文本里出现的手机号和验证码替换掉（阿里云的错误消息偶尔会回显入参）。
func redactSecrets(m, phone, code string) string {
	if phone != "" {
		m = strings.ReplaceAll(m, phone, "[phone]")
	}
	if code != "" {
		m = strings.ReplaceAll(m, code, "[code]")
	}
	if r := []rune(m); len(r) > 256 {
		m = string(r[:256])
	}
	return m
}

func newOutID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("st%d", time.Now().UnixNano())
	}
	return "st" + hex.EncodeToString(b[:])
}
