package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func newTC(names ...string) *toolCheck {
	t := &toolCheck{open: map[int]*toolAcc{}}
	if len(names) > 0 {
		t.names = map[string]bool{}
		for _, n := range names {
			t.names[n] = true
		}
	}
	return t
}

func outWith(tc *toolCheck) *outCounter {
	o := newOutCounter(Coef{})
	o.tc = tc
	return o
}

func TestToolCheckNilSafe(t *testing.T) {
	var tc *toolCheck
	tc.part(0, "a", "{}")
	tc.whole("a", []byte("{}"))
	tc.stop("length")
	if n, bad, ok := tc.result(); n != 0 || bad != 0 || ok {
		t.Fatalf("nil 应为空操作：%d %d %v", n, bad, ok)
	}
	m := &Meter{}
	setToolCounts(m, nil)
	if m.HasTools {
		t.Fatal("请求没带工具时不应标 has_tools")
	}
}

func TestDeclaredToolNames(t *testing.T) {
	body := map[string]json.RawMessage{
		"tools":     json.RawMessage(`[{"type":"function","function":{"name":"get_weather"}},{"name":"bash","input_schema":{}},{"type":"web_search"}]`),
		"functions": json.RawMessage(`[{"name":"legacy"}]`),
	}
	got := declaredToolNames(body)
	for _, n := range []string{"get_weather", "bash", "legacy"} {
		if !got[n] {
			t.Errorf("缺 %s：%v", n, got)
		}
	}
	if declaredToolNames(map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"web_search"}]`)}) != nil {
		t.Error("取不到名字时应返回 nil（不校验名字）")
	}
}

func TestToolCheckChatStream(t *testing.T) {
	tc := newTC("get_weather", "read_file")
	o := outWith(tc)
	for _, chunk := range []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"read_file","arguments":"{\"path\": "}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"name":"rm_rf","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	} {
		countChatChunk(o, []byte(chunk))
	}
	n, bad, ok := tc.result()
	if !ok || n != 3 || bad != 2 {
		t.Fatalf("应为 3 个调用、2 个不合格（半截 JSON、未声明的工具名）：n=%d bad=%d ok=%v", n, bad, ok)
	}
}

func TestToolCheckTruncatedNotCounted(t *testing.T) {
	tc := newTC("get_weather")
	o := outWith(tc)
	countChatChunk(o, []byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`))
	countChatChunk(o, []byte(`{"choices":[{"delta":{},"finish_reason":"length"}]}`))
	m := &Meter{}
	setToolCounts(m, tc)
	if !m.HasTools || m.ToolCallsN != 0 || m.ToolCallsBad != 0 {
		t.Fatalf("被长度上限截断的响应不计入：%+v", m)
	}
}

func TestToolCheckChatNonStream(t *testing.T) {
	tc := newTC("get_weather")
	o := outWith(tc)
	countChatOutput(o, []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},{"function":{"name":"get_weather","arguments":"city=Paris"}}]},"finish_reason":"tool_calls"}]}`))
	if n, bad, ok := tc.result(); !ok || n != 2 || bad != 1 {
		t.Fatalf("n=%d bad=%d ok=%v", n, bad, ok)
	}
}

func TestToolCheckMessages(t *testing.T) {
	// 非流式
	tc := newTC("bash")
	o := outWith(tc)
	countMessagesOutput(o, []byte(`{"content":[{"type":"text","text":"ok"},{"type":"tool_use","name":"bash","input":{"cmd":"ls"}},{"type":"tool_use","name":"python","input":{}}],"stop_reason":"tool_use"}`))
	if n, bad, ok := tc.result(); !ok || n != 2 || bad != 1 {
		t.Fatalf("非流式：n=%d bad=%d ok=%v", n, bad, ok)
	}
	// 流式：文本块 index 0，工具块 index 1；没有参数的工具（空串）按合格算
	tc = newTC("bash", "now")
	o = outWith(tc)
	for _, ev := range []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"bash"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"now"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
	} {
		countMessagesEvent(o, []byte(ev))
	}
	if n, bad, ok := tc.result(); !ok || n != 2 || bad != 0 {
		t.Fatalf("流式：n=%d bad=%d ok=%v", n, bad, ok)
	}
	// max_tokens 截断不计入
	tc = newTC("bash")
	o = outWith(tc)
	countMessagesEvent(o, []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"bash"}}`))
	countMessagesEvent(o, []byte(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`))
	if _, _, ok := tc.result(); ok {
		t.Fatal("max_tokens 截断应不计入")
	}
}

func TestToolCheckResponses(t *testing.T) {
	tc := newTC("get_weather")
	o := outWith(tc)
	countResponsesOutput(o, []byte(`{"status":"completed","output":[{"type":"function_call","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch"}]}`))
	if n, bad, ok := tc.result(); !ok || n != 1 || bad != 0 {
		t.Fatalf("Responses 只校验 function_call，自由文本的 custom 工具不算：n=%d bad=%d ok=%v", n, bad, ok)
	}
	tc = newTC("get_weather")
	o = outWith(tc)
	countResponsesEvent(o, &rspEvent{Type: "response.output_item.done", Item: json.RawMessage(`{"type":"function_call","name":"get_weather","arguments":"{bad"}`)})
	if n, bad, ok := tc.result(); !ok || n != 1 || bad != 1 {
		t.Fatalf("流式 function_call：n=%d bad=%d ok=%v", n, bad, ok)
	}
}

func TestWeakTools(t *testing.T) {
	mk := func(id int64, n, bad int32) *Listing { return &Listing{ID: id, ToolN: n, ToolBad: bad} }
	c := []*Listing{mk(1, 1000, 5), mk(2, 1000, 60), mk(3, 10, 9)} // 99.5%、94%、样本不足
	w := weakTools(c, 50, 970_000)
	if len(w) != 1 || !w[2] {
		t.Fatalf("只应降位 2 号：%v", w)
	}
	if weakTools([]*Listing{mk(1, 1000, 100), mk(2, 1000, 60)}, 50, 970_000) != nil {
		t.Fatal("全部偏低时不改顺序")
	}
	if weakTools([]*Listing{mk(1, 0, 0), mk(2, 1000, 1)}, 50, 970_000) != nil {
		t.Fatal("没有偏低的返回 nil")
	}
	p := &plan{cands: c, demote: w, tried: map[int64]bool{}}
	for i := 0; i < 50; i++ {
		if l := p.pick(); l.ID == 2 {
			t.Fatal("还有正常挂牌没试时不应选到被降位的挂牌")
		}
	}
	p.tried[1], p.tried[3] = true, true
	if l := p.pick(); l == nil || l.ID != 2 {
		t.Fatal("其余都试过后才用被降位的挂牌")
	}
}

// 结构化输出校验
func TestJSONCheck(t *testing.T) {
	var none *jsonCheck
	none.text("x")
	none.stop("length")
	if none.result() != jsonOutNone {
		t.Fatal("nil 应不计入")
	}
	run := func(f func(j *jsonCheck)) int16 {
		j := &jsonCheck{}
		f(j)
		return j.result()
	}
	cases := []struct {
		name string
		f    func(j *jsonCheck)
		want int16
	}{
		{"分段到达的合法对象", func(j *jsonCheck) { j.text(`{"a":`); j.text(` 1}`); j.stop("stop") }, jsonOutOK},
		{"带围栏", func(j *jsonCheck) { j.text("```json\n{\"a\":1}\n```") }, jsonOutBad},
		{"夹带说明", func(j *jsonCheck) { j.text(`好的：{"a":1}`) }, jsonOutBad},
		{"数组不是对象", func(j *jsonCheck) { j.text(`[1,2]`) }, jsonOutBad},
		{"被截断不计入", func(j *jsonCheck) { j.text(`{"a":`); j.stop("length") }, jsonOutNone},
		{"拒答不计入", func(j *jsonCheck) { j.text(`{"a":1}`); j.drop() }, jsonOutNone},
		{"正文为空（只有工具调用）不计入", func(j *jsonCheck) { j.stop("tool_calls") }, jsonOutNone},
		{"只看第 0 个候选", func(j *jsonCheck) { j.choice(0); j.text(`{"a":1}`); j.choice(1); j.text(`oops`) }, jsonOutOK},
		{"超过上限不计入", func(j *jsonCheck) { j.text(`{"a":"` + strings.Repeat("x", jsonCheckMax) + `"}`) }, jsonOutNone},
	}
	for _, c := range cases {
		if got := run(c.f); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

func TestJSONCheckChatStream(t *testing.T) {
	o := newOutCounter(Coef{})
	o.jc = &jsonCheck{}
	countChatChunk(o, []byte(`{"choices":[{"index":0,"delta":{"content":"{\"ok\":"}}]}`))
	countChatChunk(o, []byte(`{"choices":[{"index":0,"delta":{"content":"true}"},"finish_reason":"stop"}]}`))
	if got := o.jc.result(); got != jsonOutOK {
		t.Fatalf("流式合法 JSON：got %d", got)
	}
	o2 := newOutCounter(Coef{})
	o2.jc = &jsonCheck{}
	countChatOutput(o2, []byte(`{"choices":[{"index":0,"message":{"content":"Sure! {\"ok\":true}"},"finish_reason":"stop"}]}`))
	if got := o2.jc.result(); got != jsonOutBad {
		t.Fatalf("非流式夹带文字：got %d", got)
	}
}
