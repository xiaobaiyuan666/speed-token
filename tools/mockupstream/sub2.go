package main

// 假的 Sub2API 平台接口：平台识别、方式 B 读分组与建 Key、分组 Key 的只读倍率与用量接口，
// 以及测试脚本改状态用的 /_sub2/*。状态只在内存里，重启或 POST /_sub2/reset 恢复预置值。
//
// 预置分组：1 mock-Claude-Max（anthropic，公布 1.3，个人倍率 1.2 → 生效 1.2）、2 mock-ChatGPT-Pro（openai，0.15）、
// 3 mock-Gemini（gemini，1，SpeedToken 不支持的协议）。
// Key 归属：Key 里含「-g<分组ID>-」的属于该分组；不含的 Key 访问 billing / usage 返回 404（模拟非 Sub2API）；含「-badshape」的
// billing 返回 schema_version 2。/v1/models 对分组 Key 只列该分组协议的模型。
//
// 数字一律以字符串传入 /_sub2/state、原样写进响应 JSON 的数字（json.Number），不经过浮点；有峰时倍率时生效倍率按十进制精确相乘。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AccessTokenPrefix 是方式 B 访问令牌的前缀：Bearer 以它开头才通过。
const sub2AccessPrefix = "mock-sub2-access"

type sub2Group struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Platform    string  `json:"platform"`
	GroupRate   string  `json:"group_rate"`          // 分组公布倍率（groups/available 的 rate_multiplier）
	UserRate    *string `json:"user_rate,omitempty"` // 个人倍率（有就覆盖分组倍率）
	PeakEnabled bool    `json:"peak_enabled"`
	Peak        string  `json:"peak"`
	Mode        string  `json:"mode"` // unrestricted | quota_limited
	QuotaLimit  string  `json:"quota_limit"`
	QuotaUsed   string  `json:"quota_used"`
	TodayCost   string  `json:"today_cost"`
	TodayActual string  `json:"today_actual"`
	BillingHTTP int     `json:"billing_http,omitempty"` // 非 0 时 billing 直接返回该状态码（模拟上游出错）
	Billing     int64   `json:"billing_calls"`          // billing 被调用次数（断言用）
	Usage       int64   `json:"usage_calls"`
}

type sub2State struct {
	mu      sync.Mutex
	groups  map[int64]*sub2Group
	balance string // 用户余额（美元，所有 Key 共用）
	keySeq  int64
	keys    map[string]int64 // 本进程建的 Key → 分组（只用于列表断言，不影响归属判断）
}

var sub2 = newSub2State()

func ptr(s string) *string { return &s }

func newSub2State() *sub2State {
	s := &sub2State{}
	s.reset()
	return s
}

func (s *sub2State) reset() {
	s.groups = map[int64]*sub2Group{
		1: {ID: 1, Name: "mock-Claude-Max", Description: "Claude 满血分组（mock）", Platform: "anthropic", GroupRate: "1.3", UserRate: ptr("1.2"),
			Peak: "1", Mode: "unrestricted", QuotaLimit: "0", QuotaUsed: "0", TodayCost: "1.0", TodayActual: "1.2"},
		2: {ID: 2, Name: "mock-ChatGPT-Pro", Description: "ChatGPT Pro 分组（mock）", Platform: "openai", GroupRate: "0.15",
			Peak: "1", Mode: "unrestricted", QuotaLimit: "0", QuotaUsed: "0", TodayCost: "1.0", TodayActual: "0.15"},
		3: {ID: 3, Name: "mock-Gemini", Description: "Gemini 分组（mock）", Platform: "gemini", GroupRate: "1",
			Peak: "1", Mode: "unrestricted", QuotaLimit: "0", QuotaUsed: "0", TodayCost: "0", TodayActual: "0"},
	}
	s.balance = "12.5"
	s.keySeq = 0
	s.keys = map[string]int64{}
}

func (g *sub2Group) resolved() string {
	if g.UserRate != nil {
		return *g.UserRate
	}
	return g.GroupRate
}

var reKeyGroup = regexp.MustCompile(`-g(\d+)-`)

// groupOfKey 按 Key 里的 -g<ID>- 找分组；找不到返回 nil。
func (s *sub2State) groupOfKey(key string) *sub2Group {
	m := reKeyGroup.FindStringSubmatch(key)
	if m == nil {
		return nil
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return s.groups[id]
}

// apiKeyOf 取请求里的上游 Key：Authorization: Bearer 或 x-api-key。
func apiKeyOf(r *http.Request) string {
	if k := r.Header.Get("x-api-key"); k != "" {
		return k
	}
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// ---- 十进制（字符串）工具：不经过浮点 ----

var reDecimal = regexp.MustCompile(`^-?\d{1,12}(\.\d{1,12})?$`)

func validDecimal(s string) bool { return reDecimal.MatchString(s) }

// decMul 精确计算两个十进制字符串的乘积，去掉末尾的 0。
func decMul(a, b string) string {
	x, _ := new(big.Rat).SetString(a)
	y, _ := new(big.Rat).SetString(b)
	return ratString(new(big.Rat).Mul(x, y))
}

// decSub 精确计算 a − b。
func decSub(a, b string) string {
	x, _ := new(big.Rat).SetString(a)
	y, _ := new(big.Rat).SetString(b)
	return ratString(new(big.Rat).Sub(x, y))
}

// ratString 把有限小数的 big.Rat 写成十进制（两个有限小数的积、差都是有限小数，24 位足够）。
func ratString(r *big.Rat) string {
	s := r.FloatString(24)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "-0" {
		s = "0"
	}
	return s
}

func num(s string) json.Number { return json.Number(s) }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- 平台接口（/api/v1/*，Sub2API 的 {code, message, data} 外壳） ----

func sub2SettingsPublic(w http.ResponseWriter, r *http.Request) {
	record(r, "sub2 settings", nil)
	writeJSON(w, 200, map[string]any{"code": 0, "message": "success", "data": map[string]any{"site_name": "Mock Sub2API"}})
}

func sub2Authed(w http.ResponseWriter, r *http.Request) bool {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !strings.HasPrefix(tok, sub2AccessPrefix) {
		writeJSON(w, 401, map[string]any{"code": 401, "message": "unauthorized"})
		return false
	}
	return true
}

func sub2GroupsAvailable(w http.ResponseWriter, r *http.Request) {
	record(r, "sub2 groups", nil)
	if !sub2Authed(w, r) {
		return
	}
	sub2.mu.Lock()
	defer sub2.mu.Unlock()
	ids := make([]int64, 0, len(sub2.groups))
	for id := range sub2.groups {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		g := sub2.groups[id]
		out = append(out, map[string]any{"id": g.ID, "name": g.Name, "description": g.Description, "platform": g.Platform,
			"rate_multiplier": num(g.GroupRate), "status": "active"})
	}
	writeJSON(w, 200, map[string]any{"code": 0, "message": "success", "data": out})
}

func sub2CreateKey(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	record(r, "sub2 create key", body)
	if !sub2Authed(w, r) {
		return
	}
	var in struct {
		Name    string `json:"name"`
		GroupID int64  `json:"group_id"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeJSON(w, 400, map[string]any{"code": 400, "message": "invalid request"})
		return
	}
	sub2.mu.Lock()
	defer sub2.mu.Unlock()
	if sub2.groups[in.GroupID] == nil {
		writeJSON(w, 400, map[string]any{"code": 400, "message": "group not found"})
		return
	}
	sub2.keySeq++
	// 带随机尾段：真上游的 Key 不会重复；序号在 reset 或重启后归零，不加尾段时下一轮 e2e 会建出与上一轮卖家相同的 Key（平台按「同一域名 + 同一 Key」去重）
	var tail [4]byte
	_, _ = rand.Read(tail[:])
	key := fmt.Sprintf("sk-mock-sub2-g%d-%06d-%s", in.GroupID, sub2.keySeq, hex.EncodeToString(tail[:]))
	sub2.keys[key] = in.GroupID
	writeJSON(w, 200, map[string]any{"code": 0, "message": "success",
		"data": map[string]any{"id": sub2.keySeq, "key": key, "name": in.Name, "group_id": in.GroupID, "status": "active"}})
}

// ---- 分组 Key 的只读接口 ----

func sub2Billing(w http.ResponseWriter, r *http.Request) {
	record(r, "sub2 billing", nil)
	key := apiKeyOf(r)
	sub2.mu.Lock()
	defer sub2.mu.Unlock()
	g := sub2.groupOfKey(key)
	if g == nil {
		http.Error(w, `{"error":{"message":"mock: path not supported"}}`, 404)
		return
	}
	g.Billing++
	if g.BillingHTTP != 0 {
		writeJSON(w, g.BillingHTTP, map[string]any{"error": map[string]any{"message": "mock billing error"}})
		return
	}
	res := g.resolved()
	eff := res
	out := map[string]any{"object": "sub2api.key_billing", "schema_version": 1, "group_id": g.ID,
		"group_rate_multiplier": num(g.GroupRate), "resolved_rate_multiplier": num(res), "peak_rate_enabled": g.PeakEnabled,
		"timezone": "Asia/Shanghai", "observed_at": time.Now().UTC().Format(time.RFC3339)}
	if g.UserRate != nil {
		out["user_rate_multiplier"] = num(*g.UserRate)
	}
	if g.PeakEnabled {
		out["peak_rate_multiplier"] = num(g.Peak)
		eff = decMul(res, g.Peak)
	}
	out["effective_rate_multiplier"] = num(eff)
	if strings.Contains(key, "-badshape") {
		out["schema_version"] = 2
	}
	writeJSON(w, 200, out)
}

func sub2Usage(w http.ResponseWriter, r *http.Request) {
	record(r, "sub2 usage", nil)
	sub2.mu.Lock()
	defer sub2.mu.Unlock()
	g := sub2.groupOfKey(apiKeyOf(r))
	if g == nil {
		http.Error(w, `{"error":{"message":"mock: path not supported"}}`, 404)
		return
	}
	g.Usage++
	out := map[string]any{"mode": g.Mode, "unit": "USD", "balance": num(sub2.balance), "remaining": num(sub2.balance),
		"usage": map[string]any{"today": map[string]any{"cost": num(g.TodayCost), "actual_cost": num(g.TodayActual)}}}
	if g.Mode == "quota_limited" {
		rem := decSub(g.QuotaLimit, g.QuotaUsed)
		out["quota"] = map[string]any{"limit": num(g.QuotaLimit), "used": num(g.QuotaUsed), "remaining": num(rem)}
		out["remaining"] = num(rem)
	}
	writeJSON(w, 200, out)
}

// sub2ModelsFor 是分组 Key 的 /v1/models：只列该分组协议的模型（gemini 分组列一个 SpeedToken 不支持的模型名）。
// 不是分组 Key 返回 nil（走原来的全量列表）。
func sub2ModelsFor(key string) []any {
	sub2.mu.Lock()
	g := sub2.groupOfKey(key)
	platform := ""
	if g != nil {
		platform = g.Platform
	}
	sub2.mu.Unlock()
	switch platform {
	case "anthropic":
		return []any{map[string]any{"id": "mock-claude-sonnet-4", "object": "model"}}
	case "openai":
		return []any{map[string]any{"id": "mock-gpt-4o", "object": "model"}}
	case "gemini":
		return []any{map[string]any{"id": "mock-gemini-x", "object": "model"}}
	}
	return nil
}

// ---- 测试脚本控制：/_sub2/state、/_sub2/reset ----

// sub2Patch 是 POST /_sub2/state 的请求：字段都可选，只改给出的。group_id 给出时改该分组；balance 是用户级（所有 Key 共用）。
// resolved 改生效倍率：分组有个人倍率时改个人倍率，否则改分组倍率；group_rate / user_rate 直接改（user_rate 传 "" 去掉个人倍率）。
type sub2Patch struct {
	GroupID     *int64  `json:"group_id"`
	Resolved    *string `json:"resolved"`
	GroupRate   *string `json:"group_rate"`
	UserRate    *string `json:"user_rate"`
	PeakEnabled *bool   `json:"peak_enabled"`
	Peak        *string `json:"peak"`
	Mode        *string `json:"mode"`
	QuotaLimit  *string `json:"quota_limit"`
	QuotaUsed   *string `json:"quota_used"`
	TodayCost   *string `json:"today_cost"`
	TodayActual *string `json:"today_actual"`
	BillingHTTP *int    `json:"billing_http"`
	Balance     *string `json:"balance"`
}

func (s *sub2State) apply(p sub2Patch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	nums := map[string]*string{"resolved": p.Resolved, "group_rate": p.GroupRate, "peak": p.Peak, "quota_limit": p.QuotaLimit,
		"quota_used": p.QuotaUsed, "today_cost": p.TodayCost, "today_actual": p.TodayActual, "balance": p.Balance}
	for name, v := range nums {
		if v != nil && !validDecimal(*v) {
			return fmt.Errorf("%s 必须是十进制数字字符串，如 \"1.3\"", name)
		}
	}
	if p.UserRate != nil && *p.UserRate != "" && !validDecimal(*p.UserRate) {
		return fmt.Errorf("user_rate 必须是十进制数字字符串，或 \"\" 去掉个人倍率")
	}
	if p.Mode != nil && *p.Mode != "unrestricted" && *p.Mode != "quota_limited" {
		return fmt.Errorf("mode 取 unrestricted 或 quota_limited")
	}
	groupFields := p.Resolved != nil || p.GroupRate != nil || p.UserRate != nil || p.PeakEnabled != nil || p.Peak != nil || p.Mode != nil ||
		p.QuotaLimit != nil || p.QuotaUsed != nil || p.TodayCost != nil || p.TodayActual != nil || p.BillingHTTP != nil
	var g *sub2Group
	if p.GroupID != nil {
		if g = s.groups[*p.GroupID]; g == nil {
			return fmt.Errorf("没有分组 %d", *p.GroupID)
		}
	} else if groupFields {
		return fmt.Errorf("改分组字段需给 group_id")
	}
	if p.Balance != nil {
		s.balance = *p.Balance
	}
	if g == nil {
		return nil
	}
	if p.GroupRate != nil {
		g.GroupRate = *p.GroupRate
	}
	if p.UserRate != nil {
		if *p.UserRate == "" {
			g.UserRate = nil
		} else {
			g.UserRate = ptr(*p.UserRate)
		}
	}
	if p.Resolved != nil {
		if g.UserRate != nil {
			g.UserRate = ptr(*p.Resolved)
		} else {
			g.GroupRate = *p.Resolved
		}
	}
	if p.PeakEnabled != nil {
		g.PeakEnabled = *p.PeakEnabled
	}
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&g.Peak, p.Peak)
	set(&g.Mode, p.Mode)
	set(&g.QuotaLimit, p.QuotaLimit)
	set(&g.QuotaUsed, p.QuotaUsed)
	set(&g.TodayCost, p.TodayCost)
	set(&g.TodayActual, p.TodayActual)
	if p.BillingHTTP != nil {
		g.BillingHTTP = *p.BillingHTTP
	}
	return nil
}

func (s *sub2State) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	gs := make([]any, 0, len(s.groups))
	ids := make([]int64, 0, len(s.groups))
	for id := range s.groups {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		g := *s.groups[id]
		gs = append(gs, map[string]any{"group": g, "resolved": g.resolved()})
	}
	return map[string]any{"balance": s.balance, "keys_created": s.keySeq, "groups": gs}
}

func sub2StateGet(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, sub2.snapshot()) }

func sub2StatePost(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	var p sub2Patch
	if err := dec.Decode(&p); err != nil {
		writeJSON(w, 400, map[string]any{"error": "bad json: " + err.Error()})
		return
	}
	if err := sub2.apply(p); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, sub2.snapshot())
}

func sub2Reset(w http.ResponseWriter, r *http.Request) {
	sub2.mu.Lock()
	sub2.reset()
	sub2.mu.Unlock()
	writeJSON(w, 200, sub2.snapshot())
}

// registerSub2 把上面的路由挂到 mux 上。
func registerSub2(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/settings/public", sub2SettingsPublic)
	mux.HandleFunc("GET /api/v1/groups/available", sub2GroupsAvailable)
	mux.HandleFunc("POST /api/v1/keys", sub2CreateKey)
	mux.HandleFunc("GET /v1/sub2api/billing", sub2Billing)
	mux.HandleFunc("GET /v1/usage", sub2Usage)
	mux.HandleFunc("GET /_sub2/state", sub2StateGet)
	mux.HandleFunc("POST /_sub2/state", sub2StatePost)
	mux.HandleFunc("POST /_sub2/reset", sub2Reset)
}
