package asset

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// ---- 挂牌能力声明----
//
// 卖家按挂牌声明：工具调用、图片输入、JSON 模式三项能力，以及上下文长度、最大输出、目标首字延迟 P50 三项承诺值。
// 声明不触发验真，也不改在售状态：能力在下一次全量验真（上架验真、定期全量复验、自动重测、卖家手动重新验真）里核实，
// 核实结论写 cap_*（verification 的 V8）；网关只在请求用到某能力时按 cap_* 选挂牌（R1 组）。
// 声明了却核实不支持的，下一次验真功能声明组判失败——卖家要么修好上游，要么在这里取消声明后重新验真。
// 承诺值只用于可信报告与报价的「承诺 vs 实测」对比，不参与路由与计费。

// capsDTO 是挂牌 DTO 里的能力声明与核实结果，并带目录模型类型（收尾：卖家挂牌列表显示类型标签）。
type capsDTO struct {
	ModelKind    enum.ModelKind `json:"model_kind"`
	Capabilities caps.View      `json:"capabilities"`
}

// loadCaps 读一个挂牌的能力声明、核实结果与目录模型类型（buildListingDTO 用；读不到返回零值，不影响列表）。
func loadCaps(ctx context.Context, q db.Querier, listingID int64) capsDTO {
	var raw caps.Raw
	var kind int16
	dest := append(raw.Dest(), &kind)
	if err := q.QueryRow(ctx, `SELECT `+caps.Cols+`, mc.kind FROM listings l JOIN models_catalog mc ON mc.model_code = l.model_code WHERE l.id = $1`,
		listingID).Scan(dest...); err != nil {
		return capsDTO{ModelKind: enum.ModelKind(enum.ModelChat), Capabilities: caps.Raw{}.View()}
	}
	return capsDTO{ModelKind: enum.ModelKind(kind), Capabilities: raw.View()}
}

// PUT /api/console/sell/listings/{id}/capabilities：整体替换声明（不带的数值 = 不承诺）。
// 任何状态都能改（已下架的除外）；改了的能力按 caps.OnDeclare 转换核实状态，写审计 listing.capabilities。
func putCapabilities(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req caps.Decl
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		uid := uidOf(ctx)
		var refresh string
		var out capsDTO
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			refresh = ""
			l, err := GetListing(ctx, tx, lid, true)
			if err != nil || l.SellerID != uid {
				return httpx.NotFound("挂牌不存在")
			}
			if l.POItemID != nil {
				return httpx.Conflict("平台采购挂牌由采购单管理，请在管理端「平台采购」操作")
			}
			if l.Status == enum.ListingDelisted {
				return httpx.Conflict("已下架的挂牌不能修改能力声明，请先重新编辑")
			}
			m, err := pricing.LoadModel(ctx, tx, l.ModelCode)
			if err != nil {
				return err
			}
			if err := req.Validate(m.ContextLength, m.EmbedLike()); err != nil {
				return httpx.BadRequest(err.Error())
			}
			var cur caps.Raw
			if err := tx.QueryRow(ctx, `SELECT `+caps.Cols+` FROM listings l WHERE l.id = $1`, lid).Scan(cur.Dest()...); err != nil {
				return err
			}
			t, v, j := caps.OnDeclare(cur.Tools, req.Tools), caps.OnDeclare(cur.Vision, req.Vision), caps.OnDeclare(cur.JSON, req.JSON)
			if _, err := tx.Exec(ctx, `UPDATE listings SET declared_tools = $2, declared_vision = $3, declared_json = $4,
				declared_context_len = $5, declared_max_output = $6, declared_ttft_p50_ms = $7, cap_tools = $8, cap_vision = $9, cap_json = $10,
				updated_at = now() WHERE id = $1`,
				lid, req.Tools, req.Vision, req.JSON, req.ContextLen, req.MaxOutput, req.TTFTP50MS, t, v, j); err != nil {
				return err
			}
			after := cur
			after.DeclTools, after.DeclVision, after.DeclJSON = req.Tools, req.Vision, req.JSON
			after.ContextLen, after.MaxOutput, after.TTFTP50MS = req.ContextLen, req.MaxOutput, req.TTFTP50MS
			after.Tools, after.Vision, after.JSON = t, v, j
			out = capsDTO{ModelKind: enum.ModelKind(m.Kind), Capabilities: after.View()}
			if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
				refresh = l.ModelCode
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "listing.capabilities", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				Before: cur.View(), After: out.Capabilities})
		})
		if err != nil {
			return err
		}
		if refresh != "" {
			listingsync.RefreshMarket(ctx, d, refresh)
		}
		httpx.OK(w, map[string]any{"listing_id": ids.Format(ids.Listing, lid), "model_kind": out.ModelKind, "capabilities": out.Capabilities,
			"note": "能力声明会在下一次验真或定期复测时核实；需要尽快核实可在验真页申请重新验真"})
		return nil
	})
}
