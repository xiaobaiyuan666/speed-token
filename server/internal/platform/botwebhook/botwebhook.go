// Package botwebhook 是员工群机器人（企业微信 / 钉钉 / 飞书）的消息格式、加签与发送（配置位 staff_notify_webhook）。
//
//   - 地址只接受各家官方机器人域名的 https 地址（防 SSRF / 把员工信息发到任意地址）：
//     wecom   https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…（不加签，key 在地址里）
//     dingtalk https://oapi.dingtalk.com/robot/send?access_token=…（可选加签：timestamp 毫秒 + "\n" + secret，HMAC-SHA256(secret)，base64 后 URL 编码，拼到地址上）
//     feishu  https://open.feishu.cn/open-apis/bot/v2/hook/…（或 open.larksuite.com；可选加签：timestamp 秒 + "\n" + secret 作 HMAC-SHA256 的 key、消息为空，base64，放进 body）
//     开发 / 测试环境另放行 http(s)://127.0.0.1、localhost（本地假服务端）。
//   - 只发纯文本；调用方负责不放金额以外的敏感信息（员工通知本身只有待办类型、数量、到期时间）。
//   - 超时由调用方的 http.Client 决定（Client() 默认 5 秒，不跟随重定向、不读环境代理）；重试交给 outbox。
package botwebhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 机器人种类。
const (
	WeCom    = "wecom"
	DingTalk = "dingtalk"
	Feishu   = "feishu"
)

var officialHosts = map[string][]string{
	WeCom:    {"qyapi.weixin.qq.com"},
	DingTalk: {"oapi.dingtalk.com"},
	Feishu:   {"open.feishu.cn", "open.larksuite.com"},
}

// Validate 校验机器人种类与地址。kind、url 都为空表示不推送（合法）。dev 为真时另放行本机地址。
func Validate(kind, raw string, dev bool) error {
	kind, raw = strings.TrimSpace(kind), strings.TrimSpace(raw)
	if kind == "" && raw == "" {
		return nil
	}
	hosts, ok := officialHosts[kind]
	if !ok {
		return errors.New("机器人种类只能是 wecom、dingtalk、feishu")
	}
	if raw == "" {
		return errors.New("请填写机器人地址")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("机器人地址格式不对")
	}
	h := strings.ToLower(u.Hostname())
	if dev && (h == "127.0.0.1" || h == "localhost" || h == "::1") && (u.Scheme == "http" || u.Scheme == "https") {
		return nil
	}
	if u.Scheme != "https" || u.Port() != "" {
		return errors.New("机器人地址必须是 https 且不带端口")
	}
	for _, x := range hosts {
		if h == x {
			return nil
		}
	}
	return fmt.Errorf("%s 机器人地址只能是 %s", kind, strings.Join(hosts, " / "))
}

// Request 构造发送请求（地址、JSON 正文）。secret 为空表示不加签。now 用于加签时间戳。
func Request(kind, raw, secret, text string, now time.Time) (string, []byte, error) {
	switch kind {
	case WeCom:
		b, err := json.Marshal(map[string]any{"msgtype": "text", "text": map[string]string{"content": text}})
		return raw, b, err
	case DingTalk:
		target := raw
		if secret != "" {
			ts := strconv.FormatInt(now.UnixMilli(), 10)
			m := hmac.New(sha256.New, []byte(secret))
			m.Write([]byte(ts + "\n" + secret))
			sign := url.QueryEscape(base64.StdEncoding.EncodeToString(m.Sum(nil)))
			sep := "?"
			if strings.Contains(raw, "?") {
				sep = "&"
			}
			target = raw + sep + "timestamp=" + ts + "&sign=" + sign
		}
		b, err := json.Marshal(map[string]any{"msgtype": "text", "text": map[string]string{"content": text}})
		return target, b, err
	case Feishu:
		body := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
		if secret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			m := hmac.New(sha256.New, []byte(ts+"\n"+secret))
			body["timestamp"] = ts
			body["sign"] = base64.StdEncoding.EncodeToString(m.Sum(nil))
		}
		b, err := json.Marshal(body)
		return raw, b, err
	}
	return "", nil, fmt.Errorf("botwebhook: 未知的机器人种类 %q", kind)
}

// Error 是发送失败；Permanent 为真表示不该重试（地址、密钥、参数错误）。
type Error struct {
	Msg       string
	Permanent bool
}

func (e *Error) Error() string { return e.Msg }

// CheckResponse 判断机器人接口的返回：HTTP 2xx 且 errcode / code 为 0 才算成功。
func CheckResponse(kind string, status int, body []byte) error {
	if status == http.StatusTooManyRequests || status >= 500 {
		return &Error{Msg: fmt.Sprintf("机器人接口 HTTP %d", status)}
	}
	if status < 200 || status >= 300 {
		return &Error{Msg: fmt.Sprintf("机器人接口 HTTP %d", status), Permanent: true}
	}
	var r struct {
		ErrCode    *int   `json:"errcode"`
		ErrMsg     string `json:"errmsg"`
		Code       *int   `json:"code"`
		Msg        string `json:"msg"`
		StatusCode *int   `json:"StatusCode"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return &Error{Msg: "机器人接口返回无法解析"}
	}
	code, msg := 0, ""
	switch {
	case r.ErrCode != nil:
		code, msg = *r.ErrCode, r.ErrMsg
	case r.Code != nil:
		code, msg = *r.Code, r.Msg
	case r.StatusCode != nil:
		code = *r.StatusCode
	}
	if code == 0 {
		return nil
	}
	if len(msg) > 120 {
		msg = msg[:120]
	}
	// 限流、系统繁忙类重试；其余（key 无效、签名不对、关键词不匹配）同样交给 outbox 有限次重试，避免偶发的时钟偏差误判
	return &Error{Msg: fmt.Sprintf("%s 机器人返回 %d %s", kind, code, msg)}
}

// Client 返回默认的发送客户端：超时 timeout（≤ 0 取 5 秒）、不跟随重定向、不读环境代理；proxy 非空时走业务出站代理。
func Client(timeout time.Duration, proxy string) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	tr := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: timeout}).DialContext,
		TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout, MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" {
			return nil, errors.New("botwebhook: 出站代理地址无法解析")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// Send 发一条纯文本消息。地址先过 Validate；错误信息不含地址与密钥。
func Send(ctx context.Context, hc *http.Client, kind, raw, secret, text string, now time.Time, dev bool) error {
	if err := Validate(kind, raw, dev); err != nil {
		return &Error{Msg: err.Error(), Permanent: true}
	}
	target, body, err := Request(kind, raw, secret, text, now)
	if err != nil {
		return &Error{Msg: err.Error(), Permanent: true}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return &Error{Msg: "机器人请求构造失败", Permanent: true}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "speedtoken-staff-notify")
	resp, err := hc.Do(req)
	if err != nil {
		return &Error{Msg: kind + " 机器人请求失败（网络或超时）"}
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	return CheckResponse(kind, resp.StatusCode, rb)
}
