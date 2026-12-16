package report

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/dispute"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

type handlers struct {
	delivery singleflight.Group // 同模型、同在售集合的公开履约查询合并读库
	d        *app.Deps
	todos    *todosCache // 员工待办短缓存（todos_cache.go）；nil 表示不缓存（测试、员工通知任务）
}

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now()
	}
	return time.Now().UTC()
}

func userID(r *http.Request) (int64, error) {
	id, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return id, nil
}

// BuyStat 是买入侧的一组指标（金额为买家实付 buyer_cost）。
type BuyStat struct {
	ReqN             int64  `json:"req_n"`
	SuccessN         int64  `json:"success_n"`
	SuccessRatePPM   *int64 `json:"success_rate_ppm"`
	AvgDurationMS    *int64 `json:"avg_duration_ms"`
	AvgTTFTMS        *int64 `json:"avg_ttft_ms"`
	InTokens         int64  `json:"in_tokens"`
	OutTokens        int64  `json:"out_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	CostMicros       int64  `json:"cost_micros"`
	EstimatedN       int64  `json:"estimated_n"`
	PlatformBilledN  int64  `json:"platform_billed_n"`
	// 官方参考价对比：计费成功且模型有官方参考价的调用，按官方参考价估算的成本与这批调用的实付；省下 = 两者之差（可为负）
	RefCostMicros int64 `json:"ref_cost_micros"`
	RefBaseMicros int64 `json:"ref_base_micros"`
}

func buyStat(m metrics) BuyStat {
	return BuyStat{ReqN: m.ReqN, SuccessN: m.SuccessN, SuccessRatePPM: ratioPPM(m.SuccessN, m.ReqN),
		AvgDurationMS: avg(m.DurSum, m.DurN), AvgTTFTMS: avg(m.TTFTSum, m.TTFTN),
		InTokens: m.In, OutTokens: m.Out, CacheReadTokens: m.CacheRead, CacheWriteTokens: m.CacheWrite,
		TotalTokens: m.In + m.Out + m.CacheRead + m.CacheWrite, CostMicros: m.BuyerCost,
		EstimatedN: m.EstimatedN, PlatformBilledN: m.PlatformBilledN, RefCostMicros: m.RefCost, RefBaseMicros: m.RefBase}
}

// SellStat 是卖出侧的一组指标：成交额 = 平台服务费 + 卖家应结（含平台承担的探针成交）。
type SellStat struct {
	ReqN              int64  `json:"req_n"`
	SuccessN          int64  `json:"success_n"`
	SuccessRatePPM    *int64 `json:"success_rate_ppm"`
	InTokens          int64  `json:"in_tokens"`
	OutTokens         int64  `json:"out_tokens"`
	GrossMicros       int64  `json:"gross_micros"`
	PlatformFeeMicros int64  `json:"platform_fee_micros"`
	IncomeMicros      int64  `json:"income_micros"`
}

func sellStat(m metrics) SellStat {
	return SellStat{ReqN: m.ReqN, SuccessN: m.SuccessN, SuccessRatePPM: ratioPPM(m.SuccessN, m.ReqN), InTokens: m.In, OutTokens: m.Out,
		GrossMicros: m.PlatformFee + m.SellerIncome, PlatformFeeMicros: m.PlatformFee, IncomeMicros: m.SellerIncome}
}

// groupRows 按 groupExpr 分组读区间汇总。filter 引用 $5 起的参数。
func groupRows(ctx context.Context, q db.Querier, s span, now time.Time, groupExpr, filter string, extra ...any) (map[string]metrics, error) {
	args := append(s.args(now), extra...)
	rows, err := q.Query(ctx, `SELECT (`+groupExpr+`)::text, `+sumCols+` FROM `+s.source(filter)+` GROUP BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]metrics{}
	for rows.Next() {
		var k string
		var m metrics
		if err := rows.Scan(append([]any{&k}, m.dest()...)...); err != nil {
			return nil, err
		}
		out[k] = m
	}
	return out, rows.Err()
}

func totalOf(rows map[string]metrics) metrics {
	var t metrics
	for _, m := range rows {
		t.add(m)
	}
	return t
}

// ---- /api/console/buy/usage ----

// UsageItem 是用量聚合的一行。
type UsageItem struct {
	Day       *string     `json:"day,omitempty"`
	ModelCode *string     `json:"model_code,omitempty"`
	APIKeyID  *string     `json:"api_key_id,omitempty"`
	KeyName   *string     `json:"key_name,omitempty"`
	Listing   *ListingRef `json:"listing,omitempty"`
	// Tag 是 group_by=tag 时的用量标签："" = 没打标签；Other = 超出前 tagGroupLimit 个标签的合并行（Tag 为 null）
	Tag   *string `json:"tag,omitempty"`
	Other bool    `json:"other,omitempty"`
	// group_by=project 时的项目：未分组的行 ProjectID 为 null、Unassigned = true
	ProjectID   *string `json:"project_id,omitempty"`
	ProjectName *string `json:"project_name,omitempty"`
	Unassigned  bool    `json:"unassigned,omitempty"`
	// group_by=seller 时的卖家：展示名同调用日志（昵称，没设置时平台自营写「SpeedToken 自营」）；没有卖家的行（拦截、失败未命中）SellerID 为 null
	SellerID     *string `json:"seller_id,omitempty"`
	SellerName   *string `json:"seller_name,omitempty"`
	SelfOperated bool    `json:"self_operated,omitempty"`
	SharePPM     *int64  `json:"share_ppm"` // 占区间消费金额的比例
	BuyStat
}

// ListingRef 是挂牌的展示信息。
type ListingRef struct {
	ListingID string         `json:"listing_id"`
	ShortCode string         `json:"short_code"`
	ModelCode string         `json:"model_code"`
	AssetName string         `json:"asset_name"`
	SourceTag enum.SourceTag `json:"source_tag"`
}

func listingRefs(ctx context.Context, q db.Querier, idsList []int64) (map[int64]ListingRef, error) {
	out := map[int64]ListingRef{}
	if len(idsList) == 0 {
		return out, nil
	}
	// 平台采购挂牌引用供应商资产：不展示供应商的资产名，用平台卖家展示名
	rows, err := q.Query(ctx, `SELECT l.id, l.short_code, l.model_code,
		CASE WHEN l.po_item_id IS NULL THEN a.name ELSE COALESCE((SELECT NULLIF(su.nickname, '') FROM users su WHERE su.id = l.seller_id), 'SpeedToken 自营') END,
		l.source_tag FROM listings l JOIN assets a ON a.id = l.asset_id
		WHERE l.id = ANY ($1)`, idsList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r ListingRef
		var tag int16
		if err := rows.Scan(&id, &r.ShortCode, &r.ModelCode, &r.AssetName, &tag); err != nil {
			return nil, err
		}
		r.ListingID, r.SourceTag = ids.Format(ids.Listing, id), enum.SourceTag(tag)
		out[id] = r
	}
	return out, rows.Err()
}

// SellerRef 是卖家的展示信息。
type SellerRef struct {
	Name         string
	SelfOperated bool
}

// sellerRefs 读卖家展示名：昵称；没设置昵称的平台自营写「SpeedToken 自营」，其他写「卖家 usr_…」（与调用日志的卖家名同一取法的简化版，不按资产名回退：一个卖家可能有多个资产）。
func sellerRefs(ctx context.Context, q db.Querier, idsList []int64) (map[int64]SellerRef, error) {
	out := map[int64]SellerRef{}
	if len(idsList) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT u.id, NULLIF(u.nickname, ''), COALESCE(sp.is_self_operated, false)
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = ANY ($1)`, idsList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var nick *string
		var r SellerRef
		if err := rows.Scan(&id, &nick, &r.SelfOperated); err != nil {
			return nil, err
		}
		switch {
		case nick != nil:
			r.Name = *nick
		case r.SelfOperated:
			r.Name = "SpeedToken 自营"
		default:
			r.Name = "卖家 " + ids.Format(ids.User, id)
		}
		out[id] = r
	}
	return out, rows.Err()
}

var groupExprs = map[string]string{"day": "u.day", "model": "u.model_code", "key": "u.api_key_id", "listing": "u.listing_id",
	"tag": "COALESCE(u.usage_tag, '')", "project": "u.project_id", "seller": "u.seller_id"}

// tagGroupLimit：按标签分组最多列出的标签数（按消费金额从高到低），其余合并成一行「其他」。
// 依据：标签是买家自由填写的（可能把终端用户 ID 当标签），页面表格与图表超过两百行已不可读，合计仍完整。
const tagGroupLimit = 200

// rawUsageSource 是按标签分组 / 筛选时用的明细子查询：汇总表 usage_hourly / usage_daily 没有标签维度，
// 直接读 usage_records（列与 span.source 一致，另多 usage_tag；口径同汇总表：req_n 含失败与拦截、success_n 为已完整交付的 charged / platform_paid）。
// 区间为北京时间自然日 [From, To]，参数占 $1–$4（$1、$2 为起止时刻，$3、$4 不用，保持与 span.source 同样从 $5 起的过滤参数）；
// 查询总有 user_id 条件，走 usage_records_user_idx / usage_records_tag_idx，单次最长 31 天。
func rawUsageSource(filter string) string {
	if filter == "" {
		filter = "true"
	}
	return `(SELECT (request_time AT TIME ZONE 'Asia/Shanghai')::date AS day, user_id, COALESCE(api_key_id, 0) AS api_key_id,
	           COALESCE(listing_id, 0) AS listing_id, COALESCE(seller_id, 0) AS seller_id, model_code, usage_tag, COALESCE(project_id, 0) AS project_id,
	           1 AS req_n, (billing_state IN (1, 4) AND ` + billing.CompleteResponseSQL + `)::int AS success_n, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens,
	           buyer_cost, platform_fee, seller_income, COALESCE(duration_ms, 0) AS duration_ms_sum, (duration_ms IS NOT NULL)::int AS duration_n,
	           COALESCE(ttft_ms, 0) AS ttft_ms_sum, (ttft_ms IS NOT NULL)::int AS ttft_n,
	           (usage_source IN (2, 4))::int AS estimated_n, (usage_source = 3)::int AS platform_billed_n,
	           ` + refCostExpr + ` AS ref_cost, CASE WHEN billing_state = 1 AND mc.has_ref THEN buyer_cost ELSE 0 END AS ref_base
	      FROM usage_records u ` + refJoin + ` WHERE request_time >= $1 AND request_time < $2 AND $3::text IS NULL AND $4::text IS NULL AND (` + filter + `)) u`
}

// refJoin、refCostExpr：明细行按当前官方参考价估算的成本（口径同汇总表 ref_cost：只算 charged 且模型有参考价的，逐条四舍五入到微元）。
// 使用处要把 usage_records 别名为 ur。
const refJoin = `LEFT JOIN LATERAL (SELECT c.ref_price_in, c.ref_price_out, c.ref_price_cache_read, c.ref_price_cache_write,
	         (c.ref_price_in + c.ref_price_out + c.ref_price_cache_read + c.ref_price_cache_write) > 0 AS has_ref
	    FROM models_catalog c WHERE c.model_code = u.model_code) mc ON true`

const refCostExpr = `CASE WHEN u.billing_state = 1 AND mc.has_ref THEN round((u.in_tokens::numeric * mc.ref_price_in + u.out_tokens::numeric * mc.ref_price_out
	           + u.cache_read_tokens::numeric * mc.ref_price_cache_read + u.cache_write_tokens::numeric * mc.ref_price_cache_write) / 1000000)::bigint ELSE 0 END`

func rawUsageArgs(s span) []any {
	return []any{s.From.UTC(), s.To.AddDate(0, 0, 1).UTC(), nil, nil}
}

// groupRawRows 同 groupRows，读 rawUsageSource。
func groupRawRows(ctx context.Context, q db.Querier, s span, groupExpr, filter string, extra ...any) (map[string]metrics, error) {
	args := append(rawUsageArgs(s), extra...)
	rows, err := q.Query(ctx, `SELECT (`+groupExpr+`)::text, `+sumCols+` FROM `+rawUsageSource(filter)+` GROUP BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]metrics{}
	for rows.Next() {
		var k string
		var m metrics
		if err := rows.Scan(append([]any{&k}, m.dest()...)...); err != nil {
			return nil, err
		}
		out[k] = m
	}
	return out, rows.Err()
}

func (h *handlers) buyUsage(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := r.URL.Query()
	now := h.now()
	s, err := parseSpan(q.Get("from"), q.Get("to"), now, 7, 31)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	group := q.Get("group_by")
	if group == "" {
		group = "day"
	}
	expr, ok := groupExprs[group]
	if !ok {
		return httpx.BadRequest("group_by 取 day、model、key、listing、tag、project 或 seller")
	}
	// 项目筛选 project_id = prj_…（none = 未分组）；项目维度只在明细里，与标签一样读 usage_records
	var projectID int64
	projectNone := false
	switch v := strings.TrimSpace(q.Get("project_id")); v {
	case "":
	case "none":
		projectNone = true
	default:
		if projectID, err = ids.Parse(ids.Project, v); err != nil {
			return httpx.BadRequest("project_id 不合法（prj_… 或 none）")
		}
	}
	// 用量标签筛选：tag 精确匹配；untagged=true 只看没打标签的
	tag := strings.TrimSpace(q.Get("tag"))
	if len([]rune(tag)) > 64 {
		return httpx.BadRequest("tag 最长 64 个字符")
	}
	untagged := q.Get("untagged") == "true" || q.Get("untagged") == "1"
	if untagged && tag != "" {
		return httpx.BadRequest("tag 与 untagged 不能同时给")
	}
	model := strings.TrimSpace(q.Get("model"))
	var keyID int64
	if k := q.Get("key"); k != "" {
		if keyID, err = ids.Parse(ids.APIKey, k); err != nil {
			return httpx.BadRequest("key 不合法")
		}
	}
	var listingID int64
	if l := q.Get("listing_id"); l != "" {
		if listingID, err = ids.Parse(ids.Listing, l); err != nil {
			return httpx.BadRequest("listing_id 不合法")
		}
	}
	var sellerID int64
	if v := q.Get("seller_id"); v != "" {
		if sellerID, err = ids.Parse(ids.User, v); err != nil {
			return httpx.BadRequest("seller_id 不合法")
		}
	}
	filter := `user_id = $5 AND ($6 = '' OR model_code = $6) AND ($7::bigint = 0 OR api_key_id = $7::bigint) AND ($8::bigint = 0 OR listing_id = $8::bigint)
		 AND ($9::bigint = 0 OR seller_id = $9::bigint)`
	var rows map[string]metrics
	if group == "tag" || tag != "" || untagged || group == "project" || projectID != 0 || projectNone {
		// 标签维度只在明细里，按标签分组或筛选时读 usage_records（汇总表的 api_key_id / listing_id 用 0 表示没有，明细同样 COALESCE 成 0）
		// 项目维度同样只在明细里（筛选条件作用在明细列上，未分组为 NULL；分组列 u.project_id 未分组为 0）
		filter += ` AND ($10 = '' OR usage_tag = $10) AND (NOT $11::bool OR usage_tag IS NULL)
		 AND ($12::bigint = 0 OR project_id = $12::bigint) AND (NOT $13::bool OR project_id IS NULL)`
		rows, err = groupRawRows(ctx, h.d.DB, s, expr, filter, uid, model, keyID, listingID, sellerID, tag, untagged, projectID, projectNone)
	} else {
		rows, err = groupRows(ctx, h.d.DB, s, now, expr, filter, uid, model, keyID, listingID, sellerID)
	}
	if err != nil {
		return err
	}
	total := totalOf(rows)
	items := []UsageItem{}
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	if group == "day" {
		keys = s.days() // 补齐没有数据的日期
	}
	var numIDs []int64
	for _, k := range keys {
		if group == "key" || group == "listing" || group == "project" || group == "seller" {
			if n, _ := strconv.ParseInt(k, 10, 64); n > 0 {
				numIDs = append(numIDs, n)
			}
		}
	}
	keyNames := map[int64]string{}
	if group == "key" && len(numIDs) > 0 {
		kr, err := h.d.DB.Query(ctx, `SELECT id, name FROM api_keys WHERE user_id = $1 AND id = ANY ($2)`, uid, numIDs)
		if err != nil {
			return err
		}
		for kr.Next() {
			var id int64
			var n string
			if err := kr.Scan(&id, &n); err != nil {
				kr.Close()
				return err
			}
			keyNames[id] = n
		}
		kr.Close()
	}
	projNames := map[int64]string{}
	if group == "project" && len(numIDs) > 0 {
		pr, err := h.d.DB.Query(ctx, `SELECT id, name FROM projects WHERE user_id = $1 AND id = ANY ($2)`, uid, numIDs)
		if err != nil {
			return err
		}
		for pr.Next() {
			var id int64
			var n string
			if err := pr.Scan(&id, &n); err != nil {
				pr.Close()
				return err
			}
			projNames[id] = n
		}
		pr.Close()
	}
	var sellers map[int64]SellerRef
	if group == "seller" {
		if sellers, err = sellerRefs(ctx, h.d.DB, numIDs); err != nil {
			return err
		}
	}
	var lrefs map[int64]ListingRef
	if group == "listing" {
		if lrefs, err = listingRefs(ctx, h.d.DB, numIDs); err != nil {
			return err
		}
	}
	for _, k := range keys {
		it := UsageItem{BuyStat: buyStat(rows[k]), SharePPM: ratioPPM(rows[k].BuyerCost, total.BuyerCost)}
		k := k
		switch group {
		case "day":
			it.Day = &k
		case "model":
			it.ModelCode = &k
		case "key":
			n, _ := strconv.ParseInt(k, 10, 64)
			if n > 0 {
				id := ids.Format(ids.APIKey, n)
				it.APIKeyID = &id
				if name, ok := keyNames[n]; ok {
					it.KeyName = &name
				}
			}
		case "listing":
			n, _ := strconv.ParseInt(k, 10, 64)
			if ref, ok := lrefs[n]; ok {
				it.Listing = &ref
			}
		case "seller":
			n, _ := strconv.ParseInt(k, 10, 64)
			if n > 0 {
				id := ids.Format(ids.User, n)
				it.SellerID = &id
				if ref, ok := sellers[n]; ok {
					it.SellerName, it.SelfOperated = &ref.Name, ref.SelfOperated
				}
			}
		case "tag":
			it.Tag = &k
		case "project":
			n, _ := strconv.ParseInt(k, 10, 64)
			if n > 0 {
				id := ids.Format(ids.Project, n)
				it.ProjectID = &id
				if name, ok := projNames[n]; ok {
					it.ProjectName = &name
				}
			} else {
				it.Unassigned = true
			}
		}
		items = append(items, it)
	}
	if group != "day" {
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].CostMicros != items[j].CostMicros {
				return items[i].CostMicros > items[j].CostMicros
			}
			if items[i].ReqN != items[j].ReqN {
				return items[i].ReqN > items[j].ReqN
			}
			// 标签分组再按标签名排，同额时顺序稳定（map 遍历无序）
			return group == "tag" && *items[i].Tag < *items[j].Tag
		})
	}
	if group == "tag" {
		items = capTagItems(items, rows, total)
	}
	httpx.OK(w, map[string]any{"from": s.From.Format(time.DateOnly), "to": s.To.Format(time.DateOnly), "group_by": group,
		"summary": buyStat(total), "items": items})
	return nil
}

// capTagItems 把超出 tagGroupLimit 的标签行合并成一行「其他」。items 已按金额降序。
func capTagItems(items []UsageItem, rows map[string]metrics, total metrics) []UsageItem {
	if len(items) <= tagGroupLimit {
		return items
	}
	var rest metrics
	for _, it := range items[tagGroupLimit:] {
		rest.add(rows[*it.Tag])
	}
	out := append([]UsageItem(nil), items[:tagGroupLimit]...)
	return append(out, UsageItem{Other: true, BuyStat: buyStat(rest), SharePPM: ratioPPM(rest.BuyerCost, total.BuyerCost)})
}

// ---- /api/console/hall/overview ----

// Todo 是待办条的一项。
type Todo struct {
	Type   string `json:"type"`
	Count  int64  `json:"count"`
	Target string `json:"target"` // 前端路由
	Ref    string `json:"ref,omitempty"`
	// DueAt / DaysLeft：有期限的待办（待开票自动取消、实名证件到期）写最近的截止时间与剩余天数（向上取整）
	DueAt    *time.Time `json:"due_at,omitempty"`
	DaysLeft *int       `json:"days_left,omitempty"`
	// Level = danger：调用已被拦的待办（欠款、退款等待期 Key 暂停），排最前、标红。
	Level string `json:"level,omitempty"`
	// AmountMicros：带金额的待办（欠款金额、未实名还可充多少），没有金额的不给。
	AmountMicros *int64 `json:"amount_micros,omitempty"`
}

// KYCCapNearPPM：未实名累计充值达到上限的这个比例（80%）起提醒去实名。
// 依据：上限默认 1,000 元、首充上限 500 元，到 800 元时再充一两次就会被拦，提前一次提醒足够实名审核走完。
const KYCCapNearPPM = 800_000

// SellerRepliedTodoDays：卖家回应争议后，买家「可补充材料」待办保留几天（审查修正）。
const SellerRepliedTodoDays = 3

// daysLeft 是 now 到 due 还剩几天（向上取整，已过为 0）。
func daysLeft(now, due time.Time) *int {
	d := 0
	if left := due.Sub(now); left > 0 {
		d = int((left + 24*time.Hour - 1) / (24 * time.Hour))
	}
	return &d
}

func (h *handlers) todayYesterday(ctx context.Context, now time.Time, filter string, id int64) (today, yesterday, yesterdaySame metrics, err error) {
	t := bjDay(now)
	s := span{From: t.AddDate(0, 0, -1), To: t}
	rows, err := groupRows(ctx, h.d.DB, s, now, "u.day", filter, id)
	if err != nil {
		return
	}
	today, yesterday = rows[t.Format(time.DateOnly)], rows[t.AddDate(0, 0, -1).Format(time.DateOnly)]
	// 昨日同时段（环比口径）：昨天 0 点到「现在 − 24 小时」所在小时结束
	cut := ceilHour(now.Add(-24 * time.Hour))
	err = h.d.DB.QueryRow(ctx, `SELECT `+sumCols+` FROM usage_hourly u WHERE `+strings.ReplaceAll(filter, "$5", "$3")+` AND bucket_start >= $1 AND bucket_start < $2`,
		t.AddDate(0, 0, -1).UTC(), cut, id).Scan(yesterdaySame.dest()...)
	return
}

func changePPM(cur, prev int64) *int64 {
	if prev <= 0 {
		return nil
	}
	v := (cur - prev) * 1_000_000 / prev
	return &v
}

// FeeRate 读卖家当前生效的服务费率（卖家特殊费率优先于平台默认，只认已生效的规则）。没有规则返回 nil。
func FeeRate(ctx context.Context, q db.Querier, sellerID int64, now time.Time) (*int64, error) {
	var rate int64
	err := q.QueryRow(ctx, `SELECT rate_ppm FROM service_fee_rules
		WHERE status = 2 AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)
		  AND ((scope = $3 AND scope_id = $1) OR scope = $4)
		ORDER BY (scope = $3) DESC, effective_from DESC LIMIT 1`, sellerID, now, enum.FeeScopeSeller, enum.FeeScopePlatform).Scan(&rate)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rate, nil
}

// SellerBalances 是卖出收入台账余额（seller_balances）。
type SellerBalances struct {
	PendingMicros     int64 `json:"pending_micros"`
	PayableMicros     int64 `json:"payable_micros"`
	RequestedMicros   int64 `json:"requested_micros"`
	SettledMicros     int64 `json:"settled_micros"`
	TransferredMicros int64 `json:"transferred_micros"`
	DebtMicros        int64 `json:"debt_micros"`
	// ProbePendingMicros 是待结算里属于验真补偿（探针按挂牌价结给卖家、平台承担）的部分（settlement.ProbeInPending）
	ProbePendingMicros int64 `json:"probe_pending_micros"`
}

func sellerBalances(ctx context.Context, q db.Querier, id int64) (SellerBalances, error) {
	var b SellerBalances
	err := q.QueryRow(ctx, `SELECT pending, payable, requested, settled, transferred, debt FROM seller_balances WHERE seller_id = $1`, id).
		Scan(&b.PendingMicros, &b.PayableMicros, &b.RequestedMicros, &b.SettledMicros, &b.TransferredMicros, &b.DebtMicros)
	if db.IsNoRows(err) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	b.ProbePendingMicros, err = settlement.ProbeInPending(ctx, q, id, b.PendingMicros)
	return b, err
}

func (h *handlers) overview(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	var canSell, sellFrozen bool
	var kyc int16
	// 卖出能力冻结时 can_sell 为 false，但卖家中心仍要只读展示成交与余额（冻结时显示卖家概览 + 红色横幅）
	if err := h.d.DB.QueryRow(ctx, `SELECT u.can_sell, u.kyc_type, COALESCE(sp.status = $2, false)
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, uid, enum.SellerFrozen).Scan(&canSell, &kyc, &sellFrozen); err != nil {
		if db.IsNoRows(err) {
			return httpx.E(httpx.CodeUnauthorized, "账号不可用")
		}
		return err
	}
	var cashR, cashT, gift int64
	var alert *int64
	err = h.d.DB.QueryRow(ctx, `SELECT cash_refundable, cash_transferred, gift, alert_threshold FROM wallets WHERE user_id = $1`, uid).
		Scan(&cashR, &cashT, &gift, &alert)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	minBal, _ := h.d.Settings.Int64(ctx, settings.MinBalance)
	balance := cashR + cashT + gift
	today, yday, ysame, err := h.todayYesterday(ctx, now, "user_id = $5", uid)
	if err != nil {
		return err
	}
	buy := map[string]any{
		"balance_micros": balance, "cash_balance_micros": cashR + cashT, "gift_balance_micros": gift, "alert_threshold_micros": alert,
		"low_balance": (alert != nil && balance < *alert) || balance < minBal, "in_arrears": cashR+cashT < 0,
		"today": buyStat(today), "yesterday": buyStat(yday), "yesterday_same_period": buyStat(ysame),
		"cost_change_ppm": changePPM(today.BuyerCost, ysame.BuyerCost),
	}
	todos := []Todo{}
	var n int64
	add := func(t Todo) {
		if t.Count > 0 {
			todos = append(todos, t)
		}
	}
	lowBal := int64(0)
	if buy["low_balance"].(bool) {
		lowBal = 1
	}
	// 调用已经被拦的两类放最前、标红
	// 金额与钱包页「已欠费 ¥X」同口径（wallet.Debt() = max(0, −可退现金)，充值入账也只抵这部分）；是否欠费仍按现金合计 < 0（审查修正）
	if cashR+cashT < 0 {
		owed := (&wallet.Wallet{CashRefundable: cashR}).Debt()
		add(Todo{Type: "arrears", Count: 1, Target: "/wallet?action=recharge", Level: "danger", AmountMicros: &owed})
	}
	var refundWait *time.Time
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), max(settle_wait_until) FROM recharge_refunds WHERE user_id = $1 AND status = $2 AND keys_paused`,
		uid, enum.RefundSettling).Scan(&n, &refundWait); err != nil {
		return err
	}
	if n > 0 {
		t := Todo{Type: "refund_settling", Count: n, Target: "/wallet?tab=orders", Level: "danger"}
		if refundWait != nil {
			t.DueAt, t.DaysLeft = refundWait, daysLeft(now, *refundWait)
		}
		add(t)
	}
	add(Todo{Type: "low_balance", Count: lowBal, Target: "/wallet"})
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE user_id = $1 AND status = $2 AND expires_at > $3 AND expires_at <= $4`,
		uid, enum.KeyEnabled, now, now.Add(7*24*time.Hour)).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "keys_expiring", Count: n, Target: "/buy/keys"})
	// 近 24 小时调用过、现已暂停或下架的挂牌（区分不出是否用「模型@短码」指定，按命中过的挂牌算）
	if err := h.d.DB.QueryRow(ctx, `SELECT count(DISTINCT l.id) FROM usage_hourly u JOIN listings l ON l.id = u.listing_id
		WHERE u.user_id = $1 AND u.bucket_start >= $2 AND l.status IN ($3, $4)`, uid, now.Add(-24*time.Hour), enum.ListingPaused, enum.ListingDelisted).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "used_listing_unavailable", Count: n, Target: "/buy/usage?range=7d"})
	if err := h.buyerTodos(ctx, uid, kyc, now, add); err != nil {
		return err
	}
	if err := h.kycExpiringTodo(ctx, uid, now, add); err != nil {
		return err
	}

	month, err := h.buyMonth(ctx, uid, now)
	if err != nil {
		return err
	}
	buy["month"] = month

	ob, err := onboardingOf(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	buy["onboarding"] = ob

	out := map[string]any{"user_id": ids.Format(ids.User, uid), "kyc_type": enum.KYCType(kyc), "can_sell": canSell, "buy": buy, "sell": nil}
	if canSell || sellFrozen {
		st, yst, ysst, err := h.todayYesterday(ctx, now, "seller_id = $5", uid)
		if err != nil {
			return err
		}
		bal, err := sellerBalances(ctx, h.d.DB, uid)
		if err != nil {
			return err
		}
		fee, err := FeeRate(ctx, h.d.DB, uid, now)
		if err != nil {
			return err
		}
		var holdDays *int32
		if err := h.d.DB.QueryRow(ctx, `SELECT hold_days FROM seller_profiles WHERE user_id = $1`, uid).Scan(&holdDays); err != nil && !db.IsNoRows(err) {
			return err
		}
		out["sell"] = map[string]any{"today": sellStat(st), "yesterday": sellStat(yst), "yesterday_same_period": sellStat(ysst),
			"gross_change_ppm": changePPM(st.PlatformFee+st.SellerIncome, ysst.PlatformFee+ysst.SellerIncome),
			"balances":         bal, "fee_rate_ppm": fee, "hold_days": holdDays}
		if err := h.sellerBaseTodos(ctx, uid, now, add); err != nil {
			return err
		}
	}
	out["todos"] = todos
	httpx.OK(w, out)
	return nil
}

// kycExpiringTodo：实名证件 30 天内到期、还没提交续期的（买家总览与卖家待办共用）。
func (h *handlers) kycExpiringTodo(ctx context.Context, uid int64, now time.Time, add func(Todo)) error {
	// 实名证件 30 天内到期、还没提交续期的（到期当天起实名失效，卖家的挂牌全部暂停）
	var validUntil *time.Time
	if err := h.d.DB.QueryRow(ctx, `SELECT iv.valid_until FROM identity_verifications iv WHERE iv.user_id = $1 AND iv.status = $2
	AND iv.valid_until IS NOT NULL AND iv.valid_until < $3
	AND NOT EXISTS (SELECT 1 FROM identity_verifications x WHERE x.user_id = iv.user_id AND x.status IN ($4, $5) AND x.submitted_at > iv.submitted_at)
	ORDER BY iv.valid_until LIMIT 1`, uid, enum.KYCApproved, bjDay(now).AddDate(0, 0, 30), enum.KYCPending, enum.KYCNeedMore).Scan(&validUntil); err != nil && !db.IsNoRows(err) {
		return err
	}
	if validUntil != nil {
		// valid_until 当天仍有效，次日 0 点（北京时间）起失效
		due := time.Date(validUntil.Year(), validUntil.Month(), validUntil.Day(), 0, 0, 0, 0, clock.Shanghai).AddDate(0, 0, 1).UTC()
		add(Todo{Type: "kyc_expiring", Count: 1, Target: "/account?tab=kyc", DueAt: &due, DaysLeft: daysLeft(now, due)})
	}

	return nil
}

// sellerBaseTodos 是卖家待办的基础几类（挂牌被驳回 / 降权 / 被平台暂停、对账单待确认、结算被退回、待开票），
// 买家总览（hall/overview 的 todos）与卖家统一待办（/sell/todos）共用。
func (h *handlers) sellerBaseTodos(ctx context.Context, uid int64, now time.Time, add func(Todo)) error {
	var n int64
	minS := market.MinSamples(ctx, h.d.Settings)
	var rejected, platformPaused int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = $2), count(*) FILTER (WHERE status = $3 AND paused_by <> $4)
		FROM listings WHERE seller_id = $1`, uid, enum.ListingRejected, enum.ListingPaused, enum.PausedBySeller).Scan(&rejected, &platformPaused); err != nil {
		return err
	}
	degraded, err := degradedCount(ctx, h.d.DB, uid, minS)
	if err != nil {
		return err
	}
	add(Todo{Type: "listings_rejected", Count: rejected, Target: "/sell/listings?status=rejected"})
	add(Todo{Type: "listings_degraded", Count: degraded, Target: "/sell/quality"})
	add(Todo{Type: "listings_paused_by_platform", Count: platformPaused, Target: "/sell/listings?status=paused"})
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM statements WHERE seller_id = $1 AND status = $2`, uid, enum.StatementPendingConfirm).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "statements_pending_confirm", Count: n, Target: "/sell/statements?tab=statements"})
	var ref *string
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), min(request_no) FROM settlement_requests WHERE seller_id = $1 AND status = $2 AND reject_reason IS NOT NULL`,
		uid, enum.SettleInvoicePending).Scan(&n, &ref); err != nil {
		return err
	}
	t := Todo{Type: "settlement_returned", Count: n, Target: "/sell/statements?tab=requests"}
	if ref != nil {
		t.Ref = *ref
	}
	add(t)
	// 待开票的结算申请（不含被退回的，上面单列）：写最近的自动取消时间与剩余天数；只有一张时直达上传发票弹窗
	timeout := settlement.InvoiceTimeoutDays(ctx, h.d.Settings)
	var oldest *time.Time
	var one int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), min(created_at), COALESCE(min(id), 0), min(request_no) FROM settlement_requests
		WHERE seller_id = $1 AND status = $2 AND reject_reason IS NULL`, uid, enum.SettleInvoicePending).Scan(&n, &oldest, &one, &ref); err != nil {
		return err
	}
	if n > 0 && oldest != nil {
		due := settlement.InvoiceDeadline(*oldest, timeout)
		it := Todo{Type: "settlement_invoice_pending", Count: n, Target: "/sell/statements?tab=requests", DueAt: &due, DaysLeft: daysLeft(now, due)}
		if n == 1 {
			it.Target += "&invoice=" + ids.Format(ids.SettlementRequest, one)
			if ref != nil {
				it.Ref = *ref
			}
		}
		add(it)
	}
	return nil
}

func degradedCount(ctx context.Context, q db.Querier, seller int64, minS int64) (int64, error) {
	rows, err := q.Query(ctx, `SELECT l.route_tier, m.success_rate_ppm, COALESCE(m.sample_n, 0) FROM listings l
		LEFT JOIN listing_metrics m ON m.listing_id = l.id AND m.time_window = $3 WHERE l.seller_id = $1 AND l.status = $2`,
		seller, enum.ListingListed, enum.Window1h)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		var tier int16
		var sr *int32
		var sample int32
		if err := rows.Scan(&tier, &sr, &sample); err != nil {
			return 0, err
		}
		if market.QualityTier(tier, sr, sample, minS) != market.TierNormal {
			n++
		}
	}
	return n, rows.Err()
}

// ---- /api/console/sell/quality ----

// QualityItem 是质量报告的一行（「质量概况」）。
type QualityItem struct {
	StreamWarning  *riskcore.StreamEvidence `json:"stream_warning,omitempty"`
	ListingID      string                   `json:"listing_id"`
	AssetID        string                   `json:"asset_id,omitempty"`
	ShortCode      string                   `json:"short_code"`
	ModelCode      string                   `json:"model_code"`
	AssetName      string                   `json:"asset_name"`
	SourceTag      enum.SourceTag           `json:"source_tag"`
	Status         enum.ListingStatus       `json:"status"`
	PauseReason    *string                  `json:"pause_reason"`
	VerifyStatus   enum.VerifyStatus        `json:"verify_status"`
	LastVerifiedAt *time.Time               `json:"last_verified_at"`
	QualityTier    string                   `json:"quality_tier"`
	RouteTier      enum.RouteTier           `json:"route_tier"`
	Weight         int32                    `json:"weight"`
	Metrics        []market.WindowMetrics   `json:"metrics"`
	Recent         *market.RecentQuality    `json:"recent"`
	ModelMedian24h ModelMedian              `json:"model_median_24h"`
	Errors24h      []ErrorBucket            `json:"errors_24h"`
	Verification   *market.VerifySummary    `json:"verification"`
	// MeterBias7d 是近 7 天计量偏差均值（样本不足不出数，见 MeterBias）
	MeterBias7d MeterBias `json:"meter_bias_7d"`
}

// ModelMedian 是同模型在售挂牌近 24 小时的中位数（样本不足的挂牌不参与）。
type ModelMedian struct {
	SuccessRatePPM *int64 `json:"success_rate_ppm"`
	TTFTP50MS      *int64 `json:"ttft_p50_ms"`
	Listings       int64  `json:"listings"`
}

// ErrorBucket 是失败请求按状态码的分布。
type ErrorBucket struct {
	StatusCode *int16 `json:"status_code"`
	Count      int64  `json:"count"`
}

func (h *handlers) sellQuality(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	minS := market.MinSamples(ctx, h.d.Settings)
	// 仅自有资产可从质量页进入管理。采购挂牌关联的供应商资产不向平台卖家开放。
	rows, err := h.d.DB.Query(ctx, `SELECT l.id, CASE WHEN a.seller_id = $1 AND l.po_item_id IS NULL THEN a.id END,
			l.short_code, l.model_code, a.name, l.source_tag, l.status, l.pause_reason, l.verify_status,
			l.last_verified_at, l.route_tier, l.weight
		  FROM listings l JOIN assets a ON a.id = l.asset_id
		 WHERE l.seller_id = $1 AND l.status NOT IN ($2, $3) ORDER BY l.model_code, l.short_code`, uid, enum.ListingDraft, enum.ListingDelisted)
	if err != nil {
		return err
	}
	var items []QualityItem
	var lids []int64
	for rows.Next() {
		var it QualityItem
		var id int64
		var aid *int64
		var tag, status, verify, tier int16
		if err := rows.Scan(&id, &aid, &it.ShortCode, &it.ModelCode, &it.AssetName, &tag, &status, &it.PauseReason, &verify, &it.LastVerifiedAt, &tier, &it.Weight); err != nil {
			rows.Close()
			return err
		}
		if aid != nil {
			it.AssetID = ids.Format(ids.Asset, *aid)
		}
		it.ListingID, it.SourceTag, it.Status, it.VerifyStatus, it.RouteTier = ids.Format(ids.Listing, id), enum.SourceTag(tag),
			enum.ListingStatus(status), enum.VerifyStatus(verify), enum.RouteTier(tier)
		items = append(items, it)
		lids = append(lids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	medians, err := modelMedians(ctx, h.d.DB, uniqModels(items), minS)
	if err != nil {
		return err
	}
	errs, err := errorBuckets(ctx, h.d.DB, uid, now.Add(-24*time.Hour), now)
	if err != nil {
		return err
	}
	biases, err := meterBiases(ctx, h.d.DB, uid, lids, now.Add(-MeterBiasWindow), now, minS)
	if err != nil {
		return err
	}
	metrics, err := market.LoadWindowMetricsBatch(ctx, h.d.DB, lids, minS)
	if err != nil {
		return err
	}
	verification, err := market.LoadVerifySummaries(ctx, h.d.DB, lids)
	if err != nil {
		return err
	}
	recent, err := market.LoadRecentQuality(ctx, h.d.DB, lids, now, minS)
	if err != nil {
		return err
	}
	warnings, err := sellerStreamWarnings(ctx, h.d.DB, uid, lids, now)
	if err != nil {
		return err
	}
	for i := range items {
		it := &items[i]
		it.StreamWarning = warnings[lids[i]]
		it.Metrics = metrics[lids[i]]
		it.Verification = verification[lids[i]]
		it.Recent = recent[lids[i]]
		var sr *int32
		var n1 int32
		for _, m := range it.Metrics {
			if m.Window == enum.TimeWindow(enum.Window1h) {
				sr, n1 = m.SuccessRatePPM, m.SampleN
			}
		}
		it.QualityTier = market.QualityTier(int16(it.RouteTier), sr, n1, minS)
		it.ModelMedian24h = medians[it.ModelCode]
		it.MeterBias7d = biases[lids[i]]
		it.Errors24h = errs[lids[i]]
		if it.Errors24h == nil {
			it.Errors24h = []ErrorBucket{}
		}
	}
	if items == nil {
		items = []QualityItem{}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, map[string]any{"min_samples": minS, "computed_at": now, "items": items})
	return nil
}

func uniqModels(items []QualityItem) []string {
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		if !seen[it.ModelCode] {
			seen[it.ModelCode] = true
			out = append(out, it.ModelCode)
		}
	}
	return out
}

func modelMedians(ctx context.Context, q db.Querier, models []string, minS int64) (map[string]ModelMedian, error) {
	out := map[string]ModelMedian{}
	if len(models) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT l.model_code,
			round(percentile_cont(0.5) WITHIN GROUP (ORDER BY m.success_rate_ppm))::bigint,
			round(percentile_cont(0.5) WITHIN GROUP (ORDER BY m.ttft_p50_ms))::bigint, count(*)
		  FROM listings l JOIN listing_metrics m ON m.listing_id = l.id AND m.time_window = $2
		 WHERE l.model_code = ANY ($1) AND l.status = $3 AND m.sample_n >= $4 AND m.success_rate_ppm IS NOT NULL
		 GROUP BY l.model_code`, models, enum.Window24h, enum.ListingListed, minS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		var m ModelMedian
		if err := rows.Scan(&c, &m.SuccessRatePPM, &m.TTFTP50MS, &m.Listings); err != nil {
			return nil, err
		}
		out[c] = m
	}
	return out, rows.Err()
}

func errorBuckets(ctx context.Context, q db.Querier, seller int64, from, to time.Time) (map[int64][]ErrorBucket, error) {
	rows, err := q.Query(ctx, `SELECT listing_id, status_code, count(*) FROM usage_records
		WHERE seller_id = $1 AND request_time >= $2 AND request_time < $3 AND billing_state = $4 AND listing_id IS NOT NULL
		GROUP BY 1, 2 ORDER BY 1, 3 DESC`, seller, from, to, enum.BillingFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]ErrorBucket{}
	for rows.Next() {
		var id int64
		var b ErrorBucket
		if err := rows.Scan(&id, &b.StatusCode, &b.Count); err != nil {
			return nil, err
		}
		out[id] = append(out[id], b)
	}
	return out, rows.Err()
}

// ---- /api/console/sell/revenue ----

// RevenueItem 是收入报表的一行。
type RevenueItem struct {
	Day            *string     `json:"day,omitempty"`
	ModelCode      *string     `json:"model_code,omitempty"`
	Listing        *ListingRef `json:"listing,omitempty"`
	ReversalMicros *int64      `json:"reversal_micros,omitempty"` // 当日生成的冲正（负数，按日分组时给出）
	SellStat
}

func (h *handlers) sellRevenue(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := r.URL.Query()
	now := h.now()
	s, err := parseSpan(q.Get("from"), q.Get("to"), now, 7, 92)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	group := q.Get("group_by")
	if group == "" {
		group = "day"
	}
	if group != "day" && group != "model" && group != "listing" {
		return httpx.BadRequest("group_by 取 day、model 或 listing")
	}
	rows, err := groupRows(ctx, h.d.DB, s, now, groupExprs[group], `seller_id = $5`, uid)
	if err != nil {
		return err
	}
	total := totalOf(rows)
	items := []RevenueItem{}
	switch group {
	case "day":
		rev := map[string]int64{}
		rr, err := h.d.DB.Query(ctx, `SELECT ((created_at AT TIME ZONE 'Asia/Shanghai')::date)::text, sum(gross_amount)::bigint FROM settlement_entries
			WHERE seller_id = $1 AND type = $2 AND created_at >= $3 AND created_at < $4 GROUP BY 1`,
			uid, enum.EntryReversal, s.From.UTC(), s.To.AddDate(0, 0, 1).UTC())
		if err != nil {
			return err
		}
		for rr.Next() {
			var d string
			var v int64
			if err := rr.Scan(&d, &v); err != nil {
				rr.Close()
				return err
			}
			rev[d] = v
		}
		rr.Close()
		for _, d := range s.days() {
			d := d
			v := rev[d]
			items = append(items, RevenueItem{Day: &d, ReversalMicros: &v, SellStat: sellStat(rows[d])})
		}
	case "model":
		for k, m := range rows {
			k := k
			items = append(items, RevenueItem{ModelCode: &k, SellStat: sellStat(m)})
		}
	case "listing":
		var lids []int64
		for k := range rows {
			if n, _ := strconv.ParseInt(k, 10, 64); n > 0 {
				lids = append(lids, n)
			}
		}
		refs, err := listingRefs(ctx, h.d.DB, lids)
		if err != nil {
			return err
		}
		for k, m := range rows {
			n, _ := strconv.ParseInt(k, 10, 64)
			it := RevenueItem{SellStat: sellStat(m)}
			if ref, ok := refs[n]; ok {
				it.Listing = &ref
			}
			items = append(items, it)
		}
	}
	if group != "day" {
		sort.SliceStable(items, func(i, j int) bool { return items[i].GrossMicros > items[j].GrossMicros })
	}
	bal, err := sellerBalances(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	fee, err := FeeRate(ctx, h.d.DB, uid, now)
	if err != nil {
		return err
	}
	// 区间内的验真补偿（探针明细按挂牌价结给卖家、平台承担，已含在 summary 的成交额与应结里）；截到 summary 的应结，
	// 避免小时汇总尚未跑到的探针让拆分大于合计
	probe, err := settlement.ProbeIncome(ctx, h.d.DB, uid, s.From, s.To.AddDate(0, 0, 1))
	if err != nil {
		return err
	}
	sum := sellStat(total)
	probe = min(max(probe, 0), max(sum.IncomeMicros, 0))
	httpx.OK(w, map[string]any{"from": s.From.Format(time.DateOnly), "to": s.To.Format(time.DateOnly), "group_by": group,
		"summary": sum, "probe_income_micros": probe, "balances": bal, "fee_rate_ppm": fee, "items": items})
	return nil
}

// buyerTodos 是方案补的买家待办：争议有结果 / 卖家已回应可补充材料、接近未实名充值上限、对公转账订单未传凭证。
func (h *handlers) buyerTodos(ctx context.Context, uid int64, kyc int16, now time.Time, add func(Todo)) error {
	// 争议有结果：已裁决、还在申诉期内（dispute_appeal_workdays 个工作日，默认 3）、买家没申请过复核，
	// 且这笔争议还没被超管复核过（每笔只复核一次，卖家申请的复核做完后买家不能再申请；与 dispute.CanAppeal 同口径，审查修正）
	appealDays := int64(3)
	if v, err := h.d.Settings.Int64(ctx, "dispute_appeal_workdays"); err == nil && v > 0 {
		appealDays = v
	}
	rows, err := h.d.DB.Query(ctx, `SELECT id, dispute_no, decided_at FROM disputes WHERE buyer_id = $1 AND status IN ($2, $3, $4)
		AND buyer_appeal IS NULL AND appeal_decided_at IS NULL AND decided_at IS NOT NULL AND decided_at > $5 ORDER BY decided_at`,
		uid, enum.DisputeRejected, enum.DisputePartialRefund, enum.DisputeFullRefund, now.AddDate(0, 0, -int(appealDays)*2-7))
	if err != nil {
		return err
	}
	var decided []struct {
		id  int64
		no  string
		due time.Time
	}
	for rows.Next() {
		var id int64
		var no string
		var at time.Time
		if err := rows.Scan(&id, &no, &at); err != nil {
			rows.Close()
			return err
		}
		if due := market.AddWorkdays(at, int(appealDays)); due.After(now) {
			decided = append(decided, struct {
				id  int64
				no  string
				due time.Time
			}{id, no, due})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(decided) > 0 {
		t := Todo{Type: "dispute_decided", Count: int64(len(decided)), Target: "/buy/disputes", DueAt: &decided[0].due, DaysLeft: daysLeft(now, decided[0].due)}
		if len(decided) == 1 {
			t.Target += "?id=" + ids.Format(ids.Dispute, decided[0].id)
			t.Ref = decided[0].no
		}
		add(t)
	}
	// 卖家已回应、等平台裁决：买家可在裁决前补充材料。审查修正：只在卖家回应后 SellerRepliedTodoDays 天内、
	// 买家在回应之后还没补过材料、补充次数没满时提醒；补过一次、补满或过了这几天就不再算待办（剩下是等平台裁决，不是买家要做的事）。
	// 回应时间没有记录的老争议（迁移前回应的）不提醒。
	var n, one int64
	var ref *string
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), COALESCE(min(id), 0), min(dispute_no) FROM disputes d
		WHERE buyer_id = $1 AND status = $2 AND seller_reply IS NOT NULL AND seller_replied_at > $3
		AND jsonb_array_length(buyer_supplements) < $4
		AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(d.buyer_supplements) e WHERE (e->>'at')::timestamptz >= d.seller_replied_at)`,
		uid, enum.DisputeArbitrating, now.AddDate(0, 0, -SellerRepliedTodoDays), dispute.MaxSupplements).Scan(&n, &one, &ref); err != nil {
		return err
	}
	if n > 0 {
		t := Todo{Type: "dispute_seller_replied", Count: n, Target: "/buy/disputes?status=arbitrating"}
		if n == 1 {
			t.Target = "/buy/disputes?id=" + ids.Format(ids.Dispute, one)
			if ref != nil {
				t.Ref = *ref
			}
		}
		add(t)
	}
	// 接近未实名累计充值上限。审查修正：「还能充」与充值弹窗 kyc_remaining_micros 同口径（上限 − 已支付 − 仍占额度的待支付在线单，
	// payment.KYCCapUsage）；实名已提交、正在审核的不提醒（买家这时没事可做）；到了上限金额为 0，前端改说「已到上限」。
	if kyc == enum.KYCNone {
		capAmt := int64(1_000_000_000)
		if v, err := h.d.Settings.Int64(ctx, settings.KYCRequiredAmount); err == nil && v > 0 {
			capAmt = v
		}
		var reviewing bool
		if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity_verifications WHERE user_id = $1 AND status = $2)`,
			uid, enum.KYCPending).Scan(&reviewing); err != nil {
			return err
		}
		paid, held, err := payment.KYCCapUsage(ctx, h.d.DB, h.d.Settings, uid, now)
		if err != nil {
			return err
		}
		if used := paid + held; !reviewing && paid > 0 && used*1_000_000 >= capAmt*KYCCapNearPPM {
			left := max(0, capAmt-used)
			add(Todo{Type: "kyc_cap_near", Count: 1, Target: "/account?tab=kyc", AmountMicros: &left})
		}
	}
	// 对公转账订单还没上传转账凭证（未过期的待支付单）；财务已按流水认领、提交入账等复核的不算（与后台 admin.go 同口径，审查修正）
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), min(order_no) FROM recharge_orders WHERE user_id = $1 AND channel = $2 AND status = $3
		AND voucher_key IS NULL AND confirm_submitted_at IS NULL AND (expired_at IS NULL OR expired_at > $4)`, uid, enum.ChannelOffline, enum.RechargePending, now).Scan(&n, &ref); err != nil {
		return err
	}
	if n > 0 {
		t := Todo{Type: "offline_voucher_missing", Count: n, Target: "/wallet?tab=orders"}
		if n == 1 && ref != nil {
			t.Ref = *ref
		}
		add(t)
	}
	return nil
}

// Onboarding 表示买家总览的三项接入状态，包括充值到账、创建 Key 和首次成功调用。
// 建过 Key 且调用成功过即 done = true（只用赠送余额调通的不强求充值），前端不再显示。按事实判断，不另存进度：
// 充值 = 有过已付的充值单（含之后退款的）；Key = 建过 Key（含之后删掉的，老买家删光 Key 不再弹回三步）；调用 = 有过一次计费成功的调用（不含探针）。
type Onboarding struct {
	Recharged          bool   `json:"recharged"`
	FirstRechargeMicro *int64 `json:"first_recharge_micros"` // 第一笔到账金额
	HasKey             bool   `json:"has_key"`
	Called             bool   `json:"called"`
	Done               bool   `json:"done"`
}

func onboardingOf(ctx context.Context, q db.Querier, uid int64) (Onboarding, error) {
	var o Onboarding
	if err := q.QueryRow(ctx, `SELECT (SELECT amount FROM recharge_orders WHERE user_id = $1 AND paid_at IS NOT NULL ORDER BY paid_at LIMIT 1),
		EXISTS (SELECT 1 FROM api_keys WHERE user_id = $1),
		EXISTS (SELECT 1 FROM usage_records WHERE user_id = $1 AND billing_state = $2)`,
		uid, enum.BillingCharged).Scan(&o.FirstRechargeMicro, &o.HasKey, &o.Called); err != nil {
		return o, err
	}
	o.Recharged = o.FirstRechargeMicro != nil
	// 用赠送余额就调通了的也算完成（调用成功是最终目的，不逼着充值）
	o.Done = o.HasKey && o.Called
	return o, nil
}

// BuyMonth 汇总当月成交、相对官方参考价节省的金额及供货来源。
type BuyMonth struct {
	From string `json:"from"` // 本月 1 日（北京时间）
	BuyStat
	SellerN  int64 `json:"seller_n"`  // 本月计费成功的调用命中过的卖家数
	ListingN int64 `json:"listing_n"` // 同上，挂牌数
	// 按来源的本月实付：official 官方直连、relay 中转、self 平台自营（自营挂牌优先算 self，不再计入官方直连 / 中转）
	BySource map[string]int64 `json:"by_source_cost_micros"`
}

func (h *handlers) buyMonth(ctx context.Context, uid int64, now time.Time) (BuyMonth, error) {
	today := bjDay(now)
	s := span{From: time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, today.Location()), To: today}
	out := BuyMonth{From: s.From.Format(time.DateOnly), BySource: map[string]int64{"official": 0, "relay": 0, "self": 0}}
	rows, err := groupRows(ctx, h.d.DB, s, now, "u.listing_id", "user_id = $5", uid)
	if err != nil {
		return out, err
	}
	out.BuyStat = buyStat(totalOf(rows))
	var lids []int64
	for k, m := range rows {
		if n, _ := strconv.ParseInt(k, 10, 64); n > 0 && m.SuccessN > 0 {
			lids = append(lids, n)
		}
	}
	if len(lids) == 0 {
		return out, nil
	}
	lr, err := h.d.DB.Query(ctx, `SELECT l.id, l.seller_id, l.source_tag, (l.po_item_id IS NOT NULL OR COALESCE(sp.is_self_operated, false))
		FROM listings l LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id WHERE l.id = ANY ($1)`, lids)
	if err != nil {
		return out, err
	}
	defer lr.Close()
	sellers := map[int64]bool{}
	for lr.Next() {
		var id, seller int64
		var tag int16
		var self bool
		if err := lr.Scan(&id, &seller, &tag, &self); err != nil {
			return out, err
		}
		sellers[seller] = true
		out.ListingN++
		cost := rows[strconv.FormatInt(id, 10)].BuyerCost
		switch {
		case self:
			out.BySource["self"] += cost
		case tag == enum.SourceOfficial:
			out.BySource["official"] += cost
		default:
			out.BySource["relay"] += cost
		}
	}
	out.SellerN = int64(len(sellers))
	return out, lr.Err()
}
