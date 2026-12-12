package market

import (
	"strings"
	"testing"
)

// /v1/responses 与 Codex CLI 的调用示例。
func TestResponsesExamples(t *testing.T) {
	ex := Examples("https://api.example.com", "gpt-5@abc123", true)
	c := ex["curl_responses"]
	if !strings.Contains(c, "https://api.example.com/v1/responses") || !strings.Contains(c, `"input": "你好"`) ||
		!strings.Contains(c, "X-ST-Fallback: smart") || !strings.Contains(c, KeyPlaceholder) {
		t.Fatalf("curl_responses = %s", c)
	}
	cx := ex["codex"]
	for _, want := range []string{`model = "gpt-5@abc123"`, `base_url = "https://api.example.com/v1"`, `wire_api = "responses"`,
		`env_key = "SPEEDTOKEN_API_KEY"`, "export SPEEDTOKEN_API_KEY=" + KeyPlaceholder} {
		if !strings.Contains(cx, want) {
			t.Fatalf("codex 缺 %q:\n%s", want, cx)
		}
	}
	if strings.Count(cx, KeyPlaceholder) != 1 {
		t.Fatal("Key 只该出现在环境变量里，不写进 config.toml")
	}
}
