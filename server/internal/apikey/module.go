// Package apikey 是买家 API Key：生成、哈希存储、额度、模型范围、过期、重置。
//
// 本包负责：
//
//	接口（「我的买入」「交易大厅」）：
//	  GET、POST /api/console/buy/keys（明文只在创建响应返回一次；buy_requires_kyc=true 时未实名 403 kyc_required）
//	  PATCH  /api/console/buy/keys/{id}
//	  POST   /api/console/buy/keys/{id}/disable、/enable、/rotate（重置 = 换哈希，额度用量保留）
//	  DELETE /api/console/buy/keys/{id}
//	  POST   /api/console/hall/quick-buy/key（一键创建：名称「默认 Key」、不限模型、不限额度、永不过期）
//	  GET、PUT /api/console/buy/keys/{id}/routes（高级：自定义路由；PUT 整体替换，空 = 回到平台智能路由；每个模型可配 1～2 个备用模型）
//	  GET、PUT /api/console/buy/keys/{id}/route-prefs（Key 级路由偏好；部分更新，逐项覆盖账号级）
//	  创建 / 修改另有 ip_allowlist（IP 白名单）、max_concurrency（单 Key 并发上限）两个字段
//	表：api_keys；首次创建 Key 的隐私披露确认写本模块的 api_key_disclosure_acks（7.8，见 README）
//	引擎同步：key.create、key.block、key.delete 只保留认领、处理函数直接成功（平台 Key 不注册进引擎，不再入队）
//	任务：apikey.budget_alerts（每分钟扫有新用量的 Key，周期额度 / 总额度到预警阈值时发站内信、邮件与 Webhook；budget_alert.go）
//
// Key 值：engine.KeyPrefix（sk-st-）+ 随机串；库里只存 SHA-256（Hash）、前缀和后四位。
// 启停、额度、模型范围、过期、来源偏好只在网关执行（gateway 包按 key_hash 查本表）。
//
// 给其他模块的导出函数：AddQuotaUsed（billing 入账累加已用额度）、LatestUsable（market 快速买入面板）、Hash、Mask。
// 自定义路由与白名单（gateway 用）：RouteModel、RouteTarget、ParseRoutes、NormalizeAllowlist。
package apikey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/stepup"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := &service{d: d, now: time.Now}

	r.Console("GET /api/console/buy/keys", httpx.Handle(s.list))
	r.Console("POST /api/console/buy/keys", httpx.Handle(s.create))
	r.Console("PATCH /api/console/buy/keys/{id}", httpx.Handle(s.patch))
	r.Console("POST /api/console/buy/keys/{id}/disable", httpx.Handle(s.setStatus(enum.KeyDisabled)))
	r.Console("POST /api/console/buy/keys/{id}/enable", httpx.Handle(s.setStatus(enum.KeyEnabled)))
	r.Console("POST /api/console/buy/keys/{id}/rotate", httpx.Handle(s.rotate))
	r.Console("DELETE /api/console/buy/keys/{id}", httpx.Handle(s.remove))
	// 高级：自定义路由
	r.Console("GET /api/console/buy/keys/{id}/routes", httpx.Handle(s.getRoutes))
	r.Console("PUT /api/console/buy/keys/{id}/routes", httpx.Handle(s.putRoutes))
	// Key 级路由偏好（排除卖家、单价上限、排序、只用不留存 / 不训练；逐项覆盖账号级）
	r.Console("GET /api/console/buy/keys/{id}/route-prefs", httpx.Handle(s.getKeyPrefs))
	r.Console("PUT /api/console/buy/keys/{id}/route-prefs", httpx.Handle(s.putKeyPrefs))

	r.Console("POST /api/console/hall/quick-buy/key", httpx.Handle(s.quickBuy))
}

// Jobs 返回本模块的定时任务：apikey.budget_alerts（Key 预算预警，每分钟）。
func Jobs(d *app.Deps) []app.Job { return []app.Job{budgetJob(d)} }

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
// 平台 Key 不再注册进引擎，本模块不再入队这三类任务；保留认领并直接成功，用来清掉历史遗留任务。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	noop := func(ctx context.Context, t outbox.Task) error { return nil }
	return map[string]outbox.Handler{
		outbox.KindKeyCreate: noop,
		outbox.KindKeyBlock:  noop,
		outbox.KindKeyDelete: noop,
	}
}

type service struct {
	d   *app.Deps
	now func() time.Time
}

// ---- DTO（README「API 的 JSON 约定」）----

// KeyDTO 是 Key 的对外形式（表格列：名称、备注、脱敏 Key、额度进度、可用模型、过期、最近使用、状态、来源偏好）。
type KeyDTO struct {
	ID                   string             `json:"id"`
	Name                 string             `json:"name"`
	Remark               *string            `json:"remark"`
	KeyPrefix            string             `json:"key_prefix"`
	KeyTail              string             `json:"key_tail"`
	KeyMasked            string             `json:"key_masked"`
	Status               enum.KeyStatus     `json:"status"`
	Expired              bool               `json:"expired"`
	QuotaLimitMicros     *int64             `json:"quota_limit_micros"` // null 不限
	QuotaUsedMicros      int64              `json:"quota_used_micros"`
	ModelScope           []string           `json:"model_scope"` // null 全部模型
	RouteSource          enum.RouteSource   `json:"route_source"`
	EffectiveRouteSource enum.RouteSource   `json:"effective_route_source"` // 账号级与 Key 级任一 official_only 即生效
	AccountRouteSource   enum.RouteSource   `json:"account_route_source"`
	CreatedVia           enum.KeyCreatedVia `json:"created_via"`
	ExpiresAt            *time.Time         `json:"expires_at"`
	LastUsedAt           *time.Time         `json:"last_used_at"`
	CreatedAt            time.Time          `json:"created_at"`
	UpdatedAt            time.Time          `json:"updated_at"`
	// IP 白名单（null 不限；单个地址不带 /32、/128）、单 Key 并发上限（null 不单独限制，账号级余额并发照常生效）
	IPAllowlist    []string `json:"ip_allowlist"`
	MaxConcurrency *int32   `json:"max_concurrency"`
	// 配置了自定义路由的模型（空数组 = 全部走平台智能路由）；明细见 GET /api/console/buy/keys/{id}/routes
	CustomRouteModels []string `json:"custom_route_models"`
	// 这把 Key 实际生效的路由（账号级偏好 + Key 级偏好 + 自定义路由叠加后的结果）
	RouteSummary RouteSummary `json:"route_summary"`
	// 周期额度、RPM / TPM、预警阈值与本周期用量（budget.go）
	budgetDTO
	// 所属项目（null = 默认 / 未分组）；移动用 PUT /api/console/buy/keys/{id}/project（project 模块）
	ProjectID *string `json:"project_id"`
	// 被平台停用（内容安全）；为真时买家不能自己重新启用，要「联系平台」申请人工复核
	PlatformLocked bool `json:"platform_locked"`
}

// RouteSummary 是 Key 列表每行的「生效路由」摘要。路由设置有四处：账号级路由偏好（来源、只用自营、允许附加提示词）、
// Key 级来源偏好、Key 的自定义路由、调用时「模型名@短码」指定挂牌；前三处在这里叠加，第四处是每次请求自己带的，不在摘要里。
type RouteSummary struct {
	Source        enum.RouteSource `json:"source"`         // 生效的来源偏好：账号级与 Key 级任一 official_only 即生效
	SourceFrom    string           `json:"source_from"`    // official_only 来自哪里：account 账号设置 / key 这把 Key / both 两处都开了；不限来源为 none
	SelfOnly      bool             `json:"self_only"`      // 账号级「只用自营挂牌」
	AllowOverhead bool             `json:"allow_overhead"` // 账号级「智能路由可选附加提示词由买家承担的挂牌」
	CustomModels  int              `json:"custom_models"`  // 配了自定义路由的模型数（这些模型按自定义路由，其余模型走平台智能路由）
	KeyPrefs      bool             `json:"key_prefs"`      // 这把 Key 单独设了路由偏好（排除卖家、价格上限、排序等，逐项覆盖账号级）
	Text          string           `json:"text"`           // 一行中文摘要
}

// acctPrefs 是账号级路由偏好（routing_prefs；没有行时全是默认值）。
type acctPrefs struct {
	RouteSource   int16
	SelfOnly      bool
	AllowOverhead bool
}

func routeSummary(k *Key, a acctPrefs) RouteSummary {
	out := RouteSummary{Source: enum.RouteSource(enum.RouteAny), SourceFrom: "none", SelfOnly: a.SelfOnly, AllowOverhead: a.AllowOverhead,
		CustomModels: len(k.CustomRoutes), KeyPrefs: k.HasKeyPrefs}
	acct, key := a.RouteSource == enum.RouteOfficialOnly, k.RouteSource == enum.RouteOfficialOnly
	switch {
	case acct && key:
		out.SourceFrom = "both"
	case acct:
		out.SourceFrom = "account"
	case key:
		out.SourceFrom = "key"
	}
	var parts []string
	if acct || key {
		out.Source = enum.RouteSource(enum.RouteOfficialOnly)
		from := map[string]string{"both": "账户设置与该 Key 均已开启", "account": "账户设置", "key": "该 Key 设置"}[out.SourceFrom]
		parts = append(parts, "只用官方直连（"+from+"）")
	} else {
		parts = append(parts, "官方直连与中转都可能命中")
	}
	if a.SelfOnly {
		parts = append(parts, "只用自营挂牌（账户设置）")
	}
	if a.AllowOverhead {
		parts = append(parts, "允许附加提示词的挂牌（账户设置）")
	}
	if n := len(k.CustomRoutes); n > 0 {
		parts = append(parts, fmt.Sprintf("%d 个模型使用自定义路由，其余使用智能路由", n))
	} else {
		parts = append(parts, "全部使用智能路由")
	}
	out.Text = strings.Join(parts, "；")
	return out
}

// CreatedDTO 是创建 / 重置的响应：多一个只出现这一次的明文 secret。
// 同一 Idempotency-Key 的重放返回同一把 Key，secret 为 null（明文不保存，无法再次给出）。
type CreatedDTO struct {
	KeyDTO
	Secret      *string `json:"secret"`
	EngineReady bool    `json:"engine_ready"` // 买家的引擎侧用户 Key 是否已就绪；false 时调用会暂时返回 503
}

type listDTO struct {
	httpx.List[KeyDTO]
	KeyLimit int   `json:"key_limit"` // 每账号上限
	KeyCount int64 `json:"key_count"` // 当前未删除的 Key 数（不受筛选影响）
	// PlatformRPM 是平台单 Key 默认每分钟请求上限（系统设置 gateway_key_rpm，0 = 不限）；Key 自定义 RPM 不能高于它。
	PlatformRPM int64 `json:"platform_rpm"`
}

func toDTO(k *Key, prefs acctPrefs, now time.Time) KeyDTO {
	account := prefs.RouteSource
	eff := k.RouteSource
	if account == enum.RouteOfficialOnly {
		eff = enum.RouteOfficialOnly
	}
	return KeyDTO{
		ID: ids.Format(ids.APIKey, k.ID), Name: k.Name, Remark: k.Remark, KeyPrefix: k.KeyPrefix, KeyTail: k.KeyTail,
		KeyMasked: Mask(k.KeyPrefix, k.KeyTail), Status: enum.KeyStatus(k.Status), Expired: k.Expired(now),
		QuotaLimitMicros: k.QuotaLimit, QuotaUsedMicros: k.QuotaUsed, ModelScope: k.ModelScope,
		RouteSource: enum.RouteSource(k.RouteSource), EffectiveRouteSource: enum.RouteSource(eff), AccountRouteSource: enum.RouteSource(account),
		CreatedVia: enum.KeyCreatedVia(k.CreatedVia), ExpiresAt: k.ExpiresAt, LastUsedAt: k.LastUsedAt, CreatedAt: k.CreatedAt, UpdatedAt: k.UpdatedAt,
		IPAllowlist: allowlistStrings(k.IPAllowlist), MaxConcurrency: k.MaxConcurrency, CustomRouteModels: routeModels(k.CustomRoutes),
		RouteSummary: routeSummary(k, prefs),
		budgetDTO:    toBudgetDTO(k, periodBounds(k, now)),
		ProjectID:    projectIDOf(k.ProjectID), PlatformLocked: k.PlatformLocked,
	}
}

// projectIDOf 把项目主键转成对外 ID。
func projectIDOf(p *int64) *string {
	if p == nil {
		return nil
	}
	s := ids.Format(ids.Project, *p)
	return &s
}

func routeModels(rs []RouteModel) []string {
	out := make([]string, 0, len(rs))
	for _, m := range rs {
		out = append(out, m.Model)
	}
	return out
}

func (s *service) accountRoute(ctx context.Context, userID int64) (acctPrefs, error) {
	a := acctPrefs{RouteSource: enum.RouteAny}
	err := s.d.DB.QueryRow(ctx, `SELECT route_source, self_only, allow_overhead FROM routing_prefs WHERE user_id = $1`, userID).
		Scan(&a.RouteSource, &a.SelfOnly, &a.AllowOverhead)
	if db.IsNoRows(err) {
		return acctPrefs{RouteSource: enum.RouteAny}, nil
	}
	return a, err
}

func (s *service) engineReady(ctx context.Context, userID int64) bool {
	var st int16
	if err := s.d.DB.QueryRow(ctx, `SELECT state FROM engine_user_keys WHERE user_id = $1`, userID).Scan(&st); err != nil {
		return false
	}
	return st == enum.EngineKeyRegistered
}

func (s *service) createdDTO(ctx context.Context, c *Created, replay bool) (CreatedDTO, error) {
	acct, err := s.accountRoute(ctx, c.Key.UserID)
	if err != nil {
		return CreatedDTO{}, err
	}
	out := CreatedDTO{KeyDTO: toDTO(c.Key, acct, s.now()), EngineReady: s.engineReady(ctx, c.Key.UserID)}
	if !replay {
		sec := c.Secret
		out.Secret = &sec
	}
	return out, nil
}

func (s *service) keyDTO(ctx context.Context, k *Key) (KeyDTO, error) {
	acct, err := s.accountRoute(ctx, k.UserID)
	if err != nil {
		return KeyDTO{}, err
	}
	dto := toDTO(k, acct, s.now())
	return dto, s.fillPeriodUsage(ctx, []*KeyDTO{&dto}, []*Key{k})
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

// ---- 列表 ----

func (s *service) list(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f := ListFilter{Name: strings.TrimSpace(r.URL.Query().Get("name"))}
	if st := r.URL.Query().Get("status"); st != "" {
		v, err := enum.ParseKeyStatus(st)
		if err != nil || v == enum.KeyDeleted {
			return httpx.BadRequest("status 只能是 enabled 或 disabled")
		}
		f.Status = v
	}
	ctx := r.Context()
	keys, total, err := list(ctx, s.d.DB, uid, f, p)
	if err != nil {
		return err
	}
	acct, err := s.accountRoute(ctx, uid)
	if err != nil {
		return err
	}
	now := s.now()
	items := make([]KeyDTO, 0, len(keys))
	for _, k := range keys {
		items = append(items, toDTO(k, acct, now))
	}
	ptrs := make([]*KeyDTO, len(items))
	for i := range items {
		ptrs[i] = &items[i]
	}
	if err := s.fillPeriodUsage(ctx, ptrs, keys); err != nil {
		return err
	}
	var count int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE user_id = $1 AND status <> $2`, uid, enum.KeyDeleted).Scan(&count); err != nil {
		return err
	}
	httpx.OK(w, listDTO{List: httpx.NewList(items, total, p), KeyLimit: MaxKeysPerUser, KeyCount: count, PlatformRPM: s.platformRPM(ctx)})
	return nil
}

// ---- 创建 ----

type createReq struct {
	Name             string     `json:"name"`
	Remark           *string    `json:"remark"`
	QuotaLimitMicros *int64     `json:"quota_limit_micros"`
	ModelScope       []string   `json:"model_scope"`
	ExpiresAt        *time.Time `json:"expires_at"`
	RouteSource      *string    `json:"route_source"`
	DisclosureAck    bool       `json:"disclosure_ack"`  // 首次创建 Key 必须为 true
	IPAllowlist      []string   `json:"ip_allowlist"`    // 可省略
	MaxConcurrency   *int32     `json:"max_concurrency"` // 可省略
	budgetReq                   // quota_period、period_limit_micros、rpm_limit、tpm_limit、alert_thresholds_ppm，可省略
}

// kycGate：buy_requires_kyc = true 时未实名不能创建 Key。
func (s *service) kycGate(ctx context.Context, uid int64) error {
	if s.d.Settings == nil {
		return nil
	}
	on, err := s.d.Settings.Bool(ctx, settings.BuyRequiresKYC)
	if err != nil {
		return err
	}
	if !on {
		return nil
	}
	var ok bool
	if err := s.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity_verifications WHERE user_id = $1 AND status = $2)`,
		uid, enum.KYCApproved).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return httpx.E(httpx.CodeKYCRequired, "当前平台要求先完成实名认证才能创建 API Key").WithNext("kyc")
	}
	return nil
}

func parseRouteSource(p *string) (int16, error) {
	if p == nil || *p == "" {
		return enum.RouteAny, nil
	}
	v, err := enum.ParseRouteSource(*p)
	if err != nil {
		return 0, httpx.BadRequest("route_source 只能是 any 或 official_only")
	}
	return v, nil
}

func (s *service) create(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var req createReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	ctx := r.Context()
	if err := s.kycGate(ctx, uid); err != nil {
		return err
	}
	spec := Spec{}
	if spec.Name, err = validName(req.Name); err != nil {
		return err
	}
	if spec.Remark, err = validRemark(req.Remark); err != nil {
		return err
	}
	if err := validQuota(req.QuotaLimitMicros); err != nil {
		return err
	}
	spec.QuotaLimit = req.QuotaLimitMicros
	if err := validExpiry(req.ExpiresAt, s.now()); err != nil {
		return err
	}
	spec.ExpiresAt = req.ExpiresAt
	if spec.RouteSource, err = parseRouteSource(req.RouteSource); err != nil {
		return err
	}
	if spec.ModelScope, err = normalizeScope(ctx, s.d.DB, req.ModelScope); err != nil {
		return err
	}
	if spec.IPAllowlist, err = NormalizeAllowlist(req.IPAllowlist); err != nil {
		return err
	}
	if err := validConcurrency(req.MaxConcurrency); err != nil {
		return err
	}
	spec.MaxConcurrency = req.MaxConcurrency
	if spec.Budget, err = req.budgetReq.spec(); err != nil {
		return err
	}
	if err := s.checkRPMCap(ctx, spec.Budget.RPMLimit); err != nil {
		return err
	}
	body, _ := json.Marshal(req)
	return s.idempotent(w, r, uid, "create", body, func() (*Created, error) {
		meta := httpx.MetaFrom(ctx)
		return create(ctx, s.d.DB, createInput{UserID: uid, VerifyDevice: stepup.KeyCheck(r, s.d), Spec: spec, Via: enum.KeyViaManual, DisclosureAck: req.DisclosureAck,
			IP: meta.ClientIP, UA: meta.UserAgent})
	})
}

type quickBuyReq struct {
	DisclosureAck bool `json:"disclosure_ack"`
	// OfficialOnly：注册时勾了「只用官方直连挂牌」，快速开始页建这把 Key 时来源偏好设为只用官方直连。
	OfficialOnly bool `json:"official_only,omitempty"`
}

// quickBuy：一键创建（名称「默认 Key」、不限模型、无过期、无额度上限；快速开始页与「接入这个模型」面板共用）。请求体可为空。
func (s *service) quickBuy(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var req quickBuyReq
	if r.ContentLength != 0 && r.Body != nil && r.Body != http.NoBody {
		if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil && !isEmptyBody(err) {
			return err
		}
	}
	ctx := r.Context()
	if err := s.kycGate(ctx, uid); err != nil {
		return err
	}
	body, _ := json.Marshal(req)
	return s.idempotent(w, r, uid, "quick-buy", body, func() (*Created, error) {
		meta := httpx.MetaFrom(ctx)
		route := enum.RouteAny
		if req.OfficialOnly {
			route = enum.RouteOfficialOnly
		}
		return create(ctx, s.d.DB, createInput{UserID: uid, VerifyDevice: stepup.KeyCheck(r, s.d), Spec: Spec{Name: DefaultKeyName, RouteSource: route},
			Via: enum.KeyViaQuickBuy, DisclosureAck: req.DisclosureAck, IP: meta.ClientIP, UA: meta.UserAgent})
	})
}

func isEmptyBody(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he) && he.Message == "请求体为空"
}

// ---- 修改 ----

func (s *service) patch(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := httpx.ReadJSON(w, r, &raw, 0); err != nil {
		return err
	}
	var p patch
	isNull := func(b json.RawMessage) bool { return strings.TrimSpace(string(b)) == "null" }
	for k, v := range raw {
		switch k {
		case "name":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return httpx.BadRequest("name 必须是字符串")
			}
			p.Name = &s
		case "remark":
			p.RemarkSet = true
			if !isNull(v) {
				var s string
				if err := json.Unmarshal(v, &s); err != nil {
					return httpx.BadRequest("remark 必须是字符串或 null")
				}
				p.Remark = &s
			}
		case "quota_limit_micros":
			p.QuotaSet = true
			if !isNull(v) {
				var n int64
				if err := json.Unmarshal(v, &n); err != nil {
					return httpx.BadRequest("quota_limit_micros 必须是整数微元或 null")
				}
				p.QuotaLimit = &n
			}
		case "model_scope":
			p.ScopeSet = true
			if !isNull(v) {
				if err := json.Unmarshal(v, &p.ModelScope); err != nil {
					return httpx.BadRequest("model_scope 必须是模型名数组或 null")
				}
				if p.ModelScope == nil {
					p.ModelScope = []string{}
				}
			}
		case "expires_at":
			p.ExpiresSet = true
			if !isNull(v) {
				var t time.Time
				if err := json.Unmarshal(v, &t); err != nil {
					return httpx.BadRequest("expires_at 必须是 RFC3339 时间或 null")
				}
				p.ExpiresAt = &t
			}
		case "route_source":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return httpx.BadRequest("route_source 只能是 any 或 official_only")
			}
			rs, err := parseRouteSource(&s)
			if err != nil {
				return err
			}
			p.RouteSource = &rs
		case "ip_allowlist":
			p.AllowSet = true
			if !isNull(v) {
				if err := json.Unmarshal(v, &p.IPAllowlist); err != nil {
					return httpx.BadRequest("ip_allowlist 必须是 IP / CIDR 字符串数组或 null")
				}
			}
		case "max_concurrency":
			p.ConcSet = true
			if !isNull(v) {
				var n int32
				if err := json.Unmarshal(v, &n); err != nil {
					return httpx.BadRequest("max_concurrency 必须是整数或 null")
				}
				p.MaxConcurrency = &n
			}
		default:
			if ok, err := p.Budget.field(k, v); ok {
				if err != nil {
					return err
				}
				continue
			}
			return httpx.BadRequest("不支持修改字段 " + k)
		}
	}
	// 只在本次改了 RPM 时按平台默认校验（不让历史 Key 因平台调低默认而改不了别的字段）
	if p.Budget.RPMSet {
		if err := s.checkRPMCap(r.Context(), p.Budget.RPM); err != nil {
			return err
		}
	}
	k, err := update(r.Context(), s.d.DB, uid, kid, p, s.now())
	if err != nil {
		return err
	}
	dto, err := s.keyDTO(r.Context(), k)
	if err != nil {
		return err
	}
	httpx.OK(w, dto)
	return nil
}

func (s *service) setStatus(to int16) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		uid, err := userID(r)
		if err != nil {
			return err
		}
		kid, err := httpx.PathID(r, "id", ids.APIKey)
		if err != nil {
			return err
		}
		k, err := setStatus(r.Context(), s.d.DB, uid, kid, to)
		if err != nil {
			return err
		}
		dto, err := s.keyDTO(r.Context(), k)
		if err != nil {
			return err
		}
		httpx.OK(w, dto)
		return nil
	}
}

func (s *service) rotate(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	return s.idempotent(w, r, uid, "rotate:"+ids.Format(ids.APIKey, kid), nil, func() (*Created, error) {
		return rotate(r.Context(), s.d.DB, uid, kid)
	})
}

func (s *service) remove(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	if err := remove(r.Context(), s.d.DB, uid, kid); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---- 幂等（Idempotency-Key 可选）----

type idemRecord struct {
	Hash  string `json:"hash"`
	KeyID int64  `json:"key_id"` // 0 表示进行中
}

// idempotent 包住「创建一把 Key」类操作：同一用户、同一 Idempotency-Key 24 小时内只执行一次。
// 重放返回同一把 Key（secret 为 null）；请求体不同返回 409 idempotency_conflict；前一个还在进行中返回 409 conflict。
// Redis 不可用时不做幂等（照常执行）。
func (s *service) idempotent(w http.ResponseWriter, r *http.Request, uid int64, op string, body []byte, run func() (*Created, error)) error {
	ctx := r.Context()
	ik, err := httpx.IdempotencyKey(r, false)
	if err != nil {
		return err
	}
	write := func(c *Created, replay bool) error {
		dto, err := s.createdDTO(ctx, c, replay)
		if err != nil {
			return err
		}
		status := http.StatusCreated
		if replay {
			status = http.StatusOK
		}
		httpx.WriteJSON(w, status, dto)
		return nil
	}
	if ik == "" || s.d.Redis == nil {
		c, err := run()
		if err != nil {
			return err
		}
		return write(c, false)
	}
	sum := sha256.Sum256(append([]byte(op+"\n"), body...))
	hash := hex.EncodeToString(sum[:])
	rk := redisx.Key("apikey", "idem", ids.Encode(uid), ik)
	pending, _ := json.Marshal(idemRecord{Hash: hash})
	ok, err := s.d.Redis.SetNX(ctx, rk, pending, 24*time.Hour).Result()
	if err != nil {
		s.d.Log.Warn("apikey: idempotency store unavailable", "err", err)
		c, err := run()
		if err != nil {
			return err
		}
		return write(c, false)
	}
	if !ok {
		raw, err := s.d.Redis.Get(ctx, rk).Bytes()
		if err != nil {
			return err
		}
		var rec idemRecord
		_ = json.Unmarshal(raw, &rec)
		if rec.Hash != hash {
			return httpx.E(httpx.CodeIdempotencyConflict, "同一 Idempotency-Key 的请求内容不同")
		}
		if rec.KeyID == 0 {
			return httpx.Conflict("同一请求正在处理中，请稍后查看 Key 列表")
		}
		k, err := scanKey(s.d.DB.QueryRow(ctx, `SELECT `+keyCols+` FROM api_keys WHERE id = $1 AND user_id = $2`, rec.KeyID, uid))
		if err != nil {
			return err
		}
		return write(&Created{Key: k}, true)
	}
	c, err := run()
	if err != nil {
		_ = s.d.Redis.Del(context.WithoutCancel(ctx), rk).Err()
		return err
	}
	done, _ := json.Marshal(idemRecord{Hash: hash, KeyID: c.Key.ID})
	if err := s.d.Redis.Set(context.WithoutCancel(ctx), rk, done, 24*time.Hour).Err(); err != nil {
		s.d.Log.Warn("apikey: idempotency record failed", "err", err)
	}
	return write(c, false)
}

// ---- 审计 ----

// writeAudit 记录 Key 的创建、修改、启停、重置、删除（不含明文与哈希；只记后四位）。
func writeAudit(ctx context.Context, tx pgx.Tx, action string, k *Key, before any) error {
	after := map[string]any{"name": k.Name, "status": enum.KeyStatus(k.Status).Code(), "key_tail": k.KeyTail,
		"quota_limit": k.QuotaLimit, "model_scope": k.ModelScope, "expires_at": k.ExpiresAt,
		"route_source": enum.RouteSource(k.RouteSource).Code(), "version": k.Version,
		"ip_allowlist": allowlistStrings(k.IPAllowlist), "max_concurrency": k.MaxConcurrency, "custom_routes": k.CustomRoutes,
		"budget": k.Budget}
	return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, k.ID), Before: before, After: after})
}
