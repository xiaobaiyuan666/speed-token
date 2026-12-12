package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 买家自助验证：POST /api/console/buy/keys/{id}/check {model}。
// 可信报告里的数字是平台测的；这个接口让买家用自己的 Key 亲手验一次：平台用这把 Key 进程内发 buyerCheckPerRun 道
// 有唯一标准答案的公开题（与 /v1/chat/completions 同一个处理函数，鉴权、限速、余额、选路、计费全部照常，按正常价格计费），
// 返回每题是否调用成功、是否答对、耗时与请求 ID。由哪个挂牌供应、计量核对结果、费用由前端按请求 ID 取调用详情，
// 这些数据就是买家账单里的那几条，不另造一套口径。model 可以写「模型名@短码」只验某一个挂牌。
// 题目是公开的（买家能在用量明细里看到），与平台例行抽检用的题集（verification.capProbeSet）分开，互不影响。
// 与试调共用每小时次数上限（一次验证算一次）；设了 IP 白名单的 Key 同样不支持。

const (
	buyerCheckPerRun    = 3
	buyerCheckMaxTokens = 200
)

type buyerCheckQuestion struct {
	Ref, Category, Prompt, Answer string
}

const buyerCheckTail = " Reply with the answer only, no explanation."

// buyerCheckSet 是公开题集：每题答案唯一，归一化（去首尾空白、引号、句末标点，不分大小写）后完全一致才算对。
var buyerCheckSet = []buyerCheckQuestion{
	{Ref: "bc-arith", Category: "arith", Prompt: "What is 173 multiplied by 29? Digits only." + buyerCheckTail, Answer: "5017"},
	{Ref: "bc-string", Category: "string", Prompt: "Reverse the string 'marketplace'." + buyerCheckTail, Answer: "ecalptekram"},
	{Ref: "bc-code", Category: "code", Prompt: "What does this Python program print?\n\nprint(len(set('banana')))\n" + buyerCheckTail, Answer: "3"},
	{Ref: "bc-logic", Category: "logic", Prompt: "If today is Monday, what day of the week will it be 10 days from today? One word." + buyerCheckTail, Answer: "Thursday"},
	{Ref: "bc-fact", Category: "fact", Prompt: "Write the decimal number 200 in hexadecimal, uppercase, without any prefix." + buyerCheckTail, Answer: "C8"},
	{Ref: "bc-follow", Category: "follow", Prompt: "Reply with the word amber repeated twice, separated by a single hyphen, all lowercase, and nothing else.", Answer: "amber-amber"},
}

// normalizeCheckAnswer 去掉首尾的空白、引号、反引号、星号与句末标点，转小写。
func normalizeCheckAnswer(s string) string {
	s = strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`*.。!！", r)
	})
	return strings.ToLower(s)
}

func (q buyerCheckQuestion) correct(reply string) bool {
	return normalizeCheckAnswer(reply) == strings.ToLower(q.Answer)
}

// pickBuyerCheck 随机取 n 道题型各不相同的题（题集里每个题型一题）。
func pickBuyerCheck(n int) []buyerCheckQuestion {
	idx := rand.Perm(len(buyerCheckSet))
	if n > len(idx) {
		n = len(idx)
	}
	out := make([]buyerCheckQuestion, 0, n)
	for _, i := range idx[:n] {
		out = append(out, buyerCheckSet[i])
	}
	return out
}

type checkItem struct {
	Category   string `json:"category"`
	OK         bool   `json:"ok"`      // 调用成功
	Correct    bool   `json:"correct"` // 答案与标准答案一致
	Status     int    `json:"status"`
	RequestID  string `json:"request_id"`
	DurationMs int64  `json:"duration_ms"`
	ErrorCode  string `json:"error_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

type checkResp struct {
	Model   string      `json:"model"`
	Planned int         `json:"planned"` // 计划发的题数
	Items   []checkItem `json:"items"`
	Called  int         `json:"called"`  // 调用成功的题数
	Correct int         `json:"correct"` // 答对的题数
	// 没发出请求或第一题就失败时的说明（与试调同一套错误码与处理建议）
	ErrorCode string `json:"error_code,omitempty"`
	Message   string `json:"message,omitempty"`
	Fix       string `json:"fix,omitempty"`
	Help      string `json:"help,omitempty"`
}

func (g *Gateway) checkKeyByID(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	kid, err := ids.Parse(ids.APIKey, r.PathValue("id"))
	if err != nil {
		return httpx.NotFound("未找到该 Key")
	}
	var in struct {
		Model string `json:"model"`
	}
	if err := httpx.ReadJSON(w, r, &in, 8<<10); err != nil {
		return err
	}
	model := strings.TrimSpace(in.Model)
	if model == "" || len(model) > 200 {
		return httpx.BadRequest("请选择要验证的模型")
	}
	ctx := r.Context()
	var hash []byte
	var limited bool
	err = g.db.QueryRow(ctx, `SELECT key_hash, COALESCE(cardinality(ip_allowlist), 0) > 0 FROM api_keys WHERE id = $1 AND user_id = $2 AND status <> $3`,
		kid, uid, enum.KeyDeleted).Scan(&hash, &limited)
	if db.IsNoRows(err) {
		return httpx.NotFound("未找到该 Key")
	}
	if err != nil {
		return err
	}
	out := checkResp{Model: model, Planned: buyerCheckPerRun, Items: []checkItem{}}
	if limited {
		out.ErrorCode, out.Message = string(httpx.CodeIPNotAllowed), "该 Key 已设置 IP 白名单，不支持在线验证"
		out.Fix = "请在白名单内的服务器上自行调用验证"
		httpx.OK(w, out)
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
	// 与试调同：不计路由份额；题目是平台固定文本，不做内容安全检查
	tctx := withTrustedKeyHash(withoutSafety(withoutRouteStats(ctx)), hash)
	for _, q := range pickBuyerCheck(buyerCheckPerRun) {
		it := g.runCheckCall(tctx, model, q)
		out.Items = append(out.Items, it)
		if !it.OK {
			// 调用失败（余额不足、模型不可用等）：后面的题大概率同样失败，不再发，把原因说清楚
			out.ErrorCode, out.Message = it.ErrorCode, it.Message
			out.Fix = httpx.FixHint(httpx.Code(it.ErrorCode))
			break
		}
		out.Called++
		if it.Correct {
			out.Correct++
		}
	}
	httpx.OK(w, out)
	return nil
}

// runCheckCall 用这把 Key 进程内发一道题（非流式、温度 0）。每题用新的平台请求 ID，买家可在用量明细里逐条查到。
func (g *Gateway) runCheckCall(parent context.Context, model string, q buyerCheckQuestion) checkItem {
	meta := *httpx.MetaFrom(parent)
	meta.ClientIP = ""
	meta.RequestID = ids.NewRequestID()
	ctx, cancel := context.WithTimeout(httpx.WithMeta(parent, &meta), 60*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{
		"model":       model,
		"messages":    []map[string]string{{"role": "user", "content": q.Prompt}},
		"max_tokens":  buyerCheckMaxTokens,
		"temperature": 0,
		"stream":      false,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := &tryRecorder{h: http.Header{}}
	start := time.Now()
	g.inferenceHandler(enum.CallChat).ServeHTTP(rec, req)
	it := checkItem{Category: q.Category, Status: rec.status, DurationMs: time.Since(start).Milliseconds(), RequestID: meta.RequestID}
	if v := rec.h.Get("X-ST-Request-Id"); v != "" {
		it.RequestID = v
	}
	if rec.status == http.StatusOK {
		var ok struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		_ = json.Unmarshal(rec.buf.Bytes(), &ok)
		it.OK = true
		if len(ok.Choices) > 0 {
			it.Correct = q.correct(ok.Choices[0].Message.Content)
		}
		return it
	}
	var fail struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Help    string `json:"help"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.buf.Bytes(), &fail)
	it.ErrorCode, it.Message = fail.Error.Code, fail.Error.Message
	if it.ErrorCode == "" {
		it.ErrorCode, it.Message = string(httpx.CodeUpstreamError), "调用没有返回可识别的结果"
	}
	return it
}
