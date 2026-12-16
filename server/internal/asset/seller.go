package asset

import (
	"context"
	"encoding/json"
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
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/pricing"
)

// 我的卖出：挂牌与资产。

// listingFilter 解析挂牌列表的筛选条件，返回追加到 WHERE 的条件与参数。
func listingFilter(r *http.Request, args []any) ([]string, []any, error) {
	q := r.URL.Query()
	var where []string
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+itoa(len(args))))
	}
	if s := q.Get("status"); s != "" {
		v, err := enum.ParseListingStatus(s)
		if err != nil {
			return nil, nil, httpx.BadRequest("status 取值不对")
		}
		add("l.status = ?", v)
	}
	switch q.Get("tab") {
	case "", "all":
	case "live":
		add("l.status = ?", enum.ListingListed)
	case "reviewing":
		args = append(args, enum.ListingVerifying, enum.ListingPendingReview)
		where = append(where, "l.status IN ($"+itoa(len(args)-1)+", $"+itoa(len(args))+")")
	case "attention": // 已驳回、待补充、系统或运营暂停
		args = append(args, enum.ListingRejected, enum.ListingPaused, enum.PauseSeller, enum.ListingDraft, enum.ReviewNeedMore)
		n := len(args)
		where = append(where, "(l.status = $"+itoa(n-4)+" OR (l.status = $"+itoa(n-3)+" AND l.pause_reason <> $"+itoa(n-2)+") OR (l.status = $"+itoa(n-1)+
			" AND (SELECT rv.status FROM listing_reviews rv WHERE rv.listing_id = l.id ORDER BY rv.submitted_at DESC, rv.id DESC LIMIT 1) = $"+itoa(n)+"))")
	case "draft":
		add("l.status = ?", enum.ListingDraft)
	default:
		return nil, nil, httpx.BadRequest("tab 取值不对")
	}
	if s := q.Get("model"); s != "" {
		add("l.model_code = ?", strings.ToLower(s))
	}
	if s := q.Get("source"); s != "" {
		v, err := enum.ParseSourceTag(s)
		if err != nil {
			return nil, nil, httpx.BadRequest("source 取值不对")
		}
		add("l.source_tag = ?", v)
	}
	if s := q.Get("pause_reason"); s != "" {
		add("l.pause_reason = ?", s)
	}
	if s := strings.TrimSpace(q.Get("q")); s != "" {
		add("(a.name ILIKE '%' || ? || '%' OR a.base_host ILIKE '%' || ? || '%')", s)
		// 同一参数用两次
		last := "$" + itoa(len(args))
		// 也按挂牌短码、模型代码查（管理端挂牌选择器按短码搜）
		where[len(where)-1] = "(a.name ILIKE '%' || " + last + " || '%' OR a.base_host ILIKE '%' || " + last + " || '%' OR l.short_code ILIKE " + last +
			" || '%' OR l.model_code ILIKE '%' || " + last + " || '%')"
	}
	if s := q.Get("asset_id"); s != "" {
		id, err := ids.Parse(ids.Asset, s)
		if err != nil {
			return nil, nil, httpx.BadRequest("asset_id 格式不对")
		}
		add("l.asset_id = ?", id)
	}
	// 我的挂牌只拉本页资产下的挂牌（逗号分隔，最多 100 个），切页签、翻页不再拉全部挂牌
	if s := strings.TrimSpace(q.Get("asset_ids")); s != "" {
		parts := strings.Split(s, ",")
		if len(parts) > 100 {
			return nil, nil, httpx.BadRequest("asset_ids 最多 100 个")
		}
		aids := make([]int64, 0, len(parts))
		for _, p := range parts {
			id, err := ids.Parse(ids.Asset, strings.TrimSpace(p))
			if err != nil {
				return nil, nil, httpx.BadRequest("asset_ids 格式不对")
			}
			aids = append(aids, id)
		}
		add("l.asset_id = ANY(?)", aids)
	}
	return where, args, nil
}

// listListings 是卖家与管理端共用的挂牌分页查询。sellerID 为 0 时不限卖家（管理端）。
func listListings(ctx context.Context, d *app.Deps, r *http.Request, sellerID int64) (httpx.List[ListingDTO], error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	where := []string{"a.deleted_at IS NULL"}
	var args []any
	if sellerID != 0 {
		args = append(args, sellerID)
		where = append(where, "l.seller_id = $1")
	} else if s := r.URL.Query().Get("seller_id"); s != "" {
		id, err := ids.Parse(ids.User, s)
		if err != nil {
			return httpx.List[ListingDTO]{}, httpx.BadRequest("seller_id 格式不对")
		}
		args = append(args, id)
		where = append(where, "l.seller_id = $1")
	}
	if sellerID == 0 {
		ownership, err := ListingOwnershipSQL(r.URL.Query().Get("ownership"))
		if err != nil {
			return httpx.List[ListingDTO]{}, err
		}
		where = append(where, ownership)
	}
	more, args, err := listingFilter(r, args)
	if err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	cond := strings.Join(append(where, more...), " AND ")
	var total int64
	if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM listings l JOIN assets a ON a.id = l.asset_id WHERE `+cond, args...).Scan(&total); err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	args = append(args, p.PageSize, p.Offset())
	order := "l.asset_id DESC, l.model_code, l.id"
	if sellerID != 0 && r.URL.Query().Get("status") == "paused" {
		// 先展示最早暂停的挂牌，时间相同时按 ID 稳定翻页。
		order = "l.paused_at ASC NULLS LAST, l.id"
	}
	rows, err := d.DB.Query(ctx, `SELECT `+ListingCols+`, a.name FROM listings l JOIN assets a ON a.id = l.asset_id WHERE `+cond+
		` ORDER BY `+order+` LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	type row struct {
		l    *Listing
		name string
	}
	var got []row
	for rows.Next() {
		var x row
		var l Listing
		dest := listingDest(&l)
		dest = append(dest, &x.name)
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return httpx.List[ListingDTO]{}, err
		}
		x.l = &l
		got = append(got, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	// 本页挂牌一次批量组装（listing_batch.go），不再逐行十几条查询
	ls := make([]*Listing, len(got))
	names := make([]string, len(got))
	for i, x := range got {
		ls[i], names[i] = x.l, x.name
	}
	dtos, err := buildListingDTOs(ctx, d, ls, names)
	if err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	if err := fillRecovery(ctx, d, ls, dtos, sellerID); err != nil {
		return httpx.List[ListingDTO]{}, err
	}
	return httpx.NewList(dtos, total, p), nil
}

// GET /api/console/sell/listings
func myListings(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		if r.URL.Query().Has("recovery") {
			out, err := recentRecoveries(r.Context(), d, r, uidOf(r.Context()))
			if err != nil {
				return err
			}
			w.Header().Set("Cache-Control", "private, no-store")
			httpx.OK(w, out)
			return nil
		}
		out, err := listListings(r.Context(), d, r, uidOf(r.Context()))
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// sellerListing 在事务里锁住卖家自己的挂牌。
func sellerListing(ctx context.Context, tx db.Querier, r *http.Request) (*Listing, error) {
	lid, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return nil, err
	}
	l, err := GetListing(ctx, tx, lid, true)
	if err != nil || l.SellerID != uidOf(ctx) {
		return nil, httpx.NotFound("挂牌不存在")
	}
	if l.POItemID != nil {
		// 平台采购挂牌由采购单管理，平台内部卖家账号也不能在卖家中心直接操作
		return nil, httpx.Conflict("平台采购挂牌由采购单管理，请在管理端「平台采购」操作")
	}
	return l, nil
}

type actionResp struct {
	ListingID   string             `json:"listing_id"`
	Status      enum.ListingStatus `json:"status"`
	PauseReason *string            `json:"pause_reason"`
}

// sellerPause 卖家暂停：LISTED → PAUSED（pause_reason = seller）。
func sellerPause(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error {
	if l.Status != enum.ListingListed {
		return httpx.Conflict("只有已上架的挂牌可以暂停")
	}
	return Transition(ctx, tx, l, Move{To: enum.ListingPaused, PausedBy: enum.PausedBySeller, PauseReason: enum.PauseSeller, Now: now, Action: "listing.pause"})
}

// resumeHint 是不能由卖家恢复时的说明。
func resumeHint(reason string) string {
	switch reason {
	case enum.PauseOperator:
		return "该挂牌被运营暂停，需运营解除"
	case enum.PauseSellerFrozen:
		return "卖出能力已冻结，解冻（或重新实名通过）后可在此恢复"
	case enum.PauseAccountDisabled:
		return "账号已禁用，启用后可在此恢复"
	case enum.PauseMetering, enum.PauseReconcile:
		return "该挂牌正在人工复核，复核通过后由运营解除暂停"
	case enum.PauseFingerprint:
		return "模型一致性存疑：系统会自动重测，连续两次全量验真通过（间隔不少于 2 小时）后自动恢复；也可以自己申请重新验真"
	case enum.PauseOverhead:
		return "平台复测发现每次附加提示词明显变大：系统会自动重测，附加量回到正常范围（或由你承担附加量且附加量稳定）后自动恢复"
	case enum.PausePriceCap:
		return "挂牌价高于限价上限，请先改价到限价以内"
	case enum.PauseUpstreamCost:
		return "卖家调价中，暂停服务；调价后系统会自动恢复，也可以在此手动恢复"
	case enum.PausePOExclusive:
		return "该资产与模型有生效的独家平台采购单，采购单结束后自动恢复"
	case enum.PausePOExhausted, enum.PausePOSupplier:
		return "该挂牌由平台采购单管理，条件满足后自动恢复"
	}
	return "该挂牌被系统暂停，请申请重新验真，通过后自动恢复"
}

// sellerResume 卖家恢复：卖家自己暂停的直接恢复；price_cap 暂停的在当前价已回到限价以内时恢复；
// seller_frozen / account_disabled 暂停的在卖出能力已恢复（can_sell）且账号已启用后由卖家恢复（「解冻后挂牌不自动恢复」，
// 02 第 3 节 PAUSED → LISTED 由对应方恢复）；其他原因按第 3 节由对应方恢复。
// 卖家「恢复」接口不直接调它：先建恢复检测任务（resume_probe.go），连通通过后 probe 进程再校验、迁移。
func sellerResume(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error {
	if err := resumeCheck(ctx, tx, l); err != nil {
		return err
	}
	return Transition(ctx, tx, l, Move{To: enum.ListingListed, Now: now, Action: "listing.resume"})
}

func withinCap(ctx context.Context, q db.Querier, l *Listing) (bool, error) {
	if l.CurrentPriceID == nil {
		return false, nil
	}
	v, err := pricing.GetVersion(ctx, q, *l.CurrentPriceID)
	if err != nil {
		return false, err
	}
	m, err := pricing.LoadModel(ctx, q, l.ModelCode)
	if err != nil {
		return false, err
	}
	b := m.Bounds()
	return v.Prices.In <= b.CapIn && v.Prices.Out <= b.CapOut, nil
}

func sellerDelist(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error {
	if l.Status != enum.ListingListed && l.Status != enum.ListingPaused {
		return httpx.Conflict("只有已上架或已暂停的挂牌可以下架；审核中的请先撤回")
	}
	if l.POItemID == nil {
		// 方案第 12 节：有生效采购单的资产 × 模型不能直接下架（逐个挂牌下架等于绕过资产级限制）
		live, err := HasLivePOFor(ctx, tx, l.AssetID, l.ModelCode)
		if err != nil {
			return err
		}
		if live {
			return httpx.Conflict("该挂牌的资产 × 模型有生效的平台采购单，不能下架；请先与平台协商终止采购单或等采购单到期")
		}
	}
	if l.Status == enum.ListingPaused && l.PauseReason != nil && (*l.PauseReason == enum.PauseFingerprint || *l.PauseReason == enum.PauseMetering || *l.PauseReason == enum.PauseReconcile || *l.PauseReason == enum.PauseOverhead) {
		// 复核期间卖家仍可下架（不影响认定程序）；记录原因
	}
	if err := Transition(ctx, tx, l, Move{To: enum.ListingDelisted, Now: now, Action: "listing.delist"}); err != nil {
		return err
	}
	return CancelVerification(ctx, tx, l.ID, "delisted")
}

func listingAction(d *app.Deps, act func(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var resp actionResp
		var model string
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := sellerListing(ctx, tx, r)
			if err != nil {
				return err
			}
			if err := act(ctx, tx, l, nowOf(d)); err != nil {
				return asHTTP(err)
			}
			resp = actionResp{ListingID: ids.Format(ids.Listing, l.ID), Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason}
			model = l.ModelCode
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

type bulkResp struct {
	AssetID  string       `json:"asset_id"`
	Affected []actionResp `json:"affected"`
	Skipped  []skipped    `json:"skipped"`
}

type skipped struct {
	ListingID string `json:"listing_id"`
	Reason    string `json:"reason"`
}

// assetAction 资产级批量操作：作用于该资产下全部可执行的挂牌，不能执行的列在 skipped。
func assetAction(d *app.Deps, act func(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error, eligible func(l *Listing) bool) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		resp := bulkResp{AssetID: ids.Format(ids.Asset, aid), Affected: []actionResp{}, Skipped: []skipped{}}
		var models []string
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			resp.Affected, resp.Skipped, models = resp.Affected[:0], resp.Skipped[:0], models[:0]
			a, err := GetAsset(ctx, tx, aid, true)
			if err != nil || a.SellerID != uidOf(ctx) {
				return httpx.NotFound("资产不存在")
			}
			// 平台采购挂牌（主体是平台）不在卖家的资产级操作范围里
			rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.po_item_id IS NULL ORDER BY l.id FOR UPDATE`, aid)
			if err != nil {
				return err
			}
			var ls []*Listing
			for rows.Next() {
				l, err := scanListing(rows)
				if err != nil {
					rows.Close()
					return err
				}
				ls = append(ls, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			now := nowOf(d)
			for _, l := range ls {
				if !eligible(l) {
					continue
				}
				if err := act(ctx, tx, l, now); err != nil {
					if he := httpx.AsError(asHTTP(err)); he != nil && he.Code != httpx.CodeInternal {
						resp.Skipped = append(resp.Skipped, skipped{ListingID: ids.Format(ids.Listing, l.ID), Reason: he.Message})
						continue
					}
					return err
				}
				resp.Affected = append(resp.Affected, actionResp{ListingID: ids.Format(ids.Listing, l.ID), Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason})
				models = append(models, l.ModelCode)
			}
			if len(resp.Affected) == 0 {
				return httpx.Conflict("该资产下没有可以执行此操作的挂牌")
			}
			return nil
		})
		if err != nil {
			return err
		}
		listingsync.RefreshMarket(ctx, d, models...)
		httpx.OK(w, resp)
		return nil
	})
}

type assetListResp struct {
	httpx.List[AssetDTO]
	TabCounts map[string]int `json:"tab_counts"` // 页签：all、live、reviewing、attention、draft（按资产计数）
}

// GET /api/console/sell/assets?tab=&q=&page=&page_size=
func myAssets(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		tab := r.URL.Query().Get("tab")
		tabCond := map[string]string{
			"all":       "true",
			"live":      "EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status = 4)",
			"reviewing": "EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status IN (2, 3))",
			"attention": `EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND (l.status = 5 OR (l.status = 6 AND l.pause_reason <> 'seller')
			               OR (l.status = 1 AND (SELECT rv.status FROM listing_reviews rv WHERE rv.listing_id = l.id ORDER BY rv.submitted_at DESC, rv.id DESC LIMIT 1) = 3)))`,
			"draft": "NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status <> 1)",
		}
		if tab == "" {
			tab = "all"
		}
		cond, ok := tabCond[tab]
		if !ok {
			return httpx.BadRequest("tab 取值不对")
		}
		args := []any{uid}
		where := "a.seller_id = $1 AND a.deleted_at IS NULL AND " + cond
		if s := strings.TrimSpace(r.URL.Query().Get("q")); s != "" {
			args = append(args, s)
			where += " AND (a.name ILIKE '%' || $2 || '%' OR a.base_host ILIKE '%' || $2 || '%')"
		}
		// 5 个页签的计数一条 SQL 算出（原来每个页签一条）
		resp := assetListResp{TabCounts: map[string]int{}}
		tabKeys := []string{"all", "live", "reviewing", "attention", "draft"}
		var tabSQL []string
		for _, k := range tabKeys {
			tabSQL = append(tabSQL, "count(*) FILTER (WHERE "+tabCond[k]+")")
		}
		tabN := make([]int, len(tabKeys))
		tabDest := make([]any, len(tabKeys))
		for i := range tabN {
			tabDest[i] = &tabN[i]
		}
		if err := d.DB.QueryRow(ctx, `SELECT `+strings.Join(tabSQL, ", ")+` FROM assets a WHERE a.seller_id = $1 AND a.deleted_at IS NULL`, uid).Scan(tabDest...); err != nil {
			return err
		}
		for i, k := range tabKeys {
			resp.TabCounts[k] = tabN[i]
		}
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM assets a WHERE `+where, args...).Scan(&total); err != nil {
			return err
		}
		args = append(args, p.PageSize, p.Offset())
		rows, err := d.DB.Query(ctx, `SELECT `+AssetCols+` FROM assets a WHERE `+where+` ORDER BY a.updated_at DESC, a.id DESC LIMIT $`+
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
		// 本页资产一次批量组装（asset_batch.go）
		items, err := buildAssetDTOs(ctx, d, as, false)
		if err != nil {
			return err
		}
		resp.List = httpx.NewList(items, total, p)
		httpx.OK(w, resp)
		return nil
	})
}

// GET /api/console/sell/assets/{id}
func myAsset(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		o, err := loadAssetDetail(r.Context(), d, aid, uidOf(r.Context()), false)
		if err != nil {
			return err
		}
		httpx.OK(w, o)
		return nil
	})
}

type patchAssetReq struct {
	Name             *string `json:"name"`
	Summary          *string `json:"summary"`
	SourceNote       *string `json:"source_note"`
	TimeoutSec       *int    `json:"timeout_sec"`
	StreamTimeoutSec *int    `json:"stream_timeout_sec"`
	// Protocol 单独改上游协议：只允许没有审核中、在售挂牌的资产（与重新检测同一条件）；
	// 改了就沿用已存地址与 Key 建一条检测任务（probe 进程解密执行），任务 ID 见返回的 latest_probe
	Protocol *enum.Protocol `json:"protocol"`
	// ResponsesNative 声明上游原生支持 OpenAI Responses API：网关对 /v1/responses 直通到 {base_url}/responses，
	// 否则转成 chat/completions。只对 OpenAI 协议资产有效；直接生效（网关快照秒级刷新），不进审核。
	ResponsesNative *bool `json:"responses_native"`
}

// PATCH /api/console/sell/assets/{id}：改名称、简介、货源说明（过检查后直接生效）；改超时对在售挂牌重新同步引擎。
func patchAsset(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req patchAssetReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if req.Name != nil {
			n := strings.TrimSpace(*req.Name)
			if msg := CheckName(n); msg != "" {
				return httpx.BadRequest(msg)
			}
			req.Name = &n
		}
		if req.Summary != nil {
			if msg := CheckSummary(*req.Summary); msg != "" {
				return httpx.BadRequest(msg)
			}
		}
		if req.SourceNote != nil && len([]rune(*req.SourceNote)) > 500 {
			return httpx.BadRequest("货源说明不超过 500 字")
		}
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			a, err := GetAsset(ctx, tx, aid, true)
			if err != nil || a.SellerID != uidOf(ctx) {
				return httpx.NotFound("资产不存在")
			}
			to, sto := a.TimeoutSec, a.StreamTimeoutSec
			if req.TimeoutSec != nil {
				to = *req.TimeoutSec
			}
			if req.StreamTimeoutSec != nil {
				sto = *req.StreamTimeoutSec
			}
			if to < 1 || to > 600 || sto < 1 || sto > to {
				return httpx.BadRequest("超时取 1–600 秒，首字超时不大于总超时")
			}
			before := map[string]any{"name": a.Name, "summary": a.Summary, "timeout_sec": a.TimeoutSec, "stream_timeout_sec": a.StreamTimeoutSec}
			if req.Protocol != nil && int16(*req.Protocol) != a.Protocol {
				if err := changeProtocol(ctx, tx, a, int16(*req.Protocol), nowOf(d)); err != nil {
					return err
				}
				before["protocol"] = enum.Protocol(a.Protocol).Code()
			}
			if req.ResponsesNative != nil {
				proto := a.Protocol
				if req.Protocol != nil {
					proto = int16(*req.Protocol)
				}
				if *req.ResponsesNative && proto != enum.ProtocolOpenAI {
					return httpx.BadRequest("只有 OpenAI 协议的资产能声明原生支持 Responses API")
				}
				var old bool
				if err := tx.QueryRow(ctx, `SELECT responses_native FROM assets WHERE id = $1`, aid).Scan(&old); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE assets SET responses_native = $2 WHERE id = $1`, aid, *req.ResponsesNative); err != nil {
					return err
				}
				before["responses_native"] = old
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET name = COALESCE($2, name), summary = CASE WHEN $3::text IS NULL THEN summary ELSE NULLIF($3, '') END,
				source_note = CASE WHEN $4::text IS NULL THEN source_note ELSE NULLIF($4, '') END, timeout_sec = $5, stream_timeout_sec = $6, updated_at = $7
				WHERE id = $1`, aid, req.Name, req.Summary, req.SourceNote, to, sto, nowOf(d)); err != nil {
				return err
			}
			if to != a.TimeoutSec || sto != a.StreamTimeoutSec {
				rows, err := tx.Query(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND status IN ($2, $3)`, aid, enum.ListingListed, enum.ListingPaused)
				if err != nil {
					return err
				}
				var lids []int64
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						rows.Close()
						return err
					}
					lids = append(lids, id)
				}
				rows.Close()
				for _, id := range lids {
					if _, err := listingsync.Enqueue(ctx, tx, id, outbox.KindDeploymentUpsert, "timeouts"); err != nil {
						return err
					}
				}
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "asset.update", ObjectType: "asset", ObjectID: ids.Format(ids.Asset, aid), Before: before,
				After: map[string]any{"name": req.Name, "summary": req.Summary, "timeout_sec": to, "stream_timeout_sec": sto, "protocol": req.Protocol, "responses_native": req.ResponsesNative}})
		})
		if err != nil {
			return err
		}
		o, err := loadAssetDetail(ctx, d, aid, uidOf(ctx), false)
		if err != nil {
			return err
		}
		httpx.OK(w, o)
		return nil
	})
}

type versionDTO struct {
	ID        string          `json:"id"`
	VersionNo int             `json:"version_no"`
	Change    string          `json:"change"`
	Snapshot  json.RawMessage `json:"snapshot"`
	CreatedBy *string         `json:"created_by"`
	CreatedAt time.Time       `json:"created_at"`
	Current   bool            `json:"current"`
	Pending   bool            `json:"pending"`
}

type priceChangeDTO struct {
	ListingID string             `json:"listing_id"`
	ModelCode string             `json:"model_code"`
	Version   pricing.VersionDTO `json:"version"`
}

type versionsResp struct {
	httpx.List[versionDTO]
	PriceChanges []priceChangeDTO `json:"price_changes"`
}

// GET /api/console/sell/assets/{id}/versions（版本历史：资产版本 + 改价记录；只看不回滚）
func assetVersions(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		a, err := GetAsset(ctx, d.DB, aid, false)
		if err != nil || a.SellerID != uidOf(ctx) {
			return httpx.NotFound("资产不存在")
		}
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM asset_versions WHERE asset_id = $1`, aid).Scan(&total); err != nil {
			return err
		}
		rows, err := d.DB.Query(ctx, `SELECT id, version_no, snapshot, created_by, created_at FROM asset_versions WHERE asset_id = $1
			ORDER BY version_no DESC LIMIT $2 OFFSET $3`, aid, p.PageSize, p.Offset())
		if err != nil {
			return err
		}
		var items []versionDTO
		for rows.Next() {
			var v versionDTO
			var id int64
			var raw []byte
			var cb *int64
			if err := rows.Scan(&id, &v.VersionNo, &raw, &cb, &v.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			var snap map[string]any
			_ = json.Unmarshal(raw, &snap)
			delete(snap, "key_fingerprint") // 卖家侧只回显后四位
			v.Change, _ = snap["change"].(string)
			v.Snapshot, _ = json.Marshal(snap)
			v.ID = ids.Format(ids.AssetVersion, id)
			v.CreatedBy = fmtIDPtr(ids.User, cb)
			v.Current = a.CurrentVersionID != nil && *a.CurrentVersionID == id
			v.Pending = a.PendingVersionID != nil && *a.PendingVersionID == id
			items = append(items, v)
		}
		rows.Close()
		resp := versionsResp{List: httpx.NewList(items, total, p), PriceChanges: []priceChangeDTO{}}
		prow, err := d.DB.Query(ctx, `SELECT l.id, l.model_code, p.id FROM listing_prices p JOIN listings l ON l.id = p.listing_id
			WHERE l.asset_id = $1 AND l.po_item_id IS NULL AND p.change_kind > 0 ORDER BY p.created_at DESC LIMIT 100`, aid)
		if err != nil {
			return err
		}
		type pr struct {
			lid, pid int64
			code     string
		}
		var prs []pr
		for prow.Next() {
			var x pr
			if err := prow.Scan(&x.lid, &x.code, &x.pid); err != nil {
				prow.Close()
				return err
			}
			prs = append(prs, x)
		}
		prow.Close()
		for _, x := range prs {
			v, err := pricing.GetVersion(ctx, d.DB, x.pid)
			if err != nil {
				return err
			}
			resp.PriceChanges = append(resp.PriceChanges, priceChangeDTO{ListingID: ids.Format(ids.Listing, x.lid), ModelCode: x.code, Version: v.ToDTO()})
		}
		httpx.OK(w, resp)
		return nil
	})
}

// sellerRestored 报告卖家是否已恢复卖出：账号正常且 can_sell 为真（解冻、启用、重新实名 APPROVED 之后）。
// seller_frozen / account_disabled 暂停的挂牌只有在此为真时才能恢复。
func sellerRestored(ctx context.Context, q db.Querier, sellerID int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT status = $2 AND can_sell FROM users WHERE id = $1`, sellerID, enum.UserActive).Scan(&ok)
	if db.IsNoRows(err) {
		return false, nil
	}
	return ok, err
}

// changeProtocol 单独改资产的上游协议并重新检测：只有草稿、已驳回挂牌的资产可以改；
// 命中官方端点表的地址协议由端点决定，不能改成端点没有的协议。沿用已存地址与 Key（api 不解密），建检测任务交给 probe 进程。
func changeProtocol(ctx context.Context, tx db.Querier, a *Asset, proto int16, now time.Time) error {
	if proto != enum.ProtocolOpenAI && proto != enum.ProtocolAnthropic {
		return httpx.BadRequest("protocol 只能是 openai 或 anthropic")
	}
	if a.KeyDestroyedAt != nil {
		return httpx.Conflict("该资产的 Key 已按保留期销毁，请重新填写 API Key 检测")
	}
	var live int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM listings WHERE asset_id = $1 AND status NOT IN ($2, $3)`, a.ID, enum.ListingDraft, enum.ListingRejected).Scan(&live); err != nil {
		return err
	}
	if live > 0 {
		return httpx.Conflict("资产下已有审核中或已上架的挂牌，不能改上游协议")
	}
	om, err := matchOfficial(ctx, tx, a.BaseHost, proto)
	if err != nil {
		return err
	}
	source := enum.SourceRelay
	var endpointID *int64
	if om != nil {
		if om.Protocol != proto {
			return httpx.BadRequest("该地址命中官方端点表，协议固定为 " + enum.Protocol(om.Protocol).Code())
		}
		source, endpointID = enum.SourceOfficial, &om.ID
	}
	if _, err := tx.Exec(ctx, `UPDATE assets SET protocol = $2, source_tag = $3, endpoint_id = $4, updated_at = $5 WHERE id = $1`,
		a.ID, proto, source, endpointID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listings SET protocol = $2, source_tag = $3 WHERE asset_id = $1 AND status IN ($4, $5)`,
		a.ID, proto, source, enum.ListingDraft, enum.ListingRejected); err != nil {
		return err
	}
	_, err = enqueueProbe(ctx, tx, a.ID, a.SellerID, now)
	return err
}
