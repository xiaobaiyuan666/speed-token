package market

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
)

// 文档页取接入地址——配置了 ST_PUBLIC_API_BASE 用它，否则按请求 Host 推出；OpenAI 格式带 /v1、Anthropic 格式不带。
func TestAPIBaseEndpoint(t *testing.T) {
	cases := []struct {
		name string
		deps *app.Deps
		host string
		want string
	}{
		{"configured", &app.Deps{Config: &config.Config{PublicAPIBase: "https://api.example.cn"}}, "web.example.cn", "https://api.example.cn"},
		{"from host", &app.Deps{Config: &config.Config{}}, "127.0.0.1:18080", "http://127.0.0.1:18080"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := &handlers{d: c.deps}
			r := httptest.NewRequest("GET", "/api/market/api-base", nil)
			r.Host = c.host
			w := httptest.NewRecorder()
			if err := h.apiBase(w, r); err != nil {
				t.Fatal(err)
			}
			var got APIBaseDTO
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("bad json %q: %v", w.Body.String(), err)
			}
			if got.AnthropicURL != c.want || got.BaseURL != c.want+"/v1" {
				t.Fatalf("got %+v, want %s", got, c.want)
			}
			if !strings.Contains(w.Header().Get("Cache-Control"), "max-age") {
				t.Fatalf("missing cache header")
			}
		})
	}
}
