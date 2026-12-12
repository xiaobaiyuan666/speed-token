package catalog

import (
	"strings"
	"testing"
)

func testMatcher(models map[string][]string) *Matcher {
	m := &Matcher{exact: map[string]string{}, byKey: map[string][]string{}}
	codes := make([]string, 0, len(models))
	for c := range models {
		codes = append(codes, c)
	}
	for _, c := range codes {
		mm := matchModel{code: c, name: c}
		seen := map[string]bool{}
		for _, n := range append([]string{c}, models[c]...) {
			m.exact[strings.ToLower(n)] = c
			k := NameKey(n)
			if !seen[k] {
				seen[k] = true
				mm.keys = append(mm.keys, k)
				m.byKey[k] = appendUniq(m.byKey[k], c)
			}
		}
		m.models = append(m.models, mm)
	}
	return m
}

func TestNameKey(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-4.8":                           "claude-opus-4-8",
		"Claude-Opus-4-8":                           "claude-opus-4-8",
		"anthropic/claude-opus-4-8":                 "claude-opus-4-8",
		"anthropic.claude-sonnet-4-5-20250929-v1:0": "claude-sonnet-4-5",
		"【企业96缓存】claude-sonnet-4-5":                 "claude-sonnet-4-5",
		"[Kiro] claude-sonnet-4.5":                  "claude-sonnet-4-5",
		"claude-haiku-4.5-20251001":                 "claude-haiku-4-5",
		"gpt-5.4":                                   "gpt-5-4",
		"openai/gpt-5.4-2026-03-05":                 "gpt-5-4",
		"qwen_plus_latest":                          "qwen-plus",
		"MiniMax-M2.5":                              "minimax-m2-5",
	} {
		if got := NameKey(in); got != want {
			t.Errorf("NameKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatchAndSuggest(t *testing.T) {
	m := testMatcher(map[string][]string{
		"claude-opus-4-8":   {"claude-opus-4.8"},
		"claude-sonnet-4-5": {"claude-sonnet-4-5-20250929"},
		"claude-sonnet-4-6": nil,
		"claude-opus-4-5":   nil,
		"gpt-5.4":           nil,
		"gpt-5.4-mini":      nil,
		"minimax-m2.5":      nil,
	})
	for in, want := range map[string][2]string{
		"claude-opus-4.8":             {"claude-opus-4-8", "exact"},
		"CLAUDE-OPUS-4-8":             {"claude-opus-4-8", "exact"},
		"【满血】claude-opus-4-8":         {"claude-opus-4-8", "normalized"},
		"anthropic/claude-sonnet-4.5": {"claude-sonnet-4-5", "normalized"},
		"claude-sonnet-4-5-20251231":  {"claude-sonnet-4-5", "normalized"},
		"gpt-5-4":                     {"gpt-5.4", "normalized"},
		"MiniMax-M2.5":                {"minimax-m2.5", "exact"},
		"claude-sonnet-4-5-thinking":  {"", ""},
		"gpt-6":                       {"", ""},
	} {
		c, how := m.Match(in)
		if c != want[0] || how != want[1] {
			t.Errorf("Match(%q) = %q %q, want %v", in, c, how, want)
		}
	}
	s := m.Suggest("claude-sonnet-4-5-thinking", 3)
	if len(s) == 0 || s[0].ModelCode != "claude-sonnet-4-5" {
		t.Fatalf("suggest thinking: %+v", s)
	}
	for _, x := range s {
		if !strings.HasPrefix(x.ModelCode, "claude-sonnet") {
			t.Errorf("suggest should stay within the series: %+v", s)
		}
	}
	if s := m.Suggest("gpt-5.4-nano", 3); len(s) == 0 || s[0].ModelCode != "gpt-5.4" && s[0].ModelCode != "gpt-5.4-mini" {
		t.Fatalf("suggest nano: %+v", s)
	}
	if s := m.Suggest("gemini-3-pro", 3); len(s) != 0 {
		t.Fatalf("other series must not be suggested: %+v", s)
	}
}

func TestSuggestStripsUnknownPrefix(t *testing.T) {
	m := &Matcher{exact: map[string]string{}, byKey: map[string][]string{}}
	for _, c := range []string{"gpt-4o", "claude-sonnet-4-5"} {
		k := NameKey(c)
		m.byKey[k] = appendUniq(m.byKey[k], c)
		m.models = append(m.models, matchModel{code: c, name: c, keys: []string{k}})
	}
	if c, _ := m.Match("mock-gpt-4o"); c != "" {
		t.Fatalf("前缀名不应自动对应，得到 %q", c)
	}
	if s := m.Suggest("mock-gpt-4o", 3); len(s) != 1 || s[0].ModelCode != "gpt-4o" {
		t.Fatalf("mock-gpt-4o 候选 %+v", s)
	}
	if s := m.Suggest("cc-pro-claude-sonnet-4.5", 3); len(s) != 1 || s[0].ModelCode != "claude-sonnet-4-5" {
		t.Fatalf("两段前缀候选 %+v", s)
	}
	if s := m.Suggest("mock-embedding-3", 3); len(s) != 0 {
		t.Fatalf("对不上的不应给候选 %+v", s)
	}
}
