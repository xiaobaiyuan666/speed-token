package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/risk/riskcore"
)

// 卖家等级。四档：优选 preferred / 正常 normal / 观察 watch / 暂停 suspended，
// 不用「信用」二字。规则全部公式化（系统设置 seller_grade_rules，缺省取下面的默认值），每天北京时间重算一次（market.seller_grades）。
//
//   - 暂停：卖出能力被冻结（seller_profiles.status = FROZEN，含 L4 清退）、已退出（EXITED），或账号被禁用 / 注销。
//     这些情况下卖家的挂牌已经被现有机制暂停（pause_reason = seller_frozen / account_disabled），所以「暂停不参与路由」是现成的，
//     等级只是把它显示出来，不新造一套暂停（启发式命中不暂停该卖家的其他挂牌）。
//   - 观察（任一项命中；样本不足的项不判）：近 30 天成功率 < 90%；计量一致率 < 95%；例行抽检通过率 < 80%；
//     已结案争议里成立（部分或全额退款）的 > 2 笔，或成立比例 > 50%（已结案 ≥ 3 笔才看比例）；
//     有经人工确认的违规处置（risk_events 已确认、处置为暂停挂牌或暂挂结算，即 L3 及以上）。
//     「观察」的挂牌路由权重 × seller_grade_watch_weight_ppm（默认 0.5，pricing.weights 应用）。
//   - 优选（全部满足）：不是新上架；首次上架满 30 天；近 30 天有效请求 ≥ 1000；成功率 ≥ 99%；计量一致率 ≥ 99%
//     （该卖家的模型平台计数只记录、样本不足时这一项不看）；抽检通过率 ≥ 95%（抽检不足 3 次算未达到）；没有成立的争议；没有违规；
//     现在至少有一个在售挂牌。优选不加权重（只是展示）。
//   - 正常：其他。新上架（首次上架不满 14 天，或近 30 天有效请求 < 200）固定为正常并标 is_new（观察的「不需要样本」两项——
//     争议成立笔数、确认违规——照样生效）。
//   - 卖家申诉成立且运营设了 exclude_until 的项，在那之前不参与计算（excluded）。
//
// 每项都给「距观察阈值的余量」watch_margin（≥ 0 安全）与「距优选还差」preferred_gap（≤ 0 已达到），卖家后台据此显示。

// SellerGradeCode 是卖家等级的英文码。
type SellerGradeCode string

const (
	GradePreferred SellerGradeCode = "preferred" // 优选
	GradeNormal    SellerGradeCode = "normal"    // 正常
	GradeWatch     SellerGradeCode = "watch"     // 观察
	GradeSuspended SellerGradeCode = "suspended" // 暂停
)

var gradeBySmall = map[int16]SellerGradeCode{1: GradePreferred, 2: GradeNormal, 3: GradeWatch, 4: GradeSuspended}

// GradeLabels 是等级的中文名（前端也可以自己维护一份）。
var GradeLabels = map[SellerGradeCode]string{GradePreferred: "优选", GradeNormal: "正常", GradeWatch: "观察", GradeSuspended: "暂停"}

func (g SellerGradeCode) small() int16 {
	for k, v := range gradeBySmall {
		if v == g {
			return k
		}
	}
	return 2
}

// ParseGrade 解析查询参数里的等级码。
func ParseGrade(s string) (SellerGradeCode, bool) {
	for _, v := range gradeBySmall {
		if string(v) == s {
			return v, true
		}
	}
	return "", false
}

// GradeBadge 是报价表、挂牌详情、报告页、卖家列表上的等级标。没算过等级的卖家给 normal + is_new。
// Manual：平台人工临时调整中，前台在等级旁标「人工调整」。
type GradeBadge struct {
	Grade      SellerGradeCode `json:"grade"`
	IsNew      bool            `json:"is_new"`
	ComputedAt *time.Time      `json:"computed_at"`
	Manual     bool            `json:"manual,omitempty"`
}

// gradeBadgeCols 是读等级标要的列（seller_grades 别名 g，LEFT JOIN），与 gradeBadge 的参数顺序一致。
const gradeBadgeCols = `g.grade, g.is_new, g.computed_at, COALESCE(g.override_id IS NOT NULL, false)`

func gradeBadge(g *int16, isNew *bool, at *time.Time, manual bool) GradeBadge {
	if g == nil {
		return GradeBadge{Grade: GradeNormal, IsNew: true}
	}
	b := GradeBadge{Grade: gradeBySmall[*g], ComputedAt: at, Manual: manual}
	if b.Grade == "" {
		b.Grade = GradeNormal
	}
	if isNew != nil {
		b.IsNew = *isNew
	}
	return b
}

// GradeRules 是等级规则（系统设置 seller_grade_rules；缺省或 ≤ 0 的键取默认值，阈值全部写在这里，方法说明页原样公示）。
type GradeRules struct {
	WindowDays  int64 `json:"window_days"`  // 统计窗口（30 天）
	NewDays     int64 `json:"new_days"`     // 首次上架不满它为新上架（14 天）
	MinRequests int64 `json:"min_requests"` // 有效请求低于它为样本不足 = 新上架（200）
	MinChecks   int64 `json:"min_checks"`   // 抽检次数低于它不判抽检通过率（3）
	MinDisputes int64 `json:"min_disputes"` // 已结案争议低于它不判成立比例（3）

	WatchSuccessBelowPPM     int64 `json:"watch_success_below_ppm"`      // 900000
	WatchMeterBelowPPM       int64 `json:"watch_meter_below_ppm"`        // 950000
	WatchSamplingBelowPPM    int64 `json:"watch_sampling_below_ppm"`     // 800000
	WatchDisputeUpheldAbove  int64 `json:"watch_dispute_upheld_above"`   // 2（> 2 笔即 ≥ 3 笔）
	WatchDisputeRateAbovePPM int64 `json:"watch_dispute_rate_above_ppm"` // 500000
	WatchViolationsAbove     int64 `json:"watch_violations_above"`       // 0（≥ 1 次即观察）

	PreferredMinDays          int64 `json:"preferred_min_days"`           // 30
	PreferredMinRequests      int64 `json:"preferred_min_requests"`       // 1000
	PreferredSuccessPPM       int64 `json:"preferred_success_ppm"`        // 990000
	PreferredMeterPPM         int64 `json:"preferred_meter_ppm"`          // 990000
	PreferredSamplingPPM      int64 `json:"preferred_sampling_ppm"`       // 950000
	PreferredDisputeUpheldMax int64 `json:"preferred_dispute_upheld_max"` // 0（JSON 里写 -1 表示「不限」以外的值都按 ≥ 0 处理）

	// 买家分散度（审查修正，防自己开小号刷成功请求）：
	// BuyerSharePPM：单个买家在卖家近 30 天有效请求里占比超过它算「主导买家」（300000 = 30%）。成功率、计量一致率另算一遍
	// 「去掉主导买家后」的值（剩下的样本 ≥ min_requests 才算），两者取低；有效请求数里主导买家最多按 30% 计入，超出部分不算。
	// PreferredMinBuyers：优选要求近 30 天有成交的不同买家数（3）。有待复核的关联 / 集中度 / 对倒线索时不能升到优选。
	BuyerSharePPM      int64 `json:"buyer_share_ppm"`
	PreferredMinBuyers int64 `json:"preferred_min_buyers"`
}

// DefaultGradeRules 是等级规则默认值。
func DefaultGradeRules() GradeRules {
	return GradeRules{WindowDays: 30, NewDays: 14, MinRequests: 200, MinChecks: 3, MinDisputes: 3,
		WatchSuccessBelowPPM: 900_000, WatchMeterBelowPPM: 950_000, WatchSamplingBelowPPM: 800_000,
		WatchDisputeUpheldAbove: 2, WatchDisputeRateAbovePPM: 500_000, WatchViolationsAbove: 0,
		PreferredMinDays: 30, PreferredMinRequests: 1000, PreferredSuccessPPM: 990_000, PreferredMeterPPM: 990_000,
		PreferredSamplingPPM: 950_000, PreferredDisputeUpheldMax: 0, BuyerSharePPM: 300_000, PreferredMinBuyers: 3}
}

// LoadGradeRules 读系统设置 seller_grade_rules（缺省的键取默认值；计数型阈值允许 0）。
func LoadGradeRules(ctx context.Context, st *settings.Store) GradeRules {
	r := DefaultGradeRules()
	if st == nil {
		return r
	}
	var raw map[string]json.RawMessage
	if err := st.Get(ctx, "seller_grade_rules", &raw); err != nil || len(raw) == 0 {
		return r
	}
	b, _ := json.Marshal(r)
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(b, &merged)
	for k, v := range raw {
		var n int64
		if _, ok := merged[k]; ok && json.Unmarshal(v, &n) == nil && n >= 0 {
			merged[k] = v
		}
	}
	b, _ = json.Marshal(merged)
	var out GradeRules
	if json.Unmarshal(b, &out) != nil {
		return r
	}
	// 窗口、门槛类不能为 0
	def := DefaultGradeRules()
	for _, p := range []struct {
		dst *int64
		d   int64
	}{{&out.WindowDays, def.WindowDays}, {&out.MinChecks, def.MinChecks}, {&out.MinDisputes, def.MinDisputes}, {&out.BuyerSharePPM, def.BuyerSharePPM}} {
		if *p.dst <= 0 {
			*p.dst = p.d
		}
	}
	if out.WindowDays > 30 {
		out.WindowDays = 30 // listing_stats_5m 只保留 35 天
	}
	if out.BuyerSharePPM >= 1_000_000 {
		out.BuyerSharePPM = def.BuyerSharePPM
	}
	return out
}

// 等级指标键（卖家后台、方法说明页按键出文案）。
const (
	CritSuccess       = "success_rate"
	CritMeter         = "meter_consistency"
	CritSampling      = "sampling_pass"
	CritDisputeUpheld = "dispute_upheld"
	CritDisputeRate   = "dispute_upheld_rate"
	CritViolations    = "violations"
	CritListedDays    = "listed_days"
	CritRequests      = "requests"
	CritListedNow     = "listed_now"
	CritBuyers        = "buyers"       // 近 30 天有成交的不同买家数（优选条件）
	CritPendingRisk   = "pending_risk" // 待复核的关联 / 集中度 / 对倒线索（有则不能升优选）
)

// GradeCriterion 是一项等级指标与阈值的对照。
type GradeCriterion struct {
	Key          string `json:"key"`
	Value        *int64 `json:"value"`
	SampleN      int64  `json:"sample_n"`
	Unit         string `json:"unit"`
	Insufficient bool   `json:"insufficient"`
	Excluded     bool   `json:"excluded"` // 整项暂不参与计算（申诉只剔除对应挂牌的数据，不再整项排除；保留字段兼容）
	// ExcludedListings：申诉成立、在 exclude_until 之前不计入这一项的挂牌数（只剔除这些挂牌自己的数据）
	ExcludedListings int64 `json:"excluded_listings,omitempty"`
	// ExcludedPeriods：申诉更正剔除了几段时间的样本（只剔除那段时间里对应挂牌或全部挂牌的数据）
	ExcludedPeriods int64 `json:"excluded_periods,omitempty"`
	// DominantBuyers：这一项因主导买家另算过「去掉主导买家后」的值并取了低的那个
	DominantAdjusted bool   `json:"dominant_adjusted,omitempty"`
	Better           string `json:"better"` // higher | lower
	// 观察阈值：higher 时 value < 它命中，lower 时 value > 它命中；null = 这一项不触发观察
	WatchThreshold *int64 `json:"watch_threshold"`
	// 优选阈值：higher 时 value ≥ 它达到，lower 时 value ≤ 它达到；null = 这一项不是优选条件
	PreferredThreshold *int64 `json:"preferred_threshold"`
	WatchHit           bool   `json:"watch_hit"`
	PreferredMet       bool   `json:"preferred_met"`
	WatchMargin        *int64 `json:"watch_margin"`  // ≥ 0：离观察还有这么多余量；< 0：已命中
	PreferredGap       *int64 `json:"preferred_gap"` // ≤ 0：已达到优选；> 0：还差这么多
}

func (c *GradeCriterion) eval() {
	if c.Value == nil || c.Insufficient || c.Excluded {
		return
	}
	v := *c.Value
	if c.WatchThreshold != nil {
		t := *c.WatchThreshold
		if c.Better == "higher" {
			c.WatchHit, c.WatchMargin = v < t, i64p(v-t)
		} else {
			c.WatchHit, c.WatchMargin = v > t, i64p(t-v)
		}
	}
	if c.PreferredThreshold != nil {
		t := *c.PreferredThreshold
		if c.Better == "higher" {
			c.PreferredMet, c.PreferredGap = v >= t, i64p(t-v)
		} else {
			c.PreferredMet, c.PreferredGap = v <= t, i64p(v-t)
		}
	}
}

// SellerGrade 是一个卖家的等级与依据。
type SellerGrade struct {
	SellerID      int64            `json:"-"`
	Grade         SellerGradeCode  `json:"grade"`
	IsNew         bool             `json:"is_new"`
	SuspendReason string           `json:"suspend_reason,omitempty"` // seller_frozen / seller_exited / account_disabled
	WindowDays    int64            `json:"window_days"`
	Criteria      []GradeCriterion `json:"criteria"`
	ComputedAt    time.Time        `json:"computed_at"`
	GradeDay      string           `json:"grade_day"`
	// FormulaGrade 是公式算出的等级；人工调整生效时 Grade 是调整后的、这里是公式结果，没有调整时两者相同。
	// 存进库里的 metrics 才带（SaveGrades 填）；实时重算的结果为空。
	FormulaGrade SellerGradeCode `json:"formula_grade,omitempty"`
	// Override 是生效中的人工调整
	Override *OverrideBrief `json:"override,omitempty"`
}

// OverrideBrief 是等级上带的人工调整摘要（卖家后台、管理端显示；理由卖家能看到）。
type OverrideBrief struct {
	ID         string          `json:"id"`
	OverrideNo string          `json:"override_no"`
	Target     SellerGradeCode `json:"target_grade"`
	Reason     string          `json:"reason"`
	ApprovedAt time.Time       `json:"approved_at"`
	ExpiresAt  time.Time       `json:"expires_at"`
}

type sellerAgg struct {
	sellerStatus, userStatus int16
	firstListed              *time.Time
	listedNow                int64
	ok, den, req             int64
	cons, judged             int64
	sampN, sampPass          int64
	decided, upheld          int64
	violations               int64
	excluded                 map[string]bool
	exListings               map[string]int64 // 指标 → 申诉成立、暂不计入的挂牌数
	exPeriods                map[string]int64 // 指标 → 申诉更正剔除的时段数
	// 买家分散度：按买家汇总 usage_records 后算出
	buyers               int64
	successAlt, meterAlt *int64 // 去掉主导买家后的成功率、计量一致率（剩余样本足够时）
	reqExcess            int64  // 主导买家超出 buyer_share 的有效请求数（从有效请求里扣掉）
	pendingRisk          int64
}

// buyerRow 是一个卖家的一个买家近 30 天的计数（usage_records）。ok、den、cons、judged 去掉了申诉剔除的挂牌与时段（质量指标用）；
// all 是不剔除的有效请求数（请求量与主导买家封顶用：剔除只作用于成功率等质量指标，不减请求量）。all ≥ den，all 为 0 时按 den。
type buyerRow struct{ ok, den, cons, judged, all int64 }

// volume 是这一行计入请求量的有效请求数。
func (b buyerRow) volume() int64 { return max(b.all, b.den) }

// rawBuyer 是按（卖家, 买家账号）汇总的一行。
type rawBuyer struct {
	Seller, Buyer int64
	Row           buyerRow
}

// MergeBuyerRows 按关联账户组合并买家（纯函数）：同组的多个买家账号算一个买家；买家与卖家同组的视同自买，整行不计入。
// groups 是用户 → 组（不在组里的用户没有）。返回卖家 → 合并后的买家行。
func MergeBuyerRows(rows []rawBuyer, groups map[int64]int64) map[int64][]buyerRow {
	type key struct {
		seller, who int64
		group       bool
	}
	acc := map[key]*buyerRow{}
	var order []key
	for _, r := range rows {
		bg, sg := groups[r.Buyer], groups[r.Seller]
		if bg != 0 && bg == sg {
			continue
		}
		k := key{r.Seller, r.Buyer, false}
		if bg != 0 {
			k = key{r.Seller, bg, true}
		}
		v := acc[k]
		if v == nil {
			v = &buyerRow{}
			acc[k] = v
			order = append(order, k)
		}
		v.ok, v.den, v.cons, v.judged, v.all = v.ok+r.Row.ok, v.den+r.Row.den, v.cons+r.Row.cons, v.judged+r.Row.judged, v.all+r.Row.all
	}
	out := map[int64][]buyerRow{}
	for _, k := range order {
		out[k.seller] = append(out[k.seller], *acc[k])
	}
	return out
}

// applyBuyerSpread 按买家分散度规则算 successAlt、meterAlt、reqExcess、buyers。
func (a *sellerAgg) applyBuyerSpread(rows []buyerRow, r GradeRules) {
	var ok, den, cons, judged, vol int64
	for _, b := range rows {
		ok, den, cons, judged, vol = ok+b.ok, den+b.den, cons+b.cons, judged+b.judged, vol+b.volume()
		if b.volume() > 0 || b.judged > 0 {
			a.buyers++
		}
	}
	share := r.BuyerSharePPM
	// 请求量封顶按不剔除的请求量算：主导买家最多计入「其余买家 × share ÷（1 − share）」，即封顶后恰好占 share
	for _, b := range rows {
		if v := b.volume(); vol > 0 && v*1_000_000 > vol*share {
			a.reqExcess += max(0, v-(vol-v)*share/(1_000_000-share))
		}
	}
	if den <= 0 {
		return
	}
	var dOK, dDen, dCons, dJudged int64
	for _, b := range rows {
		if b.den*1_000_000 <= den*share {
			continue
		}
		dOK, dDen, dCons, dJudged = dOK+b.ok, dDen+b.den, dCons+b.cons, dJudged+b.judged
	}
	if dDen == 0 {
		return
	}
	if rest := den - dDen; rest >= r.MinRequests {
		a.successAlt = ratioPPM(ok-dOK, rest)
	}
	if rest := judged - dJudged; rest >= r.MinRequests {
		a.meterAlt = ratioPPM(cons-dCons, rest)
	}
}

// GradeDay 是北京时间的日期（等级按天算）。
func GradeDay(now time.Time) string { return now.In(clock.Shanghai).Format(time.DateOnly) }

// ComputeGrades 计算卖家等级（sellerIDs 为空时算全部开通过卖出、且有挂牌或被冻结的卖家）。只读，不写库。
func ComputeGrades(ctx context.Context, q db.Querier, now time.Time, rules GradeRules, sellerIDs []int64) (map[int64]*SellerGrade, error) {
	from := now.Add(-time.Duration(rules.WindowDays) * 24 * time.Hour)
	filter := len(sellerIDs) > 0
	aggs := map[int64]*sellerAgg{}
	rows, err := q.Query(ctx, `
		SELECT sp.user_id, sp.status, u.status,
		       (SELECT min(l.listed_at) FROM listings l WHERE l.seller_id = sp.user_id AND l.listed_at IS NOT NULL),
		       (SELECT count(*) FROM listings l WHERE l.seller_id = sp.user_id AND l.status = $1)
		  FROM seller_profiles sp JOIN users u ON u.id = sp.user_id
		 WHERE sp.status IN ($2, $3, $4, $5)
		   AND (sp.status <> $2 OR EXISTS (SELECT 1 FROM listings l WHERE l.seller_id = sp.user_id))
		   AND (NOT $6 OR sp.user_id = ANY($7))`,
		enum.ListingListed, enum.SellerApproved, enum.SellerFrozen, enum.SellerExiting, enum.SellerExited, filter, sellerIDs)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		a := &sellerAgg{excluded: map[string]bool{}, exListings: map[string]int64{}, exPeriods: map[string]int64{}}
		if err := rows.Scan(&id, &a.sellerStatus, &a.userStatus, &a.firstListed, &a.listedNow); err != nil {
			rows.Close()
			return nil, err
		}
		aggs[id] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(aggs) == 0 {
		return map[int64]*SellerGrade{}, nil
	}
	list := make([]int64, 0, len(aggs))
	for id := range aggs {
		list = append(list, id)
	}
	// each 逐行处理一个按卖家汇总的查询：第一列固定是卖家 ID，scan 读其余列
	each := func(sql string, scan func(a *sellerAgg, v []any), args ...any) error {
		rs, err := q.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			vals, err := rs.Values()
			if err != nil {
				return err
			}
			id, _ := vals[0].(int64)
			if a := aggs[id]; a != nil {
				scan(a, vals)
			}
		}
		return rs.Err()
	}
	toI := func(v any) int64 {
		switch x := v.(type) {
		case int64:
			return x
		case int32:
			return int64(x)
		case int16:
			return int64(x)
		}
		return 0
	}
	// 申诉成立、暂不计算的项：只剔除被申诉的那个挂牌在对应指标里的数据，不整项排除这个卖家
	exBy := map[string][]int64{}
	{
		rs, err := q.Query(ctx, `SELECT seller_id, listing_id, target FROM trust_appeals
			WHERE status = 2 AND exclude_until > $1 AND listing_id IS NOT NULL AND seller_id = ANY($2)`, now, list)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var sid, lid int64
			var target string
			if err := rs.Scan(&sid, &lid, &target); err != nil {
				rs.Close()
				return nil, err
			}
			for _, k := range appealExcludes[target] {
				exBy[k] = append(exBy[k], lid)
				if a := aggs[sid]; a != nil {
					a.exListings[k]++
				}
			}
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}
	ex := func(k string) []int64 {
		if v := exBy[k]; v != nil {
			return v
		}
		return []int64{}
	}
	// 申诉更正剔除的时段：只去掉那段时间里被申诉挂牌（等级类申诉为该卖家全部挂牌）在对应指标里的样本
	per, err := loadPeriodExclusions(ctx, q, from, now, list, aggs)
	if err != nil {
		return nil, err
	}
	pp := func(k string) []any { return per[k].args() }
	// 成功率（与报价表同口径：有效成功 ÷（有效请求 − 429））
	if err := each(`SELECT l.seller_id, COALESCE(sum(s.success_n - s.reversed_related_n), 0)::bigint,
			COALESCE(sum(s.req_n - s.reversed_related_n - s.err_429_n), 0)::bigint
		  FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id
		 WHERE s.bucket_start >= $1 AND s.bucket_start <= $2 AND l.seller_id = ANY($3) AND NOT l.id = ANY($4)
		   AND NOT `+periodHit(5, "l.seller_id", "l.id", "s.bucket_start")+` GROUP BY l.seller_id`,
		func(a *sellerAgg, v []any) {
			a.ok, a.den = toI(v[1]), toI(v[2])
		}, append([]any{from, now, list, ex(CritSuccess)}, pp(CritSuccess)...)...); err != nil {
		return nil, err
	}
	// 有效请求数（请求量）不受申诉剔除影响：剔除时段只作用于成功率、计量一致率、抽检与争议，挂牌的请求确实发生过
	if err := each(`SELECT l.seller_id, COALESCE(sum(s.req_n - s.reversed_related_n), 0)::bigint
		  FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id
		 WHERE s.bucket_start >= $1 AND s.bucket_start <= $2 AND l.seller_id = ANY($3) GROUP BY l.seller_id`,
		func(a *sellerAgg, v []any) {
			a.req = toI(v[1])
		}, from, now, list); err != nil {
		return nil, err
	}
	// 计量一致率（已计费、平台能判定的请求）
	if err := each(`SELECT seller_id, count(*) FILTER (WHERE meter_state IN (1, 3)), count(*) FILTER (WHERE meter_state IN (1, 2, 3, 5))
		  FROM usage_records WHERE request_time >= $1 AND request_time <= $2 AND billing_state = 1 AND seller_id = ANY($3)
		   AND NOT COALESCE(listing_id, 0) = ANY($4) AND NOT `+periodHit(5, "seller_id", "COALESCE(listing_id, 0)", "request_time")+`
		   AND NOT EXISTS (SELECT 1 FROM account_group_trades gt WHERE gt.usage_record_id = usage_records.id) GROUP BY seller_id`,
		func(a *sellerAgg, v []any) {
			a.cons, a.judged = toI(v[1]), toI(v[2])
		}, append([]any{from, now, list, ex(CritMeter)}, pp(CritMeter)...)...); err != nil {
		return nil, err
	}
	// 买家分散度：按卖家 × 买家汇总近 30 天的有效请求、成功、计量判定（口径同上：不含买家侧错误、429、买家断开；
	// 申诉剔除的挂牌照样剔除）
	byBuyer := map[int64][]buyerRow{}
	{
		succP := periodHit(6, "seller_id", "COALESCE(listing_id, 0)", "request_time")
		meterP := periodHit(10, "seller_id", "COALESCE(listing_id, 0)", "request_time")
		args := append([]any{from, now, list, ex(CritSuccess), ex(CritMeter)}, pp(CritSuccess)...)
		args = append(args, pp(CritMeter)...)
		rs, err := q.Query(ctx, `SELECT seller_id,
				count(*) FILTER (WHERE billing_state = 1 AND NOT COALESCE(listing_id, 0) = ANY($4) AND NOT `+succP+`),
				count(*) FILTER (WHERE (billing_state = 1 OR (billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499)))
				                   AND NOT COALESCE(listing_id, 0) = ANY($4) AND NOT `+succP+`),
				count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 3) AND NOT COALESCE(listing_id, 0) = ANY($5) AND NOT `+meterP+`),
				count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 2, 3, 5) AND NOT COALESCE(listing_id, 0) = ANY($5) AND NOT `+meterP+`),
				count(*) FILTER (WHERE billing_state = 1 OR (billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499))),
				user_id
			  FROM usage_records WHERE request_time >= $1 AND request_time <= $2 AND billing_state IN (1, 2) AND seller_id = ANY($3)
			 GROUP BY seller_id, user_id`, args...)
		if err != nil {
			return nil, err
		}
		var raws []rawBuyer
		people := append([]int64{}, list...)
		for rs.Next() {
			var x rawBuyer
			if err := rs.Scan(&x.Seller, &x.Row.ok, &x.Row.den, &x.Row.cons, &x.Row.judged, &x.Row.all, &x.Buyer); err != nil {
				rs.Close()
				return nil, err
			}
			raws = append(raws, x)
			people = append(people, x.Buyer)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		// 关联账户组：同组的买家合并成一个买家；与卖家同组的买家视同自买，不计入分散度
		groups, err := acctgroup.UserGroups(ctx, q, people)
		if err != nil {
			return nil, err
		}
		byBuyer = MergeBuyerRows(raws, groups)
	}
	for id, a := range aggs {
		a.applyBuyerSpread(byBuyer[id], rules)
	}
	// 待复核的关联 / 集中度 / 对倒线索：有则不能升到优选。
	// 疑似关联只算两者之间有成交的（无成交的只进观察，与 risk.SuspectNeedsHumanSQL 同口径）；
	// 关联线索只算四项硬信号（设备 / IP / 上游主机名这类弱信号不暂挂资金，也不再压卖家等级）。
	if err := each(`SELECT x.seller_id, count(*) FROM (
			SELECT e.subject_id AS seller_id FROM risk_events e
			 WHERE e.status = 1 AND e.subject_type = 1 AND e.rule_code IN ('related_party', 'buyer_concentration', 'wash_trade', 'suspect_related')
			   AND e.subject_id = ANY($1)
			UNION ALL
			SELECT k.seller_id FROM related_party_links k WHERE k.status = 1 AND k.signal = ANY($2) AND k.seller_id = ANY($1)
			UNION ALL
			SELECT u.uid FROM account_suspects sp CROSS JOIN LATERAL (VALUES (sp.user_a), (sp.user_b)) u(uid)
			 WHERE sp.status = 1 AND u.uid = ANY($1)
			   AND EXISTS (SELECT 1 FROM settlement_entries se WHERE se.type = 1
			     AND ((se.buyer_id = sp.user_a AND se.seller_id = sp.user_b) OR (se.buyer_id = sp.user_b AND se.seller_id = sp.user_a)))) x GROUP BY x.seller_id`,
		func(a *sellerAgg, v []any) {
			a.pendingRisk = toI(v[1])
		}, list, riskcore.HardSignals); err != nil {
		return nil, err
	}
	// 例行抽检（trigger = 2）：有结论的次数与通过次数（灰区经人工放行算通过，灰区待复核不计）
	if err := each(`SELECT l.seller_id,
			count(*) FILTER (WHERE r.verdict IN (1, 2) OR (r.verdict = 3 AND r.decision IS NOT NULL)),
			count(*) FILTER (WHERE r.verdict = 1 OR (r.verdict = 3 AND r.decision = 2))
		  FROM verification_reports r JOIN listings l ON l.id = r.listing_id
		 WHERE r.trigger = 2 AND r.state = 3 AND r.finished_at >= $1 AND r.finished_at <= $2 AND l.seller_id = ANY($3) AND NOT l.id = ANY($4)
		   AND NOT `+periodHit(5, "l.seller_id", "l.id", "r.finished_at")+`
		 GROUP BY l.seller_id`,
		func(a *sellerAgg, v []any) {
			a.sampN, a.sampPass = toI(v[1]), toI(v[2])
		}, append([]any{from, now, list, ex(CritSampling)}, pp(CritSampling)...)...); err != nil {
		return nil, err
	}
	// 争议：窗口内结案的（驳回、部分退款、全额退款），成立 = 部分或全额退款
	// 申诉剔除的挂牌：涉及它的争议不计入
	if err := each(`SELECT d.seller_id, count(*) FILTER (WHERE d.status IN (4, 5, 6)), count(*) FILTER (WHERE d.status IN (5, 6))
		  FROM disputes d WHERE d.decided_at >= $1 AND d.decided_at <= $2 AND d.seller_id = ANY($3)
		   AND (cardinality($4::bigint[]) = 0 OR NOT EXISTS (SELECT 1 FROM dispute_items di JOIN usage_records u ON u.id = di.usage_record_id
		                                             WHERE di.dispute_id = d.id AND u.listing_id = ANY($4)))
		   AND NOT EXISTS (SELECT 1 FROM dispute_items di2 JOIN usage_records u2 ON u2.id = di2.usage_record_id
		                    WHERE di2.dispute_id = d.id AND `+periodHit(5, "d.seller_id", "COALESCE(u2.listing_id, 0)", "u2.request_time")+`)
		 GROUP BY d.seller_id`,
		func(a *sellerAgg, v []any) {
			a.decided, a.upheld = toI(v[1]), toI(v[2])
		}, append([]any{from, now, list, ex(CritDisputeUpheld)}, pp(CritDisputeUpheld)...)...); err != nil {
		return nil, err
	}
	// 经人工确认的违规处置（L3 及以上：暂停挂牌、暂挂结算），对象是卖家本人或其挂牌
	if err := each(`SELECT x.seller_id, count(*) FROM (
			SELECT COALESCE(l.seller_id, CASE WHEN e.subject_type = 1 THEN e.subject_id END) AS seller_id
			  FROM risk_events e LEFT JOIN listings l ON e.subject_type = 3 AND l.id = e.subject_id
			 WHERE e.status = 2 AND e.action IN (3, 4) AND e.created_at >= $1 AND e.created_at <= $2) x
		 WHERE x.seller_id = ANY($3) GROUP BY x.seller_id`,
		func(a *sellerAgg, v []any) {
			a.violations = toI(v[1])
		}, from, now, list); err != nil {
		return nil, err
	}
	out := make(map[int64]*SellerGrade, len(aggs))
	for id, a := range aggs {
		g := evaluateGrade(a, rules, now)
		g.SellerID = id
		out[id] = g
	}
	return out, nil
}

// appealExcludes 是申诉对象到等级指标的对应（申诉成立并设了 exclude_until 时，这些项暂不计算）。
var appealExcludes = map[string][]string{
	"authenticity": {CritSampling},
	"metering":     {CritMeter},
	"stability":    {CritSuccess},
	"dispute":      {CritDisputeUpheld, CritDisputeRate},
}

// evaluateGrade 按规则给出等级（纯函数，便于测试）。
func evaluateGrade(a *sellerAgg, r GradeRules, now time.Time) *SellerGrade {
	g := &SellerGrade{WindowDays: r.WindowDays, ComputedAt: now, GradeDay: GradeDay(now)}
	var days *int64
	if a.firstListed != nil {
		d := int64(now.Sub(*a.firstListed) / (24 * time.Hour))
		days = &d
	}
	crit := func(key string, v *int64, n int64, min int64, unit, better string, watch, pref *int64) GradeCriterion {
		c := GradeCriterion{Key: key, Value: v, SampleN: n, Unit: unit, Better: better, WatchThreshold: watch, PreferredThreshold: pref,
			Excluded: a.excluded[key], ExcludedListings: a.exListings[key], ExcludedPeriods: a.exPeriods[key]}
		if v == nil || n < min {
			c.Insufficient = true
			c.Value = nil
		}
		c.eval()
		return c
	}
	// 买家分散度：去掉主导买家后的值更低时用它；有效请求扣掉主导买家超出的部分
	lower := func(v, alt *int64) (*int64, bool) {
		if v != nil && alt != nil && *alt < *v {
			return alt, true
		}
		return v, false
	}
	succ, succAdj := lower(ratioPPM(a.ok, a.den), a.successAlt)
	meter, meterAdj := lower(ratioPPM(a.cons, a.judged), a.meterAlt)
	req := max(0, a.req-a.reqExcess)
	g.Criteria = []GradeCriterion{
		crit(CritSuccess, succ, a.den, r.MinRequests, UnitPPM, "higher", i64p(r.WatchSuccessBelowPPM), i64p(r.PreferredSuccessPPM)),
		crit(CritMeter, meter, a.judged, r.MinRequests, UnitPPM, "higher", i64p(r.WatchMeterBelowPPM), i64p(r.PreferredMeterPPM)),
		crit(CritSampling, ratioPPM(a.sampPass, a.sampN), a.sampN, r.MinChecks, UnitPPM, "higher", i64p(r.WatchSamplingBelowPPM), i64p(r.PreferredSamplingPPM)),
		crit(CritDisputeUpheld, i64p(a.upheld), max(a.decided, 1), 0, UnitCount, "lower", i64p(r.WatchDisputeUpheldAbove), i64p(r.PreferredDisputeUpheldMax)),
		crit(CritDisputeRate, ratioPPM(a.upheld, a.decided), a.decided, r.MinDisputes, UnitPPM, "lower", i64p(r.WatchDisputeRateAbovePPM), nil),
		crit(CritViolations, i64p(a.violations), 1, 0, UnitCount, "lower", i64p(r.WatchViolationsAbove), i64p(0)),
		crit(CritListedDays, days, boolN(days != nil), 1, UnitDays, "higher", nil, i64p(r.PreferredMinDays)),
		crit(CritRequests, i64p(req), 1, 0, UnitRequestsN, "higher", nil, i64p(r.PreferredMinRequests)),
		crit(CritListedNow, i64p(a.listedNow), 1, 0, UnitCount, "higher", nil, i64p(1)),
		crit(CritBuyers, i64p(a.buyers), 1, 0, UnitCount, "higher", nil, i64p(r.PreferredMinBuyers)),
		crit(CritPendingRisk, i64p(a.pendingRisk), 1, 0, UnitCount, "lower", nil, i64p(0)),
	}
	g.Criteria[0].DominantAdjusted, g.Criteria[1].DominantAdjusted = succAdj, meterAdj
	// 争议笔数的样本数是已结案笔数（0 笔也能判「没有成立」）
	g.Criteria[3].SampleN = a.decided
	switch {
	case a.userStatus == enum.UserDisabled || a.userStatus == enum.UserClosed:
		g.Grade, g.SuspendReason = GradeSuspended, "account_disabled"
	case a.sellerStatus == enum.SellerFrozen:
		g.Grade, g.SuspendReason = GradeSuspended, "seller_frozen"
	case a.sellerStatus == enum.SellerExited:
		g.Grade, g.SuspendReason = GradeSuspended, "seller_exited"
	}
	g.IsNew = days == nil || *days < r.NewDays || req < r.MinRequests
	if g.Grade != "" {
		return g
	}
	for _, c := range g.Criteria {
		if c.WatchHit {
			g.Grade = GradeWatch
			return g
		}
	}
	if g.IsNew {
		g.Grade = GradeNormal
		return g
	}
	pref := true
	for _, c := range g.Criteria {
		if c.PreferredThreshold == nil || c.Excluded {
			continue
		}
		if c.Insufficient {
			// 计量只记录、样本不足的模型不看这一项；抽检次数不够算未达到（优选需要证据）
			if c.Key == CritMeter {
				continue
			}
			pref = false
			continue
		}
		if !c.PreferredMet {
			pref = false
		}
	}
	if pref {
		g.Grade = GradePreferred
	} else {
		g.Grade = GradeNormal
	}
	return g
}

// SaveGrades 把一批等级写入 seller_grades 与当天的 seller_grade_history，返回等级（或新上架标）变化的卖家数。
// 写之前套用人工调整（applyOverride）：grades 里的 Grade 进来是公式结果，出去是生效等级，FormulaGrade 是公式结果。
func SaveGrades(ctx context.Context, tx pgx.Tx, grades map[int64]*SellerGrade) (int, error) {
	changed := 0
	for id, g := range grades {
		ovID, err := applyOverride(ctx, tx, id, g, g.ComputedAt)
		if err != nil {
			return changed, err
		}
		b, _ := json.Marshal(g)
		var prev *int16
		var prevNew *bool
		err = tx.QueryRow(ctx, `SELECT grade, is_new FROM seller_grades WHERE seller_id = $1 FOR UPDATE`, id).Scan(&prev, &prevNew)
		if err != nil && !db.IsNoRows(err) {
			return changed, err
		}
		small := g.Grade.small()
		diff := prev == nil || *prev != small || (prevNew != nil && *prevNew != g.IsNew)
		if diff {
			changed++
		}
		formula := g.FormulaGrade.small()
		if _, err := tx.Exec(ctx, `INSERT INTO seller_grades (seller_id, grade, is_new, prev_grade, grade_day, metrics, computed_at, changed_at, formula_grade, override_id)
			VALUES ($1, $2, $3, NULL, $4, $5, $6, $6, $7, $8)
			ON CONFLICT (seller_id) DO UPDATE SET grade = EXCLUDED.grade, is_new = EXCLUDED.is_new,
			  prev_grade = CASE WHEN seller_grades.grade <> EXCLUDED.grade THEN seller_grades.grade ELSE seller_grades.prev_grade END,
			  grade_day = EXCLUDED.grade_day, metrics = EXCLUDED.metrics, computed_at = EXCLUDED.computed_at,
			  changed_at = CASE WHEN seller_grades.grade <> EXCLUDED.grade OR seller_grades.is_new <> EXCLUDED.is_new THEN EXCLUDED.computed_at
			                    ELSE seller_grades.changed_at END,
			  formula_grade = EXCLUDED.formula_grade, override_id = EXCLUDED.override_id`,
			id, small, g.IsNew, g.GradeDay, b, g.ComputedAt, formula, ovID); err != nil {
			return changed, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seller_grade_history (seller_id, grade_day, grade, is_new, metrics, computed_at, formula_grade, override_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (seller_id, grade_day) DO UPDATE SET grade = EXCLUDED.grade, is_new = EXCLUDED.is_new, metrics = EXCLUDED.metrics,
			  computed_at = EXCLUDED.computed_at, formula_grade = EXCLUDED.formula_grade, override_id = EXCLUDED.override_id`,
			id, g.GradeDay, small, g.IsNew, b, g.ComputedAt, formula, ovID); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// RecomputeGrades 算全部卖家的等级并写库；force 为假且今天（北京时间）已经算过时跳过。返回 (算了几个, 变化几个)。
func (a *Aggregator) RecomputeGrades(ctx context.Context, force bool) (int, int, error) {
	now := a.now()
	day := GradeDay(now)
	if !force {
		// 按全量重算记录判断：单卖家重算也会写当天的 seller_grades，不能拿 max(grade_day) 判断
		var last *string
		if err := a.Q.QueryRow(ctx, `SELECT max(grade_day)::text FROM seller_grade_runs`).Scan(&last); err != nil {
			return 0, 0, err
		}
		if last != nil && *last >= day {
			return 0, 0, nil
		}
	}
	grades, err := ComputeGrades(ctx, a.Q, now, LoadGradeRules(ctx, a.Settings), nil)
	if err != nil {
		return 0, 0, err
	}
	var changed int
	err = db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
		var err error
		changed, err = SaveGrades(ctx, tx, grades)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO seller_grade_runs (grade_day, sellers, changed, finished_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (grade_day) DO UPDATE SET sellers = EXCLUDED.sellers, changed = EXCLUDED.changed, finished_at = EXCLUDED.finished_at`,
			day, len(grades), changed, a.now())
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	if changed > 0 && a.Cache != nil {
		a.Cache.InvalidateAll(ctx) // 报价表带等级标
	}
	return len(grades), changed, nil
}

// SellerGradesJob 是 market.seller_grades：每小时检查一次，北京时间每天第一次跑时重算。
func (a *Aggregator) SellerGradesJob(ctx context.Context) error {
	_, _, err := a.RecomputeGrades(ctx, false)
	return err
}

// ---- 卖家后台 ----

// MyGrade 是 GET /api/console/sell/grade 的响应。
type MyGrade struct {
	// Official 是每日计算、对外展示的等级（还没算过为 null）
	Official *SellerGrade `json:"official"`
	// Live 是按现在的数据实时重算的结果（不保存、不对外），用于看「距离阈值多远」
	Live    *SellerGrade               `json:"live"`
	Rules   GradeRules                 `json:"rules"`
	History []GradeHistoryDay          `json:"history"` // 近 30 天每天的等级
	Labels  map[SellerGradeCode]string `json:"labels"`
}

// GradeHistoryDay 是某一天的等级。
type GradeHistoryDay struct {
	Day   string          `json:"day"`
	Grade SellerGradeCode `json:"grade"`
	IsNew bool            `json:"is_new"`
}

func (h *handlers) myGrade(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	rules := LoadGradeRules(ctx, h.d.Settings)
	out := MyGrade{Rules: rules, History: []GradeHistoryDay{}, Labels: GradeLabels}
	var raw []byte
	err := h.d.DB.QueryRow(ctx, `SELECT metrics FROM seller_grades WHERE seller_id = $1`, uid).Scan(&raw)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if len(raw) > 0 {
		var g SellerGrade
		if json.Unmarshal(raw, &g) == nil {
			out.Official = &g
		}
	}
	live, err := ComputeGrades(ctx, h.d.DB, h.now(), rules, []int64{uid})
	if err != nil {
		return err
	}
	out.Live = live[uid]
	if out.Official == nil && out.Live == nil {
		return httpx.NotFound("还没有开通卖出或还没有挂牌")
	}
	rows, err := h.d.DB.Query(ctx, `SELECT grade_day, grade, is_new FROM seller_grade_history WHERE seller_id = $1 AND grade_day >= $2::date
		ORDER BY grade_day`, uid, h.now().Add(-30*24*time.Hour).In(clock.Shanghai).Format(time.DateOnly))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d time.Time
		var g int16
		var n bool
		if err := rows.Scan(&d, &g, &n); err != nil {
			return err
		}
		out.History = append(out.History, GradeHistoryDay{Day: d.Format(time.DateOnly), Grade: gradeBySmall[g], IsNew: n})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 公开卖家列表 ----

// SellerRef 是卖家在公开页面上的稳定标识（不暴露用户 ID）。
func SellerRef(id int64) string {
	s := sha256.Sum256([]byte("st-seller:" + strconv.FormatInt(id, 10)))
	return "sl_" + hex.EncodeToString(s[:6])
}

// PublicSeller 是卖家列表的一行。
type PublicSeller struct {
	SellerRef     string          `json:"seller_ref"`
	DisplayName   string          `json:"display_name"`
	KYCType       enum.KYCType    `json:"kyc_type"`
	SelfOperated  bool            `json:"self_operated"`
	Grade         GradeBadge      `json:"grade"`
	ListingCount  int64           `json:"listing_count"`
	Models        []string        `json:"models"`
	Listings      []PublicListing `json:"listings"` // 最多 20 个在售挂牌（短码与模型），链接到报告页
	SampleN30d    int64           `json:"sample_n_30d"`
	SuccessRate30 *int64          `json:"success_rate_30d_ppm"` // 等级里的 30 天成功率（样本不足为 null）
	// 平台探测：卖家全部在售挂牌近 7 天的探测成功率与次数；买家流量样本不足时卖家列表显示它并标「平台探测」
	ProbeSuccessRate7d *int64 `json:"probe_success_rate_7d_ppm"`
	ProbeN7d           int64  `json:"probe_n_7d"`
}

// PublicListing 是卖家列表里的一个挂牌。
type PublicListing struct {
	ShortCode string `json:"short_code"`
	ModelCode string `json:"model_code"`
}

// SellerList 是 GET /api/market/sellers 的响应。
type SellerList struct {
	Items    []PublicSeller            `json:"items"`
	Total    int64                     `json:"total"`
	Page     int                       `json:"page"`
	PageSize int                       `json:"page_size"`
	Counts   map[SellerGradeCode]int64 `json:"grade_counts"` // 各等级的卖家数（同一模型筛选下，不受 grade 筛选影响）
}

func (c *Cache) sellersKey(q string) string { return c.key("sellers", "v1", q) }

// GET /api/market/sellers?grade=preferred,normal&model=gpt-4o&page=1&page_size=20（只列有在售挂牌的卖家）
func (h *handlers) sellers(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	qs := r.URL.Query()
	var grades []int16
	if s := strings.TrimSpace(qs.Get("grade")); s != "" {
		for _, p := range strings.Split(s, ",") {
			g, ok := ParseGrade(strings.TrimSpace(p))
			if !ok {
				return httpx.BadRequest("grade 取 preferred / normal / watch / suspended（可逗号分隔多个）")
			}
			grades = append(grades, g.small())
		}
	}
	model := strings.TrimSpace(qs.Get("model"))
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	key := h.cache.sellersKey(qs.Get("grade") + "|" + model + "|" + strconv.Itoa(pg.Page) + "|" + strconv.Itoa(pg.PageSize))
	if b, ok := h.cache.get(ctx, key); ok {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(b)
		return nil
	}
	out, err := LoadSellerList(ctx, h.d.DB, grades, model, pg.Page, pg.PageSize, MinSamples(ctx, h.d.Settings))
	if err != nil {
		return err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	h.cache.set(ctx, key, b, TickerTTL)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
	return nil
}

// LoadSellerList 读公开卖家列表：有在售挂牌（启用模型）的卖家，按等级（优选在前）、在售挂牌数排序。
// 没算过等级的卖家按「正常 + 新上架」参与筛选。
func LoadSellerList(ctx context.Context, q db.Querier, grades []int16, model string, page, size int, minSamples int64) (*SellerList, error) {
	out := &SellerList{Items: []PublicSeller{}, Page: page, PageSize: size, Counts: map[SellerGradeCode]int64{}}
	for _, g := range gradeBySmall {
		out.Counts[g] = 0
	}
	base := `
		WITH s AS (
		  SELECT l.seller_id, count(*) AS n, array_agg(DISTINCT l.model_code ORDER BY l.model_code) AS models
		    FROM listings l JOIN models_catalog mc ON mc.model_code = l.model_code
		   WHERE l.status = $1 AND mc.status = $2 AND ($3::text = '' OR l.model_code = $3)
		   GROUP BY l.seller_id)
		SELECT s.seller_id, s.n, s.models, COALESCE(g.grade, 2) AS grade, COALESCE(g.is_new, true), g.computed_at, g.metrics,
		       COALESCE(g.override_id IS NOT NULL, false) AS manual,
		       COALESCE(NULLIF(u.nickname, ''), ''), u.kyc_type, COALESCE(sp.is_self_operated, false)
		  FROM s JOIN users u ON u.id = s.seller_id
		  LEFT JOIN seller_profiles sp ON sp.user_id = s.seller_id
		  LEFT JOIN seller_grades g ON g.seller_id = s.seller_id`
	// 各等级计数
	rows, err := q.Query(ctx, `SELECT grade, count(*) FROM (`+base+`) x GROUP BY grade`, enum.ListingListed, enum.CatalogEnabled, model)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var g int16
		var n int64
		if err := rows.Scan(&g, &n); err != nil {
			rows.Close()
			return nil, err
		}
		out.Counts[gradeBySmall[g]] = n
		if len(grades) == 0 || containsI16(grades, g) {
			out.Total += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT * FROM (`+base+`) x WHERE (COALESCE(cardinality($4::smallint[]), 0) = 0 OR x.grade = ANY($4))
		ORDER BY x.grade, x.n DESC, x.seller_id LIMIT $5 OFFSET $6`, enum.ListingListed, enum.CatalogEnabled, model, grades, size, (page-1)*size)
	if err != nil {
		return nil, err
	}
	var idsList []int64
	for rows.Next() {
		var id int64
		var p PublicSeller
		var g int16
		var isNew bool
		var at *time.Time
		var raw []byte
		var kyc int16
		var manual bool
		if err := rows.Scan(&id, &p.ListingCount, &p.Models, &g, &isNew, &at, &raw, &manual, &p.DisplayName, &kyc, &p.SelfOperated); err != nil {
			rows.Close()
			return nil, err
		}
		gg := g
		p.Grade = gradeBadge(&gg, &isNew, at, manual)
		if at == nil {
			p.Grade.IsNew = true
		}
		p.SellerRef, p.KYCType = SellerRef(id), enum.KYCType(kyc)
		if len(raw) > 0 {
			var sg SellerGrade
			if json.Unmarshal(raw, &sg) == nil {
				for _, c := range sg.Criteria {
					if c.Key == CritSuccess {
						p.SampleN30d = c.SampleN
						if c.SampleN >= minSamples {
							p.SuccessRate30 = c.Value
						}
					}
				}
			}
		}
		p.Listings = []PublicListing{}
		out.Items = append(out.Items, p)
		idsList = append(idsList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(idsList) == 0 {
		return out, nil
	}
	ps, err := loadProbeWindows(ctx, q, time.Now(), probeBySeller, nil)
	if err != nil {
		return nil, err
	}
	for i, id := range idsList {
		w := ps[strconv.FormatInt(id, 10)]
		out.Items[i].ProbeN7d = w.d7.n
		out.Items[i].ProbeSuccessRate7d, _ = w.d7.gated(minSamples)
	}
	// 每个卖家最多 20 个在售挂牌；没有昵称的卖家用第一个挂牌的资产名（平台采购挂牌用平台展示名）
	rows, err = q.Query(ctx, `SELECT seller_id, short_code, model_code, name FROM (
		  SELECT l.seller_id, l.short_code, l.model_code, `+poAssetName+` AS name,
		         row_number() OVER (PARTITION BY l.seller_id ORDER BY l.model_code, l.id) AS rn
		    FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id
		    JOIN models_catalog mc ON mc.model_code = l.model_code
		   WHERE l.status = $1 AND mc.status = $2 AND l.seller_id = ANY($3) AND ($4::text = '' OR l.model_code = $4)) x
		 WHERE rn <= 20 ORDER BY seller_id, rn`, enum.ListingListed, enum.CatalogEnabled, idsList, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pos := map[int64]int{}
	for i, id := range idsList {
		pos[id] = i
	}
	for rows.Next() {
		var sid int64
		var pl PublicListing
		var name string
		if err := rows.Scan(&sid, &pl.ShortCode, &pl.ModelCode, &name); err != nil {
			return nil, err
		}
		i := pos[sid]
		out.Items[i].Listings = append(out.Items[i].Listings, pl)
		if out.Items[i].DisplayName == "" {
			out.Items[i].DisplayName = name
		}
	}
	return out, rows.Err()
}

func containsI16(v []int16, x int16) bool {
	for _, y := range v {
		if y == x {
			return true
		}
	}
	return false
}
