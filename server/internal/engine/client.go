// Package engine 是 LiteLLM 适配层（engine、第 3 节）。其他模块不直接碰 LiteLLM。
//
// 本期用到的管理接口：
//   - 模型（deployment）：/model/new、PATCH /model/{id}/update、/model/info、/model/delete、/model/block、/model/unblock
//   - 用户：/user/new、/user/update、/user/info（另有 /user/delete，只给测试和全量重建用）
//   - Key：/key/generate、/key/update、/key/delete、/key/block、/key/unblock
//   - SpendLogs：直连 LiteLLM 库只读查询（spendlogs.go）
//
// LiteLLM v1.108.5 的接入约束：
//   - 定价只写 litellm_params（只写 model_info 会被剥离）；model_info.id = listing 的对外 ID；写后回读校验。
//   - /user/new 显式带 max_budget: 0、auto_create_key: false，回读确认 max_budget == 0 且没有 budget_duration。
//   - 引擎侧 Key 的 models 留空、不设 max_budget：模型权限和 Key 额度只在网关判断。
//   - 预算耗尽时引擎返回 HTTP 422、type=budget_exceeded，IsBudgetExceeded 识别，网关映射为 402。
//   - SpendLogs 会因上游响应 ID 重复而静默丢行，只能做交叉核对，计量权威是网关。
//
// master key 只在 worker 进程注入；api、probe 进程构造的 Client 没有 master key，调用管理接口返回 ErrNoMasterKey。
//
// 9.7 Engine 接口里网关和计费要用的部分（README「引擎侧用户 Key」「用量回调」、~）：
//   - userkey.go：ProvisionBuyer（worker 的 user.create：建 user + 生成并注册买家的引擎 Key）、UserKeys（网关取 Key）
//   - usage.go：ReadResponseUsage / ReadBodyUsage / StreamUsage（网关读 usage，入账权威）、ParseUsagePush（回调）、
//     SpendLogs.PullUsage（按时间窗拉取）；三者共用一个 usage 规范化函数，输出业务侧自有的 UsageEvent
//   - translate.go：TranslateError / TranslateStreamError（只看状态码与 error.type，不透出原文）、CallIDHeader、ResolveListing
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNoMasterKey 表示当前进程没有 master key（只有 worker 有）。
var ErrNoMasterKey = errors.New("engine: 当前进程没有 LiteLLM master key")

// ErrNotFound 表示引擎里没有该对象。
var ErrNotFound = errors.New("engine: 对象不存在")

// Client 调用 LiteLLM 管理接口。
type Client struct {
	base      string
	masterKey string
	hc        *http.Client
}

// New 创建客户端。masterKey 为空时只能用于推理转发相关的辅助方法。
func New(baseURL, masterKey string) *Client {
	return &Client{
		base:      strings.TrimRight(baseURL, "/"),
		masterKey: masterKey,
		hc:        &http.Client{Timeout: 30 * time.Second},
	}
}

// BaseURL 返回引擎地址（网关转发推理请求用）。
func (c *Client) BaseURL() string { return c.base }

// HasMasterKey 报告是否持有 master key。
func (c *Client) HasMasterKey() bool { return c.masterKey != "" }

// APIError 是引擎返回的错误。
type APIError struct {
	Status  int
	Type    string // error.type，如 budget_exceeded
	Code    string // error.code（引擎里是字符串，如 "422"）
	Message string // 原文只进内部日志，不能透给买家
}

func (e *APIError) Error() string {
	return fmt.Sprintf("engine: HTTP %d type=%s: %s", e.Status, e.Type, truncate(e.Message, 300))
}

// IsBudgetExceeded 判断是否为预算耗尽（HTTP 422，type=budget_exceeded）。
func IsBudgetExceeded(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusUnprocessableEntity && e.Type == "budget_exceeded"
}

// ParseError 从引擎响应解析错误。支持 {"error":{...}} 和 FastAPI 的 {"detail":...} 两种外形。
// 网关在推理路径上拿到非 2xx 响应时也用它判断错误类型。
func ParseError(status int, body []byte) *APIError {
	e := &APIError{Status: status}
	var env struct {
		Error *struct {
			Message any    `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
		Detail any `json:"detail"`
	}
	if json.Unmarshal(body, &env) == nil {
		switch {
		case env.Error != nil:
			e.Type = env.Error.Type
			e.Message = stringify(env.Error.Message)
			e.Code = stringify(env.Error.Code)
		case env.Detail != nil:
			e.Message = stringify(env.Detail)
			if m, ok := env.Detail.(map[string]any); ok {
				if inner, ok := m["error"].(string); ok {
					e.Message = inner
				}
			}
		}
	}
	if e.Message == "" {
		e.Message = truncate(string(body), 500)
	}
	return e
}

func stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// do 发一个带 master key 的管理请求，2xx 时把响应解到 out（out 可为 nil）。
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	if c.masterKey == "" {
		return ErrNoMasterKey
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.masterKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("engine: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ParseError(resp.StatusCode, rb)
	}
	if out != nil && len(rb) > 0 {
		if err := json.Unmarshal(rb, out); err != nil {
			return fmt.Errorf("engine: 解析 %s %s 响应: %w", method, path, err)
		}
	}
	return nil
}

// Liveliness 探活（/health/liveliness，不需要 master key 之外的权限）。
func (c *Client) Liveliness(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/health/liveliness", nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("engine: liveliness HTTP %d", resp.StatusCode)
	}
	return nil
}
