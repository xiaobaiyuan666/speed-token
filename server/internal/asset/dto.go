package asset

import (
	"context"
	"math"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 对外的 DTO（README「API 的 JSON 约定」：ID 带前缀、状态英文码、金额 *_micros、单价 *_micros_per_m、比例 *_ppm）。

type pricePair struct {
	In  int64 `json:"price_in_micros_per_m"`
	Out int64 `json:"price_out_micros_per_m"`
}

type metricsDTO struct {
	SuccessRatePPM *int  `json:"success_rate_ppm"` // 样本不足 market_min_samples 时为 null（界面显示「—」）
	TTFTP50ms      *int  `json:"ttft_p50_ms"`
	Rate429PPM     *int  `json:"rate_429_ppm"`
	SampleN        int64 `json:"sample_n"`
}

type stats24hDTO struct {
	Requests     int64 `json:"requests"`
	Successes    int64 `json:"successes"`
	VolumeTokens int64 `json:"volume_tokens"`
	GrossMicros  int64 `json:"gross_amount_micros"`
}

type reviewBrief struct {
	ID          string            `json:"id"`
	Type        enum.ReviewType   `json:"type"`
	Status      enum.ReviewStatus `json:"status"`
	Opinion     *string           `json:"opinion"`
	SubmittedAt time.Time         `json:"submitted_at"`
	DecidedAt   *time.Time        `json:"decided_at"`
}

// ListingDTO 是挂牌的对外形式（挂牌子表、「挂牌」页签；管理端 「在售」「已暂停」页签）。
type ListingDTO struct {
	ID                 string              `json:"id"`
	AssetID            string              `json:"asset_id"`
	AssetName          string              `json:"asset_name"`
	SellerID           string              `json:"seller_id"`
	ModelCode          string              `json:"model_code"`
	ModelName          string              `json:"model_display_name"`
	UpstreamModel      string              `json:"upstream_model"`
	ShortCode          *string             `json:"short_code"` // 上架过才有
	Status             enum.ListingStatus  `json:"status"`
	SubStatus          *string             `json:"sub_status"` // need_more（草稿且被要求补充）、activating（审核通过、上架生效中）
	PausedBy           *enum.PausedBy      `json:"paused_by"`
	PauseReason        *string             `json:"pause_reason"`
	PauseNote          *string             `json:"pause_note"`
	PausedAt           *time.Time          `json:"paused_at"`
	VerifyStatus       enum.VerifyStatus   `json:"verify_status"`
	LastVerifiedAt     *time.Time          `json:"last_verified_at"`
	LastReportID       *string             `json:"last_report_id"`
	Protocol           enum.Protocol       `json:"protocol"`
	SourceTag          enum.SourceTag      `json:"source_tag"`
	RPMLimit           int                 `json:"rpm_limit"`
	TPMLimit           int                 `json:"tpm_limit"`
	Price              *pricing.VersionDTO `json:"price"`
	ScheduledPrice     *pricing.VersionDTO `json:"scheduled_price"` // 已提交、尚未生效的改价
	PriceChangesLeft   int64               `json:"price_changes_left"`
	PriceChangesSystem int64               `json:"price_changes_system"` // 近 24 小时系统代提交的改价数（已计入上面的次数）
	MarketMin          *pricePair          `json:"market_min"`           // 含本人挂牌（行情表口径）
	IsMarketMin        bool                `json:"is_market_min"`
	PriceRank          int                 `json:"price_rank"` // 同模型报价表里的名次（1 起，不在报价表为 0）
	PriceRankTotal     int                 `json:"price_rank_total"`
	BelowFloor         bool                `json:"below_floor"`
	AboveCap           bool                `json:"above_cap"` // 限价下调后挂牌价超出上限（cap_grace_days 内需调整）
	LowPriceWatchUntil *time.Time          `json:"low_price_watch_until"`
	Metrics1h          metricsDTO          `json:"metrics_1h"`
	// 近 1 小时质量档位 normal / degraded / fallback：与报价表同一函数 market.QualityTier，前端不再自算阈值
	QualityTier     string           `json:"quality_tier"`
	Metrics24h      metricsDTO       `json:"metrics_24h"`
	Stats24h        stats24hDTO      `json:"stats_24h"`
	Weight          int              `json:"weight"`
	WeightOverride  *int             `json:"weight_override"`
	RouteTier       enum.RouteTier   `json:"route_tier"`
	RouteScorePPM   *int             `json:"route_score_ppm"`
	EngineState     enum.EngineState `json:"engine_state"`
	AutoApproved    bool             `json:"auto_approved"`
	DelistViolation bool             `json:"delist_violation"`
	ActiveReview    *reviewBrief     `json:"active_review"`
	LatestReview    *reviewBrief     `json:"latest_review"`
	RejectReason    *string          `json:"reject_reason"` // 已驳回时的原因：人工驳回的审核意见，或验真未通过的原因；其他状态为 null
	RejectSource    *string          `json:"reject_source"` // review（人工审核驳回）/ verification（验真未通过）；其他状态为 null
	PendingChange   *pendingDTO      `json:"pending_change"`
	// 附加提示词：承担方式、公示中的承担方式变更（seller→buyer 到 effective_at 生效）、
	// 生效值（计费、路由、展示用；null = 未实测）、基线、最近实测、实测时间、每次固定成本（生效值 × 非缓存输入价，向上取整；只作展示）。
	OverheadBearer            enum.OverheadBearer  `json:"overhead_bearer"`
	OverheadBearerPending     *enum.OverheadBearer `json:"overhead_bearer_pending"`
	OverheadBearerEffectiveAt *time.Time           `json:"overhead_bearer_effective_at"`
	OverheadTokens            *int64               `json:"overhead_tokens"`
	OverheadLastTokens        *int64               `json:"overhead_last_tokens"`
	OverheadBaselineTokens    *int64               `json:"overhead_baseline_tokens"`
	OverheadMeasuredAt        *time.Time           `json:"overhead_measured_at"`
	// overhead_tokens 是分布上限 max（计费扣减上限、核对、余额预检用）；min～max 是展示区间，中位数用于比价；
	// overhead_unstable = max − min ≥ max(1000, 10% × max)（「附加量不固定」）
	OverheadMinTokens    *int64 `json:"overhead_min_tokens"`
	OverheadMedianTokens *int64 `json:"overhead_median_tokens"`
	OverheadUnstable     bool   `json:"overhead_unstable"`
	// 附加部分缓存命中比例（ppm，null 未知）与来源 verification / traffic / liveness
	OverheadCacheHitPPM *int64  `json:"overhead_cache_hit_ppm"`
	OverheadCacheSource *string `json:"overhead_cache_source"`
	// 每次固定成本：overhead_cost_micros 是期望值（中位数 × 按缓存命中折算的输入价），overhead_cost_max_micros 是全价上限（max × 输入价）
	OverheadCostMicros    *int64 `json:"overhead_cost_micros"`
	OverheadCostMaxMicros *int64 `json:"overhead_cost_max_micros"`
	// 数据政策：data_policy 为 null = 全部未声明，对象里某项为 null = 该项未声明；
	// 公示中的变更（对买家更不利的，到 data_policy_effective_at 生效）放 data_policy_pending（{} = 公示期满后撤回全部声明）
	DataPolicy            *datapolicy.Policy `json:"data_policy"`
	DataPolicyPending     *datapolicy.Policy `json:"data_policy_pending"`
	DataPolicyEffectiveAt *time.Time         `json:"data_policy_effective_at"`
	DataPolicyUpdatedAt   *time.Time         `json:"data_policy_updated_at"`
	ListedAt              *time.Time         `json:"listed_at"`
	// AutoRetest：暂停中挂牌的系统自动重测进度（卖家「我的卖出」写明下一次重测、预算停测、下架时间）；未暂停为 null
	AutoRetest     *verification.AutoRetestStatus `json:"auto_retest"`
	RecoveryTask   *recoveryTask                  `json:"recovery_task,omitempty"`
	RecoveryResult *recoveryResult                `json:"recovery_result,omitempty"`
	// 能力声明与核实结果（capabilities）；目录模型类型（model_kind，收尾：向量、重排挂牌显示类型标签、输出价「不计费」）
	capsDTO
	StatusChangedAt time.Time `json:"status_changed_at"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// fillOverhead 填附加提示词的字段（不含每次固定成本：要价格版本，在 buildListingDTO 里算）。
func fillOverhead(o *ListingDTO, l *Listing) {
	o.OverheadBearer = enum.OverheadBearer(l.OverheadBearer)
	if o.OverheadBearer == 0 {
		o.OverheadBearer = enum.OverheadBearer(enum.OverheadSeller)
	}
	if l.OverheadBearerPending != nil {
		p := enum.OverheadBearer(*l.OverheadBearerPending)
		o.OverheadBearerPending, o.OverheadBearerEffectiveAt = &p, l.OverheadBearerEffectiveAt
	}
	o.OverheadTokens, o.OverheadLastTokens, o.OverheadBaselineTokens = l.OverheadIn, l.OverheadLast, l.OverheadBaseline
	o.OverheadMeasuredAt = l.OverheadMeasuredAt
	o.OverheadMinTokens, o.OverheadMedianTokens = l.OverheadMin, l.OverheadMedian
	if l.OverheadIn != nil {
		// 回填前的行（只有一个值）：min = 中位数 = max
		if o.OverheadMinTokens == nil {
			o.OverheadMinTokens = l.OverheadIn
		}
		if o.OverheadMedianTokens == nil {
			o.OverheadMedianTokens = l.OverheadIn
		}
	}
	o.OverheadCacheHitPPM = l.OverheadCachePPM
	if l.OverheadCacheSrc != nil {
		src := OverheadCacheSourceCode(*l.OverheadCacheSrc)
		o.OverheadCacheSource = &src
	}
}

// OverheadCacheSourceCode 是 listings.overhead_cache_source 的对外编码：1 verification（验真实测，第一个样本）2 traffic（买家实际流量中位数）
// 3 liveness（平台探活样本中位数）。
func OverheadCacheSourceCode(v int16) string {
	switch v {
	case 2:
		return "traffic"
	case 3:
		return "liveness"
	}
	return "verification"
}

// overheadDist 是挂牌的生效分布（OverheadIn 为 nil 时为零值）。
func overheadDist(l *Listing) overhead.Dist {
	if l.OverheadIn == nil {
		return overhead.Dist{}
	}
	d := overhead.Dist{Min: *l.OverheadIn, Median: *l.OverheadIn, Max: *l.OverheadIn}
	if l.OverheadMin != nil {
		d.Min = *l.OverheadMin
	}
	if l.OverheadMedian != nil {
		d.Median = *l.OverheadMedian
	}
	return d
}

// cachePPMOr 是缓存命中比例，未知为 -1（按全价）。
func cachePPMOr(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

type pendingDTO struct {
	Kind           enum.ReviewType `json:"kind"`
	AssetVersionID string          `json:"asset_version_id"`
	RPMLimit       *int            `json:"rpm_limit,omitempty"`
	TPMLimit       *int            `json:"tpm_limit,omitempty"`
	UpstreamModel  *string         `json:"upstream_model,omitempty"`
	BaseHost       *string         `json:"base_host,omitempty"`
	KeyMasked      *string         `json:"key_masked,omitempty"`
	FullReview     bool            `json:"full_review"`
	RequestedAt    *time.Time      `json:"requested_at,omitempty"`
	// 换出站代理（proxy_change）：新代理（不含凭证），或 proxy_cleared = 去掉代理
	Proxy        *ProxyView `json:"proxy,omitempty"`
	ProxyCleared bool       `json:"proxy_cleared,omitempty"`
}

func brief(r *reviewdb.Review) *reviewBrief {
	if r == nil {
		return nil
	}
	return &reviewBrief{ID: ids.Format(ids.ListingReview, r.ID), Type: enum.ReviewType(r.Type), Status: enum.ReviewStatus(r.Status),
		Opinion: r.Opinion, SubmittedAt: r.SubmittedAt, DecidedAt: r.DecidedAt}
}

func loadMetrics(ctx context.Context, q db.Querier, listingID int64, window int16, minN int64) metricsDTO {
	var m metricsDTO
	var sr, ttft, r429 *int
	var n int64
	if err := q.QueryRow(ctx, `SELECT success_rate_ppm, ttft_p50_ms, rate_429_ppm, sample_n FROM listing_metrics WHERE listing_id = $1 AND time_window = $2`,
		listingID, window).Scan(&sr, &ttft, &r429, &n); err != nil {
		return m
	}
	m.SampleN = n
	if n >= minN {
		m.SuccessRatePPM, m.TTFTP50ms, m.Rate429PPM = sr, ttft, r429
	}
	return m
}

// quality1h 按近 1 小时指标给质量档位：与报价表同口径（market.QualityTier），
// 样本不足时 loadMetrics 已把成功率置空，这里只看路由层级。
func quality1h(routeTier int16, m metricsDTO, minN int64) string {
	var sr *int32
	if m.SuccessRatePPM != nil {
		v := int32(*m.SuccessRatePPM)
		sr = &v
	}
	return market.QualityTier(routeTier, sr, int32(min(m.SampleN, math.MaxInt32)), minN)
}

// buildListingDTO / buildListingDTOs 在 listing_batch.go（按页批量查询）。

// AssetDTO 是资产的对外形式（资产行、接入配置）。卖家侧只回显主机名与 Key 后四位；管理端另给完整地址（BaseURL）。
type AssetDTO struct {
	ID               string         `json:"id"`
	SellerID         string         `json:"seller_id"`
	Type             enum.AssetType `json:"type"`
	Name             string         `json:"name"`
	Summary          *string        `json:"summary"`
	SourceNote       *string        `json:"source_note"`
	BaseHost         string         `json:"base_host"`
	BaseURL          *string        `json:"base_url,omitempty"` // 只有管理端返回
	ResolvedIPs      []string       `json:"resolved_ips,omitempty"`
	Protocol         enum.Protocol  `json:"protocol"`
	SourceTag        enum.SourceTag `json:"source_tag"`
	EndpointVendor   *string        `json:"endpoint_vendor"`
	KeyMasked        string         `json:"key_masked"`
	KeyDestroyed     bool           `json:"key_destroyed"`
	Proxy            *ProxyView     `json:"proxy"` // 卖家出站代理（不含凭证）；不配为 null。详情里另带近 24 小时失败统计
	TimeoutSec       int            `json:"timeout_sec"`
	StreamTimeoutSec int            `json:"stream_timeout_sec"`
	CurrentVersionID *string        `json:"current_version_id"`
	Counts           map[string]int `json:"listing_counts"` // 按挂牌状态英文码计数
	Gross24hMicros   int64          `json:"gross_24h_micros"`
	PendingChange    *pendingDTO    `json:"pending_change"`
	LatestProbe      *probeBrief    `json:"latest_probe"`
	Listings         []ListingDTO   `json:"listings,omitempty"`
	// 卖家中心资产页提示（方案 10.2）：该资产生效中的平台采购预留（预留 RPM / TPM、是否独家）；没有为 []，管理端不返回
	POReservations []POReservation `json:"po_reservations,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`

	// ResponsesNative：卖家声明上游原生支持 Responses API；ResponsesNativeAuto：官方直连 OpenAI 接入点，不用声明也按原生处理
	ResponsesNative     bool `json:"responses_native"`
	ResponsesNativeAuto bool `json:"responses_native_auto"`

	// 上游平台分组：只有卖家侧带（嵌入指针，管理端为 nil 时整组省略，管理端 DTO 不变）；不含任何成本、倍率字段
	*AssetPlatformRef
}

// AssetPlatformRef 是资产所属的上游平台与卖家填写的分组名、分组说明；非平台资产各项为 null。
type AssetPlatformRef struct {
	PlatformID   *string `json:"platform_id"`
	PlatformName *string `json:"platform_name"`
	GroupName    *string `json:"group_name"`
	GroupNote    *string `json:"group_note"`
}

// loadPlatformRef 读资产的上游平台引用。
func loadPlatformRef(ctx context.Context, q db.Querier, assetID int64) *AssetPlatformRef {
	ref := &AssetPlatformRef{}
	var pid *int64
	if err := q.QueryRow(ctx, `SELECT a.platform_id, p.name, a.group_name, a.group_note FROM assets a LEFT JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.id = $1`, assetID).Scan(&pid, &ref.PlatformName, &ref.GroupName, &ref.GroupNote); err != nil {
		return ref
	}
	ref.PlatformID = fmtIDPtr(ids.SupplierPlatform, pid)
	return ref
}

type probeBrief struct {
	TaskID       string     `json:"task_id"`
	Status       string     `json:"status"`
	FinishedAt   *time.Time `json:"finished_at"`
	Connectivity *string    `json:"connectivity"`
}

// buildAssetDTO / buildAssetDTOs 在 asset_batch.go（按页批量查询）。

// loadAssetDetail 读资产详情（含全部挂牌）。sellerID ≠ 0 时校验归属。
func loadAssetDetail(ctx context.Context, d *app.Deps, assetID, sellerID int64, admin bool) (*AssetDTO, error) {
	a, err := GetAsset(ctx, d.DB, assetID, false)
	if err != nil || (sellerID != 0 && a.SellerID != sellerID) {
		return nil, notFoundAsset
	}
	o, err := buildAssetDTO(ctx, d, a, admin)
	if err != nil {
		return nil, err
	}
	fillProxyFailures(ctx, d.DB, &o, a.ID, nowOf(d))
	listSQL := `SELECT ` + ListingCols + ` FROM listings l WHERE l.asset_id = $1 AND l.po_item_id IS NULL ORDER BY l.model_code`
	if admin {
		listSQL = `SELECT ` + ListingCols + ` FROM listings l WHERE l.asset_id = $1 ORDER BY l.model_code, l.id`
	}
	rows, err := d.DB.Query(ctx, listSQL, assetID)
	if err != nil {
		return nil, err
	}
	var ls []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ls = append(ls, l)
	}
	rows.Close()
	names := make([]string, len(ls))
	for i := range ls {
		names[i] = a.Name
	}
	dtos, err := buildListingDTOs(ctx, d, ls, names) // 批量组装
	if err != nil {
		return nil, err
	}
	if !admin && sellerID != 0 {
		if err := fillRecovery(ctx, d, ls, dtos, sellerID); err != nil {
			return nil, err
		}
	}
	o.Listings = append([]ListingDTO{}, dtos...)
	return &o, nil
}

// ListingView 返回一个挂牌的对外形式（管理端挂牌详情用；审核队列一页用批量版 ListingViews）。
func ListingView(ctx context.Context, d *app.Deps, listingID int64) (ListingDTO, error) {
	l, err := GetListing(ctx, d.DB, listingID, false)
	if err != nil {
		return ListingDTO{}, err
	}
	var name string
	if err := d.DB.QueryRow(ctx, `SELECT name FROM assets WHERE id = $1`, l.AssetID).Scan(&name); err != nil {
		return ListingDTO{}, err
	}
	return buildListingDTO(ctx, d, l, name)
}

// AdminAssetView 返回资产的管理端形式（完整接口地址、解析到的 IP；不含 Key）。
func AdminAssetView(ctx context.Context, d *app.Deps, assetID int64) (AssetDTO, error) {
	a, err := GetAsset(ctx, d.DB, assetID, false)
	if err != nil {
		return AssetDTO{}, err
	}
	o, err := buildAssetDTO(ctx, d, a, true)
	if err == nil {
		fillProxyFailures(ctx, d.DB, &o, a.ID, nowOf(d))
	}
	return o, err
}
