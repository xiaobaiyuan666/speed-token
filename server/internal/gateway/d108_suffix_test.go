package gateway

import (
	"testing"

	"speedtoken/server/internal/apikey"
)

func TestSplitSortSuffix(t *testing.T) {
	cases := []struct {
		in, base, mode string
		has            bool
	}{
		{"claude-sonnet-5-5:cheap", "claude-sonnet-5-5", apikey.SortPrice, true},
		{"claude-sonnet-5-5:FAST", "claude-sonnet-5-5", apikey.SortTTFT, true},
		{"gpt-x:stable", "gpt-x", apikey.SortStable, true},
		{"vendor:model:fast", "vendor:model", apikey.SortTTFT, true}, // 别名里可以有冒号，只拆最后一个
		{"claude-sonnet-5-5", "claude-sonnet-5-5", "", false},
		{"claude-sonnet-5-5:nitro", "claude-sonnet-5-5:nitro", "", false}, // 不认识的后缀不拆，按模型不存在处理
		{":fast", ":fast", "", false},
	}
	for _, c := range cases {
		base, mode, has := splitSortSuffix(c.in)
		if base != c.base || mode != c.mode || has != c.has {
			t.Errorf("%q → (%q,%q,%v)，期望 (%q,%q,%v)", c.in, base, mode, has, c.base, c.mode, c.has)
		}
	}
}
