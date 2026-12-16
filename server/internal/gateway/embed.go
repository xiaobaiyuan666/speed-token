package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 向量与重排接口：
//
//	POST /v1/embeddings（OpenAI 格式：model、input 为字符串 / 字符串数组 / token 数组，可带 dimensions、encoding_format）
//	POST /v1/rerank（Jina / vLLM / Cohere 通用格式：model、query、documents，可带 top_n、return_documents）
//
// 链路与 chat 完全相同（鉴权、限速、余额预检、Key 范围与额度、候选集、选路、网关层重试、引擎 Key、计量），只在这几处不同：
//   - 模型类型必须对应（目录 kind：向量模型只接 /v1/embeddings、重排模型只接 /v1/rerank；对话模型不接这两个；反过来对话接口也不接向量 / 重排模型）
//   - 不支持流式（stream: true 返回 400）
//   - 平台计数只数输入（embeddings 的 input；rerank 的 query + 每个 document），输出计 0
//   - usage 只取输入：embeddings 读 usage.prompt_tokens（没有时读 total_tokens）；rerank 读 usage，或引擎转换后的 meta.tokens.input_tokens /
//     meta.billed_units.total_tokens。输出、缓存一律记 0，计费只用输入价（billing 再兜一次底）
//   - 响应体只保留各自协议的顶层字段，model 改写成统一模型名，usage.cost 删除（同 chat 的清理）

var (
	errKindChatOnly    = newErr(httpx.CodeInvalidRequest, "该模型是对话模型，请调用 /v1/chat/completions、/v1/messages 或 /v1/responses")
	errKindEmbedding   = newErr(httpx.CodeInvalidRequest, "该模型是向量模型，请调用 /v1/embeddings")
	errKindRerank      = newErr(httpx.CodeInvalidRequest, "该模型是重排模型，请调用 /v1/rerank")
	errEmbedStream     = newErr(httpx.CodeInvalidRequest, "向量、重排接口不支持流式（stream 必须为 false 或不传）")
	errEmbedInput      = newErr(httpx.CodeInvalidRequest, "缺少 input，或 input 不是字符串、字符串数组、token 数组")
	errRerankQuery     = newErr(httpx.CodeInvalidRequest, "缺少 query（字符串）")
	errRerankDocuments = newErr(httpx.CodeInvalidRequest, "缺少 documents，或 documents 为空")
)

// embedPath 是向量、重排调用类型转发到引擎的路径；其他调用类型返回空串。
func embedPath(ct int16) string {
	switch ct {
	case enum.CallEmbeddings:
		return "/v1/embeddings"
	case enum.CallRerank:
		return "/v1/rerank"
	}
	return ""
}

// checkKind 在解析出模型后校验「接口 ↔ 模型类型」与流式标记。
func (x *exchange) checkModelKind() *apiErr {
	kind := x.model.Kind
	if kind == 0 {
		kind = enum.ModelChat
	}
	want := enum.CallTypeOfKind(kind)
	if want != 0 && x.ct != want || want == 0 && enum.IsEmbedLike(x.ct) {
		switch kind {
		case enum.ModelEmbedding:
			return errKindEmbedding
		case enum.ModelRerank:
			return errKindRerank
		default:
			return errKindChatOnly
		}
	}
	return nil
}

func (x *exchange) checkKind() *apiErr {
	if e := x.checkModelKind(); e != nil {
		return e
	}
	if !enum.IsEmbedLike(x.ct) {
		return nil
	}
	if x.stream {
		return errEmbedStream
	}
	if x.ct == enum.CallEmbeddings {
		if !validEmbedInput(x.body["input"]) {
			return errEmbedInput
		}
		return nil
	}
	var q string
	if json.Unmarshal(x.body["query"], &q) != nil || strings.TrimSpace(q) == "" {
		return errRerankQuery
	}
	var docs []json.RawMessage
	if json.Unmarshal(x.body["documents"], &docs) != nil || len(docs) == 0 {
		return errRerankDocuments
	}
	return nil
}

// validEmbedInput：字符串、非空字符串数组、token 数组（整数）、token 数组的数组。
func validEmbedInput(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return false
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return true
	}
	var arr []json.RawMessage
	if json.Unmarshal(t, &arr) != nil || len(arr) == 0 {
		return false
	}
	for _, e := range arr {
		var es string
		var n float64
		var toks []float64
		if json.Unmarshal(e, &es) != nil && json.Unmarshal(e, &n) != nil && json.Unmarshal(e, &toks) != nil {
			return false
		}
	}
	return true
}

// countEmbedInput 是向量、重排请求的平台输入计数：文本按模型计数器数，token 数组按个数计；不加对话的消息开销。
func countEmbedInput(c *Counter, ct int16, body map[string]json.RawMessage) {
	if ct == enum.CallRerank {
		var q string
		_ = json.Unmarshal(body["query"], &q)
		c.Add(q)
		var docs []json.RawMessage
		_ = json.Unmarshal(body["documents"], &docs)
		for _, d := range docs {
			c.Break()
			var s string
			if json.Unmarshal(d, &s) == nil {
				c.Add(s)
				continue
			}
			// 结构化文档（{"text": …} 或其他字段）：数 text，没有 text 时数整个 JSON 文本
			var obj map[string]json.RawMessage
			if json.Unmarshal(d, &obj) == nil {
				if json.Unmarshal(obj["text"], &s) == nil {
					c.Add(s)
					continue
				}
			}
			c.Unsure()
			c.Add(string(d))
		}
		return
	}
	raw := bytes.TrimSpace(body["input"])
	var s string
	if json.Unmarshal(raw, &s) == nil {
		c.Add(s)
		return
	}
	var arr []json.RawMessage
	_ = json.Unmarshal(raw, &arr)
	allNums := len(arr) > 0
	for _, e := range arr {
		var n float64
		if json.Unmarshal(e, &n) != nil {
			allNums = false
			break
		}
	}
	if allNums {
		// 单条 token 数组：token 数就是个数
		c.AddOverhead(float64(len(arr)))
		return
	}
	for i, e := range arr {
		if i > 0 {
			c.Break()
		}
		if json.Unmarshal(e, &s) == nil {
			c.Add(s)
			continue
		}
		var toks []json.RawMessage
		if json.Unmarshal(e, &toks) == nil {
			c.AddOverhead(float64(len(toks)))
		}
	}
}

// 各协议响应体的顶层白名单（其余键删除，包括引擎与中转站的私有元数据）。
var (
	embedTopKeys  = map[string]bool{"object": true, "data": true, "model": true, "usage": true, "id": true}
	rerankTopKeys = map[string]bool{"id": true, "results": true, "meta": true, "model": true, "usage": true, "object": true}
)

// cleanEmbedBody 清理向量、重排响应：顶层白名单、model 改成统一模型名、删 usage.cost。不是 JSON 对象时原样返回。
func (c respCleaner) cleanEmbedBody(body []byte, ct int16) []byte {
	allow := embedTopKeys
	if ct == enum.CallRerank {
		allow = rerankTopKeys
	}
	nb, ch := editObject(body, func(top map[string]json.RawMessage) bool {
		changed := keepOnly(top, allow)
		if c.setModel(top) {
			changed = true
		}
		if u, ok := top["usage"]; ok {
			if nu, ch := dropKey(u, "cost"); ch {
				top["usage"], changed = nu, true
			}
		}
		return changed
	})
	if !ch {
		return body
	}
	return nb
}

// relayEmbed 处理向量、重排的非流式响应（relayBody 读完正文后转到这里）：读输入用量、输出计数记 0、清理后写给买家。
func (x *exchange) relayEmbed(resp *http.Response, lst *Listing, m *Meter, ttfb int64, b []byte) *attemptFail {
	if u, ok := engine.ReadEmbedUsage(b); ok {
		fillUsage(m, u)
	}
	zero := int64(0)
	m.OutCount = &zero
	m.TTFTMs = &ttfb
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	b = x.clean.cleanEmbedBody(b, x.ct)
	x.writeHeaders(ct, lst, http.StatusOK)
	if _, err := x.w.Write(b); err != nil {
		m.ClientDisconnect = true
	}
	m.StatusCode, m.ContentForwarded = http.StatusOK, len(b) > 0
	return nil
}
