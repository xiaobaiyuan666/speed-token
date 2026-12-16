package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 立即试调（方案第二部分）：POST /api/console/buy/keys/try {key, model}。
// 买家刚拿到明文 Key（建 Key、重置、快速买入到账）时，在弹窗里点一下，平台用这把 Key 发一次最小请求：
// 走的就是 /v1/chat/completions 同一个处理函数（进程内调用，不出网），鉴权、限速、余额、选路、计费全部照常，
// 按正常价格计费（max_tokens 8，一次约一分钱以内）；返回成功或错误码、改法、请求 ID。
// 平台只存 Key 的哈希，所以明文要由前端带上来；先核对这把 Key 属于当前登录的买家。每人每小时最多 key_try_hourly_limit 次（默认 20）。
// 不改网关转发路径：只是在控制台接口里多一个调用方。

const tryMaxTokens = 8

type tryReq struct {
	Key             string `json:"key"`
	Model           string `json:"model"`
	ExpectedPriceID string `json:"expected_price_id"`
}

type tryResp struct {
	OK           bool   `json:"ok"`
	Status       int    `json:"status"`
	RequestID    string `json:"request_id"`
	DurationMs   int64  `json:"duration_ms"`
	Model        string `json:"model"`
	Reply        string `json:"reply,omitempty"` // 成功时回复的前 60 个字
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	Message      string `json:"message,omitempty"`
	Fix          string `json:"fix,omitempty"`
	Help         string `json:"help,omitempty"`
}

// tryRecorder 收下进程内调用的响应（非流式，不需要 Flush）。
type tryRecorder struct {
	h      http.Header
	status int
	buf    bytes.Buffer
}

func (r *tryRecorder) Header() http.Header { return r.h }
func (r *tryRecorder) WriteHeader(s int) {
	if r.status == 0 {
		r.status = s
	}
}
func (r *tryRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.buf.Len() > 1<<20 {
		return len(b), nil
	}
	return r.buf.Write(b)
}

func (g *Gateway) tryKey(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var in tryReq
	if err := httpx.ReadJSON(w, r, &in, 8<<10); err != nil {
		return err
	}
	secret := strings.TrimSpace(in.Key)
	model := strings.TrimSpace(in.Model)
	if !strings.HasPrefix(secret, engine.KeyPrefix) || len(secret) > 200 {
		return httpx.BadRequest("Key 格式无效，应以 " + engine.KeyPrefix + " 开头")
	}
	if model == "" || len(model) > 200 {
		return httpx.BadRequest("请选择要测试的模型")
	}
	ctx := r.Context()
	var owner int64
	var limited bool
	err := g.db.QueryRow(ctx, `SELECT user_id, COALESCE(cardinality(ip_allowlist), 0) > 0 FROM api_keys WHERE key_hash = $1 AND status <> $2`,
		apikey.Hash(secret), enum.KeyDeleted).Scan(&owner, &limited)
	if db.IsNoRows(err) || (err == nil && owner != uid) {
		return httpx.NotFound("未找到该 Key")
	}
	if err != nil {
		return err
	}
	return g.tryRun(w, r, uid, model, in.ExpectedPriceID, limited, secret, nil)
}

// 按 Key ID 由平台代为试调（POST /api/console/buy/keys/{id}/try {model}）。
// 平台只存 Key 的哈希，刷新页面后买家手里没有明文；这里先核对 Key 属于当前买家，再把这把 Key 的哈希放进请求上下文，
// 进程内调 /v1/chat/completions 时网关按哈希认 Key（trustedKeyHash，外部请求无法带入），其余鉴权、限速、余额、选路、计费照常。
// 与明文试调共用每小时次数上限和 IP 白名单的处理。做法同在线体验（Playground 由平台持有专用 Key 发请求）。
func (g *Gateway) tryKeyByID(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	kid, err := ids.Parse(ids.APIKey, r.PathValue("id"))
	if err != nil {
		return httpx.NotFound("未找到该 Key")
	}
	var in struct {
		Model           string `json:"model"`
		ExpectedPriceID string `json:"expected_price_id"`
	}
	if err := httpx.ReadJSON(w, r, &in, 8<<10); err != nil {
		return err
	}
	model := strings.TrimSpace(in.Model)
	if model == "" || len(model) > 200 {
		return httpx.BadRequest("请选择要测试的模型")
	}
	var hash []byte
	var limited bool
	err = g.db.QueryRow(r.Context(), `SELECT key_hash, COALESCE(cardinality(ip_allowlist), 0) > 0 FROM api_keys WHERE id = $1 AND user_id = $2 AND status <> $3`,
		kid, uid, enum.KeyDeleted).Scan(&hash, &limited)
	if db.IsNoRows(err) {
		return httpx.NotFound("未找到该 Key")
	}
	if err != nil {
		return err
	}
	return g.tryRun(w, r, uid, model, in.ExpectedPriceID, limited, "", hash)
}

// tryRun 是两种试调共用的后半段：IP 白名单说明、每小时次数上限、进程内调用。secret 与 hash 二选一。
func (g *Gateway) tryRun(w http.ResponseWriter, r *http.Request, uid int64, model, expectedPrice string, limited bool, secret string, hash []byte) error {
	ctx := r.Context()
	// 设了 IP 白名单的 Key：试调是平台发出的，不是买家白名单里的机器，必然被白名单拦下。
	// 不发请求、不写拒绝日志，直接说明原因。
	if limited {
		httpx.OK(w, tryResp{Status: http.StatusForbidden, Model: model, ErrorCode: string(httpx.CodeIPNotAllowed),
			Message: "该 Key 已设置 IP 白名单，不支持在线测试",
			Fix:     "请在白名单内的服务器上使用调用示例测试"})
		return nil
	}
	if g.rdb != nil {
		limit := g.setInt(ctx, "key_try_hourly_limit", 20)
		slot := strconv.FormatInt(g.now().Unix()/3600, 10)
		n, err := redisx.CountWindow(ctx, g.rdb, redisx.Key("gw", "try", ids.Encode(uid), slot), 2*time.Hour)
		if err == nil && limit > 0 && n > limit {
			return httpx.E(httpx.CodeTooManyRequests, "测试调用次数已达上限（每小时 "+strconv.FormatInt(limit, 10)+" 次）")
		}
	}
	// 试调不计路由份额，试调是平台固定文本，不做内容安全检查
	tctx := withoutSafety(withoutRouteStats(ctx))
	if hash != nil {
		tctx = withTrustedKeyHash(tctx, hash)
	}
	res := g.runTry(tctx, secret, model, expectedPrice)
	httpx.OK(w, res)
	return nil
}

// trustedKeyHashKey：按 Key ID 试调时，控制台已核对过归属的 Key 哈希（只由 tryKeyByID 在进程内放入）。
type trustedKeyHashKey struct{}

func withTrustedKeyHash(ctx context.Context, h []byte) context.Context {
	return context.WithValue(ctx, trustedKeyHashKey{}, h)
}

func trustedKeyHash(ctx context.Context) ([]byte, bool) {
	h, ok := ctx.Value(trustedKeyHashKey{}).([]byte)
	return h, ok && len(h) > 0
}

// runTry 用这把 Key 进程内调一次 /v1/chat/completions（与外部调用同一个处理函数）。
// 调用来源是平台自己：去掉控制台请求里买家浏览器的 IP，否则会拿浏览器 IP 比白名单、
// 记成调用 IP 信号（identity_signals kind 5）、占用这个 IP 的限速。请求 ID 等其他元数据照旧。
func (g *Gateway) runTry(parent context.Context, secret, model, expectedPrice string) tryResp {
	meta := *httpx.MetaFrom(parent)
	meta.ClientIP = ""
	ctx, cancel := context.WithTimeout(httpx.WithMeta(parent, &meta), 60*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "你好，请回复「连接成功」"}},
		"max_tokens": tryMaxTokens,
		"stream":     false,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	req.Header.Set("Content-Type", "application/json")
	if expectedPrice != "" {
		req.Header.Set("X-ST-Expected-Price", expectedPrice)
	}
	rec := &tryRecorder{h: http.Header{}}
	start := time.Now()
	g.inferenceHandler(enum.CallChat).ServeHTTP(rec, req)
	out := tryResp{Status: rec.status, DurationMs: time.Since(start).Milliseconds(), Model: model, RequestID: httpx.RequestID(ctx)}
	if v := rec.h.Get("X-ST-Request-Id"); v != "" {
		out.RequestID = v
	}
	if rec.status == http.StatusOK {
		var ok struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				Prompt     int64 `json:"prompt_tokens"`
				Completion int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(rec.buf.Bytes(), &ok)
		out.OK = true
		if len(ok.Choices) > 0 {
			out.Reply = clip(ok.Choices[0].Message.Content, 60)
		}
		out.InputTokens, out.OutputTokens = ok.Usage.Prompt, ok.Usage.Completion
		return out
	}
	var fail struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Help    string `json:"help"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.buf.Bytes(), &fail)
	out.ErrorCode, out.Message, out.Help = fail.Error.Code, fail.Error.Message, fail.Error.Help
	if out.ErrorCode == "" {
		out.ErrorCode, out.Message = string(httpx.CodeUpstreamError), "调用没有返回可识别的结果"
	}
	out.Fix = httpx.FixHint(httpx.Code(out.ErrorCode))
	return out
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
