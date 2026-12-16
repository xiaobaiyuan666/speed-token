package apikey

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 业务常量（「示例」值，暂不进系统设置）。
const (
	MaxKeysPerUser = 20 // 每个账号最多 20 个 Key（不含已删除）
	MaxNameRunes   = 30 // 名称最长 30 字
	MaxRemarkRunes = 200
	DefaultKeyName = "默认 Key" // 一键创建的 Key 的名称（快速开始页、接入这个模型面板；由「快速买入」改名）

	// DisclosureCode 是首次创建 Key 时必须确认的隐私披露（disclosure_versions.code）。
	DisclosureCode = "relay_privacy"

	secretRandomBytes = 30 // sk-st- + 48 位 base32
)

// NewSecret 生成平台 Key 明文（sk-st- 前缀）。明文只在创建响应里返回一次，库里只存哈希。
func NewSecret() string { return engine.KeyPrefix + ids.RandomToken(secretRandomBytes) }

// Hash 返回平台 Key 的 key_hash（SHA-256）。网关鉴权按它查 api_keys。
func Hash(secret string) []byte { return crypto.SHA256([]byte(secret)) }

// HashHex 是 Hash 的十六进制形式（日志、排障）。
func HashHex(secret string) string { return hex.EncodeToString(Hash(secret)) }

// Mask 返回脱敏展示：sk-st-****…a8F3。
func Mask(prefix, tail string) string { return prefix + "****…" + tail }

// Key 是 api_keys 的一行（不含哈希）。
type Key struct {
	ID          int64
	UserID      int64
	Name        string
	Remark      *string
	KeyPrefix   string
	KeyTail     string
	QuotaLimit  *int64
	QuotaUsed   int64
	ModelScope  []string // nil 表示全部
	RouteSource int16
	ExpiresAt   *time.Time
	LastUsedAt  *time.Time
	Status      int16
	CreatedVia  int16
	Version     int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// IP 白名单（nil 不限）、单 Key 并发上限（nil 不单独限制）、自定义路由（nil = 平台智能路由）
	IPAllowlist    []netip.Prefix
	MaxConcurrency *int32
	CustomRoutes   []RouteModel
	// 周期额度、RPM / TPM 上限、预警阈值（budget.go）
	Budget
	// 所属项目（nil = 默认 / 未分组）；由 project 模块的接口移动，本包只读
	ProjectID *int64
	// 被平台停用（内容安全确认违规或重复命中自动停用）；为真时买家不能自己重新启用（PlatformLock / PlatformUnlock）
	PlatformLocked bool
	HasKeyPrefs    bool // 这把 Key 单独设了路由偏好（api_keys.route_prefs 非空）
}

// Expired 报告 Key 是否已过期。
func (k *Key) Expired(now time.Time) bool { return k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) }

const keyCols = `id, user_id, name, remark, key_prefix, key_tail, quota_limit, quota_used, model_scope, route_source,
	expires_at, last_used_at, status, created_via, version, created_at, updated_at, ip_allowlist, max_concurrency, custom_routes,
	quota_period, period_limit_micros, rpm_limit, tpm_limit, alert_thresholds_ppm, project_id, (platform_locked_at IS NOT NULL),
	(route_prefs IS NOT NULL AND route_prefs NOT IN ('{}'::jsonb, 'null'::jsonb))`

func scanKey(row pgx.Row) (*Key, error) {
	var k Key
	err := row.Scan(&k.ID, &k.UserID, &k.Name, &k.Remark, &k.KeyPrefix, &k.KeyTail, &k.QuotaLimit, &k.QuotaUsed, &k.ModelScope,
		&k.RouteSource, &k.ExpiresAt, &k.LastUsedAt, &k.Status, &k.CreatedVia, &k.Version, &k.CreatedAt, &k.UpdatedAt,
		&k.IPAllowlist, &k.MaxConcurrency, &k.CustomRoutes,
		&k.QuotaPeriod, &k.PeriodLimit, &k.RPMLimit, &k.TPMLimit, &k.AlertThresholds, &k.ProjectID, &k.PlatformLocked, &k.HasKeyPrefs)
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// errPlatformLocked 是被平台停用的 Key 不能由买家自己重新启用。
var errPlatformLocked = httpx.E(httpx.CodeForbidden, "该 Key 已被平台停用，请通过「联系平台」申请人工复核")

// errKeyNotFound 对用户统一为 404（不区分「不存在」和「不是你的」）。
var errKeyNotFound = httpx.NotFound("API Key 不存在")

// get 读本人的一把未删除 Key；forUpdate 时加行锁。
func get(ctx context.Context, q db.Querier, userID, keyID int64, forUpdate bool) (*Key, error) {
	sql := `SELECT ` + keyCols + ` FROM api_keys WHERE id = $1 AND user_id = $2 AND status <> $3`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	k, err := scanKey(q.QueryRow(ctx, sql, keyID, userID, enum.KeyDeleted))
	if db.IsNoRows(err) {
		return nil, errKeyNotFound
	}
	return k, err
}

// Spec 是创建 / 修改时的可设字段（已校验）。
type Spec struct {
	Name           string
	Remark         *string
	QuotaLimit     *int64
	ModelScope     []string
	ExpiresAt      *time.Time
	RouteSource    int16
	IPAllowlist    []netip.Prefix
	MaxConcurrency *int32
	// （AlertThresholds 为 nil 时取默认 80%、100%）
	Budget Budget
}

func validName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", httpx.BadRequest("名称不能为空")
	}
	if utf8.RuneCountInString(s) > MaxNameRunes {
		return "", httpx.BadRequest(fmt.Sprintf("名称最长 %d 字", MaxNameRunes))
	}
	return s, nil
}

func validRemark(p *string) (*string, error) {
	if p == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(s) > MaxRemarkRunes {
		return nil, httpx.BadRequest(fmt.Sprintf("备注最长 %d 字", MaxRemarkRunes))
	}
	return &s, nil
}

func validQuota(p *int64) error {
	if p != nil && *p < 0 {
		return httpx.BadRequest("额度上限不能为负")
	}
	return nil
}

func validExpiry(p *time.Time, now time.Time) error {
	if p != nil && !p.After(now) {
		return httpx.BadRequest("过期时间必须晚于当前时间")
	}
	return nil
}

// normalizeScope 去重、校验模型存在于目录（含停用的不允许）。空列表等同于不限（nil）。
func normalizeScope(ctx context.Context, q db.Querier, in []string) ([]string, error) {
	if in == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(out) > 200 {
		return nil, httpx.BadRequest("可用模型最多 200 个")
	}
	rows, err := q.Query(ctx, `SELECT model_code FROM models_catalog WHERE model_code = ANY($1) AND status = $2`, out, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		known[c] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, m := range out {
		if !known[m] {
			return nil, httpx.BadRequest("模型 " + m + " 不在模型目录内")
		}
	}
	return out, nil
}

// Created 是创建 / 重置的结果：Key 行和只返回一次的明文。
type Created struct {
	Key    *Key
	Secret string
}

// errDisclosureRequired：首次创建 Key 未勾选隐私披露确认。
var errDisclosureRequired = httpx.BadRequest("首次创建 API Key 需要先阅读并确认隐私披露（请求内容可能经过卖家的中转站及其上游）").WithNext("disclosure_ack")

// createInput 是 create 的全部输入。
type createInput struct {
	VerifyDevice  func(pgx.Tx) error
	UserID        int64
	Spec          Spec
	Via           int16
	DisclosureAck bool
	IP, UA        string
	// Secret 非空时用它作明文（Playground 专用 Key：明文由 playground 模块在服务端派生）；空则随机生成
	Secret string
}

// create 在一个事务里：锁用户行（串行化同一用户的创建，保证 20 个上限）→ 披露确认 → 插入 Key。
// 调用方先做 buy_requires_kyc 闸门。
func create(ctx context.Context, b db.Beginner, in createInput) (*Created, error) {
	var out *Created
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		c, err := createTx(ctx, tx, in)
		out = c
		return err
	})
	return out, err
}

// createTx 是 create 的事务体（playground 模块在自己的事务里建专用 Key 时复用）。
func createTx(ctx context.Context, tx pgx.Tx, in createInput) (*Created, error) {
	secret := in.Secret
	if secret == "" {
		secret = NewSecret()
	}
	var out *Created
	err := func() error {
		var status int16
		if err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1 FOR UPDATE`, in.UserID).Scan(&status); err != nil {
			if db.IsNoRows(err) {
				return httpx.E(httpx.CodeUnauthorized, "账号不可用")
			}
			return err
		}
		if status != enum.UserActive {
			return httpx.E(httpx.CodeForbidden, "账号已停用")
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE user_id = $1 AND status <> $2`, in.UserID, enum.KeyDeleted).Scan(&n); err != nil {
			return err
		}
		if n >= MaxKeysPerUser {
			return httpx.Conflict(fmt.Sprintf("每个账号最多 %d 个 API Key，请先删除不用的 Key", MaxKeysPerUser))
		}
		id := ids.New()
		var acked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_key_disclosure_acks WHERE user_id = $1 AND disclosure_code = $2)`,
			in.UserID, DisclosureCode).Scan(&acked); err != nil {
			return err
		}
		if !acked {
			if !in.DisclosureAck {
				return errDisclosureRequired
			}
			var ver string
			err := tx.QueryRow(ctx, `SELECT version FROM disclosure_versions WHERE code = $1 AND effective_from <= now()
				ORDER BY effective_from DESC LIMIT 1`, DisclosureCode).Scan(&ver)
			if err != nil && !db.IsNoRows(err) {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO api_key_disclosure_acks (id, user_id, disclosure_code, disclosure_version, api_key_id, ip, user_agent)
				VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (user_id, disclosure_code, disclosure_version) DO NOTHING`,
				ids.New(), in.UserID, DisclosureCode, ver, id, nullIP(in.IP), nullStr(in.UA)); err != nil {
				return err
			}
		}
		// 确认披露后、写入新 Key 前验证。验证失败将回滚本次披露记录。
		if in.VerifyDevice != nil {
			if err := in.VerifyDevice(tx); err != nil {
				return err
			}
		}
		k, err := scanKey(tx.QueryRow(ctx, `
			INSERT INTO api_keys (id, user_id, name, remark, key_hash, key_prefix, key_tail, quota_limit, model_scope, route_source, expires_at, created_via,
			                      ip_allowlist, max_concurrency, quota_period, period_limit_micros, rpm_limit, tpm_limit, alert_thresholds_ppm)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, COALESCE($19, '{800000,1000000}'::int[]))
			RETURNING `+keyCols,
			id, in.UserID, in.Spec.Name, in.Spec.Remark, Hash(secret), engine.KeyPrefix, crypto.Tail(secret, 4), in.Spec.QuotaLimit,
			in.Spec.ModelScope, in.Spec.RouteSource, in.Spec.ExpiresAt, in.Via, in.Spec.IPAllowlist, in.Spec.MaxConcurrency,
			in.Spec.Budget.QuotaPeriod, in.Spec.Budget.PeriodLimit, in.Spec.Budget.RPMLimit, in.Spec.Budget.TPMLimit, in.Spec.Budget.AlertThresholds))
		if err != nil {
			return err
		}
		if err := writeAudit(ctx, tx, "api_key.create", k, nil); err != nil {
			return err
		}
		out = &Created{Key: k, Secret: secret}
		return nil
	}()
	return out, err
}

// rotate 重置 Key（删旧建新，旧 Key 立即失效，quota_used 保留）。实现为同一行换哈希：
// ID、额度用量、范围、来源偏好不变，旧明文的哈希不再存在，网关立即拒绝；version 加一。
func rotate(ctx context.Context, b db.Beginner, userID, keyID int64) (*Created, error) {
	secret := NewSecret()
	var out *Created
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		old, err := get(ctx, tx, userID, keyID, true)
		if err != nil {
			return err
		}
		if old.CreatedVia == enum.KeyViaPlayground {
			// Playground 专用 Key 的明文由平台在服务端派生、从不下发，重置后平台就用不了它
			return httpx.Conflict("Playground 专用 Key 只供平台在 Playground 里使用，不能重置；不想用可以停用或删除")
		}
		k, err := scanKey(tx.QueryRow(ctx, `UPDATE api_keys SET key_hash = $2, key_prefix = $3, key_tail = $4, version = version + 1
			WHERE id = $1 RETURNING `+keyCols, keyID, Hash(secret), engine.KeyPrefix, crypto.Tail(secret, 4)))
		if err != nil {
			return err
		}
		if err := writeAudit(ctx, tx, "api_key.rotate", k, map[string]any{"key_tail": old.KeyTail}); err != nil {
			return err
		}
		out = &Created{Key: k, Secret: secret}
		return nil
	})
	return out, err
}

// setStatus 启用 / 停用（幂等：已是目标状态直接返回）。
func setStatus(ctx context.Context, b db.Beginner, userID, keyID int64, to int16) (*Key, error) {
	var out *Key
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		k, err := get(ctx, tx, userID, keyID, true)
		if err != nil {
			return err
		}
		if k.Status == to {
			out = k
			return nil
		}
		if to == enum.KeyEnabled && k.PlatformLocked {
			return errPlatformLocked
		}
		nk, err := scanKey(tx.QueryRow(ctx, `UPDATE api_keys SET status = $2, version = version + 1 WHERE id = $1 RETURNING `+keyCols, keyID, to))
		if err != nil {
			return err
		}
		action := "api_key.enable"
		if to == enum.KeyDisabled {
			action = "api_key.disable"
		}
		if err := writeAudit(ctx, tx, action, nk, map[string]any{"status": enum.KeyStatus(k.Status).Code()}); err != nil {
			return err
		}
		out = nk
		return nil
	})
	return out, err
}

// remove 软删除（status = deleted）。哈希保留以免被复用，网关按状态拒绝。
func remove(ctx context.Context, b db.Beginner, userID, keyID int64) error {
	return db.InTx(ctx, b, func(tx pgx.Tx) error {
		k, err := get(ctx, tx, userID, keyID, true)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE api_keys SET status = $2, version = version + 1 WHERE id = $1`, keyID, enum.KeyDeleted); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "api_key.delete", k, map[string]any{"status": enum.KeyStatus(k.Status).Code()})
	})
}

// patch 是 PATCH 的输入：nil 字段不改；*Set 为真表示该字段出现在请求里（可以是 null）。
type patch struct {
	Name           *string
	Remark         *string
	RemarkSet      bool
	QuotaLimit     *int64
	QuotaSet       bool
	ModelScope     []string
	ScopeSet       bool
	ExpiresAt      *time.Time
	ExpiresSet     bool
	RouteSource    *int16
	AllowSet       bool
	IPAllowlist    []string
	ConcSet        bool
	MaxConcurrency *int32
	Budget         budgetPatch
}

func update(ctx context.Context, b db.Beginner, userID, keyID int64, p patch, now time.Time) (*Key, error) {
	var out *Key
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		k, err := get(ctx, tx, userID, keyID, true)
		if err != nil {
			return err
		}
		before := map[string]any{"name": k.Name, "quota_limit": k.QuotaLimit, "model_scope": k.ModelScope, "expires_at": k.ExpiresAt,
			"route_source": enum.RouteSource(k.RouteSource).Code(), "ip_allowlist": allowlistStrings(k.IPAllowlist), "max_concurrency": k.MaxConcurrency,
			"budget": k.Budget}
		n := *k
		if p.Name != nil {
			if n.Name, err = validName(*p.Name); err != nil {
				return err
			}
		}
		if p.RemarkSet {
			if n.Remark, err = validRemark(p.Remark); err != nil {
				return err
			}
		}
		if p.QuotaSet {
			if err := validQuota(p.QuotaLimit); err != nil {
				return err
			}
			n.QuotaLimit = p.QuotaLimit
		}
		if p.ScopeSet {
			if n.ModelScope, err = normalizeScope(ctx, tx, p.ModelScope); err != nil {
				return err
			}
		}
		if p.ExpiresSet {
			if err := validExpiry(p.ExpiresAt, now); err != nil {
				return err
			}
			n.ExpiresAt = p.ExpiresAt
		}
		if p.RouteSource != nil {
			n.RouteSource = *p.RouteSource
		}
		if p.AllowSet {
			if n.IPAllowlist, err = NormalizeAllowlist(p.IPAllowlist); err != nil {
				return err
			}
		}
		if p.ConcSet {
			if err := validConcurrency(p.MaxConcurrency); err != nil {
				return err
			}
			n.MaxConcurrency = p.MaxConcurrency
		}
		if err := p.Budget.apply(&n.Budget); err != nil {
			return err
		}
		nk, err := scanKey(tx.QueryRow(ctx, `UPDATE api_keys SET name = $2, remark = $3, quota_limit = $4, model_scope = $5, expires_at = $6,
			route_source = $7, ip_allowlist = $8, max_concurrency = $9, quota_period = $10, period_limit_micros = $11, rpm_limit = $12,
			tpm_limit = $13, alert_thresholds_ppm = $14, version = version + 1 WHERE id = $1 RETURNING `+keyCols,
			keyID, n.Name, n.Remark, n.QuotaLimit, n.ModelScope, n.ExpiresAt, n.RouteSource, n.IPAllowlist, n.MaxConcurrency,
			n.QuotaPeriod, n.PeriodLimit, n.RPMLimit, n.TPMLimit, n.AlertThresholds))
		if err != nil {
			return err
		}
		if err := writeAudit(ctx, tx, "api_key.update", nk, before); err != nil {
			return err
		}
		out = nk
		return nil
	})
	return out, err
}

// ListFilter 是列表筛选。
type ListFilter struct {
	Name   string
	Status int16 // 0 不限（不含已删除）
}

func list(ctx context.Context, q db.Querier, userID int64, f ListFilter, p httpx.Page) ([]*Key, int64, error) {
	args := []any{userID, enum.KeyDeleted}
	where := `user_id = $1 AND status <> $2`
	if f.Name != "" {
		args = append(args, "%"+likeEscape(f.Name)+"%")
		where += fmt.Sprintf(` AND name ILIKE $%d ESCAPE '\'`, len(args))
	}
	if f.Status != 0 {
		args = append(args, f.Status)
		where += fmt.Sprintf(` AND status = $%d`, len(args))
	}
	var total int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, p.PageSize, p.Offset())
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM api_keys WHERE %s ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`,
		keyCols, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, k)
	}
	return out, total, rows.Err()
}

func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func nullIP(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}

// ---- 给其他模块的导出函数 ----

// AddQuotaUsed 在入账事务里累加 Key 的已用额度（billing 调用；冲正传负数，结果不低于 0）。q 传入账事务。
func AddQuotaUsed(ctx context.Context, q db.Querier, keyID int64, delta money.Micros) error {
	if delta == 0 || keyID == 0 {
		return nil
	}
	var uid, used int64
	var limit *int64
	var name string
	err := q.QueryRow(ctx, `UPDATE api_keys SET quota_used = GREATEST(0, quota_used + $2) WHERE id = $1
		RETURNING user_id, name, quota_limit, quota_used`, keyID, int64(delta)).Scan(&uid, &name, &limit, &used)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if delta < 0 {
		return nil // 冲正只会让已用额度变少
	}
	// 这一笔把已用额度推过额度线时通知（行已被本事务锁住，before = used - delta 准确）
	return notifyQuotaExhausted(ctx, q, keyID, uid, name, limit, used-int64(delta), used)
}

// Brief 是 Key 的展示摘要（不含明文）。
type Brief struct {
	ID         int64
	Name       string
	KeyPrefix  string
	KeyTail    string
	LastUsedAt *time.Time
}

// LatestUsable 返回用户最近使用（其次最近创建）的一把可用 Key（启用、未过期）；没有返回 nil。
// 给 market 的快速买入面板（/hall/quick-buy「是否已有可用 Key」）。
func LatestUsable(ctx context.Context, q db.Querier, userID int64) (*Brief, error) {
	var b Brief
	err := q.QueryRow(ctx, `SELECT id, name, key_prefix, key_tail, last_used_at FROM api_keys
		WHERE user_id = $1 AND status = $2 AND (expires_at IS NULL OR expires_at > now())
		  AND created_via <> $3 -- 00 A391：Playground 专用 Key 没有可给买家的明文，不作为「你已有的 Key」推荐
		ORDER BY last_used_at DESC NULLS LAST, created_at DESC LIMIT 1`, userID, enum.KeyEnabled, enum.KeyViaPlayground).
		Scan(&b.ID, &b.Name, &b.KeyPrefix, &b.KeyTail, &b.LastUsedAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}
