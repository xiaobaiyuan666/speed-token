package asset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/pricing/upcost"
)

// api 进程访问上游平台账号接口：
// 只在「导入上游平台」时、只用卖家当场提交的访问令牌（或不带凭证的识别请求），经 ST_EGRESS_UPSTREAM_PROXY 直连卖家地址；
// 不跟随重定向、总时长 10 秒、响应体有上限；令牌只在这一次请求里使用，不写库、不写日志、不进审计正文；不解密任何已存 Key。
// 上游返回的文字（分组名、说明）只回给浏览器供勾选和预填，不落库、不写日志；只解析需要的字段。

const (
	platformCallTimeout = 10 * time.Second
	detectBodyMax       = 64 << 10
	groupsBodyMax       = 1 << 20
	keyBodyMax          = 64 << 10
	maxUpstreamGroups   = 200
)

var (
	errPlatformNoEgress = httpx.E(httpx.CodeUnavailable, "平台暂未配置上游出站代理，暂不能从上游读取分组")
	errTokenInvalid     = &httpx.Error{Status: http.StatusUnprocessableEntity, Code: httpx.CodeInvalidRequest, Message: "访问令牌无效或已过期"}
	errUpstreamBad      = httpx.E(httpx.CodeUpstreamError, "上游返回错误")
)

// platformHTTP 返回访问平台的客户端与站点根地址。非开发环境没配上游出站代理时拒绝（不回退直连）。
func platformHTTP(ctx context.Context, d *app.Deps, p *Platform) (*http.Client, string, error) {
	ep, err := checkerFor(ctx, d).Check(ctx, p.BaseURL)
	if err != nil {
		return nil, "", err
	}
	proxy := ""
	dev := false
	if d.Config != nil {
		proxy, dev = d.Config.EgressUpstreamProxy, d.Config.IsDev()
	}
	if proxy == "" && !dev && !ep.Dev {
		return nil, "", errPlatformNoEgress
	}
	origin, err := originOf(ep.BaseURL)
	if err != nil {
		return nil, "", err
	}
	c := probeClient(proxy, ep.DialAddr, ep.Dev)
	c.Timeout = platformCallTimeout
	return c, origin, nil
}

// platformCall 发一个请求，返回状态码与（限长的）响应体；超过 max 的按读取失败。调用方用完响应体自行清零（可能含 Key）。
func platformCall(ctx context.Context, c *http.Client, method, u, token string, body []byte, max int64) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, platformCallTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "SpeedToken-Import/1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if reason := resp.Header.Get(egressReasonHeader); reason != "" && resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, nil, &egressFail{reason: reason}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(b)) > max {
		crypto.Zero(b)
		return resp.StatusCode, nil, errors.New("asset: 上游响应过大")
	}
	return resp.StatusCode, b, nil
}

// callErr 把连接类错误转成固定文案（不回显上游原文与内部地址）。
func callErr(err error) error {
	var ef *egressFail
	if errors.As(err, &ef) {
		if m := proxyReasonMessage[ef.reason]; m != "" {
			return httpx.E(httpx.CodeUpstreamError, m)
		}
		return errUpstreamBad
	}
	if msg := errCatMessage[classify(err)]; msg != "" {
		return httpx.E(httpx.CodeUpstreamError, msg)
	}
	return errUpstreamBad
}

func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}

// detectResult 是平台识别的结果。
type detectResult struct {
	PlatformType       enum.PlatformType `json:"platform_type"`
	GroupReadSupported bool              `json:"group_read_supported"`
	Error              *string           `json:"error"`
}

// detectPlatform 识别上游平台类型：/api/v1/settings/public 返回 200 且顶层 code 为数字 0、data 为对象 → sub2api；
// 否则 /api/status 返回 200 且 success == true、data 为对象 → newapi；否则 generic。失败不报错，只给 msg。
func detectPlatform(ctx context.Context, d *app.Deps, p *Platform) (int16, string) {
	c, origin, err := platformHTTP(ctx, d, p)
	if err != nil {
		return enum.PlatformGeneric, rowErr(err).Message
	}
	var lastErr error
	st, b, err := platformCall(ctx, c, http.MethodGet, origin+"/api/v1/settings/public", "", nil, detectBodyMax)
	if err == nil && st == http.StatusOK {
		var v struct {
			Code json.Number     `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if decodeNumbers(b, &v) == nil && v.Code.String() == "0" && isJSONObject(v.Data) {
			return enum.PlatformSub2API, ""
		}
	} else if err != nil {
		lastErr = err
	}
	st, b, err = platformCall(ctx, c, http.MethodGet, origin+"/api/status", "", nil, detectBodyMax)
	if err == nil && st == http.StatusOK {
		var v struct {
			Success *bool           `json:"success"`
			Data    json.RawMessage `json:"data"`
		}
		if decodeNumbers(b, &v) == nil && v.Success != nil && *v.Success && isJSONObject(v.Data) {
			return enum.PlatformNewAPI, ""
		}
	} else if err != nil {
		lastErr = err
	}
	if lastErr != nil {
		return enum.PlatformGeneric, rowErr(callErr(lastErr)).Message
	}
	return enum.PlatformGeneric, ""
}

func isJSONObject(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return strings.HasPrefix(s, "{")
}

// upstreamGroup 是读到的一个上游分组（只回浏览器，不落库）。
type upstreamGroup struct {
	Ref           int64   `json:"ref"`
	Name          string  `json:"name"`
	Note          string  `json:"note"`
	Protocol      *string `json:"protocol"` // anthropic / openai；不支持的平台为 null
	PublishedMult *string `json:"published_mult"`
	Supported     bool    `json:"supported"`
}

type rawGroup struct {
	ID             json.Number `json:"id"`
	Name           string      `json:"name"`
	Description    string      `json:"description"`
	Platform       string      `json:"platform"`
	RateMultiplier json.Number `json:"rate_multiplier"`
}

// readUpstreamGroups 读分组：GET {origin}/api/v1/groups/available，接受 data 为数组或 data.items 为数组。
func readUpstreamGroups(ctx context.Context, d *app.Deps, p *Platform, token string) ([]upstreamGroup, error) {
	c, origin, err := platformHTTP(ctx, d, p)
	if err != nil {
		var ae *AddrError
		if errors.As(err, &ae) {
			return nil, httpx.BadRequest(ae.Message)
		}
		return nil, err
	}
	st, b, err := platformCall(ctx, c, http.MethodGet, origin+"/api/v1/groups/available", token, nil, groupsBodyMax)
	if err != nil {
		return nil, callErr(err)
	}
	switch {
	case st == http.StatusUnauthorized || st == http.StatusForbidden:
		return nil, errTokenInvalid
	case st != http.StatusOK:
		return nil, errUpstreamBad
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if decodeNumbers(b, &env) != nil {
		return nil, errUpstreamBad
	}
	var items []rawGroup
	if decodeNumbers(env.Data, &items) != nil {
		var wrap struct {
			Items []rawGroup `json:"items"`
		}
		if decodeNumbers(env.Data, &wrap) != nil || wrap.Items == nil {
			return nil, errUpstreamBad
		}
		items = wrap.Items
	}
	out := []upstreamGroup{}
	for _, g := range items {
		if len(out) >= maxUpstreamGroups {
			break
		}
		ref, err := g.ID.Int64()
		if err != nil || ref <= 0 {
			continue
		}
		ug := upstreamGroup{Ref: ref, Name: clipRunes(strings.TrimSpace(g.Name), 64), Note: clipRunes(strings.TrimSpace(g.Description), 200)}
		switch strings.ToLower(strings.TrimSpace(g.Platform)) {
		case "anthropic":
			s := enum.Protocol(enum.ProtocolAnthropic).Code()
			ug.Protocol, ug.Supported = &s, true
		case "openai":
			s := enum.Protocol(enum.ProtocolOpenAI).Code()
			ug.Protocol, ug.Supported = &s, true
		}
		if g.RateMultiplier != "" {
			if v, err := upcost.ParseUpstreamNumber(g.RateMultiplier.String(), upcost.Unit); err == nil && upcost.ValidMult(v) {
				s := upcost.FormatDecimal(v, upcost.Unit)
				ug.PublishedMult = &s
			}
		}
		out = append(out, ug)
	}
	return out, nil
}

// createUpstreamKey 在上游为分组建一个 Key：POST {origin}/api/v1/keys {"name","group_id"}，取 data.key。
// 返回的 Key 由调用方封装后 crypto.Zero 清零；响应体在这里清零。
func createUpstreamKey(ctx context.Context, c *http.Client, origin, token string, groupRef int64, name string) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{"name": "SpeedToken-" + name, "group_id": groupRef})
	st, b, err := platformCall(ctx, c, http.MethodPost, origin+"/api/v1/keys", token, body, keyBodyMax)
	defer crypto.Zero(b)
	if err != nil {
		return nil, callErr(err)
	}
	switch {
	case st == http.StatusUnauthorized || st == http.StatusForbidden:
		return nil, errTokenInvalid
	case st != http.StatusOK && st != http.StatusCreated:
		return nil, errUpstreamBad
	}
	var v struct {
		Data struct {
			Key json.RawMessage `json:"key"`
		} `json:"data"`
	}
	if decodeNumbers(b, &v) != nil || len(v.Data.Key) < 2 || v.Data.Key[0] != '"' {
		return nil, errUpstreamBad
	}
	var key string
	if json.Unmarshal(v.Data.Key, &key) != nil {
		return nil, errUpstreamBad
	}
	crypto.Zero(v.Data.Key)
	k := []byte(strings.TrimSpace(key))
	if checkAPIKey(string(k)) != nil {
		crypto.Zero(k)
		return nil, errUpstreamBad
	}
	return k, nil
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
