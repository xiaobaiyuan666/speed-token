package market

import (
	"net/http"

	"speedtoken/server/internal/platform/httpx"
)

// APIBaseDTO 是 GET /api/market/api-base 的响应（站内开发者文档 /docs）：游客也能看到正确的接入地址。
// 生产环境网页与推理接口通常不在同一个域名（ST_PUBLIC_API_BASE），文档页不能用浏览器地址栏的域名代替。
type APIBaseDTO struct {
	BaseURL      string `json:"base_url"`           // OpenAI 格式（带 /v1）
	AnthropicURL string `json:"anthropic_base_url"` // Anthropic 格式（不带 /v1）
}

// apiBase 返回对外推理接入地址（与快速买入面板、GET /api/console/me 的 api_base_url 同一个来源 APIBase）。只读、不查库。
func (h *handlers) apiBase(w http.ResponseWriter, r *http.Request) error {
	base := APIBase(r, h.d)
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.OK(w, APIBaseDTO{BaseURL: base + "/v1", AnthropicURL: base})
	return nil
}
