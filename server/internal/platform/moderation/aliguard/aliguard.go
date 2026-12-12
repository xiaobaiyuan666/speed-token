// Package aliguard 对接阿里云 AI 安全护栏（MultiModalGuard，green-cip 2022-03-02），负责第二层内容安全检测。
//
// init 里登记为 moderation.ProviderAliyun（"aliyun"），装配层 import 本包后 moderation.New 即可构造；生产 api 由
// cmd/speedtoken/prod.go 在配了 ST_MODERATION_PROVIDER=aliyun 时构造。没配时护栏只能关闭（不走这里）。
//
// 约定（与 alisms、alikms 同口径）：
//   - 出站只走 ST_EGRESS_BIZ_PROXY（Transport.Proxy 显式设置，不读进程环境的 HTTPS_PROXY），不跟随重定向；
//   - 静态 AccessKey（显式给出，SDK 不走默认凭证链），SDK 不重试（护栏按次收费，失败由调用方按失败策略处理）；
//   - DEBUG 含 dara / tea / credential 时拒绝启动：SDK 调试日志会打出完整请求，里面就是待审正文；
//   - 待审正文只在内存里：不进日志、错误文本、指标标签。日志只有 RequestId、Code、耗时；
//     服务商的 Message、Description、Ext.RiskWords（命中词）一律不读、不记。
//
// 结论映射（moderation 接口约定第 1 节）：Data.Suggestion block → 命中；mask、watch 不算命中（只记建议与等级，网关不留存）；
// pass → 通过。等级取 Detail / Result 里最高的 Level；标签只取非 pass 维度的 Result[].Label（只放标签代码）。
package aliguard

import (
	"context"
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
	"sync"
	"time"
	"unicode/utf8"

	openapiutil "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	green "github.com/alibabacloud-go/green-20220302/v3/client"
	"github.com/alibabacloud-go/tea/dara"

	"speedtoken/server/internal/platform/moderation"
)

// Name 是写进 content_hits.provider 的服务商名。
const Name = moderation.ProviderAliyun

func init() {
	moderation.Register(moderation.ProviderAliyun, func(c moderation.Config) (moderation.Checker, error) {
		g, err := New(c)
		if err != nil {
			return nil, err // 不返回装着 nil 指针的接口
		}
		return g, nil
	})
}

// Options 是构造时可注入的部件（测试用；生产留空）。
type Options struct {
	HTTPClient *http.Client // 为 nil 时按 Config.Proxy、Config.Timeout 构造
	Logger     *slog.Logger // 为 nil 时用 slog.Default()
}

// Guard 实现 moderation.Checker。并发安全。
type Guard struct {
	cfg     moderation.Config
	host    string
	log     *slog.Logger
	newCli  func() (*green.Client, error)
	clients sync.Pool // *green.Client；SDK Client 不是并发安全的（每次调用改写 Headers），一个 goroutine 借用一个
}

var _ moderation.Checker = (*Guard)(nil)

// New 校验配置并创建适配器（moderation.Register 登记的工厂）。不发网络请求。
func New(cfg moderation.Config) (*Guard, error) { return NewWith(cfg, Options{}) }

// NewWith 同 New，可注入 HTTP 客户端与日志。
func NewWith(cfg moderation.Config, opt Options) (*Guard, error) {
	if err := checkSDKDebug(os.Getenv("DEBUG")); err != nil {
		return nil, err
	}
	if cfg.Provider != "" && cfg.Provider != moderation.ProviderAliyun {
		return nil, fmt.Errorf("aliguard: 服务商 %q 不是 aliyun", cfg.Provider)
	}
	var errs []error
	if cfg.Region == "" {
		errs = append(errs, errors.New("aliguard: 缺少地域（ST_MODERATION_REGION）"))
	}
	if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		errs = append(errs, errors.New("aliguard: 缺少 AccessKey（ST_MODERATION_ACCESS_KEY_ID / _SECRET_FILE）"))
	}
	host := cfg.Host()
	if host == "" || strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@") {
		errs = append(errs, errors.New("aliguard: 端点只写主机名（ST_MODERATION_ENDPOINT，留空用 VPC 内网地址）"))
	}
	if cfg.ServiceInput == "" {
		cfg.ServiceInput = moderation.DefaultServiceInput
	}
	if cfg.ServiceOutput == "" {
		cfg.ServiceOutput = moderation.DefaultServiceOutput
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = moderation.DefaultTimeout
	}
	hc := opt.HTTPClient
	if hc == nil {
		var err error
		if hc, err = newHTTPClient(cfg.Proxy, cfg.Timeout); err != nil {
			return nil, err
		}
	}
	log := opt.Logger
	if log == nil {
		log = slog.Default()
	}
	ms := dara.Int(int(cfg.Timeout / time.Millisecond))
	oc := &openapiutil.Config{
		// 静态 AK：显式给出 AccessKeyId/Secret，SDK 就不会走默认凭证链（不会去读 ECS 元数据或 ~/.alibabacloud）。
		AccessKeyId:     dara.String(cfg.AccessKeyID),
		AccessKeySecret: dara.String(cfg.AccessKeySecret),
		RegionId:        dara.String(cfg.Region),
		Endpoint:        dara.String(host),
		Protocol:        dara.String("HTTPS"),
		ConnectTimeout:  ms,
		ReadTimeout:     ms,
		// 不自动重试：护栏按次收费，重试会重复计费；超时、限流由网关按失败策略处理。
		RetryOptions: &dara.RetryOptions{Retryable: false},
		HttpClient:   httpDoer{hc},
		UserAgent:    dara.String("speedtoken-aliguard"),
	}
	g := &Guard{cfg: cfg, host: host, log: log}
	g.newCli = func() (*green.Client, error) {
		c := *oc // SDK Init 会改写传入的 Config，每个 Client 用一份拷贝
		cli, err := green.NewClient(&c)
		if err != nil {
			return nil, fmt.Errorf("aliguard: 初始化 SDK 失败: %w", err)
		}
		// 拿原始错误类型（ClientError / ServerError / ThrottlingError）做分类，不让 SDK 包成带完整消息的 SDKError。
		cli.Client.DisableSDKError = dara.Bool(true)
		return cli, nil
	}
	// 先建一次，尽早暴露配置问题。
	first, err := g.newCli()
	if err != nil {
		return nil, err
	}
	g.clients.Put(first)
	return g, nil
}

// Name 实现 moderation.Checker。
func (g *Guard) Name() string { return Name }

// Host 返回实际请求的主机名（启动日志、白名单核对用）。
func (g *Guard) Host() string { return g.host }

// serviceParams 是 MultiModalGuard 的 ServiceParameters（JSON 字符串）。只放这几项：
// content（≤2000 字符）、chatId（一轮交互，流式必填）、sessionId（同一回答的分片归组）、done（流式最后一片）、
// accountId（用户 ID 的 HMAC，不传明文 ID）。不传 ip、referer、dataId。
type serviceParams struct {
	Content   string `json:"content"`
	ChatID    string `json:"chatId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Done      *bool  `json:"done,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

// Check 实现 moderation.Checker：一次请求查一片（≤ moderation.MaxChunkRunes 字），不重试。
// 出错时返回 *Error（errors.Is 可判 moderation.ErrUnavailable / ErrTimeout / ErrRateLimited 等）。
func (g *Guard) Check(ctx context.Context, req moderation.Req) (v moderation.Verdict, err error) {
	if utf8.RuneCountInString(req.Text) > moderation.MaxChunkRunes {
		return moderation.Verdict{}, moderation.ErrTooLong
	}
	if req.Text == "" { // 空文本不花钱
		return moderation.Verdict{Suggestion: moderation.SuggestPass, Level: moderation.LevelNone, Labels: []string{}}, nil
	}
	dir := req.Direction.String()
	start := time.Now()
	var ge *Error
	defer func() {
		result := ""
		if ge != nil {
			result = string(ge.Class)
		} else {
			result = v.Suggestion
		}
		requestsTotal.WithLabelValues(dir, result).Inc()
		requestSeconds.WithLabelValues(dir).Observe(time.Since(start).Seconds())
		if ge != nil {
			g.logFailure(ge, dir, start)
		}
	}()

	p := serviceParams{Content: req.Text, ChatID: req.ChatID, SessionID: req.SessionID, AccountID: req.AccountHash}
	if req.SessionID != "" || req.Done {
		done := req.Done
		p.Done = &done
	}
	raw, _ := json.Marshal(p)
	params := string(raw)
	clear(raw) // 明文 JSON 用完清零（SDK 内部的拷贝管不到）
	request := &green.MultiModalGuardRequest{
		Service:           dara.String(g.cfg.Service(req.Direction)),
		ServiceParameters: dara.String(params),
	}

	cli, _ := g.clients.Get().(*green.Client)
	if cli == nil {
		if cli, err = g.newCli(); err != nil {
			ge = &Error{Class: ClassInvalid, Code: "local.sdk_init"}
			return moderation.Verdict{}, ge
		}
	}
	cctx, cancel := context.WithTimeout(ctx, g.cfg.Timeout)
	resp, callErr := cli.MultiModalGuardWithContext(cctx, request, &dara.RuntimeOptions{})
	cancel()
	g.clients.Put(cli)

	if callErr != nil {
		ge = classify(ctx, callErr)
		return moderation.Verdict{}, ge
	}
	if resp == nil || resp.Body == nil {
		ge = &Error{Class: ClassInvalid, Code: "net.empty_response", HTTPStatus: statusOf(resp)}
		return moderation.Verdict{}, ge
	}
	b := resp.Body
	reqID := sanitizeID(dara.StringValue(b.RequestId))
	if b.Code == nil {
		ge = &Error{Class: ClassInvalid, Code: "net.bad_response", HTTPStatus: statusOf(resp), RequestID: reqID}
		return moderation.Verdict{}, ge
	}
	if code := int(*b.Code); code != 200 {
		ge = &Error{Class: classifyBodyCode(code), Code: fmt.Sprint(code), HTTPStatus: statusOf(resp), RequestID: reqID}
		return moderation.Verdict{}, ge
	}
	v, ok := verdictOf(b.Data)
	if !ok {
		ge = &Error{Class: ClassInvalid, Code: "local.bad_suggestion", HTTPStatus: statusOf(resp), RequestID: reqID}
		return moderation.Verdict{}, ge
	}
	v.ProviderReqID = reqID
	return v, nil
}

func statusOf(resp *green.MultiModalGuardResponse) int {
	if resp == nil || resp.StatusCode == nil {
		return 0
	}
	return int(*resp.StatusCode)
}

// verdictOf 把 Data 映射成结论。Suggestion 缺失时取各维度最严重的；取值不认识时返回 false（按服务出错处理）。
func verdictOf(d *green.MultiModalGuardResponseBodyData) (moderation.Verdict, bool) {
	if d == nil {
		return moderation.Verdict{}, false
	}
	sug := strings.ToLower(strings.TrimSpace(dara.StringValue(d.Suggestion)))
	derive := sug == "" // 顶层没给建议时取各维度最严重的
	level := ""
	var labels []string
	for _, det := range d.Detail {
		if det == nil {
			continue
		}
		ds := strings.ToLower(strings.TrimSpace(dara.StringValue(det.Suggestion)))
		if derive && rank(ds, suggestionRanks) > rank(sug, suggestionRanks) {
			sug = ds
		}
		level = maxLevel(level, dara.StringValue(det.Level))
		hitDim := ds != moderation.SuggestPass // 维度没给建议时按非 pass（标签仍只取 Label 代码）
		for _, r := range det.Result {
			if r == nil {
				continue
			}
			level = maxLevel(level, dara.StringValue(r.Level))
			if l := dara.StringValue(r.Label); hitDim && labelRe.MatchString(l) && len(labels) < maxLabels {
				labels = append(labels, l)
			}
		}
	}
	if _, ok := suggestionRanks[sug]; !ok {
		return moderation.Verdict{}, false
	}
	v := moderation.Verdict{Suggestion: sug, Level: level, Labels: []string{}}
	if sug != moderation.SuggestPass {
		v.Labels = labels
	}
	// Merge 统一去重排序、按 block 重算 Hit（与 Fake、词库口径一致）。
	out := moderation.Merge(v)
	return out, true
}

var (
	suggestionRanks = map[string]int{moderation.SuggestPass: 1, moderation.SuggestWatch: 2, moderation.SuggestMask: 3, moderation.SuggestBlock: 4}
	levelRanks      = map[string]int{moderation.LevelNone: 1, moderation.LevelLow: 2, moderation.LevelMedium: 3, moderation.LevelHigh: 4}
	// labelRe 只放行标签代码样式的字符串（服务商标签如 political_entity、sexual_content）；不像代码的一律丢掉，
	// 防止自定义词库名之类的自由文本混进 content_hits.labels。
	labelRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	idRe    = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
)

const maxLabels = 16

func rank(s string, m map[string]int) int { return m[s] }

func maxLevel(cur, l string) string {
	l = strings.ToLower(strings.TrimSpace(l))
	if rank(l, levelRanks) > rank(cur, levelRanks) {
		return l
	}
	return cur
}

// sanitizeID 只保留像 RequestId 的字符串（≤128，content_hits.provider_request_id 的上限）。
func sanitizeID(s string) string {
	if idRe.MatchString(s) {
		return s
	}
	return ""
}

func (g *Guard) logFailure(e *Error, dir string, start time.Time) {
	attrs := []any{"direction", dir, "class", string(e.Class), "code", e.Code, "http_status", e.HTTPStatus,
		"request_id", e.RequestID, "elapsed_ms", time.Since(start).Milliseconds()}
	switch e.Class {
	case ClassDenied, ClassNotFound, ClassInvalid:
		g.log.Error("阿里云 AI 安全护栏调用失败：配置或账号问题，需要处理", attrs...)
	case ClassCanceled:
		g.log.Debug("阿里云 AI 安全护栏调用被取消", attrs...)
	default:
		g.log.Warn("阿里云 AI 安全护栏暂不可用", attrs...)
	}
}

// checkSDKDebug 拒绝在打开 SDK 调试日志时启动：DEBUG=dara/tea 会把完整请求（含待审正文）打到标准输出，
// DEBUG=credential 会打印凭证相关信息。
func checkSDKDebug(v string) error {
	for _, f := range strings.Split(v, ",") {
		switch f = strings.TrimSpace(f); f {
		case "dara", "tea", "credential":
			return fmt.Errorf("aliguard: 环境变量 DEBUG 含 %q，阿里云 SDK 会把待审正文打进日志，拒绝启动", f)
		}
	}
	return nil
}

// httpDoer 让 SDK 用我们自己构造的 http.Client（固定出站代理、不读进程环境里的 HTTPS_PROXY）。
type httpDoer struct{ c *http.Client }

func (d httpDoer) Call(req *http.Request, _ *http.Transport) (*http.Response, error) {
	return d.c.Do(req)
}

// newHTTPClient 构造只走指定代理（或直连）的客户端。
func newHTTPClient(proxy string, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		Proxy:                 nil, // 不读 HTTPS_PROXY 等环境变量
		DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   32, // 护栏 50 QPS，默认每主机 2 个空闲连接会反复握手
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" {
			return nil, errors.New("aliguard: 出站代理地址（ST_EGRESS_BIZ_PROXY）无法解析")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}
