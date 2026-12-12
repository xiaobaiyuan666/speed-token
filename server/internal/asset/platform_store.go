package asset

import (
	"context"
	"errors"
	"net/url"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 上游平台（实施细则 3.1、3.2、4.1）：一个上游 = 一个卖家下的一个平台，
// 平台 → 分组 = 资产 → 挂牌。平台只存卖家填写与算出的数字（名称、地址、充值汇率、加价、同步设置、代理展示字段、余额），
// 不存上游原文、登录令牌、代理密文（代理密文按分组资产各封一份，第 0 节第 3 条）。

// Platform 是 supplier_platforms 的一行。
type Platform struct {
	ID, SellerID      int64
	Name              string
	BaseURL, BaseHost string
	BasePort          int
	Type, Status      int16
	ProxyScheme       *int16
	ProxyHost         *string
	ProxyPort         *int
	ProxyUserSet      bool
	FxPPM, MarkupPPM  int64
	BillCurrency      string
	SyncConsentAt     *time.Time
	SyncMode          int16
	PauseOnLoss       bool
	SyncCaps          int16
	CapsCheckedAt     *time.Time
	BalanceKeyAssetID *int64
	BalanceNano       *int64
	BalanceCheckedAt  *time.Time
	BalanceAlertNano  *int64
	DeletedAt         *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// HasProxy 报告平台配了卖家出站代理（展示字段）。
func (p *Platform) HasProxy() bool { return p.ProxyScheme != nil }

const platformCols = `id, seller_id, name, base_url, base_host, base_port, platform_type, status, proxy_scheme, proxy_host, proxy_port, proxy_user_set,
	recharge_fx_ppm, markup_ppm, bill_currency, sync_consent_at, sync_mode, pause_on_loss, sync_caps, caps_checked_at, balance_key_asset_id,
	balance_nano, balance_checked_at, balance_alert_nano, deleted_at, created_at, updated_at`

// platformDest 是 platformCols 的扫描目标（顺序一致）。
func platformDest(p *Platform) []any {
	return []any{&p.ID, &p.SellerID, &p.Name, &p.BaseURL, &p.BaseHost, &p.BasePort, &p.Type, &p.Status, &p.ProxyScheme, &p.ProxyHost, &p.ProxyPort,
		&p.ProxyUserSet, &p.FxPPM, &p.MarkupPPM, &p.BillCurrency, &p.SyncConsentAt, &p.SyncMode, &p.PauseOnLoss, &p.SyncCaps, &p.CapsCheckedAt,
		&p.BalanceKeyAssetID, &p.BalanceNano, &p.BalanceCheckedAt, &p.BalanceAlertNano, &p.DeletedAt, &p.CreatedAt, &p.UpdatedAt}
}

func scanPlatform(row scanner) (*Platform, error) {
	var p Platform
	err := row.Scan(platformDest(&p)...)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

var errPlatformNotFound = httpx.NotFound("上游平台不存在")

// getPlatform 读卖家自己的、未删除的平台；别人的一律 404。forUpdate 时加行锁（q 必须是事务）。
func getPlatform(ctx context.Context, q db.Querier, id, sellerID int64, forUpdate bool) (*Platform, error) {
	sql := `SELECT ` + platformCols + ` FROM supplier_platforms WHERE id = $1 AND deleted_at IS NULL`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	p, err := scanPlatform(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) || (err == nil && p.SellerID != sellerID) {
		return nil, errPlatformNotFound
	}
	return p, err
}

// platformFromPath 解析路径里的 {id} 并读平台。
func platformFromPath(ctx context.Context, q db.Querier, idStr string, sellerID int64, forUpdate bool) (*Platform, error) {
	id, err := ids.Parse(ids.SupplierPlatform, idStr)
	if err != nil {
		return nil, errPlatformNotFound
	}
	return getPlatform(ctx, q, id, sellerID, forUpdate)
}

// platformAssets 返回平台下未删除的分组资产 ID（按建立时间）。
func platformAssets(ctx context.Context, q db.Querier, platformID int64) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT id FROM assets WHERE platform_id = $1 AND deleted_at IS NULL ORDER BY created_at, id`, platformID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// originOf 返回地址的 scheme://host[:port]（去掉路径）。平台识别、读分组、建 Key 的接口都在站点根路径下。
func originOf(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("asset: 地址不合规")
	}
	return u.Scheme + "://" + u.Host, nil
}

// ---- 对外形式 ----

type syncCapsDTO struct {
	Billing bool `json:"billing"`
	Usage   bool `json:"usage"`
}

// PlatformDTO 是上游平台的对外形式（实施细则 4.1）。
type PlatformDTO struct {
	ID                string                      `json:"id"`
	Name              string                      `json:"name"`
	BaseURL           string                      `json:"base_url"`
	BaseHost          string                      `json:"base_host"`
	PlatformType      enum.PlatformType           `json:"platform_type"`
	Status            enum.SupplierPlatformStatus `json:"status"`
	Proxy             *ProxyView                  `json:"proxy"`
	RechargeFx        string                      `json:"recharge_fx"`
	RechargeFxPPM     int64                       `json:"recharge_fx_ppm"`
	BillCurrency      string                      `json:"bill_currency"`
	MarkupPercent     string                      `json:"markup_percent"`
	MarkupPPM         int64                       `json:"markup_ppm"`
	FeeRatePPM        int64                       `json:"fee_rate_ppm"`
	SyncMode          enum.SyncMode               `json:"sync_mode"`
	SyncConsentAt     *time.Time                  `json:"sync_consent_at"`
	PauseOnLoss       bool                        `json:"pause_on_loss"`
	SyncCaps          syncCapsDTO                 `json:"sync_caps"`
	CapsCheckedAt     *time.Time                  `json:"caps_checked_at"`
	BalanceKeyAssetID *string                     `json:"balance_key_asset_id"`
	BalanceAlertNano  *int64                      `json:"balance_alert_usd_nano"`
	GroupsN           int                         `json:"groups_n"`
	ListedN           int                         `json:"listed_n"`
	VerifyingN        int                         `json:"verifying_n"`
	PausedN           int                         `json:"paused_n"`
	RejectedN         int                         `json:"rejected_n"` // 验真未通过（驳回）的挂牌数
	SyncEnabled       bool                        `json:"sync_enabled"`
	CreatedAt         time.Time                   `json:"created_at"`
	UpdatedAt         time.Time                   `json:"updated_at"`
}

// markupScale 是加价百分数的换算：markup_percent "10" → 100000 ppm（百分数 × 1e4，最多 4 位小数）。
const markupScale = 10_000

// feeRatePPM 读卖家当前服务费率；没有生效的平台费率时返回 0（只用于展示与预览，提交改价时 submitChange 另行校验）。
func feeRatePPM(ctx context.Context, q db.Querier, sellerID int64, now time.Time) int64 {
	f, err := pricing.FeeRateAt(ctx, q, sellerID, now)
	if err != nil {
		return 0
	}
	return int64(f.RatePPM)
}

func buildPlatformDTO(ctx context.Context, d *app.Deps, q db.Querier, p *Platform) (PlatformDTO, error) {
	o := PlatformDTO{ID: ids.Format(ids.SupplierPlatform, p.ID), Name: p.Name, BaseURL: p.BaseURL, BaseHost: p.BaseHost,
		PlatformType: enum.PlatformType(p.Type), Status: enum.SupplierPlatformStatus(p.Status),
		Proxy:      proxyViewOf(p.ProxyScheme, p.ProxyHost, p.ProxyPort, p.ProxyUserSet),
		RechargeFx: upcost.FormatDecimal(p.FxPPM, upcost.Unit), RechargeFxPPM: p.FxPPM, BillCurrency: p.BillCurrency,
		MarkupPercent: upcost.FormatDecimal(p.MarkupPPM, markupScale), MarkupPPM: p.MarkupPPM,
		FeeRatePPM: feeRatePPM(ctx, q, p.SellerID, nowOf(d)), SyncMode: enum.SyncMode(p.SyncMode), SyncConsentAt: p.SyncConsentAt,
		PauseOnLoss: p.PauseOnLoss, SyncCaps: syncCapsDTO{Billing: p.SyncCaps&1 != 0, Usage: p.SyncCaps&2 != 0}, CapsCheckedAt: p.CapsCheckedAt,
		BalanceKeyAssetID: fmtIDPtr(ids.Asset, p.BalanceKeyAssetID), BalanceAlertNano: p.BalanceAlertNano,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
	o.SyncEnabled = true // 上游成本同步是内置规则，没有全站开关（字段保留给前端兼容）
	err := q.QueryRow(ctx, `SELECT (SELECT count(*) FROM assets WHERE platform_id = $1 AND deleted_at IS NULL)::int,
		count(*) FILTER (WHERE l.status = $2)::int, count(*) FILTER (WHERE l.status IN ($3, $4))::int, count(*) FILTER (WHERE l.status = $5)::int,
		count(*) FILTER (WHERE l.status = $6)::int
		FROM listings l JOIN assets a ON a.id = l.asset_id WHERE a.platform_id = $1 AND a.deleted_at IS NULL AND l.po_item_id IS NULL`,
		p.ID, enum.ListingListed, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingPaused, enum.ListingRejected).
		Scan(&o.GroupsN, &o.ListedN, &o.VerifyingN, &o.PausedN, &o.RejectedN)
	return o, err
}

// platformErr 是单个分组、单行的错误（code + 中文说明）。
type platformErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// rowErr 把错误转成对外的 {code, message}：业务错误给原文案，其他按内部错误（不回显细节）。
func rowErr(err error) *platformErr {
	if err == nil {
		return nil
	}
	he := httpx.AsError(err)
	if he.Code == httpx.CodeInternal {
		return &platformErr{Code: string(httpx.CodeInternal), Message: "处理失败，请稍后重试"}
	}
	return &platformErr{Code: string(he.Code), Message: he.Message}
}

// groupOpResult 是平台级操作里一个分组的结果。
type groupOpResult struct {
	AssetID string       `json:"asset_id"`
	OK      bool         `json:"ok"`
	Error   *platformErr `json:"error"`
}

type platformOpResp struct {
	Platform PlatformDTO     `json:"platform"`
	Groups   []groupOpResult `json:"groups"`
}
