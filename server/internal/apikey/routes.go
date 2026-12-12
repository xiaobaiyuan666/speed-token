package apikey

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// Key 安全与「高级：自定义路由」。
//
//   - IP 白名单 ip_allowlist：IPv4 / IPv6 地址或 CIDR，最多 50 条；规范化后存（主机位清零，IPv4 映射的 IPv6 折回 IPv4），不接受 /0。
//   - 单 Key 并发上限 max_concurrency：1–1000；与账号级余额并发同时生效（取更严）。
//   - 自定义路由 custom_routes：按模型选若干挂牌，设优先级（1–10，小的先用）与权重（1–100）。同优先级按权重分流，失败按优先级降级；
//     fallback = smart（默认）时自定义挂牌都不可用或都失败后回落平台智能路由，none 时直接报错。不配置的模型走平台智能路由。
//
// 都在网关执行（gateway 在鉴权那一次查询里读出，挂牌状态看网关内存快照）；本文件只做校验、存储与展示。

// 上限。
const (
	MaxAllowlist       = 50
	MaxConcurrencyCap  = 1000
	MaxRouteModels     = 20
	MaxRouteTargets    = 10
	MaxRoutePriority   = 10
	MaxRouteWeight     = 100
	DefaultRouteWeight = 100

	RouteFallbackSmart = "smart" // 自定义挂牌都不可用 / 都失败后回落平台智能路由（默认）
	RouteFallbackNone  = "none"  // 不回落：直接 503 / 返回最后一次的错误
)

// RouteTarget 是自定义路由里的一个挂牌（api_keys.custom_routes 的存储形状）。
type RouteTarget struct {
	ListingID int64 `json:"listing_id"`
	Priority  int   `json:"priority"`
	Weight    int   `json:"weight"`
}

// RouteModel 是一个模型的自定义路由。
type RouteModel struct {
	Model    string        `json:"model"`
	Fallback string        `json:"fallback"`
	Targets  []RouteTarget `json:"targets"`
	// FallbackModels 是跨模型回退链：本模型没有可用挂牌、或都试过仍是可重试的失败时，按顺序换这 1～2 个模型
	// （同类型、在 Key 的可用模型范围内；同样受路由偏好约束），响应头 X-ST-Model-Fallback 写实际模型，按实际模型与挂牌计费。
	// Targets 可以为空（只配回退链、本模型照常走智能路由）。
	FallbackModels []string `json:"fallback_models,omitempty"`
}

// FallbackSmart 报告失败或不可用后是否回落平台智能路由（空值按 smart）。
func (m *RouteModel) FallbackSmart() bool { return m.Fallback != RouteFallbackNone }

// ParseRoutes 解析 api_keys.custom_routes（网关每次请求读出后调用；NULL / 空数组返回 nil）。
// 同一模型出现多次时以最后一次为准（apikey 写入时已去重）。
func ParseRoutes(raw []byte) (map[string]*RouteModel, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var in []RouteModel
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]*RouteModel, len(in))
	for i := range in {
		m := in[i]
		out[m.Model] = &m
	}
	return out, nil
}

// NormalizeAllowlist 校验并规范化 IP 白名单；空列表返回 nil（不限）。
func NormalizeAllowlist(in []string) ([]netip.Prefix, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := map[netip.Prefix]bool{}
	var out []netip.Prefix
	for _, s := range in {
		if strings.TrimSpace(s) == "" {
			continue
		}
		p, err := httpx.ParseIPPrefix(s)
		if err != nil {
			return nil, httpx.BadRequest("IP 白名单：" + err.Error())
		}
		if p.Bits() == 0 {
			return nil, httpx.BadRequest("IP 白名单不能写 " + strings.TrimSpace(s) + "（等于不限）；不限制请清空白名单")
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) > MaxAllowlist {
		return nil, httpx.BadRequest(fmt.Sprintf("IP 白名单最多 %d 条", MaxAllowlist))
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func allowlistStrings(p []netip.Prefix) []string {
	if len(p) == 0 {
		return nil
	}
	out := make([]string, 0, len(p))
	for _, x := range p {
		if x.Bits() == x.Addr().BitLen() {
			out = append(out, x.Addr().String()) // 单个地址不带 /32、/128
		} else {
			out = append(out, x.String())
		}
	}
	return out
}

func validConcurrency(p *int32) error {
	if p != nil && (*p < 1 || *p > MaxConcurrencyCap) {
		return httpx.BadRequest(fmt.Sprintf("单 Key 并发上限只能是 1–%d，或 null 表示不单独限制", MaxConcurrencyCap))
	}
	return nil
}

// ---- 自定义路由的读写 ----

type routeTargetReq struct {
	Listing  string `json:"listing"` // 挂牌 ID（lst_…）或 6 位短码
	Priority *int   `json:"priority"`
	Weight   *int   `json:"weight"`
}

type routeModelReq struct {
	ModelCode      string           `json:"model_code"`
	Fallback       string           `json:"fallback"`
	Targets        []routeTargetReq `json:"targets"`
	FallbackModels []string         `json:"fallback_models"` // 备用模型（最多 2 个）
}

type routesReq struct {
	Routes []routeModelReq `json:"routes"`
}

// listingRow 是校验与展示要用的挂牌信息（只读 listings、listing_prices、seller_profiles、seller_grades、gateway_blocklist）。
type listingRow struct {
	ID             int64
	ShortCode      string
	ModelCode      string
	SellerID       int64
	OwnerID        int64
	RouteSellerID  int64 // 排除卖家用的「路由卖家」（RouteSellerSQL）
	Status         int16
	SourceTag      int16
	Protocol       int16
	SelfOperated   bool
	OverheadBearer int16
	Blocked        bool
	PriceIn        *int64
	PriceOut       *int64
	Grade          *int16
}

func loadListings(ctx context.Context, q db.Querier, idList []int64, shorts []string) (map[int64]*listingRow, map[string]*listingRow, error) {
	rows, err := q.Query(ctx, `
		SELECT l.id, l.short_code, l.model_code, l.seller_id, COALESCE(a.seller_id, l.seller_id), `+RouteSellerSQL+`, l.status, l.source_tag, l.protocol,
		       COALESCE(sp.is_self_operated, false), l.overhead_bearer,
		       EXISTS (SELECT 1 FROM gateway_blocklist b WHERE b.scope = $3 AND b.scope_id = l.id AND b.lifted_at IS NULL),
		       p.price_in, p.price_out, g.grade
		  FROM listings l
		  LEFT JOIN assets a ON a.id = l.asset_id
		  LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		  LEFT JOIN listing_prices p ON p.id = l.current_price_id
		  LEFT JOIN seller_grades g ON g.seller_id = l.seller_id
		 WHERE l.id = ANY($1) OR l.short_code = ANY($2)`, idList, shorts, enum.BlockListing)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byID, byShort := map[int64]*listingRow{}, map[string]*listingRow{}
	for rows.Next() {
		var r listingRow
		if err := rows.Scan(&r.ID, &r.ShortCode, &r.ModelCode, &r.SellerID, &r.OwnerID, &r.RouteSellerID, &r.Status, &r.SourceTag, &r.Protocol,
			&r.SelfOperated, &r.OverheadBearer, &r.Blocked, &r.PriceIn, &r.PriceOut, &r.Grade); err != nil {
			return nil, nil, err
		}
		rr := r
		byID[r.ID], byShort[r.ShortCode] = &rr, &rr
	}
	return byID, byShort, rows.Err()
}

// validateRoutes 校验 PUT 的请求体并转成存储形状。k 是加了行锁的 Key（模型范围要对得上）。
func validateRoutes(ctx context.Context, q db.Querier, k *Key, in []routeModelReq) ([]RouteModel, error) {
	if len(in) > MaxRouteModels {
		return nil, httpx.BadRequest(fmt.Sprintf("自定义路由最多配置 %d 个模型", MaxRouteModels))
	}
	var lids []int64
	var shorts []string
	codes := make([]string, 0, len(in))
	seenModel := map[string]bool{}
	for _, m := range in {
		code := strings.TrimSpace(m.ModelCode)
		if code == "" {
			return nil, httpx.BadRequest("model_code 不能为空")
		}
		if seenModel[code] {
			return nil, httpx.BadRequest("模型 " + code + " 重复配置")
		}
		seenModel[code] = true
		codes = append(codes, code)
		if m.Fallback != "" && m.Fallback != RouteFallbackSmart && m.Fallback != RouteFallbackNone {
			return nil, httpx.BadRequest("fallback 只能是 smart 或 none")
		}
		if len(m.Targets) == 0 && len(m.FallbackModels) == 0 {
			return nil, httpx.BadRequest("模型 " + code + " 至少选一个挂牌或一个备用模型；不想自定义请删掉这个模型的配置")
		}
		if len(m.Targets) > MaxRouteTargets {
			return nil, httpx.BadRequest(fmt.Sprintf("每个模型最多选 %d 个挂牌", MaxRouteTargets))
		}
		for _, t := range m.Targets {
			s := strings.TrimSpace(t.Listing)
			if id, err := ids.Parse(ids.Listing, s); err == nil {
				lids = append(lids, id)
			} else {
				shorts = append(shorts, strings.ToLower(s))
			}
		}
	}
	if _, err := normalizeScope(ctx, q, codes); err != nil {
		return nil, err
	}
	byID, byShort, err := loadListings(ctx, q, lids, shorts)
	if err != nil {
		return nil, err
	}
	scope := map[string]bool{}
	for _, s := range k.ModelScope {
		scope[s] = true
	}
	kinds, err := modelKinds(ctx, q, in)
	if err != nil {
		return nil, err
	}
	out := make([]RouteModel, 0, len(in))
	for _, m := range in {
		code := strings.TrimSpace(m.ModelCode)
		if k.ModelScope != nil && !scope[code] {
			return nil, httpx.BadRequest("模型 " + code + " 不在该 Key 的可用模型范围内")
		}
		rm := RouteModel{Model: code, Fallback: RouteFallbackSmart}
		if m.Fallback == RouteFallbackNone {
			rm.Fallback = RouteFallbackNone
		}
		seen := map[int64]bool{}
		for _, t := range m.Targets {
			s := strings.TrimSpace(t.Listing)
			var l *listingRow
			if id, err := ids.Parse(ids.Listing, s); err == nil {
				l = byID[id]
			} else {
				l = byShort[strings.ToLower(s)]
			}
			if l == nil || l.ModelCode != code || (l.Status != enum.ListingListed && l.Status != enum.ListingPaused) {
				return nil, httpx.BadRequest("挂牌 " + s + " 不存在、不是模型 " + code + " 的挂牌，或已下架")
			}
			if l.SellerID == k.UserID || l.OwnerID == k.UserID {
				return nil, httpx.E(httpx.CodeSelfListingNotAllowed, "不能把自己的挂牌加进自定义路由（不能调用自己的挂牌）："+l.ShortCode)
			}
			if seen[l.ID] {
				return nil, httpx.BadRequest("模型 " + code + " 里挂牌 " + l.ShortCode + " 重复")
			}
			seen[l.ID] = true
			tg := RouteTarget{ListingID: l.ID, Priority: 1, Weight: DefaultRouteWeight}
			if t.Priority != nil {
				tg.Priority = *t.Priority
			}
			if t.Weight != nil {
				tg.Weight = *t.Weight
			}
			if tg.Priority < 1 || tg.Priority > MaxRoutePriority {
				return nil, httpx.BadRequest(fmt.Sprintf("priority 只能是 1–%d（数字小的先用）", MaxRoutePriority))
			}
			if tg.Weight < 1 || tg.Weight > MaxRouteWeight {
				return nil, httpx.BadRequest(fmt.Sprintf("weight 只能是 1–%d", MaxRouteWeight))
			}
			rm.Targets = append(rm.Targets, tg)
		}
		fbs, err := validateFallbackModels(code, m.FallbackModels, kinds, k.ModelScope, scope)
		if err != nil {
			return nil, err
		}
		rm.FallbackModels = fbs
		out = append(out, rm)
	}
	return out, nil
}

// modelKinds 读请求里出现的全部模型（主模型与备用模型）的类型（enum.ModelChat 等）；不在目录或已停用的不在结果里。
func modelKinds(ctx context.Context, q db.Querier, in []routeModelReq) (map[string]int16, error) {
	codes := []string{}
	for _, m := range in {
		codes = append(codes, strings.TrimSpace(m.ModelCode))
		for _, f := range m.FallbackModels {
			codes = append(codes, strings.TrimSpace(f))
		}
	}
	out := map[string]int16{}
	rows, err := q.Query(ctx, `SELECT model_code, kind FROM models_catalog WHERE model_code = ANY($1) AND status = $2`, codes, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		var k int16
		if err := rows.Scan(&c, &k); err != nil {
			return nil, err
		}
		out[c] = k
	}
	return out, rows.Err()
}

// validateFallbackModels 校验跨模型回退链：最多 2 个、不重复、不是本模型、在目录里、与本模型同类型、在 Key 的可用模型范围内。
func validateFallbackModels(code string, in []string, kinds map[string]int16, keyScope []string, scope map[string]bool) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxFallbackModels {
		return nil, httpx.BadRequest(fmt.Sprintf("模型 %s 最多配 %d 个备用模型", code, MaxFallbackModels))
	}
	out := make([]string, 0, len(in))
	for _, f := range in {
		f = strings.TrimSpace(f)
		switch {
		case f == "":
			return nil, httpx.BadRequest("备用模型不能为空")
		case f == code:
			return nil, httpx.BadRequest("模型 " + code + " 的备用模型不能是它自己")
		case contains(out, f):
			return nil, httpx.BadRequest("模型 " + code + " 的备用模型 " + f + " 重复")
		}
		k, ok := kinds[f]
		if !ok {
			return nil, httpx.BadRequest("备用模型 " + f + " 不在模型目录内")
		}
		if k != kinds[code] {
			return nil, httpx.BadRequest("备用模型 " + f + " 与 " + code + " 类型不同（对话 / 向量 / 重排不能互相回退）")
		}
		if keyScope != nil && !scope[f] {
			return nil, httpx.BadRequest("备用模型 " + f + " 不在该 Key 的可用模型范围内")
		}
		out = append(out, f)
	}
	return out, nil
}

// RouteTargetDTO 是自定义路由里一个挂牌的展示（含当前是否可用、与偏好冲突的提示）。
type RouteTargetDTO struct {
	ListingID      string             `json:"listing_id"`
	ShortCode      string             `json:"short_code"`
	Priority       int                `json:"priority"`
	Weight         int                `json:"weight"`
	Status         enum.ListingStatus `json:"status"`
	SourceTag      enum.SourceTag     `json:"source_tag"`
	SelfOperated   bool               `json:"self_operated"`
	OverheadBuyer  bool               `json:"overhead_buyer"` // 附加提示词计入（buyer）的挂牌：自定义路由视同买家明确指定，不受 allow_overhead 限制
	SellerGrade    *string            `json:"seller_grade"`   // preferred / normal / watch / suspended；没算过为 null
	PriceInMicros  *int64             `json:"price_in_micros"`
	PriceOutMicros *int64             `json:"price_out_micros"`
	// Usable：按当前状态网关会不会用它；不可用时 Reason 是 delisted / paused / blocked / official_only / self_only / gone
	Usable bool   `json:"usable"`
	Reason string `json:"reason,omitempty"`
}

// RouteModelDTO 是一个模型的自定义路由展示。
type RouteModelDTO struct {
	ModelCode string           `json:"model_code"`
	Fallback  string           `json:"fallback"`
	Targets   []RouteTargetDTO `json:"targets"`
	// FallbackModels 是跨模型回退链，没配为空数组
	FallbackModels []string `json:"fallback_models"`
	// UsableCount 是当前可用的挂牌数；为 0 时 fallback=smart 走平台智能路由，fallback=none 返回 503
	UsableCount int `json:"usable_count"`
}

// RoutesDTO 是 GET / PUT /api/console/buy/keys/{id}/routes 的响应。
type RoutesDTO struct {
	KeyID  string          `json:"key_id"`
	Mode   string          `json:"mode"` // smart（没配置，全部平台智能路由）/ custom（至少一个模型配置了）
	Routes []RouteModelDTO `json:"routes"`
	// 生效中的账号级 / Key 级偏好（前端据此提示「这几个挂牌与偏好冲突，不会被选」）
	OfficialOnly bool `json:"official_only"`
	SelfOnly     bool `json:"self_only"`
}

var gradeCodes = map[int16]string{1: "preferred", 2: "normal", 3: "watch", 4: "suspended"}

func (s *service) routesView(ctx context.Context, k *Key) (RoutesDTO, error) {
	out := RoutesDTO{KeyID: ids.Format(ids.APIKey, k.ID), Mode: "smart", Routes: []RouteModelDTO{}}
	var acctRS int16
	err := s.d.DB.QueryRow(ctx, `SELECT route_source, self_only FROM routing_prefs WHERE user_id = $1`, k.UserID).Scan(&acctRS, &out.SelfOnly)
	if err != nil && !db.IsNoRows(err) {
		return out, err
	}
	out.OfficialOnly = acctRS == enum.RouteOfficialOnly || k.RouteSource == enum.RouteOfficialOnly
	if len(k.CustomRoutes) == 0 {
		return out, nil
	}
	out.Mode = "custom"
	var lids []int64
	for _, m := range k.CustomRoutes {
		for _, t := range m.Targets {
			lids = append(lids, t.ListingID)
		}
	}
	byID, _, err := loadListings(ctx, s.d.DB, lids, []string{})
	if err != nil {
		return out, err
	}
	for _, m := range k.CustomRoutes {
		md := RouteModelDTO{ModelCode: m.Model, Fallback: m.Fallback, Targets: []RouteTargetDTO{}, FallbackModels: []string{}}
		md.FallbackModels = append(md.FallbackModels, m.FallbackModels...)
		if md.Fallback == "" {
			md.Fallback = RouteFallbackSmart
		}
		for _, t := range m.Targets {
			td := RouteTargetDTO{ListingID: ids.Format(ids.Listing, t.ListingID), Priority: t.Priority, Weight: t.Weight}
			l := byID[t.ListingID]
			switch {
			case l == nil:
				td.Reason = "gone"
			default:
				td.ShortCode, td.Status, td.SourceTag, td.SelfOperated = l.ShortCode, enum.ListingStatus(l.Status), enum.SourceTag(l.SourceTag), l.SelfOperated
				td.OverheadBuyer, td.PriceInMicros, td.PriceOutMicros = l.OverheadBearer == enum.OverheadBuyer, l.PriceIn, l.PriceOut
				if l.Grade != nil {
					g := gradeCodes[*l.Grade]
					td.SellerGrade = &g
				}
				switch {
				case l.Status == enum.ListingPaused:
					td.Reason = "paused"
				case l.Status != enum.ListingListed:
					td.Reason = "delisted"
				case l.Blocked:
					td.Reason = "blocked"
				case out.OfficialOnly && l.SourceTag != enum.SourceOfficial:
					td.Reason = "official_only"
				case out.SelfOnly && !l.SelfOperated:
					td.Reason = "self_only"
				default:
					td.Usable = true
					md.UsableCount++
				}
			}
			md.Targets = append(md.Targets, td)
		}
		out.Routes = append(out.Routes, md)
	}
	return out, nil
}

func (s *service) getRoutes(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	k, err := get(r.Context(), s.d.DB, uid, kid, false)
	if err != nil {
		return err
	}
	v, err := s.routesView(r.Context(), k)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

// putRoutes 整体替换这把 Key 的自定义路由；routes 为空数组或 null 时清空（全部回到平台智能路由）。
func (s *service) putRoutes(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	var req routesReq
	if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var nk *Key
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		k, err := get(ctx, tx, uid, kid, true)
		if err != nil {
			return err
		}
		routes, err := validateRoutes(ctx, tx, k, req.Routes)
		if err != nil {
			return err
		}
		var raw any
		if len(routes) > 0 {
			b, _ := json.Marshal(routes)
			raw = string(b)
		}
		nk, err = scanKey(tx.QueryRow(ctx, `UPDATE api_keys SET custom_routes = $2::jsonb, version = version + 1 WHERE id = $1 RETURNING `+keyCols, kid, raw))
		if err != nil {
			return err
		}
		return writeAudit(ctx, tx, "api_key.routes", nk, map[string]any{"custom_routes": k.CustomRoutes})
	})
	if err != nil {
		return err
	}
	v, err := s.routesView(ctx, nk)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}
