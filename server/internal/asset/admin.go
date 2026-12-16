package asset

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 管理端「上架审核」的资产、挂牌视图与强制操作（「在售」「已暂停」页签）。运营可看完整接口地址，不可看 Key。

type sellerBrief struct {
	ID           string       `json:"id"`
	PhoneMasked  string       `json:"phone_masked"`
	RealName     *string      `json:"real_name"`
	KYCType      enum.KYCType `json:"kyc_type"`
	SellerSince  *time.Time   `json:"seller_since"`
	SelfOperated *bool        `json:"self_operated"`
}

// SellerBrief 读管理端卖家摘要，未能读取归属时保留 null。
func SellerBrief(ctx context.Context, q db.Querier, sellerID int64) sellerBrief {
	b := sellerBrief{ID: ids.Format(ids.User, sellerID)}
	var phone string
	var kyc int16
	_ = q.QueryRow(ctx, `SELECT u.phone, u.kyc_type, u.kyc_verified_at, `+sellerpolicy.SelfOperatedSQL("u.id")+`,
		(SELECT iv.real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = $2 ORDER BY iv.decided_at DESC NULLS LAST LIMIT 1)
		FROM users u WHERE u.id = $1`, sellerID, enum.KYCApproved).Scan(&phone, &kyc, &b.SellerSince, &b.SelfOperated, &b.RealName)
	b.KYCType = enum.KYCType(kyc)
	b.PhoneMasked = maskPhone(phone)
	return b
}

func maskPhone(p string) string {
	if len(p) >= 7 {
		return p[:3] + "****" + p[len(p)-4:]
	}
	return "****"
}

type adminListingDTO struct {
	ListingDTO
	Seller   sellerBrief `json:"seller"`
	BaseURL  string      `json:"base_url"`
	BaseHost string      `json:"base_host"`
	// 近 7 天指标与最近抽检结论（admin_quality.go）
	Metrics7d  metricsDTO     `json:"metrics_7d"`
	LastSample *lastSampleDTO `json:"last_sample"`
}

// ListingOwnershipSQL 在审核和挂牌两个队列中按经营归属筛选，独立于官方直连 / 中转。
func ListingOwnershipSQL(value string) (string, error) {
	switch value {
	case "":
		return "true", nil
	case "self":
		return sellerpolicy.SelfOperatedSQL("l.seller_id"), nil
	case "third":
		return "NOT " + sellerpolicy.SelfOperatedSQL("l.seller_id"), nil
	default:
		return "", httpx.BadRequest("ownership 取 self 或 third")
	}
}

// GET /api/admin/listings?status=&tab=&model=&source=&ownership=&seller_id=&pause_reason=&q=&page=&page_size=
func adminListings(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		base, err := listListings(ctx, d, r, 0)
		if err != nil {
			return err
		}
		// 资产地址、卖家摘要、7 天指标、最近抽检按本页一次查出（admin_batch.go）
		items, err := adminListingItems(ctx, d, base.Items)
		if err != nil {
			return err
		}
		httpx.OK(w, httpx.NewList(items, base.Total, httpx.Page{Page: base.Page, PageSize: base.PageSize}))
		return nil
	})
}

// GET /api/admin/listings/{id}：单条挂牌（与列表同一结构；抽屉刷新用）。
func adminListing(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		dto, err := ListingView(ctx, d, lid)
		if errors.Is(err, ErrNotFound) || db.IsNoRows(err) {
			return httpx.NotFound("挂牌不存在")
		}
		if err != nil {
			return err
		}
		var sid int64
		var url, host string
		if err := d.DB.QueryRow(ctx, `SELECT a.seller_id, a.base_url, a.base_host FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, lid).
			Scan(&sid, &url, &host); err != nil {
			return err
		}
		x := adminListingDTO{ListingDTO: dto, Seller: SellerBrief(ctx, d.DB, sid), BaseURL: url, BaseHost: host}
		x.Metrics7d, x.LastSample = adminQuality(ctx, d, lid, settingInt(ctx, d.Settings, "market_min_samples", 50))
		httpx.OK(w, x)
		return nil
	})
}

// GET /api/admin/assets/{id}：单个资产（与列表同一结构，含全部挂牌；在售挂牌抽屉的资产信息）。
func adminAsset(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		a, err := GetAsset(ctx, d.DB, aid, false)
		if errors.Is(err, ErrNotFound) {
			return httpx.NotFound("资产不存在")
		}
		if err != nil {
			return err
		}
		dto, err := buildAssetDTO(ctx, d, a, true)
		if err != nil {
			return err
		}
		fillProxyFailures(ctx, d.DB, &dto, a.ID, nowOf(d))
		x := adminAssetDTO{AssetDTO: dto, Seller: SellerBrief(ctx, d.DB, a.SellerID)}
		_ = d.DB.QueryRow(ctx, `SELECT count(DISTINCT seller_id) FROM assets WHERE base_host = $1 AND seller_id <> $2 AND deleted_at IS NULL`,
			a.BaseHost, a.SellerID).Scan(&x.SameHostOtherSellers)
		httpx.OK(w, x)
		return nil
	})
}

type adminAssetDTO struct {
	AssetDTO
	Seller sellerBrief `json:"seller"`
	// 同一接口域名下的其他账号数（关联与重复上架线索）
	SameHostOtherSellers int `json:"same_host_other_sellers"`
}

// GET /api/admin/assets?seller_id=&source=&q=&page=&page_size=
func adminAssets(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		q := r.URL.Query()
		where := []string{"a.deleted_at IS NULL"}
		var args []any
		add := func(cond string, v any) {
			args = append(args, v)
			where = append(where, strings.ReplaceAll(cond, "?", "$"+itoa(len(args))))
		}
		if s := q.Get("seller_id"); s != "" {
			id, err := ids.Parse(ids.User, s)
			if err != nil {
				return httpx.BadRequest("seller_id 格式不对")
			}
			add("a.seller_id = ?", id)
		}
		if s := q.Get("source"); s != "" {
			v, err := enum.ParseSourceTag(s)
			if err != nil {
				return httpx.BadRequest("source 取值不对")
			}
			add("a.source_tag = ?", v)
		}
		if s := strings.TrimSpace(q.Get("q")); s != "" {
			add("(a.name ILIKE '%' || ? || '%' OR a.base_host ILIKE '%' || ? || '%')", s)
			last := "$" + itoa(len(args))
			where[len(where)-1] = "(a.name ILIKE '%' || " + last + " || '%' OR a.base_host ILIKE '%' || " + last + " || '%')"
		}
		cond := strings.Join(where, " AND ")
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM assets a WHERE `+cond, args...).Scan(&total); err != nil {
			return err
		}
		args = append(args, p.PageSize, p.Offset())
		rows, err := d.DB.Query(ctx, `SELECT `+AssetCols+` FROM assets a WHERE `+cond+` ORDER BY a.updated_at DESC, a.id DESC LIMIT $`+
			itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
		if err != nil {
			return err
		}
		var as []*Asset
		for rows.Next() {
			a, err := scanAsset(rows)
			if err != nil {
				rows.Close()
				return err
			}
			as = append(as, a)
		}
		rows.Close()
		var items []adminAssetDTO
		for _, a := range as {
			dto, err := buildAssetDTO(ctx, d, a, true)
			if err != nil {
				return err
			}
			x := adminAssetDTO{AssetDTO: dto, Seller: SellerBrief(ctx, d.DB, a.SellerID)}
			_ = d.DB.QueryRow(ctx, `SELECT count(DISTINCT seller_id) FROM assets WHERE base_host = $1 AND seller_id <> $2 AND deleted_at IS NULL`,
				a.BaseHost, a.SellerID).Scan(&x.SameHostOtherSellers)
			items = append(items, x)
		}
		httpx.OK(w, httpx.NewList(items, total, p))
		return nil
	})
}

type reasonReq struct {
	Reason    string `json:"reason"`
	Violation *bool  `json:"violation"` // force-delist：是否确认违规（默认 true；违规下架的卖家重新编辑前需运营解除）
}

// adminAction 包装运营对单个挂牌的强制操作：必填原因，写审计（Transition 内）。
func adminAction(d *app.Deps, act func(ctx context.Context, tx db.Querier, l *Listing, req reasonReq, staff int64, now time.Time) error) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req reasonReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Reason == "" {
			return httpx.BadRequest("必须填写原因")
		}
		if len([]rune(req.Reason)) > 500 {
			return httpx.BadRequest("原因不超过 500 字")
		}
		var resp actionResp
		var model string
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := GetListing(ctx, tx, lid, true)
			if err != nil {
				return httpx.NotFound("挂牌不存在")
			}
			model = l.ModelCode
			if err := act(ctx, tx, l, req, staffOf(ctx), nowOf(d)); err != nil {
				return asHTTP(err)
			}
			resp = actionResp{ListingID: ids.Format(ids.Listing, l.ID), Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason}
			return nil
		})
		if err != nil {
			return err
		}
		listingsync.RefreshMarket(ctx, d, model)
		httpx.OK(w, resp)
		return nil
	})
}

// forcePause：在售 → 暂停（operator）；已被系统暂停的改记为运营暂停（只有运营能解除）。网关拦截名单立即生效。
func forcePause(ctx context.Context, tx db.Querier, l *Listing, req reasonReq, staff int64, now time.Time) error {
	switch {
	case l.Status == enum.ListingListed:
		return Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorStaff, ActorID: staff, PausedBy: enum.PausedByOperator,
			PauseReason: enum.PauseOperator, Note: req.Reason, Now: now, Action: "listing.force_pause"})
	case l.Status == enum.ListingPaused && l.PauseReason != nil && *l.PauseReason != enum.PauseOperator:
		before := stateSnap{Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason}
		if _, err := tx.Exec(ctx, `UPDATE listings SET pause_reason = $2, paused_by = $3, pause_note = $4 WHERE id = $1`,
			l.ID, enum.PauseOperator, enum.PausedByOperator, req.Reason); err != nil {
			return err
		}
		if err := block(ctx, tx, l.ID, enum.PauseOperator+": "+req.Reason, Move{ActorType: enum.ActorStaff, ActorID: staff, Now: now}); err != nil {
			return err
		}
		r := enum.PauseOperator
		l.PauseReason = &r
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff, Action: "listing.force_pause", ObjectType: "listing",
			ObjectID: ids.Format(ids.Listing, l.ID), Before: before, After: stateSnap{Status: enum.ListingStatus(l.Status), PauseReason: &r, Note: &req.Reason}})
	case l.Status == enum.ListingPaused:
		return httpx.Conflict("该挂牌已被运营暂停")
	}
	return httpx.Conflict("只有已上架或已暂停的挂牌可以强制暂停")
}

// unpause：运营解除暂停（运营强制暂停，及指纹、计量、对账等需复核的系统暂停；必填复核结论）。
// 卖家自己暂停的由卖家恢复；冻结、禁用暂停的在卖家已恢复卖出（账号正常且 can_sell）后可由运营或卖家解除（解冻、启用不自动恢复）；
// price_cap 需先把价格改回限价以内。
func unpause(ctx context.Context, tx db.Querier, l *Listing, req reasonReq, staff int64, now time.Time) error {
	if l.Status != enum.ListingPaused || l.PauseReason == nil {
		return httpx.Conflict("只有已暂停的挂牌可以解除暂停")
	}
	switch *l.PauseReason {
	case enum.PauseSeller:
		return httpx.Conflict("卖家自己暂停的挂牌由卖家恢复")
	case enum.PausePOExhausted, enum.PausePOExclusive, enum.PausePOSupplier:
		return httpx.Conflict("该暂停由平台采购单管理（预付用完、独家采购或供应商不可卖出），请在采购单里处理，条件满足后自动恢复")
	case enum.PauseSellerFrozen, enum.PauseAccountDisabled:
		ok, err := sellerRestored(ctx, tx, l.SellerID)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.Conflict("卖出能力冻结或账号禁用期间不能解除，请先解冻卖出能力或启用账号")
		}
	case enum.PausePriceCap:
		ok, err := withinCap(ctx, tx, l)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.Conflict("挂牌价仍高于限价上限，需卖家先改价")
		}
	}
	if ok, err := SellerMayList(ctx, tx, l.SellerID); err != nil {
		return err
	} else if !ok {
		return httpx.Conflict("卖家当前不能卖出（卖出能力冻结、账号禁用或实名失效），不能解除暂停")
	}
	overheadPause := *l.PauseReason == enum.PauseOverhead
	if err := Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorStaff, ActorID: staff, Note: req.Reason, Now: now, Action: "listing.unpause"}); err != nil {
		return err
	}
	if !overheadPause {
		return nil
	}
	return resetOverheadBaseline(ctx, tx, l.ID, staff)
}

// resetOverheadBaseline：运营解除 overhead 暂停即认可新的附加量：基线 = 生效值 = 最近实测。
func resetOverheadBaseline(ctx context.Context, tx db.Querier, listingID, staff int64) error {
	var before, after *int64
	if err := tx.QueryRow(ctx, `UPDATE listings n SET overhead_baseline_tokens = n.overhead_last_tokens, overhead_in_tokens = n.overhead_last_tokens,
		overhead_baseline_legacy = false,
		overhead_min_tokens = COALESCE(n.overhead_last_min_tokens, n.overhead_last_tokens),
		overhead_median_tokens = COALESCE(n.overhead_last_median_tokens, n.overhead_last_tokens)
		FROM listings o WHERE n.id = o.id AND n.id = $1 AND n.overhead_last_tokens IS NOT NULL
		RETURNING o.overhead_baseline_tokens, n.overhead_baseline_tokens`, listingID).Scan(&before, &after); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff, Action: "listing.overhead_baseline_reset", ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, listingID), Before: map[string]any{"overhead_baseline_tokens": before},
		After: map[string]any{"overhead_baseline_tokens": after, "overhead_in_tokens": after}})
}

// forceDelist：运营下架（确认违规）。先按暂停处理（网关拦截名单），一个轮询周期后删除 deployment。
func forceDelist(ctx context.Context, tx db.Querier, l *Listing, req reasonReq, staff int64, now time.Time) error {
	if l.Status != enum.ListingListed && l.Status != enum.ListingPaused {
		return httpx.Conflict("只有已上架或已暂停的挂牌可以下架")
	}
	violation := req.Violation == nil || *req.Violation
	if err := Transition(ctx, tx, l, Move{To: enum.ListingDelisted, ActorType: enum.ActorStaff, ActorID: staff, Note: req.Reason, Violation: violation,
		Now: now, Action: "listing.force_delist"}); err != nil {
		return err
	}
	return CancelVerification(ctx, tx, l.ID, "delisted")
}
