package gateway

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// caller 是 Key 预检通过后的调用方（第 4、6、8 条要用到的全部字段，一次查询取齐）。
type caller struct {
	KeyID           int64
	UserID          int64
	ModelScope      []string // nil 表示全部
	QuotaLimit      *int64
	QuotaUsed       int64
	KeyRouteSource  int16
	AcctRouteSource int16
	AllowOverhead   bool  // 账号级「允许附加提示词的挂牌」（routing_prefs.allow_overhead；只做账号级）
	SelfOnly        bool  // 账号级「只用自营挂牌」（routing_prefs.self_only；只做账号级）
	Cash            int64 // cash_refundable + cash_transferred（可为负 = 欠款）
	Gift            int64
	// IP 白名单（nil 不限）与单 Key 并发上限（nil 不单独限制），自定义路由（模型 → 配置，nil = 平台智能路由）。
	// 都在鉴权这一次查询里读出，不新增数据库往返。
	IPAllowlist    []netip.Prefix
	MaxConcurrency *int32
	Routes         map[string]*apikey.RouteModel
	// 路由偏好补齐（账号级 routing_prefs.route_prefs 与 Key 级 api_keys.route_prefs 合并，Key 级逐项覆盖），同一次查询读出
	Prefs apikey.EffectivePrefs
	// 周期额度（api_keys.quota_period 0 不设 1 天 2 周 3 月，北京时间；period_limit_micros nil = 不限）
	// 与自定义限速（rpm_limit、tpm_limit nil = 不单独限制，RPM 仍受平台单 Key 默认限速）。同一次查询读出
	QuotaPeriod int16
	PeriodLimit *int64
	RPMLimit    *int32
	SpikeRPM    int64 // 临时上限独立于用户设置，0 表示没有生效中的限制
	TPMLimit    *int32
	// Key 所属项目的策略（nil = 未分组，project.go）；acctSelfOnly 是账号级原值（SelfOnly 已并入项目的「只用自营」）
	Project      *projectPolicy
	acctSelfOnly bool
}

// ipAllowed 判断调用 IP 是否在白名单内（白名单为空 = 不限；拿不到 IP 时拒绝）。ip 是 httpx 规范化后的客户端 IP。
func ipAllowed(list []netip.Prefix, ip string) bool {
	if len(list) == 0 {
		return true
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.WithZone("").Unmap()
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (c *caller) officialOnly() bool {
	return c.keyOrAcctOfficialOnly() || (c.Project != nil && c.Project.OfficialOnly) // 项目级同样生效，取最严
}

func (c *caller) keyOrAcctOfficialOnly() bool {
	return c.KeyRouteSource == enum.RouteOfficialOnly || c.AcctRouteSource == enum.RouteOfficialOnly
}

// allows：Key 的模型范围与项目的允许模型同时满足。
func (c *caller) allows(model string) bool { return c.keyAllows(model) && c.projectAllows(model) }

// extractKey 取平台 Key：Authorization: Bearer 优先；/v1/messages 与 count_tokens 另外接受 x-api-key。
// 两者同时出现且不一致时以 Authorization 为准。
func extractKey(r *http.Request, allowXAPIKey bool) string {
	if a := strings.TrimSpace(r.Header.Get("Authorization")); a != "" {
		if len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			return strings.TrimSpace(a[7:])
		}
		return ""
	}
	if allowXAPIKey {
		return strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	return ""
}

// authenticate 做 Key 预检（哈希、Key 状态、过期、账号状态、拦截名单），并带回额度、范围、偏好、钱包。
func (g *Gateway) authenticate(ctx context.Context, secret string) (*caller, *apiErr) {
	c, e, _ := g.authKey(ctx, secret)
	return c, e
}

// authKey 同 authenticate；被拒时如果已经认出是哪把 Key（停用、过期、拦截、账号停用、IP 白名单、退款结算中），
// 第三个返回值带回 Key 与用户（写拒绝日志用）；Key 不存在、没带 Key 时为 nil。
func (g *Gateway) authKey(ctx context.Context, secret string) (*caller, *apiErr, *caller) {
	c, e := g.lookupKey(ctx, secret)
	if e != nil {
		if c != nil && c.KeyID != 0 {
			return nil, e, c
		}
		return nil, e, nil
	}
	return c, nil, nil
}

func (g *Gateway) lookupKey(ctx context.Context, secret string) (*caller, *apiErr) {
	// 按 Key ID 试调时，控制台已核对归属，直接按哈希认 Key（上下文值只能由进程内调用放入）
	hash, trusted := trustedKeyHash(ctx)
	if !trusted {
		if secret == "" {
			return nil, errKeyMissing
		}
		if !strings.HasPrefix(secret, engine.KeyPrefix) || len(secret) > 200 {
			return nil, errKeyInvalid
		}
		hash = apikey.Hash(secret)
	}
	return g.readCaller(ctx, hash, 0, 0)
}

// 网关只按哈希查找。控制台预检只按当前买家和 Key ID 联合查找，既不读取也不传递凭证。
func (g *Gateway) readCaller(ctx context.Context, hash []byte, uid, keyID int64) (*caller, *apiErr) {
	where := "k.key_hash = $1"
	args := []any{hash, enum.RouteAny, enum.BlockKey, enum.BlockUser, enum.RefundSettling, g.now()}
	if uid != 0 || keyID != 0 {
		where = "k.id = $1 AND k.user_id = $7"
		args[0] = keyID
		args = append(args, uid)
	}
	var c caller
	var keyStatus, userStatus int16
	var expires *time.Time
	var keyBlocked, userBlocked, refundSettling bool
	var routesRaw, acctPrefsRaw, keyPrefsRaw []byte
	var projID *int64
	var proj projectPolicy
	var projName *string
	err := g.db.QueryRow(ctx, `
		SELECT k.id, k.user_id, k.status, k.expires_at, k.quota_limit, k.quota_used, k.model_scope, k.route_source,
		       u.status, COALESCE(rp.route_source, $2), COALESCE(rp.allow_overhead, false), COALESCE(rp.self_only, false),
		       COALESCE(w.cash_refundable, 0) + COALESCE(w.cash_transferred, 0), COALESCE(w.gift, 0),
		       EXISTS (SELECT 1 FROM gateway_blocklist b WHERE b.scope = $3 AND b.scope_id = k.id AND b.lifted_at IS NULL),
		       EXISTS (SELECT 1 FROM gateway_blocklist b WHERE b.scope = $4 AND b.scope_id = k.user_id AND b.lifted_at IS NULL),
		       EXISTS (SELECT 1 FROM recharge_refunds f WHERE f.user_id = k.user_id AND f.status = $5 AND f.keys_paused),
		       k.ip_allowlist, k.max_concurrency, k.custom_routes, rp.route_prefs, k.route_prefs,
		       k.quota_period, k.period_limit_micros, k.rpm_limit, k.tpm_limit, COALESCE(sl.rpm, 0),
		       p.id, p.name, p.archived_at IS NOT NULL, COALESCE(p.official_only, false), COALESCE(p.self_only, false), p.model_scope,
		       COALESCE(p.budget_period, 0), p.budget_limit_micros, COALESCE(pb.billed_seq, 0)
		FROM api_keys k
		JOIN users u ON u.id = k.user_id
		LEFT JOIN api_key_spike_limits sl ON sl.api_key_id = k.id AND sl.expires_at > $6
		LEFT JOIN projects p ON p.id = k.project_id
		LEFT JOIN project_billed_seq pb ON pb.project_id = p.id AND p.budget_limit_micros IS NOT NULL
		LEFT JOIN routing_prefs rp ON rp.user_id = k.user_id
		LEFT JOIN wallets w ON w.user_id = k.user_id
		WHERE `+where, args...).
		Scan(&c.KeyID, &c.UserID, &keyStatus, &expires, &c.QuotaLimit, &c.QuotaUsed, &c.ModelScope, &c.KeyRouteSource,
			&userStatus, &c.AcctRouteSource, &c.AllowOverhead, &c.SelfOnly, &c.Cash, &c.Gift, &keyBlocked, &userBlocked, &refundSettling,
			&c.IPAllowlist, &c.MaxConcurrency, &routesRaw, &acctPrefsRaw, &keyPrefsRaw,
			&c.QuotaPeriod, &c.PeriodLimit, &c.RPMLimit, &c.TPMLimit, &c.SpikeRPM,
			&projID, &projName, &proj.Archived, &proj.OfficialOnly, &proj.SelfOnly, &proj.ModelScope, &proj.Period, &proj.Limit, &proj.BilledSeq)
	if db.IsNoRows(err) {
		return nil, errKeyInvalid
	}
	if err != nil {
		g.log.Error("gateway: key lookup failed", "err", err)
		return nil, errUnavailable
	}
	c.acctSelfOnly = c.SelfOnly
	if projID != nil { // 项目策略与账号级取最严
		proj.ID = *projID
		if projName != nil {
			proj.Name = *projName
		}
		c.Project = &proj
		c.SelfOnly = c.SelfOnly || proj.SelfOnly
	}
	// 以下被拒的都已认出 Key：返回 &c（只给拒绝日志用 KeyID、UserID），调用方按 authKey 取
	switch {
	case keyStatus == enum.KeyDeleted:
		return nil, errKeyInvalid
	case !ipAllowed(c.IPAllowlist, httpx.MetaFrom(ctx).ClientIP):
		// IP 白名单（排在其他状态之前：白名单外的来源看不到 Key 是否停用、过期、余额状态）。
		// 客户端 IP 只认可信反向代理写的 X-Real-IP（httpx.clientIP），X-Forwarded-For 不读，伪造无效
		return &c, errIPNotAllowed
	case keyStatus == enum.KeyDisabled:
		return &c, errKeyDisabled
	case c.Project != nil && c.Project.Archived: // 已归档项目里的 Key 按停用处理
		return &c, projectArchivedErr(c.Project.Name)
	case expires != nil && !g.now().Before(*expires):
		return &c, errKeyExpired
	case userStatus != enum.UserActive || userBlocked:
		return &c, errAccountBlocked
	case keyBlocked:
		return &c, errKeyBlocked
	case refundSettling:
		// 退款申请进入 SETTLING（等待在途结算）即拦截该买家全部 Key（同 wallet.RefundSettling 的口径；引擎侧另由 wallet 把预算写 0）。
		// 申请时已冻结申请额的（keys_paused = false）不拦
		return &c, errRefundSettling
	}
	c.Prefs = apikey.MergePrefs(apikey.ParseRoutePrefs(acctPrefsRaw), apikey.ParseRoutePrefs(keyPrefsRaw))
	if len(routesRaw) > 0 {
		rs, err := apikey.ParseRoutes(routesRaw)
		if err != nil {
			// 存储是 apikey 校验过才写的；万一坏了按没配置处理（走平台智能路由），不因此拒绝调用
			g.log.Error("gateway: custom routes unreadable", "key_id", ids.Format(ids.APIKey, c.KeyID), "err", err)
		} else {
			c.Routes = rs
		}
	}
	return &c, nil
}

// touchKey 异步更新 last_used_at（同一把 Key 一分钟内只写一次）。
func (g *Gateway) touchKey(keyID int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := g.db.Exec(ctx, `UPDATE api_keys SET last_used_at = now()
			WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, keyID)
		if err != nil {
			g.log.Warn("gateway: touch key failed", "err", err)
		}
	}()
}
