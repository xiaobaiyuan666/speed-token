package catalog

import (
	"net/http"
	"strings"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// ConsoleModel 是用户控制台的模型目录一行（GET /api/console/models）：只读、不含参考价来源、限价参数等运营字段。
// 供 上架第 2 步「平台模型」下拉、Key「可用模型」、模型筛选使用。
type ConsoleModel struct {
	ModelCode       string          `json:"model_code"`
	DisplayName     string          `json:"display_name"`
	Vendor          string          `json:"vendor"`
	Origin          enum.Origin     `json:"origin"`
	Aliases         []string        `json:"aliases"`
	ContextLength   *int32          `json:"context_length"`
	MaxOutputTokens *int32          `json:"max_output_tokens"`
	Capabilities    map[string]bool `json:"capabilities"`
	Listable        bool            `json:"listable"` // 卖家可以上架：启用（向量、重排须已有验真基线）
	// BaselinePending：对话模型还没有验真基线，第一个上架的挂牌走「首个上架采集」（转人工审核）
	BaselinePending bool               `json:"baseline_pending"`
	Status          enum.CatalogStatus `json:"status"`
	Kind            enum.ModelKind     `json:"kind"` // chat / embedding / rerank：上架向导与 Key 可用模型据此标类型
}

type consoleModels struct{ d *app.Deps }

// list 是 GET /api/console/models：启用中的模型（按厂商、模型名排序），可选 q（模糊匹配名称与别名）、vendor、listable=true。
// 停用的模型不出现（网关也不接受）。目录只有几十行，不分页，响应 {"items": [...]}。
func (c *consoleModels) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	ms, err := List(r.Context(), c.d.DB, ListFilter{Status: enum.CatalogEnabled, Vendor: strings.TrimSpace(q.Get("vendor")), Query: q.Get("q")})
	if err != nil {
		return err
	}
	onlyListable := q.Get("listable") == "true"
	items := []ConsoleModel{}
	for _, m := range ms {
		hasBase := m.BaselineVersion != nil && *m.BaselineVersion != ""
		listable := m.Status == enum.CatalogEnabled && (hasBase || KindOf(m) == enum.ModelChat)
		if onlyListable && !listable {
			continue
		}
		items = append(items, ConsoleModel{ModelCode: m.Code, DisplayName: m.DisplayName, Vendor: m.Vendor, Origin: enum.Origin(m.Origin),
			Aliases: m.Aliases, ContextLength: m.ContextLength, MaxOutputTokens: m.MaxOutputTokens, Capabilities: m.Capabilities,
			Listable: listable, BaselinePending: listable && !hasBase, Status: enum.CatalogStatus(m.Status), Kind: enum.ModelKind(KindOf(m))})
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

// match 是 GET /api/console/models/match?name=<上游模型名>：按 Matcher 规则给对应的平台统一模型名
// （matched_by = exact | normalized；没对上为 null）与最多 3 个候选。卖家手填上游模型名时用。
func (c *consoleModels) match(w http.ResponseWriter, r *http.Request) error {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" || len(name) > 200 {
		return httpx.BadRequest("name 为 1–200 个字符的模型名")
	}
	mt, err := LoadMatcher(r.Context(), c.d.DB)
	if err != nil {
		return err
	}
	out := map[string]any{"model_code": nil, "matched_by": nil, "suggestions": []MatchCandidate{}}
	if code, how := mt.Match(name); code != "" {
		out["model_code"], out["matched_by"] = code, how
	} else if s := mt.Suggest(name, 3); len(s) > 0 {
		out["suggestions"] = s
	}
	httpx.OK(w, out)
	return nil
}
