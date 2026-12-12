package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

// 响应体清理：
//
//  1. model 一律改写成买家请求解析出的统一模型名（不带短码）。指定挂牌、受限选路时引擎回的是挂牌 ID（lst_…），
//     组内选路时引擎回的是组名；改写后两种情况买家看到的都一样，不暴露内部 ID。
//  2. 删掉上游与引擎加的非标准字段。原则：信封层（顶层、choices[] 这一层）按协议白名单保留；
//     内容层（message / delta / content block，以及 message / delta 里 tool_calls[] 的每个元素）只删已知的私有元数据（provider_specific_fields 及 litellm_、_ 开头的键），
//     reasoning_content、thinking_blocks 这类承载模型输出的扩展字段保留（买家要用，删了等于丢内容）；
//     usage 只删 cost（引擎成本），其余计数保留（买家对账要用）。
//
// 解析失败的对象原样转发（只可能是上游回了坏 JSON，改写不了也不该吞掉）。

// OpenAI chat completion / chunk 的顶层标准字段。
var chatTopKeys = map[string]bool{
	"id": true, "object": true, "created": true, "model": true, "choices": true, "usage": true,
	"system_fingerprint": true, "service_tier": true, "obfuscation": true,
}

// choices[] 的标准字段（非流式 message、流式 delta）。
var chatChoiceKeys = map[string]bool{"index": true, "message": true, "delta": true, "finish_reason": true, "logprobs": true}

// Anthropic message 对象的顶层标准字段（非流式响应体、流式 message_start.message）。
var messageTopKeys = map[string]bool{
	"id": true, "type": true, "role": true, "model": true, "content": true, "stop_reason": true, "stop_sequence": true,
	"stop_details": true, "usage": true, "container": true, "context_management": true,
}

// privateKey 是内容层要删的私有元数据键。
func privateKey(k string) bool {
	return k == "provider_specific_fields" || strings.HasPrefix(k, "litellm") || strings.HasPrefix(k, "_")
}

// respCleaner 按一次请求的统一模型名清理响应对象。
type respCleaner struct {
	model json.RawMessage // 统一模型名（JSON 字符串）
}

func newRespCleaner(model string) respCleaner {
	b, _ := json.Marshal(model)
	return respCleaner{model: b}
}

// setModel 把对象里已有的 model 改成统一模型名；没有 model 键的不加。
func (c respCleaner) setModel(obj map[string]json.RawMessage) bool {
	v, ok := obj["model"]
	if !ok || bytes.Equal(bytes.TrimSpace(v), c.model) {
		return false
	}
	obj["model"] = c.model
	return true
}

// keepOnly 删掉 obj 里不在白名单里的键。
func keepOnly(obj map[string]json.RawMessage, allow map[string]bool) bool {
	changed := false
	for k := range obj {
		if !allow[k] {
			delete(obj, k)
			changed = true
		}
	}
	return changed
}

// dropPrivate 删掉 obj 里的私有元数据键。
func dropPrivate(obj map[string]json.RawMessage) bool {
	changed := false
	for k := range obj {
		if privateKey(k) {
			delete(obj, k)
			changed = true
		}
	}
	return changed
}

// dropPrivateMsg 清理 chat 的 message / delta：删私有键，tool_calls[] 每个元素里的私有键也删（中转站会在工具调用元素里
// 也挂 provider_specific_fields）；function.name / arguments 等标准内容原样保留。
func dropPrivateMsg(obj map[string]json.RawMessage) bool {
	changed := dropPrivate(obj)
	if raw, ok := obj["tool_calls"]; ok {
		if nv, ch := editArray(raw, dropPrivate); ch {
			obj["tool_calls"], changed = nv, true
		}
	}
	return changed
}

// editObject 解析 raw 为对象，交给 f 修改；f 报告有改动时重新编码。raw 不是对象时原样返回。
func editObject(raw json.RawMessage, f func(map[string]json.RawMessage) bool) (json.RawMessage, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return raw, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(t, &obj) != nil {
		return raw, false
	}
	if !f(obj) {
		return raw, false
	}
	return encodeJSON(obj), true
}

// editArray 对数组里的每个对象元素调 f。raw 不是数组时原样返回。
func editArray(raw json.RawMessage, f func(map[string]json.RawMessage) bool) (json.RawMessage, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '[' {
		return raw, false
	}
	var arr []json.RawMessage
	if json.Unmarshal(t, &arr) != nil {
		return raw, false
	}
	changed := false
	for i, el := range arr {
		if nv, ch := editObject(el, f); ch {
			arr[i], changed = nv, true
		}
	}
	if !changed {
		return raw, false
	}
	return encodeJSON(arr), true
}

// encodeJSON 编码时不转义 <>&（原样保留模型输出的字节含义；encoding/json 默认会把它们改写成 < 等）。
func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		b, _ := json.Marshal(v)
		return b
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// chat 清理一个 chat completion（或 chunk）顶层对象：model 改写、顶层与 choices[] 白名单、message / delta 删私有键。
// usage 不在这里处理（流式要按买家是否要了 include_usage 决定，见 cleanChatChunk）。
func (c respCleaner) chat(top map[string]json.RawMessage) bool {
	changed := keepOnly(top, chatTopKeys)
	if c.setModel(top) {
		changed = true
	}
	if raw, ok := top["choices"]; ok {
		if nv, ch := editArray(raw, func(choice map[string]json.RawMessage) bool {
			ch := keepOnly(choice, chatChoiceKeys)
			for _, k := range []string{"message", "delta"} {
				if raw, ok := choice[k]; ok {
					if nv, ch2 := editObject(raw, dropPrivateMsg); ch2 {
						choice[k], ch = nv, true
					}
				}
			}
			return ch
		}); ch {
			top["choices"], changed = nv, true
		}
	}
	return changed
}

// message 清理一个 Anthropic message 对象：model 改写、顶层白名单、content 块删私有键。
func (c respCleaner) message(top map[string]json.RawMessage) bool {
	changed := keepOnly(top, messageTopKeys)
	if c.setModel(top) {
		changed = true
	}
	if raw, ok := top["content"]; ok {
		if nv, ch := editArray(raw, dropPrivate); ch {
			top["content"], changed = nv, true
		}
	}
	return changed
}

// messagesEvent 清理一个 Anthropic 流式事件：message_start 的 message 按 message 对象清理，
// content_block / delta 删私有键，事件顶层删私有键（各事件类型的标准键不同，顶层不做白名单）。
func (c respCleaner) messagesEvent(top map[string]json.RawMessage) bool {
	changed := dropPrivate(top)
	if raw, ok := top["message"]; ok {
		if nv, ch := editObject(raw, c.message); ch {
			top["message"], changed = nv, true
		}
	}
	for _, k := range []string{"content_block", "delta"} {
		if raw, ok := top[k]; ok {
			if nv, ch := editObject(raw, dropPrivate); ch {
				top[k], changed = nv, true
			}
		}
	}
	return changed
}

// cleanBody 清理非流式响应体（chat 或 messages），同时删 usage.cost。不是 JSON 对象时原样返回。
func (c respCleaner) cleanBody(body []byte, messages bool) []byte {
	nb, ch := editObject(body, func(top map[string]json.RawMessage) bool {
		var changed bool
		if messages {
			changed = c.message(top)
		} else {
			changed = c.chat(top)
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

// cleanMessagesEvent 清理一个 Anthropic 流式事件的 data。返回新 data 与是否改写过。
func (c respCleaner) cleanMessagesEvent(d []byte) ([]byte, bool) {
	nb, ch := editObject(d, c.messagesEvent)
	return nb, ch
}

// cleanChatChunk 处理一个 chat 流式分片：
//   - 先按 chat 清理（model 改写、非标准字段）。
//   - 买家没要 include_usage：去掉 usage；去掉之后分片里没有任何内容（choices 为空或 delta 全空且没有 finish_reason）就整片吞掉。
//   - 买家要了：保留 usage，但去掉引擎附加的 usage.cost（引擎成本，不对买家展示，与 x-litellm-response-cost 同理）。
//
// 返回新的 data、是否转发、是否改写过。
func (c respCleaner) cleanChatChunk(d []byte, wantUsage bool) ([]byte, bool, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(d, &top) != nil {
		return d, true, false
	}
	changed := c.chat(top)
	if u := bytes.TrimSpace(top["usage"]); len(u) > 0 && string(u) != "null" {
		if wantUsage {
			if nu, ch := dropKey(u, "cost"); ch {
				top["usage"], changed = nu, true
			}
		} else {
			delete(top, "usage")
			changed = true
			if emptyChunk(top) {
				return nil, false, true
			}
		}
	}
	if !changed {
		return d, true, false
	}
	return encodeJSON(top), true, true
}

// emptyChunk：choices 为空，或每个 choice 的 delta 都为空且没有 finish_reason。
func emptyChunk(top map[string]json.RawMessage) bool {
	var choices []struct {
		Delta        map[string]json.RawMessage `json:"delta"`
		FinishReason json.RawMessage            `json:"finish_reason"`
	}
	_ = json.Unmarshal(top["choices"], &choices)
	for _, c := range choices {
		fr := strings.TrimSpace(string(c.FinishReason))
		if len(c.Delta) > 0 || (fr != "" && fr != "null") {
			return false
		}
	}
	return true
}
