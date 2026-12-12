package gateway

import (
	"testing"

	"speedtoken/server/internal/catalog"
)

// 目录名一律小写：买家照厂商官方写法（带大写）请求也能匹配到模型名或别名。
func TestResolveModelCaseInsensitive(t *testing.T) {
	sn := &snapshot{models: map[string]*Model{"minimax-m2": {Code: "minimax-m2"}, "claude-opus-4-8": {Code: "claude-opus-4-8"}},
		alias: map[string]string{"claude-opus-4.8": "claude-opus-4-8"}}
	for name, want := range map[string]string{"minimax-m2": "minimax-m2", "MiniMax-M2": "minimax-m2", "Claude-Opus-4.8": "claude-opus-4-8", "claude-opus-4.8": "claude-opus-4-8"} {
		m, ok := sn.resolveModel(name)
		if !ok || m.Code != want {
			t.Errorf("%s → %v %v，要 %s", name, m, ok, want)
		}
	}
	if _, ok := sn.resolveModel("gpt-6"); ok {
		t.Error("目录里没有的不应匹配")
	}
}

// 写法不同（点号、厂商前缀、括号标注、日期）但去掉差异后唯一对上的也能匹配；对上多个模型的不匹配。
func TestResolveModelByKey(t *testing.T) {
	sn := &snapshot{models: map[string]*Model{"claude-opus-4-8": {Code: "claude-opus-4-8"}, "gpt-5.4": {Code: "gpt-5.4"},
		"x-1-2": {Code: "x-1-2"}, "x-1.2": {Code: "x-1.2"}}, alias: map[string]string{}, keyIdx: map[string]string{}}
	for code := range sn.models {
		k := catalog.NameKey(code)
		if prev, ok := sn.keyIdx[k]; ok && prev != code {
			sn.keyIdx[k] = ""
		} else {
			sn.keyIdx[k] = code
		}
	}
	for name, want := range map[string]string{"claude-opus-4.8": "claude-opus-4-8", "anthropic/claude-opus-4-8": "claude-opus-4-8",
		"claude-opus-4-8-20260101": "claude-opus-4-8", "gpt-5-4": "gpt-5.4", "openai/gpt-5.4": "gpt-5.4"} {
		if m, ok := sn.resolveModel(name); !ok || m.Code != want {
			t.Errorf("%s → %v %v, want %s", name, m, ok, want)
		}
	}
	if _, ok := sn.resolveModel("x-1-2-latest"); ok {
		t.Error("ambiguous key must not match")
	}
	if m, ok := sn.resolveModel("x-1.2"); !ok || m.Code != "x-1.2" {
		t.Error("exact still wins")
	}
}
