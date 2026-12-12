package asset

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 上游平台的增删改查（实施细则 4.1）。

// registerPlatforms 注册上游平台、导入、平台级操作、分组成本与超管读取的接口（module.go 追加一行调用）。
func registerPlatforms(r *app.Router, d *app.Deps) {
	r.Console("GET /api/console/sell/platforms", listPlatforms(d))
	r.Seller("POST /api/console/sell/platforms", createPlatform(d))
	r.Console("GET /api/console/sell/platforms/{id}", platformDetail(d))
	r.Seller("PATCH /api/console/sell/platforms/{id}", patchPlatform(d))
	r.Seller("DELETE /api/console/sell/platforms/{id}", deletePlatform(d))
	r.Seller("POST /api/console/sell/platforms/{id}/reprice", repricePlatform(d))
	r.Seller("POST /api/console/sell/platforms/{id}/pause", pausePlatform(d))
	r.Seller("POST /api/console/sell/platforms/{id}/resume", resumePlatform(d))
	r.Seller("PUT /api/console/sell/platforms/{id}/base", changePlatformBase(d))

	// 导入（方式 A 粘贴 Key、方式 B 读分组并建 Key、预览、提交）
	r.Seller("POST /api/console/sell/platforms/{id}/groups", addGroupsByKey(d))
	r.Seller("POST /api/console/sell/platforms/{id}/groups/read", readGroups(d))
	r.Seller("POST /api/console/sell/platforms/{id}/groups/from-upstream", addGroupsFromUpstream(d))
	r.Console("GET /api/console/sell/platforms/{id}/import-preview", importPreview(d))
	r.Seller("PUT /api/console/sell/platforms/{id}/model-map", putModelMap(d))
	r.Seller("POST /api/console/sell/platforms/{id}/submit", submitImport(d))

	// 分组成本
	r.Console("GET /api/console/sell/assets/{id}/cost", assetCost(d))
	r.Console("GET /api/console/sell/assets/{id}/cost-history", assetCostHistory(d))
	r.Seller("PUT /api/console/sell/assets/{id}/cost", setAssetCost(d))
	r.Seller("PUT /api/console/sell/assets/{id}/cost-markup", setCostMarkup(d))
	r.Seller("POST /api/console/sell/assets/{id}/cost/ack-anomaly", ackCostAnomaly(d))
	r.Seller("POST /api/console/sell/assets/{id}/cost/apply-suggestion", applySuggestion(d))
	r.Seller("PUT /api/console/sell/listings/{id}/follow-upstream", setFollowUpstream(d))

	// 超管读取（运营、财务 403）
	r.Admin("GET /api/admin/assets/{id}/upstream-cost", app.SuperOnly, adminUpstreamCost(d))
	// 管理端「上游平台」只读页（平台自己的货源）
	registerPlatformAdmin(r, d)
}

// GET /api/console/sell/platforms
func listPlatforms(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		rows, err := d.DB.Query(ctx, `SELECT `+platformCols+` FROM supplier_platforms WHERE seller_id = $1 AND deleted_at IS NULL ORDER BY created_at DESC, id DESC`,
			uidOf(ctx))
		if err != nil {
			return err
		}
		var ps []*Platform
		for rows.Next() {
			p, err := scanPlatform(rows)
			if err != nil {
				rows.Close()
				return err
			}
			ps = append(ps, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out := []PlatformDTO{}
		for _, p := range ps {
			o, err := buildPlatformDTO(ctx, d, d.DB, p)
			if err != nil {
				return err
			}
			out = append(out, o)
		}
		httpx.OK(w, map[string]any{"items": out})
		return nil
	})
}

// parseFx 解析充值汇率：> 0、≤ 100、最多 6 位小数。
func parseFx(s string) (int64, error) {
	v, err := upcost.ParseDecimal(s, upcost.Unit)
	if err != nil || v <= 0 || v > 100*upcost.Unit {
		return 0, httpx.BadRequest("充值汇率须大于 0、不超过 100，最多 6 位小数")
	}
	return v, nil
}

// parseMarkup 解析加价比例（百分数）：0～1000、最多 4 位小数。
func parseMarkup(s string) (int64, error) {
	v, err := upcost.ParseDecimal(s, markupScale)
	if err != nil || v < 0 || v > 1000*markupScale {
		return 0, httpx.BadRequest("加价比例取 0～1000（%），最多 4 位小数")
	}
	return v, nil
}

func checkPlatformName(name string) error {
	if msg := CheckName(name); msg != "" {
		return httpx.BadRequest(strings.Replace(msg, "资产名称", "平台名称", 1))
	}
	return nil
}

type createPlatformReq struct {
	Name          string  `json:"name"`
	BaseURL       string  `json:"base_url"`
	UseProxy      bool    `json:"use_proxy"`
	PlatformType  *string `json:"platform_type"`
	RechargeFx    string  `json:"recharge_fx"`
	MarkupPercent *string `json:"markup_percent"`
	SyncConsent   bool    `json:"sync_consent"`
	SyncMode      *string `json:"sync_mode"`
}

type createPlatformResp struct {
	Platform PlatformDTO  `json:"platform"`
	Detect   detectResult `json:"detect"`
}

// errPlatformExists 带上已有平台的 ID（409 正文另给 platform_id）。
type errPlatformExists struct{ id int64 }

func (e *errPlatformExists) Error() string { return "asset: 该平台已导入" }

// writePlatformExists 写 409：{"error":{"code":"conflict","message":…},"platform_id":"spl_x"}。
func writePlatformExists(w http.ResponseWriter, r *http.Request, id int64) {
	httpx.WriteJSON(w, http.StatusConflict, map[string]any{
		"error":       map[string]any{"code": httpx.CodeConflict, "message": "该平台已导入，请在平台详情里新增分组", "request_id": httpx.RequestID(r.Context())},
		"platform_id": ids.Format(ids.SupplierPlatform, id),
	})
}

// POST /api/console/sell/platforms：建平台草稿并识别平台类型。
func createPlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req createPlatformReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		req.Name = strings.TrimSpace(req.Name)
		if err := checkPlatformName(req.Name); err != nil {
			return err
		}
		ep, err := checkerFor(ctx, d).Check(ctx, strings.TrimSpace(req.BaseURL))
		if err != nil {
			return addrHTTP(ctx, d, uid, err)
		}
		fx, err := parseFx(req.RechargeFx)
		if err != nil {
			return err
		}
		if req.MarkupPercent == nil {
			return httpx.BadRequest("请填写加价比例")
		}
		markup, err := parseMarkup(*req.MarkupPercent)
		if err != nil {
			return err
		}
		mode := enum.SyncOff
		if req.SyncConsent {
			mode = enum.SyncAuto
		}
		if req.SyncMode != nil {
			if mode, err = enum.ParseSyncMode(*req.SyncMode); err != nil {
				return httpx.BadRequest("sync_mode 取 off、notify 或 auto")
			}
		}
		if !req.SyncConsent && mode != enum.SyncOff {
			return httpx.BadRequest("开启成本同步需先勾选授权")
		}
		ptype := enum.PlatformGeneric
		typed := req.PlatformType != nil && *req.PlatformType != ""
		if typed {
			if ptype, err = enum.ParsePlatformType(*req.PlatformType); err != nil {
				return httpx.BadRequest("platform_type 取 sub2api、newapi 或 generic")
			}
		}
		now := nowOf(d)
		id := ids.New()
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var dup int64
			err := tx.QueryRow(ctx, `SELECT id FROM supplier_platforms WHERE seller_id = $1 AND base_host = $2 AND base_port = $3 AND deleted_at IS NULL`,
				uid, ep.Host, ep.Port).Scan(&dup)
			if err == nil {
				return &errPlatformExists{id: dup}
			}
			if !db.IsNoRows(err) {
				return err
			}
			var consentAt *time.Time
			if req.SyncConsent {
				consentAt = &now
			}
			_, err = tx.Exec(ctx, `INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, base_port, platform_type, status,
				recharge_fx_ppm, markup_ppm, sync_consent_at, sync_mode, created_at, updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13)`,
				id, uid, req.Name, ep.BaseURL, ep.Host, ep.Port, ptype, enum.SupplierPlatformDraft, fx, markup, consentAt, mode, now)
			if db.IsUniqueViolation(err, "supplier_platforms_seller_host_uq") {
				return httpx.Conflict("该平台已导入，请在平台详情里新增分组")
			}
			if err != nil {
				return err
			}
			if err := signals.Record(ctx, tx, d.Hasher, uid, enum.SignalUpstreamHost, ep.Host, now); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.create", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, id),
				After: map[string]any{"name": req.Name, "base_url": ep.BaseURL, "platform_type": enum.PlatformType(ptype).Code(), "use_proxy": req.UseProxy,
					"recharge_fx": upcost.FormatDecimal(fx, upcost.Unit), "markup_percent": upcost.FormatDecimal(markup, markupScale),
					"sync_mode": enum.SyncMode(mode).Code(), "sync_consent": req.SyncConsent}})
		})
		var pe *errPlatformExists
		if errors.As(err, &pe) {
			writePlatformExists(w, r, pe.id)
			return nil
		}
		if err != nil {
			return err
		}
		var det detectResult
		// 识别：卖家选了出站代理（只能经代理访问）或手动指定了类型时跳过（第 0 节第 4 条）
		if !typed && !req.UseProxy {
			p, err := getPlatform(ctx, d.DB, id, uid, false)
			if err != nil {
				return err
			}
			t, msg := detectPlatform(ctx, d, p)
			if msg != "" {
				det.Error = &msg
			}
			if t != ptype {
				ptype = t
				if _, err := d.DB.Exec(ctx, `UPDATE supplier_platforms SET platform_type = $2, updated_at = $3 WHERE id = $1`, id, t, nowOf(d)); err != nil {
					return err
				}
			}
		}
		p, err := getPlatform(ctx, d.DB, id, uid, false)
		if err != nil {
			return err
		}
		dto, err := buildPlatformDTO(ctx, d, d.DB, p)
		if err != nil {
			return err
		}
		det.PlatformType = enum.PlatformType(ptype)
		det.GroupReadSupported = ptype == enum.PlatformSub2API && !req.UseProxy && !p.HasProxy()
		httpx.OK(w, createPlatformResp{Platform: dto, Detect: det})
		return nil
	})
}

// ---- 详情 ----

type platformSummary struct {
	Orders24h  int64  `json:"orders_24h"`
	Success24h *int64 `json:"success_rate_24h_ppm"`
}

type platformBalance struct {
	State     string     `json:"state"` // ok / unknown / unlimited
	USDNano   *int64     `json:"usd_nano"`
	CNYMicros *int64     `json:"cny_micros"`
	CheckedAt *time.Time `json:"checked_at"`
	HoursLeft *int64     `json:"hours_left"`
	AlertNano *int64     `json:"alert_usd_nano"`
}

type groupListingCounts struct {
	Total     int `json:"total"`
	Listed    int `json:"listed"`
	Verifying int `json:"verifying"`
	Paused    int `json:"paused"`
	Following int `json:"following"`
	Rejected  int `json:"rejected"` // 验真未通过（驳回）的挂牌数；不计入 total 等原有字段
}

type groupQuota struct {
	LimitNano     *int64     `json:"limit_usd_nano"`
	RemainingNano *int64     `json:"remaining_usd_nano"`
	CheckedAt     *time.Time `json:"checked_at"`
}

type lastChangeDTO struct {
	ID          string    `json:"id"`
	ConfirmedAt time.Time `json:"confirmed_at"`
	OldMultPPM  *int64    `json:"old_mult_ppm"`
	NewMultPPM  int64     `json:"new_mult_ppm"`
}

type platformGroupDTO struct {
	AssetID      string             `json:"asset_id"`
	GroupName    string             `json:"group_name"`
	GroupNote    *string            `json:"group_note"`
	Protocol     enum.Protocol      `json:"protocol"`
	Mult         multView           `json:"mult"`
	Listings     groupListingCounts `json:"listings"`
	Success24h   *int64             `json:"success_rate_24h_ppm"`
	OverheadIn   *int64             `json:"overhead_in_tokens"`
	MinMarginPPM *int64             `json:"min_margin_ppm"`
	Loss         bool               `json:"loss"`
	NeedSeller   int                `json:"need_seller"`
	Quota        *groupQuota        `json:"quota"`
	LastChange   *lastChangeDTO     `json:"last_change"`
}

type platformDetailResp struct {
	Platform PlatformDTO        `json:"platform"`
	Summary  platformSummary    `json:"summary"`
	Balance  platformBalance    `json:"balance"`
	Groups   []platformGroupDTO `json:"groups"`
}

// GET /api/console/sell/platforms/{id}
func platformDetail(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uidOf(ctx), false)
		if err != nil {
			return err
		}
		out, err := loadPlatformDetail(ctx, d, p)
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

func loadPlatformDetail(ctx context.Context, d *app.Deps, p *Platform) (*platformDetailResp, error) {
	q := d.DB
	now := nowOf(d)
	dto, err := buildPlatformDTO(ctx, d, q, p)
	if err != nil {
		return nil, err
	}
	out := &platformDetailResp{Platform: dto, Groups: []platformGroupDTO{}}
	since := now.Add(-24 * time.Hour)
	var req, ok int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(s.req_n), 0), COALESCE(sum(s.success_n), 0) FROM listing_stats_5m s
		JOIN listings l ON l.id = s.listing_id JOIN assets a ON a.id = l.asset_id
		WHERE a.platform_id = $1 AND l.po_item_id IS NULL AND s.bucket_start >= $2`, p.ID, since).Scan(&req, &ok); err != nil {
		return nil, err
	}
	out.Summary.Orders24h, out.Summary.Success24h = req, ratePPM(ok, req)
	out.Balance = platformBalance{State: "unknown", CheckedAt: p.BalanceCheckedAt, AlertNano: p.BalanceAlertNano}
	switch {
	case p.BalanceNano != nil:
		out.Balance.State = "ok"
		out.Balance.USDNano = p.BalanceNano
		cny := nanoUSDToCNYMicros(*p.BalanceNano, p.FxPPM)
		out.Balance.CNYMicros = &cny
	case p.BalanceCheckedAt != nil && p.BalanceKeyAssetID != nil:
		out.Balance.State = "unlimited" // 读到过但上游返回负数（不限额），sync_poll 写 NULL
	}
	w := pricing.CompositeWeights(ctx, d.Settings)
	alertPPM := settingInt(ctx, d.Settings, "upstream_loss_alert_margin_ppm", 20_000)
	var cost24h big.Int // 平台下全部挂牌近 24 小时我方用量 × 各自成本（微元 × 1e6）
	aids, err := platformAssets(ctx, q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, aid := range aids {
		g, err := loadGroupRow(ctx, q, aid, now)
		if err != nil {
			return nil, err
		}
		us, err := pricing.LoadUpstreamCostsByAsset(ctx, q, aid, now)
		if err != nil && !errors.Is(err, pricing.ErrNotUpstream) {
			return nil, err
		}
		for _, u := range us {
			if u.POItem {
				continue
			}
			mix, err := listingMix(ctx, q, u.ListingID, since)
			if err != nil {
				return nil, err
			}
			if u.Cost.Known() {
				addCost(&cost24h, mix, u.Cost, u.CacheSupported)
			}
			if u.Current == nil || (u.Status != enum.ListingListed && u.Status != enum.ListingPaused) {
				continue
			}
			l := upcost.CheckLoss(pricing.Price4Of(u.Current.Prices), u.Cost, u.FeePPM, mix, w.In, w.Out, u.CacheSupported, alertPPM, 0, 0)
			if !l.Known {
				continue
			}
			if g.MinMarginPPM == nil || l.MarginPPM < *g.MinMarginPPM {
				m := l.MarginPPM
				g.MinMarginPPM = &m
			}
			if l.Alert {
				g.Loss = true
			}
		}
		out.Groups = append(out.Groups, *g)
	}
	if p.BalanceNano != nil && *p.BalanceNano > 0 && cost24h.Sign() > 0 && p.FxPPM > 0 {
		// 预计可用时长 = 余额（美元）÷（近 24 小时成本折美元 ÷ 24）（第 0 节第 11 条）。
		// cost24h 是 Σ token × 成本（微元 / 百万 token）= 微元 × 1e6；折纳美元 = cost24h × 1e3 ÷ fx_ppm，
		// 所以 hours = balance_nano × 24 × fx_ppm ÷ (cost24h × 1e3)（向下取整）
		num := new(big.Int).Mul(big.NewInt(*p.BalanceNano), big.NewInt(24))
		num.Mul(num, big.NewInt(p.FxPPM))
		den := new(big.Int).Mul(&cost24h, big.NewInt(1_000))
		h := new(big.Int).Quo(num, den)
		if h.IsInt64() {
			v := h.Int64()
			out.Balance.HoursLeft = &v
		}
	}
	return out, nil
}

// nanoUSDToCNYMicros 把纳美元按充值汇率折成人民币微元：nano × fx_ppm ÷ 1e9（向下取整）。
func nanoUSDToCNYMicros(nano, fxPPM int64) int64 {
	v := new(big.Int).Mul(big.NewInt(nano), big.NewInt(fxPPM))
	v.Quo(v, big.NewInt(1_000_000_000))
	if !v.IsInt64() {
		return 0
	}
	return v.Int64()
}

func ratePPM(ok, n int64) *int64 {
	if n <= 0 {
		return nil
	}
	v := ok * 1_000_000 / n
	return &v
}

// listingMix 读挂牌近 24 小时我方 token 数（usage_hourly）。
func listingMix(ctx context.Context, q db.Querier, listingID int64, since time.Time) (upcost.Mix, error) {
	var m upcost.Mix
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(in_tokens), 0)::bigint, COALESCE(sum(out_tokens), 0)::bigint, COALESCE(sum(cache_read_tokens), 0)::bigint,
		COALESCE(sum(cache_write_tokens), 0)::bigint FROM usage_hourly WHERE listing_id = $1 AND bucket_start >= $2`, listingID, since).
		Scan(&m.In, &m.Out, &m.CacheRead, &m.CacheWrite)
	return m, err
}

// addCost 累加 Σ token × 成本；挂牌不支持缓存时缓存 token 按输入成本计；缓存成本未知时也按输入成本计。
func addCost(sum *big.Int, m upcost.Mix, c upcost.Cost4, cacheSupported bool) {
	cr, cw := *c.In, *c.In
	if cacheSupported && c.CacheKnown() {
		cr, cw = *c.CacheRead, *c.CacheWrite
	}
	for _, x := range [][2]int64{{m.In, *c.In}, {m.Out, *c.Out}, {m.CacheRead, cr}, {m.CacheWrite, cw}} {
		sum.Add(sum, new(big.Int).Mul(big.NewInt(x[0]), big.NewInt(x[1])))
	}
}

// loadGroupRow 读平台详情里一个分组的行（倍率、挂牌计数、24 小时成功率、开销、额度、最近一次变动）。
func loadGroupRow(ctx context.Context, q db.Querier, aid int64, now time.Time) (*platformGroupDTO, error) {
	g := &platformGroupDTO{AssetID: ids.Format(ids.Asset, aid)}
	var proto int16
	var groupName *string
	var ql, qr *int64
	var qat *time.Time
	if err := q.QueryRow(ctx, `SELECT group_name, group_note, protocol, quota_limit_nano, quota_remaining_nano, sync_obs_at FROM assets WHERE id = $1`, aid).
		Scan(&groupName, &g.GroupNote, &proto, &ql, &qr, &qat); err != nil {
		return nil, err
	}
	if groupName != nil {
		g.GroupName = *groupName
	}
	g.Protocol = enum.Protocol(proto)
	mv, err := loadMultView(ctx, q, aid)
	if err != nil {
		return nil, err
	}
	g.Mult = mv
	if ql != nil || qr != nil {
		g.Quota = &groupQuota{LimitNano: ql, RemainingNano: qr, CheckedAt: qat}
	}
	// total 等原有字段口径不变（在售、验真中含待审、暂停、草稿）；rejected 单独计数
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status <> $7)::int, count(*) FILTER (WHERE status = $2)::int, count(*) FILTER (WHERE status IN ($3, $4))::int,
		count(*) FILTER (WHERE status = $5)::int, count(*) FILTER (WHERE follow_upstream_cost AND status IN ($2, $3, $4, $5))::int,
		max(overhead_in_tokens) FILTER (WHERE status <> $7), count(*) FILTER (WHERE status = $7)::int
		FROM listings WHERE asset_id = $1 AND po_item_id IS NULL AND status IN ($2, $3, $4, $5, $6, $7)`,
		aid, enum.ListingListed, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingPaused, enum.ListingDraft, enum.ListingRejected).
		Scan(&g.Listings.Total, &g.Listings.Listed, &g.Listings.Verifying, &g.Listings.Paused, &g.Listings.Following, &g.OverheadIn, &g.Listings.Rejected); err != nil {
		return nil, err
	}
	var req, ok int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(s.req_n), 0), COALESCE(sum(s.success_n), 0) FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id
		WHERE l.asset_id = $1 AND l.po_item_id IS NULL AND s.bucket_start >= $2`, aid, now.Add(-24*time.Hour)).Scan(&req, &ok); err != nil {
		return nil, err
	}
	g.Success24h = ratePPM(ok, req)
	var lc lastChangeDTO
	var lcID int64
	err = q.QueryRow(ctx, `SELECT id, confirmed_at, old_mult_ppm, new_mult_ppm FROM upstream_cost_changes WHERE asset_id = $1 ORDER BY confirmed_at DESC, id DESC LIMIT 1`, aid).
		Scan(&lcID, &lc.ConfirmedAt, &lc.OldMultPPM, &lc.NewMultPPM)
	switch {
	case err == nil:
		lc.ID = ids.Format(ids.UpstreamCostChange, lcID)
		g.LastChange = &lc
		// 待卖家确认：最近一条变动里 action = need_seller 的挂牌数（B2 写 results）
		var raw []byte
		if err := q.QueryRow(ctx, `SELECT results FROM upstream_cost_changes WHERE id = $1`, lcID).Scan(&raw); err == nil {
			var rs []struct {
				Action string `json:"action"`
			}
			if json.Unmarshal(raw, &rs) == nil {
				for _, x := range rs {
					if x.Action == "need_seller" {
						g.NeedSeller++
					}
				}
			}
		}
	case !db.IsNoRows(err):
		return nil, err
	}
	return g, nil
}

// ---- 修改 ----

type patchPlatformReq struct {
	Name              *string         `json:"name"`
	RechargeFx        *string         `json:"recharge_fx"`
	MarkupPercent     *string         `json:"markup_percent"`
	SyncMode          *string         `json:"sync_mode"`
	SyncConsent       *bool           `json:"sync_consent"`
	PauseOnLoss       *bool           `json:"pause_on_loss"`
	BalanceAlertUSD   json.RawMessage `json:"balance_alert_usd"`
	BalanceKeyAssetID *string         `json:"balance_key_asset_id"`
	PlatformType      *string         `json:"platform_type"`
}

type repriceRow struct {
	ListingID       string           `json:"listing_id"`
	ModelCode       string           `json:"model_code"`
	GroupName       string           `json:"group_name"`
	Current         *price4DTO       `json:"current"`
	Target          *price4DTO       `json:"target"`
	Kind            string           `json:"kind"` // decrease / increase / same / unknown
	Capped          []string         `json:"capped"`
	BelowFloor      bool             `json:"below_floor"`
	CacheKnown      bool             `json:"cache_known"`
	ChangesLeft     int64            `json:"changes_left"`
	PendingIncrease *pendingIncrease `json:"pending_increase"`
}

type patchPlatformResp struct {
	Platform       PlatformDTO  `json:"platform"`
	RepricePreview []repriceRow `json:"reprice_preview"`
	FeeRatePPM     int64        `json:"fee_rate_ppm"`
}

// PATCH /api/console/sell/platforms/{id}：只写平台；汇率或加价变了时响应带改价预览（卖家另调 reprice 逐个提交）。
func patchPlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req patchPlatformReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		now := nowOf(d)
		var resp patchPlatformResp
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			p, err := platformFromPath(ctx, tx, r.PathValue("id"), uid, true)
			if err != nil {
				return err
			}
			before := platformAuditView(p)
			np := *p
			if req.Name != nil {
				np.Name = strings.TrimSpace(*req.Name)
				if err := checkPlatformName(np.Name); err != nil {
					return err
				}
			}
			if req.RechargeFx != nil {
				if np.FxPPM, err = parseFx(*req.RechargeFx); err != nil {
					return err
				}
			}
			if req.MarkupPercent != nil {
				if np.MarkupPPM, err = parseMarkup(*req.MarkupPercent); err != nil {
					return err
				}
			}
			if req.SyncConsent != nil {
				if *req.SyncConsent {
					if np.SyncConsentAt == nil {
						np.SyncConsentAt = &now
					}
				} else {
					np.SyncConsentAt, np.SyncMode = nil, enum.SyncOff
				}
			}
			if req.SyncMode != nil {
				m, err := enum.ParseSyncMode(*req.SyncMode)
				if err != nil {
					return httpx.BadRequest("sync_mode 取 off、notify 或 auto")
				}
				if req.SyncConsent != nil && !*req.SyncConsent && m != enum.SyncOff {
					return httpx.BadRequest("开启成本同步需先勾选授权")
				}
				np.SyncMode = m
			}
			if np.SyncMode != enum.SyncOff && np.SyncConsentAt == nil {
				return httpx.BadRequest("开启成本同步需先勾选授权")
			}
			if req.PauseOnLoss != nil {
				np.PauseOnLoss = *req.PauseOnLoss
			}
			if s := strings.TrimSpace(string(req.BalanceAlertUSD)); s != "" {
				if s == "null" {
					np.BalanceAlertNano = nil
				} else {
					var v string
					if json.Unmarshal(req.BalanceAlertUSD, &v) != nil {
						return httpx.BadRequest("余额提醒线写成美元十进制字符串，如 \"50\"")
					}
					n, err := upcost.ParseDecimal(v, 1_000_000_000)
					if err != nil || n > 1_000_000*1_000_000_000 {
						return httpx.BadRequest("余额提醒线须为非负金额（美元），最多 9 位小数，不超过 100 万")
					}
					np.BalanceAlertNano = &n
				}
			}
			if req.BalanceKeyAssetID != nil {
				aid, err := ids.Parse(ids.Asset, *req.BalanceKeyAssetID)
				if err != nil {
					return httpx.BadRequest("balance_key_asset_id 须是本平台的分组")
				}
				var okp bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assets WHERE id = $1 AND platform_id = $2 AND deleted_at IS NULL)`, aid, p.ID).Scan(&okp); err != nil {
					return err
				}
				if !okp {
					return httpx.BadRequest("balance_key_asset_id 须是本平台的分组")
				}
				np.BalanceKeyAssetID = &aid
			}
			if req.PlatformType != nil {
				t, err := enum.ParsePlatformType(*req.PlatformType)
				if err != nil {
					return httpx.BadRequest("platform_type 取 sub2api、newapi 或 generic")
				}
				np.Type = t
			}
			balanceChanged := (p.BalanceKeyAssetID == nil) != (np.BalanceKeyAssetID == nil) ||
				(p.BalanceKeyAssetID != nil && np.BalanceKeyAssetID != nil && *p.BalanceKeyAssetID != *np.BalanceKeyAssetID)
			if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET name = $2, recharge_fx_ppm = $3, markup_ppm = $4, sync_consent_at = $5, sync_mode = $6,
				pause_on_loss = $7, balance_alert_nano = $8, balance_key_asset_id = $9, platform_type = $10, updated_at = $11,
				balance_nano = CASE WHEN $12 THEN NULL ELSE balance_nano END, balance_checked_at = CASE WHEN $12 THEN NULL ELSE balance_checked_at END
				WHERE id = $1`, p.ID, np.Name, np.FxPPM, np.MarkupPPM, np.SyncConsentAt, np.SyncMode, np.PauseOnLoss, np.BalanceAlertNano,
				np.BalanceKeyAssetID, np.Type, now, balanceChanged); err != nil {
				return err
			}
			np.UpdatedAt = now
			if err := audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.update", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, p.ID),
				Before: before, After: platformAuditView(&np)}); err != nil {
				return err
			}
			if np.FxPPM != p.FxPPM || np.MarkupPPM != p.MarkupPPM {
				rows, err := repricePreview(ctx, d, tx, p.ID, now)
				if err != nil {
					return err
				}
				resp.RepricePreview = rows
			}
			fresh, err := getPlatform(ctx, tx, p.ID, uid, false)
			if err != nil {
				return err
			}
			resp.Platform, err = buildPlatformDTO(ctx, d, tx, fresh)
			resp.FeeRatePPM = resp.Platform.FeeRatePPM
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// platformAuditView 是平台审计里记的卖家填写字段（不含余额等读到的值）。
func platformAuditView(p *Platform) map[string]any {
	return map[string]any{"name": p.Name, "recharge_fx": upcost.FormatDecimal(p.FxPPM, upcost.Unit), "markup_percent": upcost.FormatDecimal(p.MarkupPPM, markupScale),
		"sync_mode": enum.SyncMode(p.SyncMode).Code(), "sync_consent": p.SyncConsentAt != nil, "pause_on_loss": p.PauseOnLoss,
		"balance_alert_usd_nano": p.BalanceAlertNano, "balance_key_asset_id": fmtIDPtr(ids.Asset, p.BalanceKeyAssetID),
		"platform_type": enum.PlatformType(p.Type).Code()}
}

// repricePreview 按平台当前的汇率与加价，列出平台下在售、暂停挂牌的目标价（已在同一事务里写入新值后调用）。
func repricePreview(ctx context.Context, d *app.Deps, q db.Querier, platformID int64, now time.Time) ([]repriceRow, error) {
	aids, err := platformAssets(ctx, q, platformID)
	if err != nil {
		return nil, err
	}
	out := []repriceRow{}
	for _, aid := range aids {
		var gname string
		if err := q.QueryRow(ctx, `SELECT COALESCE(group_name, '') FROM assets WHERE id = $1`, aid).Scan(&gname); err != nil {
			return nil, err
		}
		us, err := pricing.LoadUpstreamCostsByAsset(ctx, q, aid, now)
		if err != nil {
			return nil, err
		}
		for _, u := range us {
			if u.POItem || (u.Status != enum.ListingListed && u.Status != enum.ListingPaused) || u.Current == nil {
				continue
			}
			row := repriceRow{ListingID: ids.Format(ids.Listing, u.ListingID), ModelCode: u.ModelCode, GroupName: gname,
				Current: price4Ptr(pricing.Price4Of(u.Current.Prices)), Kind: "unknown", Capped: []string{}, CacheKnown: u.Target.CacheKnown}
			if row.ChangesLeft, err = pricing.ChangesLeft(ctx, q, d.Settings, u.ListingID, now); err != nil {
				return nil, err
			}
			row.PendingIncrease = pendingIncreaseOf(u.Scheduled)
			if in, ok := pricing.SuggestedInput(u); ok {
				if tp, ok := checkedPrices(ctx, q, u.ModelCode, in); ok {
					row.Target = price4Ptr(tp)
					row.Kind = priceKind(tp, pricing.Price4Of(u.Current.Prices))
					row.Capped, row.BelowFloor = u.Target.Capped, u.BelowFloor
				}
			}
			out = append(out, row)
		}
	}
	return out, nil
}

// checkedPrices 把 PriceInput 过一遍 pricing.Validate（缓存价按不支持缓存时存成输入价等规则），返回最终四项。不合法返回 false。
func checkedPrices(ctx context.Context, q db.Querier, code string, in pricing.PriceInput) (upcost.Price4, bool) {
	m, err := pricing.LoadModel(ctx, q, code)
	if err != nil {
		return upcost.Price4{}, false
	}
	c, err := pricing.Validate(m, in)
	if err != nil {
		return upcost.Price4{}, false
	}
	return pricing.Price4Of(c.Prices), true
}

func priceKind(target, cur upcost.Price4) string {
	switch {
	case target == cur:
		return "same"
	case target.In > cur.In || target.Out > cur.Out || target.CacheRead > cur.CacheRead || target.CacheWrite > cur.CacheWrite:
		return "increase"
	}
	return "decrease"
}

// ---- 删除 ----

// DELETE /api/console/sell/platforms/{id}：平台下没有验真中、待审、在售、暂停的挂牌时软删除；分组资产与平台解除关联（成本页签随之不再显示）。
func deletePlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		now := nowOf(d)
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			p, err := platformFromPath(ctx, tx, r.PathValue("id"), uid, true)
			if err != nil {
				return err
			}
			var live int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM listings l JOIN assets a ON a.id = l.asset_id
				WHERE a.platform_id = $1 AND l.status IN ($2, $3, $4, $5)`, p.ID,
				enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused).Scan(&live); err != nil {
				return err
			}
			if live > 0 {
				return httpx.Conflict("平台下还有验真中、待审、在售或暂停的挂牌")
			}
			if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET balance_key_asset_id = NULL, sync_mode = 0, deleted_at = $2, updated_at = $2 WHERE id = $1`, p.ID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET platform_id = NULL, updated_at = $2 WHERE platform_id = $1`, p.ID, now); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.delete", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, p.ID),
				Before: platformAuditView(p)})
		})
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
