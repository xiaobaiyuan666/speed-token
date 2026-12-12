package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ---- 用户（3.1：一个业务用户对应一个引擎 user，不挂 team，不设 budget_duration）----

// UserInfo 是 /user/info 回读的预算相关字段。
type UserInfo struct {
	UserID         string   `json:"user_id"`
	MaxBudget      *float64 `json:"max_budget"`
	Spend          float64  `json:"spend"`
	BudgetDuration *string  `json:"budget_duration"`
	TeamID         *string  `json:"team_id"`
	// KeyHashes 是 /user/info 顶层 keys[].token（引擎侧哈希，即 engine_user_keys.engine_key_hash）；
	// KeysKnown 为假表示引擎没回 keys 字段，调用方不据此判断 Key 是否缺失（周期核对）。
	KeyHashes []string `json:"-"`
	KeysKnown bool     `json:"-"`
}

// UserInfo 读取用户（GET /user/info?user_id=）。不存在返回 ErrNotFound。
func (c *Client) UserInfo(ctx context.Context, userID string) (*UserInfo, error) {
	var out struct {
		UserID   string    `json:"user_id"`
		UserInfo *UserInfo `json:"user_info"`
		Keys     *[]struct {
			Token string `json:"token"`
		} `json:"keys"`
	}
	err := c.do(ctx, http.MethodGet, "/user/info", url.Values{"user_id": {userID}}, nil, &out)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && (ae.Status == 404 || (ae.Status == 400 && strings.Contains(strings.ToLower(ae.Message), "not found"))) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if out.UserInfo == nil || out.UserInfo.UserID == "" {
		return nil, ErrNotFound
	}
	if out.Keys != nil {
		out.UserInfo.KeysKnown = true
		for _, k := range *out.Keys {
			if k.Token == "" {
				out.UserInfo.KeysKnown = false // 有 Key 没带哈希：按不知道处理
				break
			}
			out.UserInfo.KeyHashes = append(out.UserInfo.KeyHashes, k.Token)
		}
	}
	return out.UserInfo, nil
}

// UserNew 建用户（POST /user/new）：显式 max_budget 0、auto_create_key false，不传 budget_duration。
func (c *Client) UserNew(ctx context.Context, userID string) error {
	body := map[string]any{
		"user_id":         userID,
		"max_budget":      0,
		"auto_create_key": false,
		"user_role":       "internal_user",
	}
	var out map[string]any
	if err := c.do(ctx, http.MethodPost, "/user/new", nil, body, &out); err != nil {
		return err
	}
	if k, _ := out["key"].(string); k != "" {
		// auto_create_key 没生效：引擎自动建了一把 Key，立刻删掉，避免出现不受网关管控的 Key
		_ = c.KeyDelete(ctx, k)
		return fmt.Errorf("engine: /user/new 返回了自动创建的 Key（已删除），检查引擎配置")
	}
	return nil
}

// EnsureUser 建用户并回读校验；用户已存在时只做校验（同步任务可重放）。
// 校验：max_budget 不为空、没有 budget_duration、不挂 team。新建时 max_budget 必须为 0。
func (c *Client) EnsureUser(ctx context.Context, userID string) (*UserInfo, error) {
	u, err := c.UserInfo(ctx, userID)
	created := false
	if errors.Is(err, ErrNotFound) {
		if err := c.UserNew(ctx, userID); err != nil {
			return nil, err
		}
		created = true
		u, err = c.UserInfo(ctx, userID)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case u.MaxBudget == nil:
		return u, fmt.Errorf("engine: 用户 %s 的 max_budget 为空（无上限窗口），拒绝继续", userID)
	case created && *u.MaxBudget != 0:
		return u, fmt.Errorf("engine: 新用户 %s 的 max_budget=%v，应为 0", userID, *u.MaxBudget)
	case u.BudgetDuration != nil && *u.BudgetDuration != "":
		return u, fmt.Errorf("engine: 用户 %s 设置了 budget_duration=%s", userID, *u.BudgetDuration)
	case u.TeamID != nil && *u.TeamID != "":
		return u, fmt.Errorf("engine: 用户 %s 挂在 team %s 下", userID, *u.TeamID)
	}
	return u, nil
}

// UserSetBudget 写熔断额度（POST /user/update，只改 max_budget，单位元，绝对值；绝不写 spend）。
func (c *Client) UserSetBudget(ctx context.Context, userID string, maxBudgetYuan float64) error {
	if maxBudgetYuan < 0 {
		maxBudgetYuan = 0
	}
	return c.do(ctx, http.MethodPost, "/user/update", nil, map[string]any{"user_id": userID, "max_budget": maxBudgetYuan}, nil)
}

// UserDelete 删除用户（POST /user/delete）。只给集成测试清理和全量重建用。
func (c *Client) UserDelete(ctx context.Context, userIDs ...string) error {
	return c.do(ctx, http.MethodPost, "/user/delete", nil, map[string]any{"user_ids": userIDs}, nil)
}

// ---- Key（3.2（2）（3）：Key 值由业务层生成，sk-st- 前缀；models 留空、不设 max_budget）----

// KeyPrefix 是业务层生成的 Key 前缀（引擎要求自定义 Key 以 sk- 开头）。
const KeyPrefix = "sk-st-"

// GeneratedKey 是 /key/generate 的结果。
type GeneratedKey struct {
	Key   string `json:"key"`
	Token string `json:"token"` // 引擎侧哈希，存 api_keys.engine_key_hash，对上回调里的 user_api_key_hash
}

// KeyGenerate 注册业务层生成的 Key（POST /key/generate）。不传 models、max_budget、team_id、budget_duration。
// metadata 只放业务侧对外 ID（如 {"st_key_id":"key_xxx"}），不放任何用户信息。
func (c *Client) KeyGenerate(ctx context.Context, key, userID string, metadata map[string]string) (*GeneratedKey, error) {
	if !strings.HasPrefix(key, KeyPrefix) {
		return nil, fmt.Errorf("engine: Key 必须以 %s 开头", KeyPrefix)
	}
	body := map[string]any{"key": key, "user_id": userID}
	if len(metadata) > 0 {
		body["metadata"] = metadata
	}
	var out GeneratedKey
	if err := c.do(ctx, http.MethodPost, "/key/generate", nil, body, &out); err != nil {
		return nil, err
	}
	if out.Key != key {
		return nil, errors.New("engine: /key/generate 返回的 Key 与请求不一致")
	}
	return &out, nil
}

// KeyUpdate 更新 Key 的元数据（POST /key/update）。
// 只允许改 metadata；models、max_budget、spend 等字段在适配层就拒绝，保证 Key 的限制只在网关一处（3.2（3））。
func (c *Client) KeyUpdate(ctx context.Context, key string, fields map[string]any) error {
	for k := range fields {
		if k != "metadata" {
			return fmt.Errorf("engine: KeyUpdate 不允许改 %s（模型范围与额度只在网关执行）", k)
		}
	}
	body := map[string]any{"key": key}
	for k, v := range fields {
		body[k] = v
	}
	return c.do(ctx, http.MethodPost, "/key/update", nil, body, nil)
}

// KeyDelete 删除 Key（POST /key/delete）。Key 重置 = 删旧建新（3.3）。不存在视为成功。
func (c *Client) KeyDelete(ctx context.Context, keys ...string) error {
	err := c.do(ctx, http.MethodPost, "/key/delete", nil, map[string]any{"keys": keys}, nil)
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == 404 || (ae.Status == 400 && strings.Contains(strings.ToLower(ae.Message), "not found"))) {
		return nil
	}
	return err
}

// KeyBlock 屏蔽 Key（POST /key/block）。网关拦截名单是第一道。
func (c *Client) KeyBlock(ctx context.Context, key string) error {
	return c.do(ctx, http.MethodPost, "/key/block", nil, map[string]any{"key": key}, nil)
}

// KeyUnblock 解除屏蔽（POST /key/unblock）。
func (c *Client) KeyUnblock(ctx context.Context, key string) error {
	return c.do(ctx, http.MethodPost, "/key/unblock", nil, map[string]any{"key": key}, nil)
}
