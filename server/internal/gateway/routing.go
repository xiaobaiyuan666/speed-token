package gateway

import (
	"context"
	"net/http"
	"sort"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

// 账号级路由偏好（routing_prefs、/buy/routing）：
//   - route_source「只用官方直连」（Key 级字段与 X-ST-Route 请求头也能设）；
//   - allow_overhead「允许附加提示词的挂牌」（只做账号级，没有 Key 级字段和请求头）。
// PUT 是部分更新：只改请求里出现的字段，两个都没有时 400。

// RoutingDTO 是 GET / PUT /api/console/buy/routing 的响应。
type RoutingDTO struct {
	RouteSource enum.RouteSource `json:"route_source"`
	// 智能路由是否可选附加提示词计入（buyer）的挂牌；默认 false。「模型@短码」指定不受限
	AllowOverhead bool `json:"allow_overhead"`
	// 只用自营挂牌（账号级）：智能路由只在自营挂牌（原厂货源与集中采购）里选，指定市场卖家挂牌 403
	SelfOnly bool `json:"self_only"`
	// 「当前有官方直连挂牌的模型：6 / 8」与打开开关时的二次确认（列出没有官方直连挂牌的模型）
	ModelsTotal           int            `json:"models_total"`
	ModelsWithOfficial    int            `json:"models_with_official"`
	ModelsWithoutOfficial []ModelBriefDT `json:"models_without_official"`
	// 有纯净计费（seller）挂牌的模型数，与没有的模型（不开 allow_overhead 时这些模型的智能路由会 503 no_clean_listing）
	ModelsWithClean    int            `json:"models_with_clean"`
	ModelsWithoutClean []ModelBriefDT `json:"models_without_clean"`
	// 有自营挂牌的模型数与没有的模型（开「只用自营挂牌」时这些模型会 503）
	ModelsWithSelf    int            `json:"models_with_self"`
	ModelsWithoutSelf []ModelBriefDT `json:"models_without_self"`
	// 顶部橙色提示：充值余额低于 min_balance、只剩赠送余额
	GiftOnly bool `json:"gift_only"`
	// 路由偏好补齐（账号级；null 项 = 没设，用默认）：卖家名单、单价上限、排序、只用不留存 / 不训练。Key 级见 /buy/keys/{id}/route-prefs
	Prefs apikey.RoutePrefsDTO `json:"prefs"`
	// 「折扣上限」的厂商行：当前有在售挂牌（不含本人、拦截名单）的模型所属厂商（模型目录 vendor 原值），
	// 模型多的在前；ref_models 是其中有官方参考价（受折扣上限约束）的模型数。
	Vendors []VendorDT `json:"vendors"`
}

// VendorDT 是折扣上限的一个厂商行。
type VendorDT struct {
	Vendor    string `json:"vendor"`
	Models    int    `json:"models"`
	RefModels int    `json:"ref_models"`
}

// ModelBriefDT 是模型的简要信息。
type ModelBriefDT struct {
	ModelCode   string `json:"model_code"`
	DisplayName string `json:"display_name"`
}

// routingReq 是部分更新：nil 表示不改。
type routingReq struct {
	RouteSource   *enum.RouteSource `json:"route_source"`
	AllowOverhead *bool             `json:"allow_overhead"`
	SelfOnly      *bool             `json:"self_only"`
	// 路由偏好补齐（部分更新：不出现不改，出现且为 null 清除回默认）
	apikey.PrefsInput
}

// AccountRouteSource 读账号级偏好（没有行时为 any）。apikey 等模块展示「账号已开启」时用。
func AccountRouteSource(ctx context.Context, q db.Querier, userID int64) (int16, error) {
	var rs int16
	err := q.QueryRow(ctx, `SELECT route_source FROM routing_prefs WHERE user_id = $1`, userID).Scan(&rs)
	if db.IsNoRows(err) {
		return enum.RouteAny, nil
	}
	return rs, err
}

// AccountSelfOnly 读账号级「只用自营挂牌」（没有行时为 false）。
func AccountSelfOnly(ctx context.Context, q db.Querier, userID int64) (bool, error) {
	var v bool
	err := q.QueryRow(ctx, `SELECT self_only FROM routing_prefs WHERE user_id = $1`, userID).Scan(&v)
	if db.IsNoRows(err) {
		return false, nil
	}
	return v, err
}

// AccountRoutingPrefs 读账号级两项偏好（没有行时为 any、false）。
func AccountRoutingPrefs(ctx context.Context, q db.Querier, userID int64) (routeSource int16, allowOverhead bool, err error) {
	err = q.QueryRow(ctx, `SELECT route_source, allow_overhead FROM routing_prefs WHERE user_id = $1`, userID).Scan(&routeSource, &allowOverhead)
	if db.IsNoRows(err) {
		return enum.RouteAny, false, nil
	}
	return routeSource, allowOverhead, err
}

func (g *Gateway) routingView(ctx context.Context, userID int64) (RoutingDTO, error) {
	rs, ao, err := AccountRoutingPrefs(ctx, g.db, userID)
	if err != nil {
		return RoutingDTO{}, err
	}
	so, err := AccountSelfOnly(ctx, g.db, userID)
	if err != nil {
		return RoutingDTO{}, err
	}
	out := RoutingDTO{RouteSource: enum.RouteSource(rs), AllowOverhead: ao, SelfOnly: so, ModelsWithoutOfficial: []ModelBriefDT{}, ModelsWithoutClean: []ModelBriefDT{},
		ModelsWithoutSelf: []ModelBriefDT{}}
	sn, err := g.snaps.Get(ctx)
	if err != nil {
		return RoutingDTO{}, err
	}
	sn, err = sn.quoted(ctx, g.db, g.now())
	if err != nil {
		return RoutingDTO{}, err
	}
	codes := make([]string, 0, len(sn.models))
	for c := range sn.models {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	out.ModelsTotal = len(codes)
	vidx := map[string]int{}
	out.Vendors = []VendorDT{}
	for _, code := range codes {
		has, clean, self, listed := false, false, false, false
		for _, l := range sn.byModel[code] {
			if l.OwnedBy(userID) || l.Blocked {
				continue
			}
			listed = true
			has = has || l.SourceTag == enum.SourceOfficial
			clean = clean || l.OverheadBearer != enum.OverheadBuyer
			self = self || l.SelfOperated
		}
		m := sn.models[code]
		brief := ModelBriefDT{ModelCode: code, DisplayName: m.DisplayName}
		if listed && m.Vendor != "" {
			i, ok := vidx[m.Vendor]
			if !ok {
				i = len(out.Vendors)
				vidx[m.Vendor] = i
				out.Vendors = append(out.Vendors, VendorDT{Vendor: m.Vendor})
			}
			out.Vendors[i].Models++
			if m.RefIn > 0 && m.RefOut > 0 {
				out.Vendors[i].RefModels++
			}
		}
		if has {
			out.ModelsWithOfficial++
		} else {
			out.ModelsWithoutOfficial = append(out.ModelsWithoutOfficial, brief)
		}
		if clean {
			out.ModelsWithClean++
		} else {
			out.ModelsWithoutClean = append(out.ModelsWithoutClean, brief)
		}
		if self {
			out.ModelsWithSelf++
		} else {
			out.ModelsWithoutSelf = append(out.ModelsWithoutSelf, brief)
		}
	}
	sort.SliceStable(out.Vendors, func(i, j int) bool {
		if out.Vendors[i].Models != out.Vendors[j].Models {
			return out.Vendors[i].Models > out.Vendors[j].Models
		}
		return out.Vendors[i].Vendor < out.Vendors[j].Vendor
	})
	var cash, gift int64
	err = g.db.QueryRow(ctx, `SELECT cash_refundable + cash_transferred, gift FROM wallets WHERE user_id = $1`, userID).Scan(&cash, &gift)
	if err != nil && !db.IsNoRows(err) {
		return RoutingDTO{}, err
	}
	out.GiftOnly = gift > 0 && cash < g.setInt(ctx, settings.MinBalance, 10_000)
	ap, err := apikey.AccountRoutePrefs(ctx, g.db, userID)
	if err != nil {
		return RoutingDTO{}, err
	}
	if out.Prefs, err = apikey.PrefsView(ctx, g.db, ap); err != nil {
		return RoutingDTO{}, err
	}
	return out, nil
}

func (g *Gateway) getRouting(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	v, err := g.routingView(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

func (g *Gateway) putRouting(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var req routingReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	if req.RouteSource == nil && req.AllowOverhead == nil && req.SelfOnly == nil && !req.PrefsInput.Any() {
		return httpx.BadRequest("至少传 route_source、allow_overhead、self_only 或一项路由偏好")
	}
	var rs *int16
	if req.RouteSource != nil {
		if !req.RouteSource.Valid() {
			return httpx.BadRequest("route_source 只能是 any 或 official_only")
		}
		v := int16(*req.RouteSource)
		rs = &v
	}
	// 基础字段和偏好在同一事务里更新，避免名单校验失败时已经写入其他设置。
	err := db.InTx(r.Context(), g.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `INSERT INTO routing_prefs (user_id, route_source, allow_overhead, self_only)
		VALUES ($1, COALESCE($2::smallint, $4::smallint), COALESCE($3::boolean, false), COALESCE($5::boolean, false))
		ON CONFLICT (user_id) DO UPDATE SET route_source = COALESCE($2::smallint, routing_prefs.route_source),
		       allow_overhead = COALESCE($3::boolean, routing_prefs.allow_overhead),
		       self_only = COALESCE($5::boolean, routing_prefs.self_only), updated_at = now()`,
			uid, rs, req.AllowOverhead, enum.RouteAny, req.SelfOnly); err != nil {
			return err
		}
		if !req.PrefsInput.Any() {
			return nil
		}
		var raw []byte
		if err := tx.QueryRow(r.Context(), `SELECT route_prefs FROM routing_prefs WHERE user_id = $1 FOR UPDATE`, uid).Scan(&raw); err != nil {
			return err
		}
		next, err := apikey.ApplyPrefsInput(r.Context(), tx, uid, apikey.ParseRoutePrefs(raw), req.PrefsInput)
		if err != nil {
			return err
		}
		return apikey.SaveAccountRoutePrefs(r.Context(), tx, uid, next)
	})
	if err != nil {
		return err
	}
	v, err := g.routingView(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

// getRoutingSellers 是 GET /api/console/buy/routing/sellers：最近 30 天用过的卖家（按资产所有者合并），
// 卖家名单从这里或模型详情报价表挑。不返回卖家 ID，ref 是那个卖家的一个挂牌短码。
func (g *Gateway) getRoutingSellers(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	list, err := apikey.RecentSellers(r.Context(), g.db, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": list})
	return nil
}
