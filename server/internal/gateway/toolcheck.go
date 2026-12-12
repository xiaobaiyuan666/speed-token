package gateway

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
)

// 工具调用正确率：请求带了工具时，校验响应里每个工具调用的格式——工具名在请求声明的工具里、参数是合法的 JSON 对象。
// 只衡量格式对不对（编程代理拿到错的工具名或坏 JSON 就没法执行），不判断「该不该调用工具」（判断不了）。
// 不计入的情况：响应因长度上限或内容过滤被截断（半截 JSON 不是上游的错）；统计时再排除失败、客户端断开的请求
// （market 聚合只取 status 200、无错误码、客户端没断开的行）。结果写在 request_meters 的 has_tools / tool_calls_n / tool_calls_bad。
// Responses 接口只看 function_call（参数是 JSON）；custom 工具（自由文本输入，如 apply_patch）不校验。
type toolCheck struct {
	names     map[string]bool // 请求声明的工具名；nil = 取不到声明，不校验名字
	open      map[int]*toolAcc
	n, bad    int
	truncated bool
}

type toolAcc struct {
	name string
	args bytes.Buffer
}

// newToolCheck：请求没带工具时返回 nil（下面的方法对 nil 都是空操作）。
func (x *exchange) newToolCheck() *toolCheck {
	if !x.caps.tools {
		return nil
	}
	return &toolCheck{names: declaredToolNames(x.body), open: map[int]*toolAcc{}}
}

// declaredToolNames 取请求里声明的工具名：chat 的 tools[].function.name、旧版 functions[].name、
// messages 与 Responses 的 tools[].name。一个都取不到返回 nil。
func declaredToolNames(body map[string]json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for _, k := range []string{"tools", "functions"} {
		var defs []struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(body[k], &defs) != nil {
			continue
		}
		for _, d := range defs {
			if d.Name != "" {
				out[d.Name] = true
			}
			if d.Function.Name != "" {
				out[d.Function.Name] = true
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// part 累加流式里的一段：idx 是工具调用的序号，名字只在第一段出现，参数分段到达。
func (t *toolCheck) part(idx int, name, args string) {
	if t == nil || name == "" && args == "" {
		return
	}
	a := t.open[idx]
	if a == nil {
		a = &toolAcc{}
		t.open[idx] = a
	}
	if name != "" && a.name == "" {
		a.name = name
	}
	a.args.WriteString(args)
}

// whole 记一个完整的工具调用（非流式响应、Responses 的 output_item.done）。
func (t *toolCheck) whole(name string, args []byte) {
	if t == nil {
		return
	}
	t.n++
	if !t.valid(name, args) {
		t.bad++
	}
}

// stop 记结束原因：被长度上限或内容过滤截断的响应不计入。
func (t *toolCheck) stop(reason string) {
	if t == nil {
		return
	}
	switch reason {
	case "length", "max_tokens", "content_filter", "incomplete", "model_context_window_exceeded":
		t.truncated = true
	}
}

func (t *toolCheck) valid(name string, args []byte) bool {
	if name == "" || t.names != nil && !t.names[name] {
		return false
	}
	args = bytes.TrimSpace(args)
	if len(args) == 0 {
		return true // 没有参数的工具，有的上游给空串；按合格算
	}
	return args[0] == '{' && json.Valid(args)
}

// result 结算：工具调用数、其中不合格数；ok = false 表示这次响应不计入（被截断）。
func (t *toolCheck) result() (n, bad int, ok bool) {
	if t == nil || t.truncated {
		return 0, 0, false
	}
	idx := make([]int, 0, len(t.open))
	for i := range t.open {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		a := t.open[i]
		t.whole(a.name, a.args.Bytes())
	}
	t.open = map[int]*toolAcc{}
	return t.n, t.bad, true
}

// setToolCounts 把结算结果写进用量记录。
func setToolCounts(m *Meter, t *toolCheck) {
	if t == nil {
		return
	}
	m.HasTools = true
	n, bad, ok := t.result()
	if !ok {
		m.ToolCallsN, m.ToolCallsBad = 0, 0
		return
	}
	m.ToolCallsN, m.ToolCallsBad = int16(min(n, math.MaxInt16)), int16(min(bad, math.MaxInt16))
}

// ---- 结构化输出校验 ----

// jsonCheck：请求要求 JSON 输出时，累计响应正文，结束后看是不是合法的 JSON 对象。
// 不计入的情况：被长度上限或内容过滤截断、模型拒答、正文为空（只返回了工具调用）、正文超过 jsonCheckMax（不为校验占太多内存）。
// 多个候选（n > 1）只看第 0 个。带 ```json 围栏、前后夹带说明文字都算不合格——买家拿到的就不是能直接解析的 JSON。
type jsonCheck struct {
	buf       bytes.Buffer
	skip      bool // 不计入
	otherPick bool // 当前累加的是第 0 个以外的候选，丢弃
}

// 校验时最多累计的正文字节数
const jsonCheckMax = 256 << 10

// JSON 输出校验结果（request_meters.json_out）
const (
	jsonOutNone int16 = 0
	jsonOutOK   int16 = 1
	jsonOutBad  int16 = 2
)

// newJSONCheck：请求没要求 JSON 输出时返回 nil（下面的方法对 nil 都是空操作）。
func (x *exchange) newJSONCheck() *jsonCheck {
	if !x.caps.json {
		return nil
	}
	return &jsonCheck{}
}

// choice 切换当前候选序号（chat 的 choices[].index）。
func (j *jsonCheck) choice(idx int) {
	if j != nil {
		j.otherPick = idx != 0
	}
}

func (j *jsonCheck) text(s string) {
	if j == nil || j.skip || j.otherPick || s == "" {
		return
	}
	if j.buf.Len()+len(s) > jsonCheckMax {
		j.skip = true
		j.buf.Reset()
		return
	}
	j.buf.WriteString(s)
}

// drop 标记这次响应不计入（拒答等）。
func (j *jsonCheck) drop() {
	if j != nil {
		j.skip = true
	}
}

func (j *jsonCheck) stop(reason string) {
	if j == nil {
		return
	}
	switch reason {
	case "length", "max_tokens", "content_filter", "incomplete", "model_context_window_exceeded", "refusal":
		j.skip = true
	}
}

func (j *jsonCheck) result() int16 {
	if j == nil || j.skip {
		return jsonOutNone
	}
	b := bytes.TrimSpace(j.buf.Bytes())
	if len(b) == 0 {
		return jsonOutNone
	}
	if b[0] == '{' && json.Valid(b) {
		return jsonOutOK
	}
	return jsonOutBad
}

// stopReason 把结束原因同时交给工具调用校验与结构化输出校验。
func (o *outCounter) stopReason(reason string) {
	o.tc.stop(reason)
	o.jc.stop(reason)
}
