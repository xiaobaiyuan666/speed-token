package verification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// ---- 实测上游是否原生支持 OpenAI Responses API ----
//
// 起因：Codex 等客户端走 /v1/responses，请求里常带网关转不成 chat/completions 的内容（Codex 的自定义工具 tools[].type = custom 等），
// 只能直通原生支持 Responses 的上游。仅依赖资产声明（assets.responses_native）或官方直连 OpenAI 来判断，
// 这会漏掉通过上游平台导入的原生渠道，触发 503 no_native_listing。
//
// 做法：功能声明组（V8，全量范围）里对 OpenAI 协议的对话挂牌多发一次最小的 /v1/responses（经引擎，与网关直通同一条路），
// 返回 2xx 且 object = "response" 记「支持」，上游明确拒绝（4xx，或 2xx 但不是 Responses 外形）记「不支持」，
// 没测成（预算、超时、平台侧通道、上游 5xx）不改原值。结论写 listings.cap_responses（2 / 3），只记录、不判失败（卖家没有声明这一项）。

// probeResponses 返回 (结论, 原因)；结论 nil = 没测出或不适用。
func (r *run) probeResponses(ctx context.Context) (*bool, string) {
	if r.l.Protocol != enum.ProtocolOpenAI || r.l.ModelKind != enum.ModelChat {
		return nil, ""
	}
	msgs := []Message{{Role: "user", Content: "Reply with the single word: ok"}}
	res, sent := r.call(ctx, CheckFeatures, "responses", ProbeRequest{Messages: msgs, MaxTokens: 16, Responses: true})
	return judgeResponses(res, sent)
}

func judgeResponses(res ProbeResult, sent bool) (*bool, string) {
	if !sent {
		return nil, res.Reason
	}
	yes, no := true, false
	switch {
	case res.OK && res.Object == "response":
		return &yes, ""
	case res.Status/100 == 2:
		return &no, ReasonFeature // 2xx 但不是 Responses 外形：上游把它当成别的接口
	case res.Status == 400 || res.Status == 404 || res.Status == 405 || res.Status == 422 || res.Status == 501:
		return &no, ReasonFeature // 上游不认 /responses
	}
	return nil, res.Reason // 超时、5xx、限流、平台侧：没测成
}

// responsesBody 是 Responses 探针的请求体：取最后一条消息作为 input，输出上限至少 16（部分上游拒绝更小的值）。
func responsesBody(req ProbeRequest) map[string]any {
	text := ""
	if n := len(req.Messages); n > 0 {
		if s, ok := req.Messages[n-1].Content.(string); ok {
			text = s
		}
	}
	return map[string]any{"model": req.Model, "input": text, "max_output_tokens": max(req.MaxTokens, 16), "store": false}
}

func (p *EngineProber) callResponses(ctx context.Context, req ProbeRequest, res ProbeResult) ProbeResult {
	return p.postJSON(ctx, req, res, "/v1/responses", responsesBody(req), parseResponsesBody)
}

// parseResponsesBody 解 Responses 非流式响应：object、status、output 里的文本；usage（input_tokens 含缓存）换成 chat 外形再规范化。
func parseResponsesBody(raw []byte, res *ProbeResult) {
	var b struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Model  string `json:"model"`
		Status string `json:"status"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
			InputDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &b) != nil {
		res.Reason = ReasonBadResponse
		return
	}
	res.RespID, res.Object, res.ModelField, res.FinishReason = b.ID, b.Object, b.Model, b.Status
	var sb strings.Builder
	for _, o := range b.Output {
		for _, c := range o.Content {
			if c.Type == "output_text" {
				sb.WriteString(c.Text)
			}
		}
	}
	res.Text = sb.String()
	if u := b.Usage; u != nil {
		var cached int64
		if u.InputDetails != nil {
			cached = u.InputDetails.CachedTokens
		}
		chat, _ := json.Marshal(map[string]any{"usage": map[string]any{
			"prompt_tokens": u.InputTokens, "completion_tokens": u.OutputTokens,
			"prompt_tokens_details": map[string]any{"cached_tokens": cached},
		}})
		res.Usage, res.HasUsage = engine.ReadBodyUsage(chat)
	}
	res.OK = true
}

// ResponsesBackfill 是 verification.responses_backfill：在售、引擎已同步的 OpenAI 协议对话挂牌里还没测过的（cap_responses = 0），
// 经正式 deployment（model = 挂牌 ID）各发一次最小 /v1/responses，结论写回 cap_responses。新上架与复验由 V8 测，这里只补上线前的存量，
// 以及 V8 当时没测出结论的。记一条 purpose = 例行抽检的探针调用（计入 probe_daily_budget），没测出结论的下一轮再测。返回探测数。
func (s *Service) ResponsesBackfill(ctx context.Context) (int, error) {
	s.init()
	if s.Prober == nil {
		return 0, errors.New("verification: 当前进程没有探针通道")
	}
	p := s.params(ctx)
	rows, err := s.DB.Query(ctx, `
		SELECT l.id FROM listings l JOIN models_catalog m ON m.model_code = l.model_code
		 WHERE l.status = $1 AND l.engine_state = $2 AND l.protocol = $3 AND m.kind = $4 AND l.cap_responses = 0
		   AND NOT EXISTS (SELECT 1 FROM verification_reports a WHERE a.listing_id = l.id AND a.state = $5)
		   AND NOT EXISTS (SELECT 1 FROM verification_probe_calls c WHERE c.listing_id = l.id AND c.check_code = $6
		                    AND c.purpose = $7 AND c.created_at > now() - interval '6 hours')
		 ORDER BY l.id LIMIT 20`, enum.ListingListed, enum.EngineActive, enum.ProtocolOpenAI, enum.ModelChat, StateRunning,
		checkResponsesBackfill, PurposeSampling)
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		over, err := s.budgetExceeded(ctx, id, p)
		if err != nil {
			return n, err
		}
		if over {
			continue
		}
		if err := s.responsesOne(ctx, id); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// checkResponsesBackfill 是补测探针调用的 check_code（与 V8 的 features 区分，6 小时内不重复补测同一挂牌）。
const checkResponsesBackfill = "responses"

func (s *Service) responsesOne(ctx context.Context, listingID int64) error {
	l, err := loadListing(ctx, s.DB, listingID)
	if err != nil {
		return err
	}
	res := s.Prober.Call(ctx, ProbeRequest{Check: checkResponsesBackfill, Model: l.PublicID(), Protocol: l.Protocol, Kind: l.ModelKind,
		Messages: []Message{{Role: "user", Content: "Reply with the single word: ok"}}, MaxTokens: 16, Responses: true, Timeout: 60 * time.Second})
	if res.Reason == ReasonChannel {
		return nil // 平台侧（引擎未同步、内部 Key 不可用）：不记、下一轮再测
	}
	var cost money.Micros
	if res.HasUsage {
		cost, _ = money.Cost(res.Usage.Tokens(), l.Prices)
	}
	if err := insertProbeCall(ctx, s.DB, probeCall{ListingID: l.ID, SellerID: l.SellerID, Purpose: PurposeSampling, Check: checkResponsesBackfill,
		ViaEngine: true, Res: res, PriceID: l.PriceID, Cost: cost, Settle: true}); err != nil {
		return err
	}
	v, _ := judgeResponses(res, true)
	if v == nil {
		return nil
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := writeCapResponses(ctx, tx, l.ID, v); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
