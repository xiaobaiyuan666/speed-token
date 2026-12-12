package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// 导入预览的手动模型对应（「PUT model-map」）：
// 上游中转的模型名常与平台目录不同（如 mock-claude-sonnet-4），与快速上架一样，卖家可以把某个上游模型名对应到目录里的 model_code。
// 对应关系按分组存在草稿资产的 assets.import_model_map（{上游模型名: model_code}），预览按它重算成本与建议价；
// 提交仍由浏览器按预览行带 model_code + upstream_model（listingRow 本来就支持任意对应），两边看到的是同一份对应。
// 没有对应的目录缺失模型照旧：发现时已记进目录缺口（recordGaps）。

const maxModelMap = 200

// latestDiscovery 读分组最新一条挂牌检测任务（状态与结果）；没有任务时 ok = false。
func latestDiscovery(ctx context.Context, q db.Querier, aid int64) (st int16, dr *DiscoveryResult, ok bool, err error) {
	var res []byte
	err = q.QueryRow(ctx, `SELECT status, result FROM asset_probe_tasks WHERE asset_id = $1 AND purpose = $2 ORDER BY created_at DESC, id DESC LIMIT 1`,
		aid, ProbePurposeListing).Scan(&st, &res)
	if db.IsNoRows(err) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	if len(res) > 0 {
		var r DiscoveryResult
		if json.Unmarshal(res, &r) == nil {
			dr = &r
		}
	}
	return st, dr, true, nil
}

// effectiveModels 把发现结果与卖家的手动对应合成每个上游模型的有效 model_code（nil = 目录缺失），并标出哪些是手动对应。
// 手动对应先占用 model_code；自动匹配的行若与手动对应或前面的行重复则丢弃（多个上游名对应同一平台模型只取一个）。
func effectiveModels(models []DiscoveredModel, mp map[string]string) (out []DiscoveredModel, mapped []bool) {
	taken := map[string]bool{}
	for _, dm := range models {
		if c, ok := mp[dm.UpstreamModel]; ok {
			taken[c] = true
		}
	}
	seen := map[string]bool{}
	for _, dm := range models {
		c, isMapped := mp[dm.UpstreamModel]
		if isMapped {
			if seen[c] {
				continue
			}
			code := c
			dm.ModelCode, dm.DisplayName = &code, nil
		} else if dm.ModelCode != nil && (taken[*dm.ModelCode] || seen[*dm.ModelCode]) {
			continue
		}
		if dm.ModelCode != nil {
			seen[*dm.ModelCode] = true
		}
		out = append(out, dm)
		mapped = append(mapped, isMapped)
	}
	return out, mapped
}

func readModelMap(raw []byte) map[string]string {
	mp := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &mp)
	}
	return mp
}

// previewGroupOf 算一个分组的预览（buildPreview 与 PUT model-map 共用）；pending 表示检测还没跑完。
func previewGroupOf(ctx context.Context, q db.Querier, p *Platform, aid int64, feePPM int64, w pricing.Weights) (previewGroup, bool, error) {
	g := previewGroup{AssetID: ids.Format(ids.Asset, aid), Rows: []previewRow{}}
	var gname *string
	var proto int16
	var mult *int64
	var peak int64
	var src *int16
	var rawMap []byte
	var groupMarkup *int64
	if err := q.QueryRow(ctx, `SELECT group_name, protocol, cost_mult_ppm, cost_peak_ppm, cost_source, import_model_map, cost_markup_ppm,
		EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = assets.id AND l.po_item_id IS NULL AND l.status IN ($2, $3, $4, $5)),
		EXISTS (SELECT 1 FROM listings l JOIN listing_reviews r ON r.listing_id = l.id WHERE l.asset_id = assets.id AND l.po_item_id IS NULL)
		FROM assets WHERE id = $1`, aid, enum.ListingListed, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingPaused).
		Scan(&gname, &proto, &mult, &peak, &src, &rawMap, &groupMarkup, &g.HasActiveListings, &g.SubmittedBefore); err != nil {
		return g, false, err
	}
	g.MarkupPPM = p.MarkupPPM
	if groupMarkup != nil { // 分组级加价（2026-11-24）：建议价按分组的算
		gp := *p
		gp.MarkupPPM, g.MarkupPPM = *groupMarkup, *groupMarkup
		p = &gp
	}
	if gname != nil {
		g.GroupName = *gname
	}
	g.Protocol, g.MultPPM = enum.Protocol(proto), mult
	if src != nil {
		cs := enum.CostSource(*src)
		g.MultSource = &cs
	}
	st, dr, ok, err := latestDiscovery(ctx, q, aid)
	if err != nil {
		return g, false, err
	}
	if !ok {
		g.TaskStatus = "failed"
		msg := "还没有检测记录"
		g.Error = &msg
		return g, false, nil
	}
	g.TaskStatus = probeStatusCode[st]
	pending := st == ProbePending || st == ProbeRunning
	if dr == nil {
		return g, pending, nil
	}
	if dr.Connectivity != "pass" && dr.ErrorMessage != "" {
		msg := dr.ErrorMessage
		g.Error = &msg
	}
	models, mapped := effectiveModels(dr.Models, readModelMap(rawMap))
	// 检测记录可能早于目录更新（新收录的模型、新加的别名）：没对上的行按当前目录重新匹配
	var mt *catalog.Matcher
	for i := range models {
		if models[i].ModelCode != nil || mapped[i] {
			continue
		}
		if mt == nil {
			if mt, err = catalog.LoadMatcher(ctx, q); err != nil {
				return g, pending, err
			}
		}
		matchDiscovered(ctx, q, mt, &models[i])
	}
	for i, dm := range models {
		row, err := previewRowOf(ctx, q, dm, proto, mult, peak, p, feePPM, w)
		if err != nil {
			return g, pending, err
		}
		row.Mapped = mapped[i]
		g.Rows = append(g.Rows, row)
	}
	return g, pending, nil
}

// PUT /api/console/sell/platforms/{id}/model-map
// {"asset_id": "ast_x", "upstream_model": "mock-claude-sonnet-4", "model_code": "claude-sonnet-4" | null}
// model_code 为 null 或空串 = 取消手动对应（回到按目录名称与别名自动匹配）。返回该分组重算后的预览 {"group": previewGroup}。
func putModelMap(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req struct {
			AssetID       string  `json:"asset_id"`
			UpstreamModel string  `json:"upstream_model"`
			ModelCode     *string `json:"model_code"`
		}
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uid, false)
		if err != nil {
			return err
		}
		aid, err := ids.Parse(ids.Asset, req.AssetID)
		if err != nil {
			return notFoundAsset
		}
		up := strings.TrimSpace(req.UpstreamModel)
		if err := checkUpstreamModel(up); err != nil {
			return err
		}
		var out previewGroup
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var pid *int64
			var proto int16
			var rawMap []byte
			if err := tx.QueryRow(ctx, `SELECT platform_id, protocol, import_model_map FROM assets WHERE id = $1 AND seller_id = $2 AND deleted_at IS NULL FOR UPDATE`,
				aid, uid).Scan(&pid, &proto, &rawMap); err != nil {
				if db.IsNoRows(err) {
					return notFoundAsset
				}
				return err
			}
			if pid == nil || *pid != p.ID {
				return notFoundAsset
			}
			st, dr, ok, err := latestDiscovery(ctx, tx, aid)
			if err != nil {
				return err
			}
			if !ok || st == ProbePending || st == ProbeRunning || dr == nil {
				return httpx.Conflict("该分组的模型检测还没有完成")
			}
			var found *DiscoveredModel
			for i := range dr.Models {
				if dr.Models[i].UpstreamModel == up {
					found = &dr.Models[i]
					break
				}
			}
			if found == nil {
				return httpx.BadRequest("上游模型 " + up + " 不在该分组最近一次检测到的模型里")
			}
			mp := readModelMap(rawMap)
			if req.ModelCode == nil || strings.TrimSpace(*req.ModelCode) == "" {
				delete(mp, up)
			} else {
				code, err := pricing.ResolveModel(ctx, tx, *req.ModelCode)
				if errors.Is(err, pricing.ErrModelNotFound) {
					return httpx.BadRequest("模型 " + strings.TrimSpace(*req.ModelCode) + " 不在平台目录里，目录里没有的模型暂不能上架")
				}
				if err != nil {
					return err
				}
				m, err := pricing.LoadModel(ctx, tx, code)
				if err != nil {
					return err
				}
				if err := listable(m); err != nil {
					return err
				}
				if proto == enum.ProtocolAnthropic && !isClaude(m) {
					return httpx.BadRequest("Anthropic 原生协议的分组只能对应 Claude 系列模型：" + code)
				}
				if m.EmbedLike() && proto != enum.ProtocolOpenAI {
					return httpx.BadRequest("向量、重排模型只能对应 OpenAI 协议的分组：" + code)
				}
				if found.ModelCode != nil && *found.ModelCode == code {
					delete(mp, up) // 与自动匹配相同：不必另存
				} else {
					mp[up] = code
				}
			}
			// 同一分组里一个平台模型只能对应一个上游模型名（按改后的对应关系检查；取消对应后回到自动匹配的名称也要查）
			eff := found.ModelCode
			if c, ok := mp[up]; ok {
				eff = &c
			}
			if eff != nil {
				code := *eff
				for _, dm := range dr.Models {
					if dm.UpstreamModel == up {
						continue
					}
					other := dm.ModelCode
					if c, ok := mp[dm.UpstreamModel]; ok {
						other = &c
					}
					if other != nil && *other == code {
						return httpx.Conflict("该分组里上游模型 " + dm.UpstreamModel + " 已对应 " + code + "，同一分组一个平台模型只能对应一个上游模型")
					}
				}
			}
			// 只保留最近一次检测里还在的上游模型名
			live := map[string]bool{}
			for _, dm := range dr.Models {
				live[dm.UpstreamModel] = true
			}
			for k := range mp {
				if !live[k] {
					delete(mp, k)
				}
			}
			if len(mp) > maxModelMap {
				return httpx.BadRequest("一个分组最多手动对应 200 个模型")
			}
			b, _ := json.Marshal(mp)
			if _, err := tx.Exec(ctx, `UPDATE assets SET import_model_map = $2, updated_at = $3 WHERE id = $1`, aid, b, nowOf(d)); err != nil {
				return err
			}
			g, _, err := previewGroupOf(ctx, tx, p, aid, feeRatePPM(ctx, tx, p.SellerID, nowOf(d)), pricing.CompositeWeights(ctx, d.Settings))
			out = g
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"group": out})
		return nil
	})
}
