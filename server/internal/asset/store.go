package asset

import (
	"context"
	"errors"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// Listing 是 listings 的一行（本组读写的全部列）。
type Listing struct {
	ID, AssetID, SellerID int64
	ModelCode             string
	UpstreamModel         string
	Protocol, SourceTag   int16
	ShortCode             string
	Status                int16
	PausedBy              *int16
	PauseReason           *string
	PauseNote             *string
	VerifyStatus          int16
	LastVerifiedAt        *time.Time
	LastReportID          *int64
	RPM, TPM              int
	CurrentPriceID        *int64
	Weight                int
	RouteTier             int16
	EngineState           int16
	Version               int64
	EngineSyncedVersion   int64
	ListedAt              *time.Time
	CreatedAt, UpdatedAt  time.Time
	StatusChangedAt       time.Time
	PausedAt              *time.Time
	DelistedAt            *time.Time
	DelistViolation       bool
	ActivationRequestedAt *time.Time
	AutoApproved          bool
	PriceCapSince         *time.Time
	LowPriceWatchUntil    *time.Time
	WeightOverride        *int
	RouteScorePPM         *int
	PendingUpstreamModel  *string
	PendingRPM            *int
	PendingTPM            *int
	PendingVersionID      *int64
	// 附加提示词：承担方式、待生效承担方式与生效时间、生效值 / 基线 / 最近实测（NULL = 未实测，按 0）、实测时间。
	OverheadBearer            int16
	OverheadBearerPending     *int16
	OverheadBearerEffectiveAt *time.Time
	OverheadIn                *int64
	OverheadBaseline          *int64
	OverheadLast              *int64
	OverheadMeasuredAt        *time.Time
	// 生效分布的 min / 中位数（OverheadIn 是上限 max）、附加部分缓存命中比例（ppm，NULL 未知）与来源（1 验真 2 买家流量）
	OverheadMin      *int64
	OverheadMedian   *int64
	OverheadCachePPM *int64
	OverheadCacheSrc *int16
	// 平台采购挂牌：非空时主体是平台内部卖家，asset_id 指向供应商资产
	POItemID *int64
	// 数据政策：生效值、公示中的值与生效时刻（读时到点即视为生效）、最近一次生效变更时间；原始 JSON，用 datapolicy 解析
	DataPolicyRaw         []byte
	DataPolicyPendingRaw  []byte
	DataPolicyEffectiveAt *time.Time
	DataPolicyUpdatedAt   *time.Time
}

// ListingCols 是 scanListing 对应的列（表别名 l）。
const ListingCols = `l.id, l.asset_id, l.seller_id, l.model_code, l.upstream_model, l.protocol, l.source_tag, l.short_code, l.status,
	l.paused_by, l.pause_reason, l.pause_note, l.verify_status, l.last_verified_at, l.last_report_id, l.rpm_limit, l.tpm_limit,
	l.current_price_id, l.weight, l.route_tier, l.engine_state, l.version, l.engine_synced_version, l.listed_at, l.created_at, l.updated_at,
	l.status_changed_at, l.paused_at, l.delisted_at, l.delist_violation, l.activation_requested_at, l.auto_approved,
	l.price_cap_exceeded_since, l.low_price_watch_until, l.weight_override, l.route_score_ppm,
	l.pending_upstream_model, l.pending_rpm_limit, l.pending_tpm_limit, l.pending_version_id,
	l.overhead_bearer, l.overhead_bearer_pending, l.overhead_bearer_effective_at, l.overhead_in_tokens, l.overhead_baseline_tokens,
	l.overhead_last_tokens, l.overhead_measured_at, l.overhead_min_tokens, l.overhead_median_tokens, l.overhead_cache_ppm, l.overhead_cache_source,
	l.po_item_id, l.data_policy, l.data_policy_pending, l.data_policy_effective_at, l.data_policy_updated_at`

type scanner interface{ Scan(...any) error }

// listingDest 返回 ListingCols 对应的扫描目标。
func listingDest(l *Listing) []any {
	return []any{&l.ID, &l.AssetID, &l.SellerID, &l.ModelCode, &l.UpstreamModel, &l.Protocol, &l.SourceTag, &l.ShortCode, &l.Status,
		&l.PausedBy, &l.PauseReason, &l.PauseNote, &l.VerifyStatus, &l.LastVerifiedAt, &l.LastReportID, &l.RPM, &l.TPM,
		&l.CurrentPriceID, &l.Weight, &l.RouteTier, &l.EngineState, &l.Version, &l.EngineSyncedVersion, &l.ListedAt, &l.CreatedAt, &l.UpdatedAt,
		&l.StatusChangedAt, &l.PausedAt, &l.DelistedAt, &l.DelistViolation, &l.ActivationRequestedAt, &l.AutoApproved,
		&l.PriceCapSince, &l.LowPriceWatchUntil, &l.WeightOverride, &l.RouteScorePPM,
		&l.PendingUpstreamModel, &l.PendingRPM, &l.PendingTPM, &l.PendingVersionID,
		&l.OverheadBearer, &l.OverheadBearerPending, &l.OverheadBearerEffectiveAt, &l.OverheadIn, &l.OverheadBaseline,
		&l.OverheadLast, &l.OverheadMeasuredAt, &l.OverheadMin, &l.OverheadMedian, &l.OverheadCachePPM, &l.OverheadCacheSrc,
		&l.POItemID, &l.DataPolicyRaw, &l.DataPolicyPendingRaw, &l.DataPolicyEffectiveAt, &l.DataPolicyUpdatedAt}
}

func scanListing(row scanner) (*Listing, error) {
	var l Listing
	if err := row.Scan(listingDest(&l)...); err != nil {
		return nil, err
	}
	return &l, nil
}

// ErrNotFound 表示对象不存在（或不属于当前卖家）。
var ErrNotFound = errors.New("asset: 不存在")

// GetListing 读一个 listing；forUpdate 时加行锁（q 必须是事务）。
func GetListing(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Listing, error) {
	sql := `SELECT ` + ListingCols + ` FROM listings l WHERE l.id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	l, err := scanListing(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return l, err
}

// Asset 是 assets 的一行（不含密文列）。
type Asset struct {
	ID, SellerID          int64
	Type                  int16
	Name                  string
	Summary               *string
	BaseURL, BaseHost     string
	BasePort              int
	ResolvedIPs           []string
	Protocol, SourceTag   int16
	EndpointID            *int64
	KeyFingerprint        string
	SourceNote            *string
	CurrentVersionID      *int64
	DeletedAt             *time.Time
	CreatedAt, UpdatedAt  time.Time
	TimeoutSec            int
	StreamTimeoutSec      int
	KeyDestroyedAt        *time.Time
	PendingKind           *int16
	PendingFull           bool
	PendingVersionID      *int64
	PendingKeyFingerprint *string
	PendingBaseURL        *string
	PendingBaseHost       *string
	PendingBasePort       *int
	PendingSourceTag      *int16
	PendingEndpointID     *int64
	PendingRequestedAt    *time.Time
	// 卖家出站代理：只读明文的类型、主机、端口与「是否配了账号」「是否有密文」，密文与凭证不进内存。
	ProxyScheme         *int16
	ProxyHost           *string
	ProxyPort           *int
	ProxyUserSet        bool
	ProxyRev            int
	PendingProxyScheme  *int16
	PendingProxyHost    *string
	PendingProxyPort    *int
	PendingProxyUserSet bool
	PendingProxyClear   bool
}

// HasProxy 报告资产当前（正式配置）是否配了出站代理。
func (a *Asset) HasProxy() bool { return a.ProxyScheme != nil }

// PendingProxy 报告待生效配置下是否走代理：换代理（kind 5）看待生效列（「去掉代理」为否），换 Key、换地址沿用正式代理。
// 没有待生效变更时与 HasProxy 相同。
func (a *Asset) PendingProxy() bool {
	if a.PendingKind != nil && *a.PendingKind == enum.ReviewProxyChange {
		return a.PendingProxyScheme != nil && !a.PendingProxyClear
	}
	return a.HasProxy()
}

// AssetCols 是 scanAsset 对应的列（表别名 a）。
const AssetCols = `a.id, a.seller_id, a.type, a.name, a.summary, a.base_url, a.base_host, a.base_port, COALESCE(a.resolved_ips::text[], '{}'),
	a.protocol, a.source_tag, a.endpoint_id, a.api_key_fingerprint, a.source_note, a.current_version_id, a.deleted_at, a.created_at, a.updated_at,
	a.timeout_sec, a.stream_timeout_sec, a.key_destroyed_at, a.pending_kind, a.pending_full, a.pending_version_id, a.pending_key_fingerprint,
	a.pending_base_url, a.pending_base_host, a.pending_base_port, a.pending_source_tag, a.pending_endpoint_id, a.pending_requested_at,
	a.proxy_scheme, a.proxy_host, a.proxy_port, a.proxy_user_set, a.proxy_rev,
	a.pending_proxy_scheme, a.pending_proxy_host, a.pending_proxy_port, a.pending_proxy_user_set, a.pending_proxy_clear`

func scanAsset(row scanner) (*Asset, error) {
	var a Asset
	err := row.Scan(&a.ID, &a.SellerID, &a.Type, &a.Name, &a.Summary, &a.BaseURL, &a.BaseHost, &a.BasePort, &a.ResolvedIPs,
		&a.Protocol, &a.SourceTag, &a.EndpointID, &a.KeyFingerprint, &a.SourceNote, &a.CurrentVersionID, &a.DeletedAt, &a.CreatedAt, &a.UpdatedAt,
		&a.TimeoutSec, &a.StreamTimeoutSec, &a.KeyDestroyedAt, &a.PendingKind, &a.PendingFull, &a.PendingVersionID, &a.PendingKeyFingerprint,
		&a.PendingBaseURL, &a.PendingBaseHost, &a.PendingBasePort, &a.PendingSourceTag, &a.PendingEndpointID, &a.PendingRequestedAt,
		&a.ProxyScheme, &a.ProxyHost, &a.ProxyPort, &a.ProxyUserSet, &a.ProxyRev,
		&a.PendingProxyScheme, &a.PendingProxyHost, &a.PendingProxyPort, &a.PendingProxyUserSet, &a.PendingProxyClear)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetAsset 读一个未删除的资产；forUpdate 时加行锁。
func GetAsset(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Asset, error) {
	sql := `SELECT ` + AssetCols + ` FROM assets a WHERE a.id = $1 AND a.deleted_at IS NULL`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	a, err := scanAsset(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return a, err
}

// KeyAAD 是卖家上游 Key 的附加认证数据（绑定资产行，防止密文被挪到别的行；用途标签由 SealFor 另外绑定）。
// 待生效的新 Key（pending_key_cipher）用同一个 AAD：切换时只搬列、不需要解密（api 进程没有解密权限）。
func KeyAAD(assetID int64) string { return "asset:" + ids.Format(ids.Asset, assetID) }

// ErrKeyDestroyed 表示 Key 密文已按保留期销毁，需要卖家重新提交 Key。
var ErrKeyDestroyed = errors.New("asset: 上游 Key 已销毁")

// OpenUpstreamKey 解密资产的上游 Key（只有 worker、probe 的 Opener 有 PurposeUpstreamKey 权限；api 进程返回 crypto.ErrDecryptNotPermitted）。
// pending 为真时解密待生效的新 Key（换 Key 的验真用）；没有待生效 Key 时回落到正式 Key。调用方用完调 crypto.Zero 清零。
// 每次解密写一条 kms.decrypt 审计由调用方在自己的事务里写（见 auditDecrypt）。
func OpenUpstreamKey(ctx context.Context, q db.Querier, opener crypto.PurposeOpener, assetID int64, pending bool) ([]byte, error) {
	var ct, dek []byte
	var ver string
	var pct, pdek []byte
	var pver *string
	var destroyed *time.Time
	err := q.QueryRow(ctx, `SELECT api_key_cipher, dek_wrapped, kek_version, pending_key_cipher, pending_dek_wrapped, pending_kek_version, key_destroyed_at
		FROM assets WHERE id = $1`, assetID).Scan(&ct, &dek, &ver, &pct, &pdek, &pver, &destroyed)
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if pending && pct != nil && pver != nil {
		return opener.OpenFor(ctx, crypto.PurposeUpstreamKey, crypto.Sealed{Ciphertext: pct, WrappedDEK: pdek, KEKVersion: *pver}, KeyAAD(assetID))
	}
	if destroyed != nil || len(ct) == 0 {
		return nil, ErrKeyDestroyed
	}
	return opener.OpenFor(ctx, crypto.PurposeUpstreamKey, crypto.Sealed{Ciphertext: ct, WrappedDEK: dek, KEKVersion: ver}, KeyAAD(assetID))
}
