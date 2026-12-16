package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

// 调用日志（/buy/logs、/sell/logs、/admin/logs）。只有元数据，没有正文。

// BillingLabel 是调用日志的「计费状态」：charged 已计费、charged_platform 已计费（平台计数）、
// charged_estimated 已计费（估算，含 estimated 与 platform_estimated）、failed 未计费（失败）、blocked 未计费（拦截）、probe 平台承担（探针）。
func BillingLabel(billingState, usageSource int16) string {
	switch billingState {
	case enum.BillingCharged:
		switch usageSource {
		case enum.UsagePlatform:
			return "charged_platform"
		case enum.UsageEstimated, enum.UsagePlatformEstimated:
			return "charged_estimated"
		}
		return "charged"
	case enum.BillingFailed:
		return "failed"
	case enum.BillingBlocked:
		return "blocked"
	case enum.BillingPlatformPaid:
		return "probe"
	}
	return ""
}

func routeModeCode(v *int16) string {
	if v != nil && *v == 2 {
		return "pinned"
	}
	return "smart"
}

type logFilter struct {
	from, to     time.Time
	userID       *int64
	sellerID     *int64
	listingID    *int64
	apiKeyID     *int64
	model        string
	requestID    string
	status       string // success | failed | blocked
	outcome      string // 交付明细仅从卖家挂牌进入
	billing      string // BillingLabel
	excludeProbe bool
	// 买家追踪号（精确匹配）与用量标签（精确匹配；untagged = 只看没打标签的）。只有买家本人与管理端能用，
	// 卖家视角不解析这两个参数。
	clientReqID string
	tag         string
	untagged    bool
	// 项目：projectID 精确匹配；unassigned = 只看未分组（project_id 为空）的。只有买家本人能用
	projectID  *int64
	unassigned bool
}

// parseProjectFilter 解析 project_id（prj_… 或 none = 未分组）；买家调用日志与导出用。
func (f *logFilter) parseProjectFilter(r *http.Request) error {
	switch v := strings.TrimSpace(r.URL.Query().Get("project_id")); v {
	case "":
	case "none":
		f.unassigned = true
	default:
		id, err := ids.Parse(ids.Project, v)
		if err != nil {
			return httpx.BadRequest("项目参数无效")
		}
		f.projectID = &id
	}
	return nil
}

// parseTrackFilter 解析 client_request_id、tag、untagged；买家与管理端调用日志用。
func (f *logFilter) parseTrackFilter(r *http.Request) error {
	q := r.URL.Query()
	f.clientReqID = strings.TrimSpace(q.Get("client_request_id"))
	if len(f.clientReqID) > 128 {
		return httpx.BadRequest("自定义请求 ID 最长 128 个字符")
	}
	f.tag = strings.TrimSpace(q.Get("tag"))
	if len([]rune(f.tag)) > 64 {
		return httpx.BadRequest("标签最长 64 个字符")
	}
	switch q.Get("untagged") {
	case "", "false", "0":
	case "true", "1":
		f.untagged = true
	default:
		return httpx.BadRequest("标签筛选值无效")
	}
	if f.untagged && f.tag != "" {
		return httpx.BadRequest("标签筛选条件冲突")
	}
	return nil
}

func parseLogFilter(r *http.Request, now time.Time) (logFilter, error) {
	q := r.URL.Query()
	f := logFilter{to: now.Add(time.Minute), from: now.Add(-24 * time.Hour)}
	parseT := func(k string, dst *time.Time) error {
		s := q.Get(k)
		if s == "" {
			return nil
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			*dst = t.UTC()
			return nil
		}
		if d, err := time.ParseInLocation("2006-01-02", s, clock.Shanghai); err == nil {
			if k == "to" {
				d = d.Add(24 * time.Hour)
			}
			*dst = d.UTC()
			return nil
		}
		return httpx.BadRequest("时间格式无效")
	}
	if err := parseT("from", &f.from); err != nil {
		return f, err
	}
	if err := parseT("to", &f.to); err != nil {
		return f, err
	}
	if !f.to.After(f.from) {
		return f, httpx.BadRequest("结束时间须晚于开始时间")
	}
	if f.to.Sub(f.from) > 31*24*time.Hour {
		return f, httpx.BadRequest("时间范围一次最长 31 天")
	}
	parseID := func(k string, kind ids.Kind) (*int64, error) {
		s := q.Get(k)
		if s == "" {
			return nil, nil
		}
		v, err := ids.Parse(kind, s)
		if err != nil {
			return nil, httpx.BadRequest("筛选参数无效")
		}
		return &v, nil
	}
	var err error
	if f.listingID, err = parseID("listing_id", ids.Listing); err != nil {
		return f, err
	}
	if f.apiKeyID, err = parseID("api_key_id", ids.APIKey); err != nil {
		return f, err
	}
	f.model = strings.TrimSpace(q.Get("model"))
	f.requestID = strings.TrimSpace(q.Get("request_id"))
	switch s := q.Get("status"); s {
	case "", "success", "failed", "blocked":
		f.status = s
	default:
		return f, httpx.BadRequest("状态筛选值无效")
	}
	switch s := q.Get("billing_state"); s {
	case "", "charged", "charged_platform", "charged_estimated", "failed", "blocked", "probe":
		f.billing = s
	default:
		return f, httpx.BadRequest("计费状态筛选值无效")
	}
	return f, nil
}

const deliveredSQL = `(u.billing_state IN (1, 4) AND ` + CompleteResponseSQL + `)`

// where 生成 WHERE 子句与参数（参数从 $1 开始）。
func (f logFilter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	add("u.request_time >= ?", f.from)
	add("u.request_time < ?", f.to)
	if f.userID != nil {
		add("u.user_id = ?", *f.userID)
	}
	if f.sellerID != nil {
		add("u.seller_id = ?", *f.sellerID)
	}
	if f.listingID != nil {
		add("u.listing_id = ?", *f.listingID)
	}
	if f.apiKeyID != nil {
		add("u.api_key_id = ?", *f.apiKeyID)
	}
	if f.model != "" {
		add("u.model_code = ?", f.model)
	}
	if f.requestID != "" {
		add("(u.base_request_id LIKE ? OR u.litellm_call_id LIKE ?)", strings.ReplaceAll(strings.ReplaceAll(f.requestID, "%", ""), "_", "\\_")+"%")
	}
	if f.outcome != "" {
		conds = append(conds, FinalDeliverySQL, "l.model_code = u.model_code AND l.seller_id = u.seller_id")
		if f.outcome == "all" {
			conds = append(conds, DeliveryOutcomeSQL+" <> 'blocked'")
		} else {
			add(DeliveryOutcomeSQL+" = ?", f.outcome)
		}
	}
	switch f.status {
	case "success":
		conds = append(conds, deliveredSQL)
	case "failed":
		conds = append(conds, "NOT "+deliveredSQL)
	case "blocked": // 被拦截（转发前就拒了，没发往上游）
		conds = append(conds, "u.billing_state = 3")
	}
	switch f.billing {
	case "charged":
		conds = append(conds, "u.billing_state = 1 AND u.usage_source = 1")
	case "charged_platform":
		conds = append(conds, "u.billing_state = 1 AND u.usage_source = 3")
	case "charged_estimated":
		conds = append(conds, "u.billing_state = 1 AND u.usage_source IN (2, 4)")
	case "failed":
		conds = append(conds, "u.billing_state = 2")
	case "blocked":
		conds = append(conds, "u.billing_state = 3")
	case "probe":
		conds = append(conds, "u.billing_state = 4")
	}
	if f.excludeProbe {
		conds = append(conds, "u.billing_state <> 4")
	}
	if f.clientReqID != "" {
		add("u.client_request_id = ?", f.clientReqID)
	}
	if f.tag != "" {
		add("u.usage_tag = ?", f.tag)
	}
	if f.untagged {
		conds = append(conds, "u.usage_tag IS NULL")
	}
	if f.projectID != nil {
		add("u.project_id = ?", *f.projectID)
	}
	if f.unassigned {
		conds = append(conds, "u.project_id IS NULL")
	}
	return strings.Join(conds, " AND "), args
}

// logRow 是一条调用记录的全部可展示字段；不同视角输出不同子集。
type logRow struct {
	Outcome           string
	ID                int64
	CallID            string
	RequestTime       time.Time
	EndedAt           *time.Time
	ModelCode         string
	ListingID         *int64
	ShortCode         *string
	AssetName         *string // 卖家展示名：nickname，未设置时为资产名称
	SelfOperated      *bool
	SourceTag         *int16
	RouteMode         *int16
	UserID            int64
	APIKeyID          *int64
	APIKeyName        *string
	SellerID          *int64
	In, Out, CR, CW   int64
	BuyerCost         int64
	PlatformFee       int64
	SellerIncome      int64
	DurationMs        *int32
	TTFTMs            *int32
	StatusCode        *int16
	Delivered         bool
	BillingState      int16
	UsageSource       int16
	CallType          int16
	IsStream          bool
	ErrorCode         *string
	UpIn, UpOut       *int64
	MeterIn           *int64
	MeterOut          *int64
	MeterState        *int16
	CountSkipped      bool
	PriceID           *int64
	FeePPM            int32
	PaidR, PaidT      int64
	PaidG             int64
	EngineCost        *int64
	ClientIP          *string
	ClientDisconnect  bool
	Attempts          []byte
	Source            int16
	OverheadTokens    int64    // 附加量 adj（seller / 探针已从 In、CR、CW 扣除，buyer 含在其中）
	OverheadBearer    *int16   // 计费时的承担方式；NULL = 旧行
	UpCR, UpCW        *int64   // 上游缓存读写原值；NULL = 旧行（CR、CW 是计费值，不能代替）
	InUncal, OutUncal bool     // 该侧平台计数没校准
	Attribution       *int16   // 失败归因来源：NULL 直接归因；1 引擎失败回调；2 首选挂牌兜底
	AttributedShorts  []string // 这条失败计入质量统计的挂牌短码
	ClientRequestID   *string  // 买家自带的 X-Request-Id
	UsageTag          *string  // 买家用量标签
	ProjectID         *int64   // 请求时 Key 所属项目
	ProjectName       *string
	RefCost           *int64 // 按官方参考价估算的同量成本：只有计费成功且模型有官方参考价的行有值
}

const logCols = `u.id, COALESCE(NULLIF(u.base_request_id,''), u.litellm_call_id), u.request_time, u.ended_at, u.model_code, u.listing_id, l.short_code,
	COALESCE((SELECT NULLIF(su.nickname, '') FROM users su WHERE su.id = u.seller_id), CASE WHEN l.po_item_id IS NULL THEN a.name ELSE 'SpeedToken 自营' END), sp.is_self_operated,
	u.source_tag, u.route_mode, u.user_id, k.id, k.name, u.seller_id, u.in_tokens, u.out_tokens, u.cache_read_tokens, u.cache_write_tokens,
	u.buyer_cost, u.platform_fee, u.seller_income, u.duration_ms, u.ttft_ms, u.status_code, u.billing_state, u.usage_source, u.call_type,
	u.is_stream, u.error_code, u.upstream_in_tokens, u.upstream_out_tokens, u.meter_in, u.meter_out, u.meter_state, u.count_skipped,
	u.price_id, u.fee_rate_ppm, u.paid_by_cash_refundable, u.paid_by_cash_transferred, u.paid_by_gift, u.engine_cost, host(u.client_ip),
	u.client_disconnected, u.attempts, u.source, u.overhead_tokens, u.overhead_bearer, u.upstream_cache_read_tokens, u.upstream_cache_write_tokens,
	u.in_uncalibrated, u.out_uncalibrated, u.listing_attribution,
	(SELECT array_agg(al.short_code ORDER BY al.id) FROM listings al WHERE al.id = ANY(u.attributed_listing_ids)),
	u.client_request_id, u.usage_tag, u.project_id, pj.name,
	(SELECT round((u.in_tokens::numeric * c.ref_price_in + u.out_tokens::numeric * c.ref_price_out
	        + u.cache_read_tokens::numeric * c.ref_price_cache_read + u.cache_write_tokens::numeric * c.ref_price_cache_write) / 1000000)::bigint
	   FROM models_catalog c WHERE c.model_code = u.model_code AND u.billing_state = 1
	    AND c.ref_price_in + c.ref_price_out + c.ref_price_cache_read + c.ref_price_cache_write > 0), ` + deliveredSQL

const logFrom = ` FROM usage_records u
	LEFT JOIN listings l ON l.id = u.listing_id
	LEFT JOIN assets a ON a.id = u.asset_id
	LEFT JOIN seller_profiles sp ON sp.user_id = u.seller_id
	LEFT JOIN api_keys k ON k.id = u.api_key_id AND k.user_id = u.user_id
	LEFT JOIN projects pj ON pj.id = u.project_id`

func scanLog(row pgx.Row, extra ...any) (logRow, error) {
	var x logRow
	dst := []any{&x.ID, &x.CallID, &x.RequestTime, &x.EndedAt, &x.ModelCode, &x.ListingID, &x.ShortCode, &x.AssetName, &x.SelfOperated,
		&x.SourceTag, &x.RouteMode, &x.UserID, &x.APIKeyID, &x.APIKeyName, &x.SellerID, &x.In, &x.Out, &x.CR, &x.CW,
		&x.BuyerCost, &x.PlatformFee, &x.SellerIncome, &x.DurationMs, &x.TTFTMs, &x.StatusCode, &x.BillingState, &x.UsageSource, &x.CallType,
		&x.IsStream, &x.ErrorCode, &x.UpIn, &x.UpOut, &x.MeterIn, &x.MeterOut, &x.MeterState, &x.CountSkipped,
		&x.PriceID, &x.FeePPM, &x.PaidR, &x.PaidT, &x.PaidG, &x.EngineCost, &x.ClientIP, &x.ClientDisconnect, &x.Attempts, &x.Source,
		&x.OverheadTokens, &x.OverheadBearer, &x.UpCR, &x.UpCW, &x.InUncal, &x.OutUncal, &x.Attribution, &x.AttributedShorts,
		&x.ClientRequestID, &x.UsageTag, &x.ProjectID, &x.ProjectName, &x.RefCost, &x.Delivered}
	err := row.Scan(append(dst, extra...)...)
	return x, err
}

func fmtID(kind ids.Kind, v *int64) *string {
	if v == nil {
		return nil
	}
	s := ids.Format(kind, *v)
	return &s
}

func srcTag(v *int16) *enum.SourceTag {
	if v == nil {
		return nil
	}
	t := enum.SourceTag(*v)
	return &t
}

// buyerLog 是买家视角的一行。
type buyerLog struct {
	RequestID          string           `json:"request_id"`
	RequestTime        time.Time        `json:"request_time"`
	EndedAt            *time.Time       `json:"ended_at"`
	ModelCode          string           `json:"model_code"`
	ListingID          *string          `json:"listing_id"`
	ListingShortCode   *string          `json:"listing_short_code"`
	SellerName         *string          `json:"seller_name"` // 卖家展示名（users.nickname，未设置时为资产名称；与报价表 seller_display_name 同口径）
	SellerID           *string          `json:"seller_id"`   // 卖家用户 ID（与「卖家」筛选同一个值；勾选多笔发起争议时按它分组）
	SelfOperated       bool             `json:"self_operated"`
	SourceTag          *enum.SourceTag  `json:"source_tag"`
	RouteMode          string           `json:"route_mode"` // smart | pinned
	APIKeyID           *string          `json:"api_key_id"`
	APIKeyName         *string          `json:"api_key_name"`
	InputTokens        int64            `json:"input_tokens"` // 不含缓存
	OutputTokens       int64            `json:"output_tokens"`
	CacheReadTokens    int64            `json:"cache_read_tokens"`
	CacheWriteTokens   int64            `json:"cache_write_tokens"`
	CostMicros         int64            `json:"cost_micros"`
	DurationMs         *int32           `json:"duration_ms"`
	TTFTMs             *int32           `json:"ttft_ms"`
	StatusCode         *int16           `json:"status_code"`
	ClientDisconnected bool             `json:"client_disconnected"`
	Success            bool             `json:"success"`
	ErrorCode          *string          `json:"error_code"`
	BillingState       string           `json:"billing_state"`
	UsageSource        enum.UsageSource `json:"usage_source"`
	CallType           enum.CallType    `json:"call_type"`
	Stream             bool             `json:"stream"`
	// 附加提示词：overhead_tokens 为本次扣除（seller：已从上面的输入里扣掉、不计费）或计入（buyer：含在上面的输入里）的附加 token；
	// overhead_bearer 为计费时的承担方式（旧记录为 null）。
	OverheadTokens int64                `json:"overhead_tokens"`
	OverheadBearer *enum.OverheadBearer `json:"overhead_bearer"`
	// 失败原因与改法：按 error_code 给一句改法和控制台去处（相对路径）；成功的为空
	Fix  string `json:"fix,omitempty"`
	Help string `json:"help,omitempty"`
	// 列表行是否可勾选发起争议（与详情 can_dispute 同口径：已计费、有费用、在争议期内、没有进行中的争议）；详情接口另给 dispute_deadline
	CanDispute *bool `json:"can_dispute,omitempty"`
	// 买家追踪号（请求头 X-Request-Id）与用量标签（X-ST-Tag / 请求体 user）；没带为 null
	ClientRequestID *string `json:"client_request_id"`
	Tag             *string `json:"tag"`
	// 请求时 Key 所属的项目；未分组为 null
	ProjectID   *string `json:"project_id"`
	ProjectName *string `json:"project_name"`
	// 按该模型当前官方参考价估算的同量成本（总览成交回报、「较官方参考价」列）；失败、未计费或模型没有参考价为 null
	RefCostMicros *int64 `json:"ref_cost_micros"`
}

func toBuyerLog(x logRow) buyerLog {
	return buyerLog{RequestID: x.CallID, RequestTime: x.RequestTime, EndedAt: x.EndedAt, ModelCode: x.ModelCode,
		ListingID: fmtID(ids.Listing, x.ListingID), ListingShortCode: x.ShortCode, SellerName: x.AssetName, SellerID: fmtID(ids.User, x.SellerID),
		SelfOperated: x.SelfOperated != nil && *x.SelfOperated, SourceTag: srcTag(x.SourceTag), RouteMode: routeModeCode(x.RouteMode),
		APIKeyID: fmtID(ids.APIKey, x.APIKeyID), APIKeyName: x.APIKeyName, InputTokens: x.In, OutputTokens: x.Out,
		CacheReadTokens: x.CR, CacheWriteTokens: x.CW, CostMicros: x.BuyerCost, DurationMs: x.DurationMs, TTFTMs: x.TTFTMs,
		StatusCode: x.StatusCode, Success: x.Delivered, ClientDisconnected: x.ClientDisconnect,
		ErrorCode: x.ErrorCode, BillingState: BillingLabel(x.BillingState, x.UsageSource), UsageSource: enum.UsageSource(x.UsageSource),
		CallType: enum.CallType(x.CallType), Stream: x.IsStream, OverheadTokens: x.OverheadTokens, OverheadBearer: bearerOf(x.OverheadBearer),
		Fix: fixOf(x.ErrorCode), Help: helpOf(x.ErrorCode), ClientRequestID: x.ClientRequestID, Tag: x.UsageTag,
		ProjectID: fmtID(ids.Project, x.ProjectID), ProjectName: x.ProjectName, RefCostMicros: x.RefCost}
}

func fixOf(code *string) string {
	if code == nil {
		return ""
	}
	return httpx.FixHint(httpx.Code(*code))
}

func helpOf(code *string) string {
	if code == nil {
		return ""
	}
	return httpx.HelpPath(httpx.Code(*code))
}

func bearerOf(v *int16) *enum.OverheadBearer {
	if v == nil || *v == 0 {
		return nil
	}
	b := enum.OverheadBearer(*v)
	return &b
}

type logSummary struct {
	Requests      int64    `json:"requests"`
	SuccessRate   *float64 `json:"success_rate"` // 0–1；没有请求为 null
	AvgDurationMs *int64   `json:"avg_duration_ms"`
	TotalTokens   int64    `json:"total_tokens"`
	CostMicros    int64    `json:"cost_micros"`
}

func summarize(ctx context.Context, q db.Querier, where string, args []any) (logSummary, error) {
	var s logSummary
	var succ int64
	var avg *float64
	err := q.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE `+deliveredSQL+`), avg(u.duration_ms),
		COALESCE(sum(u.in_tokens + u.out_tokens + u.cache_read_tokens + u.cache_write_tokens), 0), COALESCE(sum(u.buyer_cost), 0)
		FROM usage_records u WHERE `+where, args...).Scan(&s.Requests, &succ, &avg, &s.TotalTokens, &s.CostMicros)
	if err != nil {
		return s, err
	}
	if s.Requests > 0 {
		r := float64(succ) / float64(s.Requests)
		s.SuccessRate = &r
	}
	if avg != nil {
		v := int64(*avg + 0.5)
		s.AvgDurationMs = &v
	}
	return s, nil
}

func (s *Service) queryLogs(ctx context.Context, f logFilter, p httpx.Page) ([]logRow, int64, error) {
	where, args := f.where()
	args = append(args, p.PageSize, p.Offset())
	cols := logCols + ", count(*) OVER ()"
	if f.outcome != "" {
		cols += ", " + DeliveryOutcomeSQL
	}
	rows, err := s.DB.Query(ctx, `SELECT `+cols+logFrom+` WHERE `+where+
		fmt.Sprintf(` ORDER BY u.request_time DESC, u.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (logRow, error) {
		if f.outcome == "" {
			return scanLog(r, &total)
		}
		var outcome string
		row, err := scanLog(r, &total, &outcome)
		row.Outcome = outcome
		return row, err
	})
	return list, total, err
}

// queryLogsLight 只取第一页最新的几条，不算总数（总览「成交回报」每 10 秒刷新，不能每次都数一遍 24 小时的记录）。
func (s *Service) queryLogsLight(ctx context.Context, f logFilter, limit int) ([]logRow, error) {
	where, args := f.where()
	args = append(args, limit)
	rows, err := s.DB.Query(ctx, `SELECT `+logCols+logFrom+` WHERE `+where+
		fmt.Sprintf(` ORDER BY u.request_time DESC, u.id DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (logRow, error) { return scanLog(r) })
}

type buyerLogsResp struct {
	httpx.List[buyerLog]
	Summary   logSummary `json:"summary"`
	UpdatedAt time.Time  `json:"updated_at"`
}

func (s *Service) handleBuyerLogs(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f, err := parseLogFilter(r, s.now())
	if err != nil {
		return err
	}
	f.userID = &uid
	f.excludeProbe = true
	if err := f.parseTrackFilter(r); err != nil {
		return err
	}
	if err := f.parseProjectFilter(r); err != nil {
		return err
	}
	// 按卖家筛选（「卖家」下拉）：seller_id = usr_…
	if v := r.URL.Query().Get("seller_id"); v != "" {
		sid, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("seller_id 格式不对")
		}
		f.sellerID = &sid
	}
	// light=1（总览成交回报轮询）：只给第一页最新 page_size 条（最多 20），不算总数和汇总；total 为 -1
	light := r.URL.Query().Get("light") == "1" || r.URL.Query().Get("light") == "true"
	var list []logRow
	var total int64
	var sum logSummary
	if light {
		if p.PageSize > 20 {
			p.PageSize = 20
		}
		if list, err = s.queryLogsLight(r.Context(), f, p.PageSize); err != nil {
			return err
		}
		total = -1
	} else {
		if list, total, err = s.queryLogs(r.Context(), f, p); err != nil {
			return err
		}
		where, args := f.where()
		if sum, err = summarize(r.Context(), s.DB, where, args); err != nil {
			return err
		}
	}
	refunds, err := s.buyerRefunds(r.Context(), uid, list)
	if err != nil {
		return err
	}
	window := time.Duration(s.disputeWindowDays(r.Context())) * 24 * time.Hour
	now := s.now()
	items := make([]buyerLog, 0, len(list))
	for _, x := range list {
		b := toBuyerLog(x)
		can := refunds[x.ID].canDispute(x, uid, now, window)
		b.CanDispute = &can
		items = append(items, b)
	}
	httpx.OK(w, wallet.UTC(buyerLogsResp{List: httpx.NewList(items, total, p), Summary: sum, UpdatedAt: s.now()}))
	return nil
}

// ---- 详情 ----

type lineItem struct {
	Item            string `json:"item"` // input | cache_read | cache_write | output
	Tokens          int64  `json:"tokens"`
	UnitPriceMicros int64  `json:"unit_price_micros_per_m"`
	SubtotalMicros  int64  `json:"subtotal_micros"` // 分项四舍五入，仅展示；合计以「先求和再舍入一次」为准
}

type meterView struct {
	UsageSource    enum.UsageSource `json:"usage_source"`
	UpstreamInput  *int64           `json:"upstream_input_tokens"`
	UpstreamOutput *int64           `json:"upstream_output_tokens"`
	PlatformInput  *int64           `json:"platform_input_tokens"`
	PlatformOutput *int64           `json:"platform_output_tokens"`
	MeterState     *enum.MeterState `json:"meter_state"`
	CountSkipped   bool             `json:"count_skipped"`
	// 该侧平台计数没有校准：交叉校验对该侧只记录、不改判
	InUncalibrated  bool `json:"in_uncalibrated"`
	OutUncalibrated bool `json:"out_uncalibrated"`
	// 附加提示词：seller 方式（纯净计费）为已扣除、不计费的附加 token；buyer 方式为计入的附加 token。另一项为 null。
	OverheadDeducted *int64 `json:"overhead_deducted"`
	OverheadIncluded *int64 `json:"overhead_included"`
}

type buyerLogDetail struct {
	buyerLog
	buyerRefund
	routeReceipt
	RouteChanged                *bool           `json:"route_changed"` // 仅能核实指定挂牌和实际成交时才有值
	PriceID                     *string         `json:"price_id"`
	PriceEffectiveFrom          *time.Time      `json:"price_effective_from"`
	Items                       []lineItem      `json:"items"`
	FeeRatePPM                  *int32          `json:"fee_rate_ppm,omitempty"`
	PaidByCashMicros            int64           `json:"paid_by_cash_micros"` // 充值余额（含收入转入）
	PaidByCashRefundableMicros  int64           `json:"paid_by_cash_refundable_micros"`
	PaidByCashTransferredMicros int64           `json:"paid_by_cash_transferred_micros"`
	PaidByGiftMicros            int64           `json:"paid_by_gift_micros"`
	Meter                       meterView       `json:"meter"`
	Attempts                    json.RawMessage `json:"attempts"`
	CanDispute                  bool            `json:"can_dispute"`
	DisputeDeadline             *time.Time      `json:"dispute_deadline"`
}

// 明细和价格版本取同一条成交价，不能在调价后拿当前价还原旧账。
func (s *Service) fillBuyerPrice(ctx context.Context, x logRow, d *buyerLogDetail) error {
	d.Items = []lineItem{}
	if x.PriceID == nil || x.ListingID == nil {
		return nil
	}
	var pin, pout, pcr, pcw int64
	if err := s.DB.QueryRow(ctx, `SELECT price_in, price_out, price_cache_read, price_cache_write, effective_from
		FROM listing_prices WHERE id = $1 AND listing_id = $2`, *x.PriceID, *x.ListingID).
		Scan(&pin, &pout, &pcr, &pcw, &d.PriceEffectiveFrom); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	d.PriceID = fmtID(ids.ListingPrice, x.PriceID)
	mk := func(name string, tokens, price int64) lineItem {
		c, _ := money.Cost(money.Tokens{In: tokens}, money.Prices{In: money.UnitPrice(price)})
		return lineItem{Item: name, Tokens: tokens, UnitPriceMicros: price, SubtotalMicros: int64(c)}
	}
	items := []lineItem{mk("input", x.In, pin), mk("output", x.Out, pout)}
	if x.CR > 0 {
		items = append(items, mk("cache_read", x.CR, pcr))
	}
	if x.CW > 0 {
		items = append(items, mk("cache_write", x.CW, pcw))
	}
	d.Items = items
	return nil
}

func meterOf(x logRow) meterView {
	mv := meterView{UsageSource: enum.UsageSource(x.UsageSource), UpstreamInput: x.UpIn, UpstreamOutput: x.UpOut,
		PlatformInput: x.MeterIn, PlatformOutput: x.MeterOut, CountSkipped: x.CountSkipped, InUncalibrated: x.InUncal, OutUncalibrated: x.OutUncal}
	if x.MeterState != nil {
		st := enum.MeterState(*x.MeterState)
		mv.MeterState = &st
	}
	deducted := x.OverheadTokens > 0 && x.OverheadBearer != nil && *x.OverheadBearer == enum.OverheadSeller
	if x.UpIn != nil {
		// 上游输入总量 = 非缓存 + 缓存读写（与平台计数同口径），缓存读写取上游原值
		rebilled := x.MeterState != nil && *x.MeterState == enum.MeterRebilled
		switch {
		case x.UpCR != nil || x.UpCW != nil:
			v := *x.UpIn + deref(x.UpCR) + deref(x.UpCW)
			mv.UpstreamInput = &v
		case rebilled && x.CR+x.CW > 0:
			// 旧行改判：CR、CW 已按平台计数缩小，又没有存上游原值，算不出上游总量，不给数
			mv.UpstreamInput = nil
		case deducted && !rebilled:
			// 旧行纯净计费：计费的三个桶已扣掉附加量（按单价从贵到便宜扣，可能扣在非缓存输入上），上游原值 = 计费输入 + 附加量
			v := x.In + x.CR + x.CW + x.OverheadTokens
			mv.UpstreamInput = &v
		default:
			v := *x.UpIn + x.CR + x.CW
			mv.UpstreamInput = &v
		}
	}
	if x.OverheadTokens > 0 && x.OverheadBearer != nil {
		v := x.OverheadTokens
		if *x.OverheadBearer == enum.OverheadSeller {
			mv.OverheadDeducted = &v
		} else {
			mv.OverheadIncluded = &v
		}
	}
	return mv
}

// 平台请求号按交付统计的顺序取最终回执。明确指定子请求号时只查相应尝试。
const buyerLogByRequest = `SELECT ` + logCols + logFrom + ` WHERE (u.base_request_id = $1 OR u.litellm_call_id = $1)
	AND u.user_id = $2 AND u.billing_state <> 4
	ORDER BY (u.billing_state = 1) DESC, COALESCE(u.ended_at,u.request_time) DESC, u.id DESC LIMIT 1`

func (s *Service) handleBuyerLogDetail(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	callID := r.PathValue("request_id")
	ctx := r.Context()
	x, err := scanLog(s.DB.QueryRow(ctx, buyerLogByRequest, callID, uid))
	if db.IsNoRows(err) {
		return httpx.NotFound("调用记录不存在")
	}
	if err != nil {
		return err
	}
	d := buyerLogDetail{buyerLog: toBuyerLog(x), PaidByCashMicros: x.PaidR + x.PaidT,
		PaidByCashRefundableMicros: x.PaidR, PaidByCashTransferredMicros: x.PaidT, PaidByGiftMicros: x.PaidG,
		Meter: meterOf(x), Attempts: json.RawMessage(`[]`)}
	if err := s.fillBuyerPrice(ctx, x, &d); err != nil {
		return err
	}
	if len(x.Attempts) > 0 {
		d.Attempts = x.Attempts
		// 老记录只有实际尝试，不能把第一次命中的挂牌当成买家指定。
		var attempts []attemptView
		if json.Unmarshal(x.Attempts, &attempts) == nil && len(attempts) > 0 {
			last := attempts[len(attempts)-1]
			if last.Receipt != nil && last.ModelCode == x.ModelCode {
				d.routeReceipt = *last.Receipt
				if d.Success && d.RouteMode == "pinned" && d.RequestedListing != nil && x.ShortCode != nil {
					changed := *d.RequestedListing != *x.ShortCode
					d.RouteChanged = &changed
				}
			}
		}
	}
	refunds, err := s.buyerRefunds(ctx, uid, []logRow{x})
	if err != nil {
		return err
	}
	d.buyerRefund = refunds[x.ID]
	if x.BillingState == enum.BillingCharged && x.EndedAt != nil {
		window := time.Duration(s.disputeWindowDays(ctx)) * 24 * time.Hour
		dl := x.EndedAt.Add(window)
		d.DisputeDeadline = &dl
		d.CanDispute = d.buyerRefund.canDispute(x, uid, s.now(), window)
	}
	httpx.OK(w, wallet.UTC(d))
	return nil
}

func (s *Service) disputeWindowDays(ctx context.Context) int64 {
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, settings.DisputeWindowDays); err == nil {
			return v
		}
	}
	return 7
}

// ---- 卖家视角（不含买家身份和内容）----

type sellerLog struct {
	DeliveryOutcome    string    `json:"delivery_outcome,omitempty"`
	DeliveryIssue      string    `json:"delivery_issue,omitempty"`
	ID                 string    `json:"id"` // 用量记录 ID（use_…），不是买家的请求 ID
	RequestTime        time.Time `json:"request_time"`
	ModelCode          string    `json:"model_code"`
	ListingID          *string   `json:"listing_id"`
	ListingShortCode   *string   `json:"listing_short_code"`
	InputTokens        int64     `json:"input_tokens"`
	OutputTokens       int64     `json:"output_tokens"`
	CacheReadTokens    int64     `json:"cache_read_tokens"`
	CacheWriteTokens   int64     `json:"cache_write_tokens"`
	GrossMicros        int64     `json:"gross_micros"`
	PlatformFeeMicros  int64     `json:"platform_fee_micros"`
	SellerIncomeMicros int64     `json:"seller_income_micros"`
	FeeRatePPM         int32     `json:"fee_rate_ppm"`
	DurationMs         *int32    `json:"duration_ms"`
	TTFTMs             *int32    `json:"ttft_ms"`
	StatusCode         *int16    `json:"status_code"`
	BillingState       string    `json:"billing_state"`
	Meter              meterView `json:"meter"` // 按平台计数计费的显示双方数字
	Stream             bool      `json:"stream"`
	// 附加提示词：同买家视角
	OverheadTokens int64                `json:"overhead_tokens"`
	OverheadBearer *enum.OverheadBearer `json:"overhead_bearer"`
	// 内容安全拦截：输出中途未通过内容安全检查、平台中断了输出（按实际用量照常结算）。只给标记，不给错误码以外的任何内容
	ContentBlocked bool `json:"content_blocked,omitempty"`
}

func (s *Service) handleSellerLogs(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f, err := parseLogFilter(r, s.now())
	if err != nil {
		return err
	}
	f.sellerID = &uid
	f.apiKeyID = nil
	if err := f.sellerDeliveryFilter(r.URL.Query()); err != nil {
		return err
	}
	// light=1（卖家概览「卖出回报」10 秒轮询）：同买家日志，只取最新 page_size 条（最多 20），不算总数（total 为 -1）
	var list []logRow
	var total int64
	if q := r.URL.Query().Get("light"); q == "1" || q == "true" {
		if p.PageSize > 20 {
			p.PageSize = 20
		}
		if list, err = s.queryLogsLight(r.Context(), f, p.PageSize); err != nil {
			return err
		}
		total = -1
	} else if list, total, err = s.queryLogs(r.Context(), f, p); err != nil {
		return err
	}
	items := make([]sellerLog, 0, len(list))
	for _, x := range list {
		gross := x.BuyerCost
		if x.BillingState == enum.BillingPlatformPaid {
			gross = x.SellerIncome
		}
		var issue string
		if x.BillingState == enum.BillingCharged && !x.Delivered {
			code := ""
			if x.ErrorCode != nil {
				code = strings.ToLower(*x.ErrorCode)
			}
			switch {
			case x.ClientDisconnect || (x.StatusCode != nil && *x.StatusCode == 499) || code == "client_disconnected":
				issue = "disconnected"
			case code == "content_blocked" || code == "content_check_unavailable":
				// 内容问题沿用专门的标记，不归为上游异常。
			case x.IsStream && x.StatusCode != nil && *x.StatusCode == 200:
				issue = "interrupted"
			default:
				issue = "error"
			}
		}
		items = append(items, sellerLog{DeliveryOutcome: x.Outcome, DeliveryIssue: issue, ID: ids.Format(ids.UsageRecord, x.ID), RequestTime: x.RequestTime, ModelCode: x.ModelCode,
			ListingID: fmtID(ids.Listing, x.ListingID), ListingShortCode: x.ShortCode, InputTokens: x.In, OutputTokens: x.Out,
			CacheReadTokens: x.CR, CacheWriteTokens: x.CW, GrossMicros: gross, PlatformFeeMicros: x.PlatformFee, SellerIncomeMicros: x.SellerIncome,
			FeeRatePPM: x.FeePPM, DurationMs: x.DurationMs, TTFTMs: x.TTFTMs, StatusCode: x.StatusCode,
			BillingState: BillingLabel(x.BillingState, x.UsageSource), Meter: meterOf(x), Stream: x.IsStream,
			OverheadTokens: x.OverheadTokens, OverheadBearer: bearerOf(x.OverheadBearer),
			ContentBlocked: x.ErrorCode != nil && *x.ErrorCode == string(httpx.CodeContentBlocked)})
	}
	httpx.OK(w, wallet.UTC(httpx.NewList(items, total, p)))
	return nil
}

// ---- 管理端全局调用日志（元数据） ----

type adminLog struct {
	buyerLog
	ID                 string                 `json:"id"`
	UserID             string                 `json:"user_id"`
	SellerID           *string                `json:"seller_id"`
	PlatformFeeMicros  int64                  `json:"platform_fee_micros"`
	SellerIncomeMicros int64                  `json:"seller_income_micros"`
	FeeRatePPM         int32                  `json:"fee_rate_ppm"`
	EngineCostMicros   *int64                 `json:"engine_cost_micros"`
	PaidByGiftMicros   int64                  `json:"paid_by_gift_micros"`
	Meter              meterView              `json:"meter"`
	ClientIP           *string                `json:"client_ip"`
	RecordSource       enum.UsageRecordSource `json:"record_source"`
	Attempts           json.RawMessage        `json:"attempts"`
	// 智能路由整组失败的归因：null = 直接归因（或不是这类失败）
	FailureAttribution *failureAttribution `json:"failure_attribution"`
}

type failureAttribution struct {
	Source   string   `json:"source"`   // engine_callback 引擎失败回调 | preferred_fallback 首选挂牌兜底
	Listings []string `json:"listings"` // 计入质量统计的挂牌短码
}

func attributionOf(x logRow) *failureAttribution {
	if x.Attribution == nil {
		return nil
	}
	src := "engine_callback"
	if *x.Attribution == AttrPreferredFallback {
		src = "preferred_fallback"
	}
	ls := x.AttributedShorts
	if ls == nil {
		ls = []string{}
	}
	return &failureAttribution{Source: src, Listings: ls}
}

// parseAdminLogFilter 是管理端调用日志的筛选（列表与导出共用）。
func (s *Service) parseAdminLogFilter(r *http.Request) (logFilter, error) {
	f, err := parseLogFilter(r, s.now())
	if err != nil {
		return f, err
	}
	if err := f.parseTrackFilter(r); err != nil {
		return f, err
	}
	q := r.URL.Query()
	if v := q.Get("user_id"); v != "" {
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return f, httpx.BadRequest("user_id 格式不对")
		}
		f.userID = &id
	}
	if v := q.Get("seller_id"); v != "" {
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return f, httpx.BadRequest("seller_id 格式不对")
		}
		f.sellerID = &id
	}
	return f, nil
}

func (s *Service) handleAdminLogs(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f, err := s.parseAdminLogFilter(r)
	if err != nil {
		return err
	}
	list, total, err := s.queryLogs(r.Context(), f, p)
	if err != nil {
		return err
	}
	items := make([]adminLog, 0, len(list))
	for _, x := range list {
		a := adminLog{buyerLog: toBuyerLog(x), ID: ids.Format(ids.UsageRecord, x.ID), UserID: ids.Format(ids.User, x.UserID),
			SellerID: fmtID(ids.User, x.SellerID), PlatformFeeMicros: x.PlatformFee, SellerIncomeMicros: x.SellerIncome, FeeRatePPM: x.FeePPM,
			EngineCostMicros: x.EngineCost, PaidByGiftMicros: x.PaidG, Meter: meterOf(x), ClientIP: x.ClientIP,
			RecordSource: enum.UsageRecordSource(x.Source), Attempts: json.RawMessage(`[]`),
			FailureAttribution: attributionOf(x)}
		if len(x.Attempts) > 0 {
			a.Attempts = x.Attempts
		}
		items = append(items, a)
	}
	httpx.OK(w, wallet.UTC(httpx.NewList(items, total, p)))
	return nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
