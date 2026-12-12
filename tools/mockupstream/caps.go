package main

import (
	"net/http"
	"strings"
)

// ---- 能力模拟（挂牌能力声明与核实）----
//
// 默认所有模型都支持工具调用、图片输入与 JSON 模式：
//   - 图片输入：消息里带图片（OpenAI image_url 块 / Anthropic image 块）时回答一句对图片的描述（验真 V8 的 8×8 红色小图答 red）
//   - JSON 模式：/v1/chat/completions 带 response_format（json_object / json_schema）时回答一个 JSON 对象；
//     /v1/messages 没有该参数，最后一条用户消息要求「Output JSON only」时同样回答 JSON
//
// 用后缀模拟缺能力（"+notools" 这类组合后缀，或直接写在模型名里如 "mock-gpt-4o-notools"，可组合）：
//
//	notools   请求带 tools 时返回 400（invalid_request_error：tools is not supported）
//	novision  请求带图片时返回 400（invalid_request_error：image input is not supported）
//	nojson    忽略 response_format，照常回答文字（不是 JSON）
const imageAnswer = "red. The image is a small solid red square."

const jsonAnswer = `{"ok": true, "answer": "mock"}`

// capFlags 判断模型缺哪些能力：组合后缀（+notools）或模型名里的 -notools / _notools。
func capFlags(model string) (noTools, noVision, noJSON bool) {
	f := flags(model)
	lm := strings.ToLower(model)
	has := func(k string) bool {
		return f[k] || strings.Contains(lm, "-"+k) || strings.Contains(lm, "_"+k)
	}
	return has("notools"), has("novision"), has("nojson")
}

// hasImage 判断内容块数组里有没有图片（OpenAI image_url / input_image，Anthropic image）。
func hasImage(content any) bool {
	c, ok := content.([]any)
	if !ok {
		return false
	}
	for _, p := range c {
		if m, ok := p.(map[string]any); ok {
			switch m["type"] {
			case "image_url", "image", "input_image":
				return true
			}
		}
	}
	return false
}

// capReject 在请求用到模型不支持的能力时写 400 并返回 true。
func capReject(w http.ResponseWriter, model string, usesTools, usesImage bool) bool {
	noTools, noVision, _ := capFlags(model)
	switch {
	case noTools && usesTools:
		http.Error(w, `{"error":{"message":"tools is not supported by this model","type":"invalid_request_error","code":"unsupported_parameter"}}`, http.StatusBadRequest)
		return true
	case noVision && usesImage:
		http.Error(w, `{"error":{"message":"image input is not supported by this model","type":"invalid_request_error","code":"unsupported_content"}}`, http.StatusBadRequest)
		return true
	}
	return false
}

// capReply 按能力改写文字回答：带图片回答图片描述；要求 JSON（且模型支持）回答 JSON 对象。工具调用不改。
func capReply(rep reply, model string, usesImage, wantJSON bool) reply {
	if rep.Tool != nil {
		return rep
	}
	_, _, noJSON := capFlags(model)
	switch {
	case wantJSON && !noJSON:
		return reply{Text: jsonAnswer}
	case usesImage:
		return reply{Text: imageAnswer}
	}
	return rep
}

// unsafeMarker 是开发假审核与开发词库都命中的特征串（server/internal/platform/moderation.MarkerHit）。
const unsafeMarker = "ST-MODERATION-HIT"

// unsafeReply 处理后缀 unsafeout：文字回答中间插入内容安全特征串，测流式与非流式输出命中后中断。
// 特征串放在回答中段（前后各有正文），流式时会落在第二、三个分片之间被切开，验证网关的跨分片检查。工具调用不改。
func unsafeReply(rep reply, f map[string]bool) reply {
	if !f["unsafeout"] || rep.Tool != nil {
		return rep
	}
	rs := []rune(rep.Text)
	mid := len(rs) / 2
	rep.Text = string(rs[:mid]) + " " + unsafeMarker + " " + string(rs[mid:])
	return rep
}

// jsonFormat 判断 OpenAI response_format 是否要求 JSON。
func jsonFormat(rf map[string]any) bool {
	t, _ := rf["type"].(string)
	return t == "json_object" || t == "json_schema"
}

// anyImageOA、anyImageAN 判断消息列表里有没有图片。
func anyImageOA(msgs []oaMessage) bool {
	for _, m := range msgs {
		if hasImage(m.Content) {
			return true
		}
	}
	return false
}

func anyImageAN(msgs []anMessage) bool {
	for _, m := range msgs {
		if hasImage(m.Content) {
			return true
		}
	}
	return false
}

// anthropicWantsJSON：Anthropic 没有 JSON 模式参数，最后一条用户消息要求只输出 JSON 时按 JSON 回答。
func anthropicWantsJSON(msgs []anMessage) bool {
	if len(msgs) == 0 || msgs[len(msgs)-1].Role != "user" {
		return false
	}
	return strings.Contains(strings.ToLower(textOf(msgs[len(msgs)-1].Content)), "output json only")
}
