package market

import (
	"errors"
	"net/http"
	"strings"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// KeyExamples 是 GET /api/console/hall/examples 的响应：API Key 创建 / 重置弹窗里的调用示例（方案示例部分）。
// 示例与快速买入面板同一个生成函数（Examples），Key 用占位符 KeyPlaceholder，前端拿明文替换。
type KeyExamples struct {
	Model string `json:"model"`
	// ScopeUnavailable：传了 ?model=（Key 限定的模型）但都已下架或停用，示例退回近 30 天 / 在售最多的模型（审查修正），
	// 前端据此说明「这把 Key 限定的模型都已下架」
	ScopeUnavailable bool              `json:"scope_unavailable"`
	ModelSource      string            `json:"model_source"` // param 请求指定（前端传 Key 可用模型的第一个）/ recent 近 30 天用得最多 / popular 在售挂牌最多 / none 没有可用模型
	BaseURL          string            `json:"base_url"`
	AnthropicURL     string            `json:"anthropic_base_url"`
	Examples         map[string]string `json:"examples"`
	Kind             enum.ModelKind    `json:"kind"` // 示例模型的类型（chat / embedding / rerank）
}

// keyExamples 选示例里的 model：先用 ?model=（Key 限定了模型时前端传整个范围，逗号分隔，取第一个仍在启用的；都不在了不报错，往下退），
// 否则取本人近 30 天调用最多的模型，再否则取在售挂牌最多的模型；都没有时用占位名。只读，不发请求、不计费。
func (h *handlers) keyExamples(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	out := KeyExamples{}
	if raw := strings.TrimSpace(r.URL.Query().Get("model")); raw != "" {
		codes := strings.Split(raw, ",")
		if len(codes) > 50 {
			codes = codes[:50]
		}
		for _, code := range codes {
			if code = strings.TrimSpace(code); code == "" {
				continue
			}
			m, err := publicModel(ctx, h.d.DB, code)
			if err != nil {
				var he *httpx.Error
				if errors.As(err, &he) && he.Code == httpx.CodeNotFound {
					continue
				}
				return err
			}
			out.Model, out.ModelSource = m.Code, "param"
			break
		}
		out.ScopeUnavailable = out.Model == ""
	}
	if out.Model == "" {
		err := h.d.DB.QueryRow(ctx, `SELECT d.model_code FROM usage_daily d JOIN models_catalog c ON c.model_code = d.model_code AND c.status = $2
			WHERE d.user_id = $1 AND d.day >= (now() AT TIME ZONE 'Asia/Shanghai')::date - 30
			GROUP BY d.model_code ORDER BY sum(d.req_n) DESC, d.model_code LIMIT 1`, uid, enum.CatalogEnabled).Scan(&out.Model)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if out.Model != "" {
			out.ModelSource = "recent"
		}
	}
	if out.Model == "" {
		err := h.d.DB.QueryRow(ctx, `SELECT l.model_code FROM listings l JOIN models_catalog c ON c.model_code = l.model_code AND c.status = $2
			WHERE l.status = $1 GROUP BY l.model_code ORDER BY count(*) DESC, l.model_code LIMIT 1`, enum.ListingListed, enum.CatalogEnabled).Scan(&out.Model)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if out.Model != "" {
			out.ModelSource = "popular"
		}
	}
	if out.Model == "" {
		out.Model, out.ModelSource = "模型名", "none"
	}
	base := APIBase(r, h.d)
	out.BaseURL, out.AnthropicURL = base+"/v1", base
	out.Examples = Examples(base, out.Model, false)
	// 示例模型是向量、重排模型时换成 /v1/embeddings、/v1/rerank 的示例
	var kind int16
	if out.Model != "" {
		_ = h.d.DB.QueryRow(ctx, `SELECT kind FROM models_catalog WHERE model_code = $1`, out.Model).Scan(&kind)
	}
	if ex := EmbedExamples(base, out.Model, kind, false); ex != nil {
		out.Examples = ex
	}
	out.Kind = enum.ModelKind(max(kind, enum.ModelChat))
	httpx.OK(w, out)
	return nil
}

// Recommended 是 GET /api/console/hall/recommended 的响应：快速开始页的默认模型。
// ?self_only=1 只在自营挂牌里挑（账号只有体验额度时，保证默认示例拿体验额度就能跑通）。
type Recommended struct {
	ModelCode string `json:"model_code"` // 空 = 没有可推荐的（前端落模型列表）
	Source    string `json:"source"`     // volume 近 7 天成交最多 / listed 在售挂牌最多 / none
}

// recommended 选推荐模型：只看在售的自营或官方直连挂牌（新买家第一次用，先给最稳的来源；self_only=1 时只看自营），
// 按这些挂牌近 7 天的请求数取最多的模型；都没有成交时取这类挂牌最多的模型。只看对话模型（向量 / 重排模型
// 不能拿来做快速开始的默认对话示例和试调）。只读。
func (h *handlers) recommended(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if _, ok := auth.UserID(ctx); !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	safe := `l.status = $1 AND (l.source_tag = $2 OR COALESCE(sp.is_self_operated, false) OR l.po_item_id IS NOT NULL)`
	if r.URL.Query().Get("self_only") == "1" {
		safe = `l.status = $1 AND $2::smallint IS NOT NULL AND COALESCE(sp.is_self_operated, false)`
	}
	out := Recommended{Source: "none"}
	err := h.d.DB.QueryRow(ctx, `SELECT l.model_code FROM usage_daily d
		JOIN listings l ON l.id = d.listing_id
		JOIN models_catalog c ON c.model_code = l.model_code AND c.status = $3 AND c.kind = $4
		LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		WHERE d.day >= (now() AT TIME ZONE 'Asia/Shanghai')::date - 7 AND `+safe+`
		GROUP BY l.model_code ORDER BY sum(d.success_n) DESC, l.model_code LIMIT 1`,
		enum.ListingListed, enum.SourceOfficial, enum.CatalogEnabled, enum.ModelChat).Scan(&out.ModelCode)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if out.ModelCode != "" {
		out.Source = "volume"
	} else {
		err = h.d.DB.QueryRow(ctx, `SELECT l.model_code FROM listings l
			JOIN models_catalog c ON c.model_code = l.model_code AND c.status = $3 AND c.kind = $4
			LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
			WHERE `+safe+` GROUP BY l.model_code ORDER BY count(*) DESC, l.model_code LIMIT 1`,
			enum.ListingListed, enum.SourceOfficial, enum.CatalogEnabled, enum.ModelChat).Scan(&out.ModelCode)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if out.ModelCode != "" {
			out.Source = "listed"
		}
	}
	httpx.OK(w, out)
	return nil
}
