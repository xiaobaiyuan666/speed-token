package gateway

import (
	"encoding/json"
	"testing"
)

func toolsBody(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const toolReq = `{"messages":[{"role":"user","content":"上海今天天气怎么样？"}],
 "tools":[{"type":"function","function":{"name":"get_weather","description":"查询城市天气","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`

// 工具定义的隐藏开销没有校准时，带工具的请求不参与交叉校验（真实上游联调：DeepSeek 实际 272 token，平台只数出 129）。
func TestToolsUncalibratedSkipsMeter(t *testing.T) {
	c := NewCounter(Coef{})
	countChatInput(c, toolsBody(t, toolReq))
	if !c.Skipped() {
		t.Fatal("未校准工具开销时应标记 count_skipped")
	}
	plain := NewCounter(Coef{})
	countChatInput(plain, toolsBody(t, `{"messages":[{"role":"user","content":"你好"}]}`))
	if plain.Skipped() {
		t.Fatal("不带工具的请求照常计数")
	}
}

func TestToolsCalibratedAddsOverhead(t *testing.T) {
	without := NewCounter(Coef{PerTool: 1})
	countChatInput(without, toolsBody(t, toolReq))
	with := NewCounter(Coef{ToolBase: 100, PerTool: 40})
	countChatInput(with, toolsBody(t, toolReq))
	if with.Skipped() {
		t.Fatal("已校准时不应跳过")
	}
	if got := with.Tokens() - without.Tokens(); got < 135 || got > 145 {
		t.Fatalf("工具开销应约为 100+40-1=139，实际差 %d", got)
	}
}
