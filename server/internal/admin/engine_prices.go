package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"speedtoken/server/internal/admin/enginecost"
	"speedtoken/server/internal/admin/initimport"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 管理端「模型与价格 → 引擎价格表」：
//
//	GET  /api/admin/engine-prices                    运营、超管：引擎价格表里有、目录里没有的模型；已有模型要补的别名；成本基准价与价格表不一致的模型
//	POST /api/admin/engine-prices/import {model_codes} 仅超管：把勾选的模型按收录规则生成数据导入单并复核
//
// 导入单的内容由服务端从内置价格表（与生产引擎同一版本，enginecost）生成，不接受上传内容，所以不违背「数据导入只在服务器上发起」
// 的本意；只新增目录里没有的模型，不改已有模型的参考价（参考价影响折扣与限价，改动要人看）。
// 发起人与复核人都是当前超管：单管理员模式开着时当场生效；关着时导入单留待另一位超管复核（approval.Self，与 import-init 同一规则）。

type enginePriceRow struct {
	ModelCode     string          `json:"model_code"`
	DisplayName   string          `json:"display_name"`
	Vendor        string          `json:"vendor"`
	Origin        string          `json:"origin"`
	Aliases       []string        `json:"aliases"`
	USDIn         string          `json:"usd_in"`
	USDOut        string          `json:"usd_out"`
	USDCacheRead  string          `json:"usd_cache_read"`
	USDCacheWrite string          `json:"usd_cache_write"`
	ContextLength *int32          `json:"context_length"`
	MaxOutput     *int32          `json:"max_output_tokens"`
	Capabilities  map[string]bool `json:"capabilities"`
	ResponsesOnly bool            `json:"responses_only"`
	SourceKey     string          `json:"source_key"`
}

type enginePriceDiff struct {
	ModelCode string    `json:"model_code"`
	Catalog   [4]*int64 `json:"catalog_usd_micros"` // 目录里的成本基准价（输入、输出、缓存读、缓存写；微美元 / 百万 token），null = 没填
	Engine    [4]*int64 `json:"engine_usd_micros"`
	SourceKey string    `json:"source_key"`
}

type enginePricesDTO struct {
	EngineVersion string               `json:"engine_version"`
	Fresh         []enginePriceRow     `json:"fresh"`
	AliasAdds     []map[string]any     `json:"alias_adds"`
	PriceDiff     []enginePriceDiff    `json:"price_diff"`
	Skipped       []enginecost.Skipped `json:"skipped"`
}

func (h *handler) engineBuild(r *http.Request) (enginecost.Result, []*catalog.Model, error) {
	tb, err := enginecost.Table()
	if err != nil {
		return enginecost.Result{}, nil, err
	}
	ms, err := catalog.List(r.Context(), h.d.DB, catalog.ListFilter{})
	if err != nil {
		return enginecost.Result{}, nil, err
	}
	taken := map[string]string{}
	for _, m := range ms {
		taken[m.Code] = m.Code
		for _, a := range m.Aliases {
			taken[a] = m.Code
		}
	}
	return enginecost.Build(tb, taken, h.now()), ms, nil
}

func (h *handler) getEnginePrices(w http.ResponseWriter, r *http.Request) error {
	res, ms, err := h.engineBuild(r)
	if err != nil {
		return err
	}
	out := enginePricesDTO{EngineVersion: enginecost.EngineVersion, Fresh: []enginePriceRow{}, AliasAdds: []map[string]any{}, PriceDiff: []enginePriceDiff{}, Skipped: res.Skipped}
	for _, c := range res.Fresh {
		m := c.Model
		out.Fresh = append(out.Fresh, enginePriceRow{ModelCode: m.ModelCode, DisplayName: m.DisplayName, Vendor: m.Vendor, Origin: m.Origin,
			Aliases: append([]string{}, m.Aliases...), USDIn: c.USDIn, USDOut: c.USDOut, USDCacheRead: c.USDCacheRead, USDCacheWrite: c.USDCacheWrite,
			ContextLength: m.ContextLength, MaxOutput: m.MaxOutputTokens, Capabilities: m.Capabilities, ResponsesOnly: c.Responses, SourceKey: c.SourceKey})
	}
	codes := make([]string, 0, len(res.AliasAdds))
	for c := range res.AliasAdds {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, c := range codes {
		out.AliasAdds = append(out.AliasAdds, map[string]any{"model_code": c, "aliases": res.AliasAdds[c]})
	}
	for _, m := range ms {
		c, ok := res.Known[m.Code]
		if !ok {
			continue
		}
		eng := [4]*int64{usdMicros(c.USDIn), usdMicros(c.USDOut), usdMicros(c.USDCacheRead), usdMicros(c.USDCacheWrite)}
		cat := [4]*int64{m.CostBasisUSDIn, m.CostBasisUSDOut, m.CostBasisUSDCacheRead, m.CostBasisUSDCacheWrite}
		differ := false
		for i := range eng {
			if eng[i] != nil && (cat[i] == nil || *cat[i] != *eng[i]) {
				differ = true
			}
		}
		if differ {
			out.PriceDiff = append(out.PriceDiff, enginePriceDiff{ModelCode: m.Code, Catalog: cat, Engine: eng, SourceKey: c.SourceKey})
		}
	}
	sort.Slice(out.PriceDiff, func(i, j int) bool { return out.PriceDiff[i].ModelCode < out.PriceDiff[j].ModelCode })
	httpx.OK(w, out)
	return nil
}

func usdMicros(s string) *int64 {
	if s == "" {
		return nil
	}
	v, err := money.ParseUnitPrice(s)
	if err != nil {
		return nil
	}
	x := int64(v)
	return &x
}

func (h *handler) importEnginePrices(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		ModelCodes []string `json:"model_codes"`
	}
	if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
		return err
	}
	if len(req.ModelCodes) == 0 || len(req.ModelCodes) > 500 {
		return httpx.BadRequest("model_codes 为 1–500 个模型")
	}
	res, _, err := h.engineBuild(r)
	if err != nil {
		return err
	}
	byCode := map[string]initimport.ModelIn{}
	for _, c := range res.Fresh {
		byCode[c.Model.ModelCode] = c.Model
	}
	f := &initimport.File{PriceUnit: "CNY_PER_1M_TOKENS", Note: "管理端「引擎价格表」收录（LiteLLM v" + enginecost.EngineVersion + "）"}
	seen := map[string]bool{}
	for _, c := range req.ModelCodes {
		c = strings.TrimSpace(c)
		if seen[c] {
			continue
		}
		seen[c] = true
		m, ok := byCode[c]
		if !ok {
			return httpx.BadRequest("模型 " + c + " 不在引擎价格表的待收录清单里（可能已在目录里）")
		}
		f.Models = append(f.Models, m)
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	ctx := r.Context()
	staff := staffOf(r).SubjectID
	var username string
	if err := h.d.DB.QueryRow(ctx, `SELECT username FROM staff WHERE id = $1`, staff).Scan(&username); err != nil {
		return err
	}
	now := h.now().UTC()
	sub, err := initimport.Submit(ctx, h.d.DB, initimport.SubmitInput{SourceName: "engine-prices-v" + enginecost.EngineVersion + ".json", Raw: raw, File: f,
		RequestedBy: username, Options: initimport.Options{Now: now}})
	if errors.Is(err, initimport.ErrPendingExists) {
		return httpx.Conflict("已有一张待复核的数据导入单，先处理它再收录")
	}
	var pr initimport.Problems
	if errors.As(err, &pr) {
		return httpx.Conflict(pr.Error())
	}
	if err != nil {
		return err
	}
	x, err := initimport.Review(ctx, h.d.DB, initimport.ReviewInput{ID: sub.ID, ReviewerID: staff, Approve: true, Storage: h.d.Storage, Now: now, Via: "engine_prices"})
	status := enum.ApprovalStatus(enum.ApprovalApproved)
	if err != nil {
		var he *httpx.Error
		if !errors.As(err, &he) || he.Code != httpx.CodeForbidden {
			return err
		}
		// 单管理员模式关着：导入单留待另一位超管复核
		status = enum.ApprovalStatus(enum.ApprovalPending)
	} else {
		status = enum.ApprovalStatus(x.Status)
	}
	httpx.OK(w, map[string]any{"import_id": ids.Format(ids.InitImport, sub.ID), "status": status, "models": len(f.Models), "summary": sub.Summary})
	return nil
}
