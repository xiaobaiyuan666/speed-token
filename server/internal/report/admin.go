package report

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk"
	"speedtoken/server/internal/risk/riskcore"
)

// 运营总览的角色过滤：金额类（成交额、服务费、充值额、交易趋势的金额维度、模型成交 TOP 5、卖方成交排行）只给财务、超管；
// 挂牌健康度、验真与抽检只给运营、超管；待办按角色分：审核类给运营、财务类给财务，超管全看。

type roleView struct{ money, ops, super bool }

func viewOf(role int16) roleView {
	switch role {
	case enum.RoleSuper:
		return roleView{money: true, ops: true, super: true}
	case enum.RoleFinance:
		return roleView{money: true}
	default:
		return roleView{ops: true}
	}
}

func parseAdminSpan(r *http.Request, now time.Time) (span, string, error) {
	q := r.URL.Query()
	today := bjDay(now)
	rng := q.Get("range")
	switch rng {
	case "", "today":
		return span{From: today, To: today}, "today", nil
	case "yesterday":
		y := today.AddDate(0, 0, -1)
		return span{From: y, To: y}, rng, nil
	case "7d":
		return span{From: today.AddDate(0, 0, -6), To: today}, rng, nil
	case "30d":
		return span{From: today.AddDate(0, 0, -29), To: today}, rng, nil
	case "custom":
		s, err := parseSpan(q.Get("from"), q.Get("to"), now, 7, 92)
		if err != nil {
			return s, rng, httpx.BadRequest(err.Error())
		}
		return s, rng, nil
	}
	return span{}, rng, httpx.BadRequest("range 取 today、yesterday、7d、30d 或 custom（带 from、to）")
}

// thirdPartyCond：自营卖家（seller_profiles.is_self_operated，判断统一在 sellerpolicy）的成交不算第三方。
var thirdPartyCond = `NOT ` + sellerpolicy.SelfOperatedSQL("u.seller_id")

func (h *handlers) adminOverview(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	view := viewOf(ss.Role)
	ctx := r.Context()
	now := h.now()
	s, rng, err := parseAdminSpan(r, now)
	if err != nil {
		return err
	}
	cards, all, err := h.overviewCards(ctx, s, now, view)
	if err != nil {
		return err
	}
	out := map[string]any{"range": rng, "from": s.From.Format(time.DateOnly), "to": s.To.Format(time.DateOnly), "role": enum.StaffRole(ss.Role),
		"cards": cards, "buyer_concentration_max_ppm": h.concentrationMaxPPM(ctx), "trial_credit": nil, "trend": nil, "top_models": nil, "top_sellers": nil, "health": nil, "verification": nil}
	// 工作台只取一次近 7 天数据，带 ?with_today=1 时附带「今天」的卡片（today_cards），「今天」不再另发一次总览请求
	if r.URL.Query().Get("with_today") == "1" {
		if rng == "today" {
			out["today_cards"] = cards
		} else {
			today := bjDay(now)
			tc, _, err := h.overviewCards(ctx, span{From: today, To: today}, now, view)
			if err != nil {
				return err
			}
			out["today_cards"] = tc
		}
	}

	// 交易趋势：按日；金额维度只给财务、超管
	trend, err := h.adminTrend(ctx, s, now, view)
	if err != nil {
		return err
	}
	out["trend"] = trend
	if view.money {
		if out["trial_credit"], err = h.trialCreditStats(ctx, now); err != nil {
			return err
		}
		if out["top_models"], err = h.topModels(ctx, s, now, all.BuyerCost); err != nil {
			return err
		}
		if out["top_sellers"], err = h.topSellers(ctx, s, now); err != nil {
			return err
		}
	}
	if view.ops {
		minS := market.MinSamples(ctx, h.d.Settings)
		health, err := market.HealthSummary(ctx, h.d.DB, minS, 20)
		if err != nil {
			return err
		}
		out["health"] = health
		if out["verification"], err = h.verificationStats(ctx, now); err != nil {
			return err
		}
	}
	// 工作台另有 /api/admin/todos，带 ?todos=0 时不再附带待办（省一遍约 30 条统计 SQL）；默认照旧附带
	if r.URL.Query().Get("todos") == "0" {
		out["todos"] = []AdminTodo{}
	} else {
		todos, err := h.cachedAdminTodos(ctx, now, view, ss.SubjectID, r.URL.Query().Get("fresh") == "1")
		if err != nil {
			return err
		}
		out["todos"] = todos
	}
	httpx.OK(w, out)
	return nil
}

// overviewCards 计算运营总览的卡片（统计区间 s；金额类只给财务、超管，运营为 nil）。
// 返回的 metrics 是区间内用量合计（模型成交 TOP 5 算占比要用成交额）。
func (h *handlers) overviewCards(ctx context.Context, s span, now time.Time, view roleView) (map[string]any, metrics, error) {
	args := s.args(now)
	src := s.source("")
	var all metrics
	var thirdGross, thirdFee int64
	var activeBuyers, activeSellers, both int64
	if err := h.d.DB.QueryRow(ctx, `SELECT `+sumCols+`,
			COALESCE(sum(u.buyer_cost) FILTER (WHERE u.seller_id <> 0 AND `+thirdPartyCond+`), 0)::bigint,
			COALESCE(sum(u.platform_fee) FILTER (WHERE u.seller_id <> 0 AND `+thirdPartyCond+`), 0)::bigint
		  FROM `+src, args...).Scan(append(all.dest(), &thirdGross, &thirdFee)...); err != nil {
		return nil, all, err
	}
	if err := h.d.DB.QueryRow(ctx, `
		WITH b AS (SELECT DISTINCT user_id FROM `+src+` WHERE u.req_n > 0),
		     s AS (SELECT DISTINCT seller_id FROM `+s.source("seller_id <> 0")+` WHERE u.platform_fee + u.seller_income > 0)
		SELECT (SELECT count(*) FROM b), (SELECT count(*) FROM s), (SELECT count(*) FROM b JOIN s ON s.seller_id = b.user_id)`, args...).
		Scan(&activeBuyers, &activeSellers, &both); err != nil {
		return nil, all, err
	}
	from, to := s.From.UTC(), s.To.AddDate(0, 0, 1).UTC()
	var newUsers int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM users WHERE created_at >= $1 AND created_at < $2`, from, to).Scan(&newUsers); err != nil {
		return nil, all, err
	}
	// 新增买方 = 统计区间内首次产生计费调用（buyer_cost > 0）的用户——区间内有计费用量，且区间开始之前
	// 日表、小时表都没有计费用量（小时表只覆盖最近两天，更早的看日表；两表重叠只影响 NOT EXISTS，不会重复计数）。
	// 「新增用户」是注册数，不等于新增买方，两个都给。
	var newBuyers int64
	if err := h.d.DB.QueryRow(ctx, `
		SELECT count(*) FROM (SELECT DISTINCT user_id FROM `+src+` WHERE u.buyer_cost > 0) b
		WHERE NOT EXISTS (SELECT 1 FROM usage_daily d WHERE d.user_id = b.user_id AND d.day < $1::date AND d.buyer_cost > 0)
		  AND NOT EXISTS (SELECT 1 FROM usage_hourly hh WHERE hh.user_id = b.user_id AND hh.bucket_start < $5 AND hh.buyer_cost > 0)`,
		append(args, from)...).Scan(&newBuyers); err != nil {
		return nil, all, err
	}
	cards := map[string]any{
		"active_buyers": activeBuyers, "new_users": newUsers, "new_buyers": newBuyers, "active_sellers": activeSellers, "buy_and_sell_users": both,
		"req_n": all.ReqN, "success_n": all.SuccessN, "error_rate_ppm": errRate(all),
		"gross_micros": nil, "third_party_gross_micros": nil, "platform_fee_micros": nil, "recharge_micros": nil, "recharge_count": nil,
		"self_gross_micros": nil, "self_costed_gross_micros": nil, "self_cost_micros": nil, "self_profit_micros": nil, "self_margin_ppm": nil,
		"self_cost_unknown_gross_micros": nil, "self_cost_unknown_by_reason": nil, "self_no_fee_rule": nil,
	}
	if !view.money {
		return cards, all, nil
	}
	var rech, rechN int64
	if err := h.d.DB.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint, count(*) FROM recharge_orders
		WHERE paid_at >= $1 AND paid_at < $2 AND status IN ($3, $4, $5, $6)`,
		from, to, enum.RechargePaid, enum.RechargeRefunding, enum.RechargePartRefunded, enum.RechargeRefunded).Scan(&rech, &rechN); err != nil {
		return nil, all, err
	}
	cards["gross_micros"], cards["third_party_gross_micros"], cards["platform_fee_micros"] = all.BuyerCost, thirdGross, thirdFee
	cards["recharge_micros"], cards["recharge_count"] = rech, rechN
	// 自营毛利（成交额 − 按挂牌成本算出的上游成本；成本未知的挂牌不计入，单列其成交额）
	sp, err := h.selfOpProfit(ctx, s, now)
	if err != nil {
		return nil, all, err
	}
	cards["self_gross_micros"], cards["self_costed_gross_micros"], cards["self_cost_micros"] = sp.Gross, sp.CostedGross, sp.Cost
	cards["self_profit_micros"], cards["self_margin_ppm"], cards["self_cost_unknown_gross_micros"] = sp.Profit, sp.MarginPPM, sp.CostUnknownGross
	cards["self_cost_unknown_by_reason"], cards["self_no_fee_rule"] = sp.UnknownByReason, sp.NoFeeRule
	return cards, all, nil
}

// concentrationMaxPPM 是「最大单一买方占比」标红阈值：与对账单锁定检查同一个配置 buyer_concentration_max_ppm，
// 读不到时按默认 50%（与 settlement.concentrationLimits 一致）。
func (h *handlers) concentrationMaxPPM(ctx context.Context) int64 {
	if h.d.Settings != nil {
		if v, err := h.d.Settings.Int64(ctx, settings.BuyerConcentrationMaxPPM); err == nil && v > 0 {
			return v
		}
	}
	return 500_000
}

func errRate(m metrics) *int64 {
	if m.ReqN <= 0 {
		return nil
	}
	v := (m.ReqN - m.SuccessN) * 1_000_000 / m.ReqN
	return &v
}

// TrendPoint 是交易趋势的一天。
type TrendPoint struct {
	Day                  string `json:"day"`
	ReqN                 int64  `json:"req_n"`
	SuccessN             int64  `json:"success_n"`
	GrossMicros          *int64 `json:"gross_micros"`
	PlatformFeeMicros    *int64 `json:"platform_fee_micros"`
	RechargeMicros       *int64 `json:"recharge_micros"`
	IncomeTransferMicros *int64 `json:"income_transfer_micros"`
}

func (h *handlers) adminTrend(ctx context.Context, s span, now time.Time, view roleView) ([]TrendPoint, error) {
	rows, err := groupRows(ctx, h.d.DB, s, now, "u.day", "")
	if err != nil {
		return nil, err
	}
	daily := func(sql string, args ...any) (map[string]int64, error) {
		out := map[string]int64{}
		rr, err := h.d.DB.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rr.Close()
		for rr.Next() {
			var d string
			var v int64
			if err := rr.Scan(&d, &v); err != nil {
				return nil, err
			}
			out[d] = v
		}
		return out, rr.Err()
	}
	var rech, transfer map[string]int64
	from, to := s.From.UTC(), s.To.AddDate(0, 0, 1).UTC()
	if view.money {
		if rech, err = daily(`SELECT ((paid_at AT TIME ZONE 'Asia/Shanghai')::date)::text, sum(amount)::bigint FROM recharge_orders
			WHERE paid_at >= $1 AND paid_at < $2 AND status IN ($3, $4, $5, $6) GROUP BY 1`,
			from, to, enum.RechargePaid, enum.RechargeRefunding, enum.RechargePartRefunded, enum.RechargeRefunded); err != nil {
			return nil, err
		}
		if transfer, err = daily(`SELECT ((completed_at AT TIME ZONE 'Asia/Shanghai')::date)::text, sum(amount)::bigint FROM income_transfers
			WHERE completed_at >= $1 AND completed_at < $2 AND status = $3 GROUP BY 1`, from, to, enum.TransferDone); err != nil {
			return nil, err
		}
	}
	out := []TrendPoint{}
	for _, d := range s.days() {
		m := rows[d]
		p := TrendPoint{Day: d, ReqN: m.ReqN, SuccessN: m.SuccessN}
		if view.money {
			g, f, rc, tr := m.BuyerCost, m.PlatformFee, rech[d], transfer[d]
			p.GrossMicros, p.PlatformFeeMicros, p.RechargeMicros, p.IncomeTransferMicros = &g, &f, &rc, &tr
		}
		out = append(out, p)
	}
	return out, nil
}

func (h *handlers) topModels(ctx context.Context, s span, now time.Time, total int64) ([]map[string]any, error) {
	rows, err := groupRows(ctx, h.d.DB, s, now, "u.model_code", "")
	if err != nil {
		return nil, err
	}
	type kv struct {
		k string
		m metrics
	}
	var list []kv
	for k, m := range rows {
		if m.BuyerCost > 0 {
			list = append(list, kv{k, m})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].m.BuyerCost > list[j].m.BuyerCost })
	out := []map[string]any{}
	for i, x := range list {
		if i >= 5 {
			break
		}
		out = append(out, map[string]any{"model_code": x.k, "gross_micros": x.m.BuyerCost, "req_n": x.m.ReqN, "share_ppm": ratioPPM(x.m.BuyerCost, total)})
	}
	return out, nil
}

// SellerRank 是卖方成交排行的一行。
type SellerRank struct {
	Rank              int          `json:"rank"`
	SellerID          string       `json:"seller_id"`
	SellerName        *string      `json:"seller_name"` // 企业名称 / 脱敏个人姓名 / 展示名（market.AdminSellerNameSQL）
	KYCType           enum.KYCType `json:"kyc_type"`
	SelfOperated      bool         `json:"self_operated"`
	GrossMicros       int64        `json:"gross_micros"` // 平台服务费 + 卖家应结
	PlatformFeeMicros int64        `json:"platform_fee_micros"`
	ReqN              int64        `json:"req_n"`
	SuccessRate7dPPM  *int64       `json:"success_rate_7d_ppm"`
	TopBuyerSharePPM  *int64       `json:"top_buyer_share_ppm"` // 最大单一买方占比
}

func (h *handlers) topSellers(ctx context.Context, s span, now time.Time) ([]SellerRank, error) {
	args := s.args(now)
	rows, err := h.d.DB.Query(ctx, `
		WITH pair AS (SELECT u.seller_id, u.user_id, sum(u.platform_fee + u.seller_income)::bigint g, sum(u.platform_fee)::bigint f, sum(u.req_n)::bigint n
		                FROM `+s.source("seller_id <> 0")+` GROUP BY 1, 2),
		     sel AS (SELECT seller_id, sum(g)::bigint g, sum(f)::bigint f, sum(n)::bigint n, max(g)::bigint top FROM pair GROUP BY 1)
		SELECT sel.seller_id, u.kyc_type, COALESCE(sp.is_self_operated, false), sel.g, sel.f, sel.n, sel.top, `+market.AdminSellerNameSQL("sel.seller_id")+`
		  FROM sel JOIN users u ON u.id = sel.seller_id LEFT JOIN seller_profiles sp ON sp.user_id = sel.seller_id
		 WHERE sel.g > 0 ORDER BY sel.g DESC, sel.seller_id LIMIT 10`, args...)
	if err != nil {
		return nil, err
	}
	var out []SellerRank
	var sellerIDs []int64
	for rows.Next() {
		var x SellerRank
		var id, top int64
		var kyc int16
		if err := rows.Scan(&id, &kyc, &x.SelfOperated, &x.GrossMicros, &x.PlatformFeeMicros, &x.ReqN, &top, &x.SellerName); err != nil {
			rows.Close()
			return nil, err
		}
		x.Rank, x.SellerID, x.KYCType = len(out)+1, ids.Format(ids.User, id), enum.KYCType(kyc)
		x.TopBuyerSharePPM = ratioPPM(top, x.GrossMicros)
		out = append(out, x)
		sellerIDs = append(sellerIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []SellerRank{}, nil
	}
	// 7 天成功率：近 7 天（含今天）该卖家全部请求
	s7 := span{From: bjDay(now).AddDate(0, 0, -6), To: bjDay(now)}
	sr, err := groupRows(ctx, h.d.DB, s7, now, "u.seller_id", "seller_id = ANY ($5)", sellerIDs)
	if err != nil {
		return nil, err
	}
	for i, id := range sellerIDs {
		m := sr[itoa(id)]
		out[i].SuccessRate7dPPM = ratioPPM(m.SuccessN, m.ReqN)
	}
	return out, nil
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// VerificationStats 是「验真与抽检」卡片（今日，北京时间）。
type VerificationStats struct {
	VerifyRuns      int64 `json:"verify_runs"`
	VerifyFailed    int64 `json:"verify_failed"`
	ListedListings  int64 `json:"listed_listings"`
	SampledListings int64 `json:"sampled_listings_24h"` // 近 24 小时有抽检报告的在售挂牌（覆盖率 = 它 ÷ listed_listings）
	FingerprintHits int64 `json:"fingerprint_hits"`     // 模型一致性命中（风控事件）
	MeterAlerts     int64 `json:"meter_alerts"`         // 计量偏差告警（风控事件）
	PlatformBilledN int64 `json:"platform_billed_n"`    // 按平台计数计费的请求数
	EstimatedN      int64 `json:"estimated_n"`
}

func (h *handlers) verificationStats(ctx context.Context, now time.Time) (*VerificationStats, error) {
	var v VerificationStats
	start := bjDay(now).UTC()
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE verdict = $2) FROM verification_reports WHERE started_at >= $1`,
		start, enum.VerdictFail).Scan(&v.VerifyRuns, &v.VerifyFailed); err != nil {
		return nil, err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS (SELECT 1 FROM verification_reports r
			WHERE r.listing_id = l.id AND r.trigger = $2 AND r.started_at >= $3)) FROM listings l WHERE l.status = $1`,
		enum.ListingListed, enum.TriggerSample, now.Add(-24*time.Hour)).Scan(&v.ListedListings, &v.SampledListings); err != nil {
		return nil, err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE rule_code IN ('fingerprint', 'model_consistency')),
			count(*) FILTER (WHERE rule_code = 'metering_mismatch') FROM risk_events WHERE created_at >= $1`, start).
		Scan(&v.FingerprintHits, &v.MeterAlerts); err != nil {
		return nil, err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT COALESCE(sum(platform_billed_n), 0)::bigint, COALESCE(sum(estimated_n), 0)::bigint
		FROM usage_hourly WHERE bucket_start >= $1`, start).Scan(&v.PlatformBilledN, &v.EstimatedN); err != nil {
		return nil, err
	}
	return &v, nil
}

// AdminTodo 是运营总览的待办事项。
type AdminTodo struct {
	Type         string           `json:"type"`
	Count        int64            `json:"count"`
	AmountMicros *int64           `json:"amount_micros,omitempty"`
	OldestAt     *time.Time       `json:"oldest_at,omitempty"` // 最长等待的起点
	Breakdown    map[string]int64 `json:"breakdown,omitempty"`
	Target       string           `json:"target"`
	// 有处理时限的类型按最长等待算到期时间；已超期 overdue，剩余不到四分之一 due_soon（顶栏分组）
	DueAt   *time.Time `json:"due_at,omitempty"`
	Overdue bool       `json:"overdue"`
	DueSoon bool       `json:"due_soon"`
	// dueFrom 是事先算好 DueAt 时那一单的起点（同一类里不同状态时限不同，如争议），markDue 用它算「快到期」
	dueFrom *time.Time
}

// adminTodos 是员工的全部待办。me 是当前员工：需要第二人处理的单子排除他自己发起 / 经办的（见 workbench.go approvalDefs）。
func (h *handlers) adminTodos(ctx context.Context, now time.Time, view roleView, me int64) ([]AdminTodo, error) {
	me = h.fourEyesMe(ctx, me)
	out := []AdminTodo{}
	q := h.d.DB
	add := func(t AdminTodo) {
		if t.Count > 0 {
			out = append(out, t)
		}
	}
	countAmt := func(sql string, args ...any) (int64, int64, *time.Time, error) {
		var n, amt int64
		var oldest *time.Time
		err := q.QueryRow(ctx, sql, args...).Scan(&n, &amt, &oldest)
		return n, amt, oldest, err
	}
	if view.ops {
		// 上架审核只剩系统判定的例外，按转人工原因分项（auto_route.reasons，原因码见 review/auto_approve.go Route*）；
		// 首个上架采集基线还在拟合的（first_listing_fit_pending）由系统稍后再判，不算待办
		var n int64
		var oldest *time.Time
		var err error
		if err := q.QueryRow(ctx, `SELECT count(*), min(submitted_at) FROM listing_reviews WHERE status = $1
			AND NOT COALESCE(auto_route->'reasons' = '["first_listing_fit_pending"]'::jsonb, false)`, enum.ReviewPending).Scan(&n, &oldest); err != nil {
			return nil, err
		}
		lr := AdminTodo{Type: "listing_reviews", Count: n, OldestAt: oldest, Target: "/admin/reviews?tab=pending"}
		if n > 0 {
			rr, err := q.Query(ctx, `SELECT x.reason, count(*) FROM listing_reviews rv, jsonb_array_elements_text(COALESCE(rv.auto_route->'reasons', '[]'::jsonb)) AS x(reason)
				WHERE rv.status = $1 AND x.reason <> 'first_listing_fit_pending' GROUP BY x.reason`, enum.ReviewPending)
			if err != nil {
				return nil, err
			}
			bd := map[string]int64{}
			for rr.Next() {
				var k string
				var c int64
				if err := rr.Scan(&k, &c); err != nil {
					rr.Close()
					return nil, err
				}
				bd[k] = c
			}
			rr.Close()
			if err := rr.Err(); err != nil {
				return nil, err
			}
			if len(bd) > 0 {
				lr.Breakdown = bd
			}
		}
		add(lr)
		var ind, ent int64
		var oldestK *time.Time
		if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE kind = $2), count(*) FILTER (WHERE kind = $3), min(submitted_at)
			FROM identity_verifications WHERE status = $1 AND face_state IS DISTINCT FROM 1`, enum.KYCPending, enum.IdentityIndividual, enum.IdentityEnterprise).Scan(&ind, &ent, &oldestK); err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "kyc_reviews", Count: ind + ent, OldestAt: oldestK, Breakdown: map[string]int64{"individual": ind, "enterprise": ent},
			Target: "/admin/kyc?tab=pending"})
		// 争议页的快捷页签是「待受理 open / 待裁决 arbitrating」，直达有单的那个（两个都有时先去待受理）
		var dOpen, dArb int64
		var openAt, arbAt *time.Time
		if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = $1), count(*) FILTER (WHERE status = $2), min(created_at),
			min(created_at) FILTER (WHERE status = $1), min(created_at) FILTER (WHERE status = $2)
			FROM disputes WHERE status IN ($1, $2) AND NOT (seller_offer IS NOT NULL AND seller_offer ? 'buyer_deadline' AND seller_offer->>'buyer_response' IS NULL)`,
			enum.DisputeOpen, enum.DisputeArbitrating).Scan(&dOpen, &dArb, &oldest, &openAt, &arbAt); err != nil {
			return nil, err
		}
		// 申请复核（买家 / 卖家申诉、超管每笔复核一次）也计进争议待办，单列 breakdown.appeal
		var dAppeal int64
		var appealAt *time.Time
		if err := q.QueryRow(ctx, `SELECT count(*), min(decided_at) FROM disputes
			WHERE (buyer_appeal IS NOT NULL OR seller_appeal IS NOT NULL) AND appeal_decided_at IS NULL`).Scan(&dAppeal, &appealAt); err != nil {
			return nil, err
		}
		if appealAt != nil && (oldest == nil || appealAt.Before(*oldest)) {
			oldest = appealAt
		}
		dt := AdminTodo{Type: "disputes", Count: dOpen + dArb + dAppeal, OldestAt: oldest, Target: "/admin/disputes?tab=open",
			Breakdown: map[string]int64{"open": dOpen, "arbitrating": dArb, "appeal": dAppeal}}
		// 审查修正：待受理按初筛 1 个工作日算；待裁决是等卖家回应后才转来的，按 dispute_decide_days 个工作日算（与升级超管同口径，从发起算），
		// 不再一律按初筛时限，免得一转过来就显示已超期。取两类里更早到期的那个。
		decide := 5
		if v, err := h.d.Settings.Int64(ctx, "dispute_decide_days"); err == nil && v > 0 {
			decide = int(v)
		}
		setDue := func(from *time.Time, days int) {
			if from == nil {
				return
			}
			due := market.AddWorkdays(*from, days)
			if dt.DueAt == nil || due.Before(*dt.DueAt) {
				dt.DueAt, dt.dueFrom = &due, from
			}
		}
		setDue(openAt, 1)
		setDue(arbAt, decide)
		if dOpen == 0 {
			dt.Target = "/admin/disputes?tab=arbitrating"
			if dArb == 0 && dAppeal > 0 {
				dt.Target = "/admin/disputes?tab=appeal"
			}
		}
		add(dt)
		if err := h.listingDisputeTodos(ctx, now, view, add); err != nil { // 免审抽查、需复核暂停、争议裁决超期
			return nil, err
		}
		if err := h.caseTodos(ctx, now, view, add); err != nil { // 认定程序待出结论
			return nil, err
		}
		if err := h.sellerB3AdminTodos(ctx, view, add); err != nil { // 目录缺口、用户留言
			return nil, err
		}
		// 内容安全：删除「命中待复核」（逐条贴标签不改变结果，处置由重复命中规则负责，命中记录只作为可查询的日志）
		// 与「正文查看待审批」（单管理员模式下填写理由即可查看）
		// 只统计需要人判断的（自动关闭是内置规则：仅记录类与五类只告警不算，已标「反复出现」的仍算）
		// L3（暂停结算、拦截 Key，02 第 12 节）4 小时内要有人工结论；其余风控事件没有时限
		// 暂停挂牌类不再单独计 4 小时（暂停一直有效，挂牌恢复或下架后系统关闭事件；冲正或认定走认定程序）；
		// 告警类只通知、关联交易与集中度在业务队列，都不在这里（riskcore.NeedsHumanSQL）
		var repeated, l3 int64
		var l3At *time.Time
		if err := q.QueryRow(ctx, `SELECT count(*), min(created_at), count(*) FILTER (WHERE auto_repeat_at IS NOT NULL),
				count(*) FILTER (WHERE action >= 4), min(created_at) FILTER (WHERE action >= 4) FROM risk_events WHERE `+
			riskcore.OpsNeedsHumanSQL()).Scan(&n, &oldest, &repeated, &l3, &l3At); err != nil {
			return nil, err
		}
		t := AdminTodo{Type: "risk_events", Count: n, OldestAt: oldest, Target: "/admin/risk?tab=events&status=pending&human=true"}
		if repeated > 0 || l3 > 0 {
			t.Breakdown = map[string]int64{}
			if repeated > 0 {
				t.Breakdown["repeated"] = repeated
			}
			if l3 > 0 {
				t.Breakdown["l3"] = l3
			}
		}
		if l3At != nil {
			due := l3At.Add(riskL3Limit)
			t.DueAt, t.dueFrom = &due, l3At
		}
		add(t)
		// 卖家对可信报告与等级的申诉；提交即由系统受理，只剩「处理中」待运营出结论（一次生效）
		var repeatedAppeals int64
		if err := q.QueryRow(ctx, `SELECT count(*), min(created_at), count(*) FILTER (WHERE (system_draft->>'repeat')::boolean IS TRUE)
			FROM trust_appeals WHERE status = 5`).Scan(&n, &oldest, &repeatedAppeals); err != nil {
			return nil, err
		}
		ta := AdminTodo{Type: "trust_appeals", Count: n, OldestAt: oldest, Target: "/admin/seller-grades?tab=appeals&status=pending"}
		if repeatedAppeals > 0 {
			ta.Breakdown = map[string]int64{"repeated": repeatedAppeals}
		}
		add(ta)
		// 待运营初审的平台供应商申请
		n, _, oldest, err = countAmt(`SELECT count(*), 0::bigint, min(submitted_at) FROM supplier_applications WHERE status = 2`)
		if err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "supplier_apps_initial", Count: n, OldestAt: oldest, Target: "/admin/suppliers?tab=initial"})
		// 入驻通过、到期续采时系统起草的采购单草稿，待运营核对后提交（提交即发给供应商）
		n, _, oldest, err = countAmt(`SELECT count(*), 0::bigint, min(created_at) FROM purchase_orders WHERE status = $1 AND created_by IS NULL`, enum.PODraft)
		if err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "po_system_drafts", Count: n, OldestAt: oldest, Target: "/admin/procurement?tab=orders&status=draft"})
		// 平台采购的运营提醒（原只在采购页提示条里）：预付余额低、系统建议终止（「供应商观察待复核」已取消）
		for _, x := range []struct {
			typ, sql, target string
			args             []any
		}{
			{"po_low_balance", `SELECT count(*), 0::bigint, min(low_balance_alerted_at) FROM purchase_orders WHERE low_balance_alerted_at IS NOT NULL AND status IN ($1, $2)`,
				"/admin/procurement?tab=orders&status=active", []any{enum.POActive, enum.POExhausted}},
			{"po_terminate_suggested", `SELECT count(*), 0::bigint, min(terminate_suggested_at) FROM purchase_orders
				WHERE terminate_suggested_at IS NOT NULL AND status BETWEEN $1 AND $2`, "/admin/procurement?tab=orders", []any{enum.POPaying, enum.POExhausted}},
		} {
			n, _, oldest, err := countAmt(x.sql, x.args...)
			if err != nil {
				return nil, err
			}
			add(AdminTodo{Type: x.typ, Count: n, OldestAt: oldest, Target: x.target})
		}
	}
	if view.ops || view.money {
		// 疑似关联只统计有成交且成交合计达到门槛、需要人确认的（没有成交或金额太小的在「观察」列表，不进待办）
		n, _, oldest, err := countAmt(`SELECT count(*), 0::bigint, min(a.detected_at) FROM account_suspects a WHERE ` +
			risk.SuspectNeedsHumanSQL(risk.SuspectReviewMinAmount(ctx, h.d.Settings)))
		if err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "account_suspects", Count: n, OldestAt: oldest, Target: "/admin/account-links?tab=suspects&queue=confirm"})
		// 用户对系统自动结论的人工复核申请（删除每周抽查待办 auto_samples）
		n, _, oldest, err = countAmt(`SELECT count(*), 0::bigint, min(created_at) FROM auto_review_requests WHERE status = 1`)
		if err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "auto_reviews", Count: n, OldestAt: oldest, Target: "/admin/system-status?tab=reviews"})
	}
	if view.money {
		// 供应商上传待核对的采购发票（待财务复核的供应商申请是四眼待办，在 approvalTodos）
		var n, recheck, amt int64
		var oldest *time.Time
		if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(total), 0)::bigint, min(created_at), count(*) FILTER (WHERE recheck_requested_at IS NOT NULL)
			FROM po_supplier_invoices WHERE status = 1`).Scan(&n, &amt, &oldest, &recheck); err != nil {
			return nil, err
		}
		inv := AdminTodo{Type: "po_supplier_invoices", Count: n, AmountMicros: &amt, OldestAt: oldest, Target: "/admin/procurement?tab=statements&sub=invoices"}
		if recheck > 0 {
			inv.Breakdown = map[string]int64{"recheck": recheck} // 供应商对系统查验结论申请了人工查验
		}
		add(inv)
		if err := h.financeTodos(ctx, add); err != nil {
			return nil, err
		}
		if err := h.settlementReviewTodo(ctx, me, add); err != nil {
			return nil, err
		}
		for _, x := range []struct {
			typ, sql, target string
			args             []any
		}{
			{"offline_recharge_entry", `SELECT count(*), COALESCE(sum(amount), 0)::bigint, min(created_at) FROM recharge_orders
				WHERE channel = $1 AND status = $2 AND confirm_submitted_at IS NULL AND (voucher_key IS NOT NULL
				  OR EXISTS (SELECT 1 FROM audit_logs a WHERE a.object_type = 'recharge_order' AND a.object_id = recharge_orders.order_no AND a.action = '` + payment.ActionOfflineConfirmReset + `'))`,
				"/admin/recharge-orders?tab=offline&sub=offline_pending", []any{enum.ChannelOffline, enum.RechargePending}},
			// 只计系统判过、要人办的（系统还没判的、原路退回中或排着自动重试的不计；退回失败转人工的照计）
			{"recharge_abnormal", `SELECT count(*), COALESCE(sum(o.amount), 0)::bigint, min(o.created_at) FROM recharge_orders o WHERE o.status = $1
				AND (o.abnormal_auto_at IS NOT NULL OR o.created_at < now() - interval '1 hour') AND NOT EXISTS (SELECT 1 FROM recharge_returns r WHERE r.order_id = o.id AND r.kind = 1
				  AND (r.status = 2 OR (r.status = 4 AND r.next_retry_at IS NOT NULL)))`,
				"/admin/recharge-orders?tab=abnormal&sub=orders", []any{enum.RechargeAbnormal}},
			// 「退款需人工处理」：只计系统判过、要人办的（排着自动重试的、熔断转出等次日自动重判的不计）。
			// 系统判过 = 写了 manual_reason 或渠道失败；判了几次都出错（auto_checked_at 一直为空）超过 1 小时的也计进来——
			// 自动任务停摆时不能把待审核的退款单藏起来（同「充值异常待处理」的口径）。
			{"refund_reviews", `SELECT count(*), COALESCE(sum(requested_amount), 0)::bigint, min(created_at) FROM recharge_refunds WHERE status = $1
				AND (auto_checked_at IS NOT NULL OR channel_error IS NOT NULL OR created_at < now() - interval '1 hour')
				AND next_retry_at IS NULL AND manual_reason IS DISTINCT FROM $2`,
				"/admin/recharge-orders?tab=refunds&status=reviewing", []any{enum.RefundReviewing, payment.ManualBreakerRecheck}},
			// 充值单「转人工」未处理的（不改订单状态；金额按订单金额）。单管理员模式下没有「交给别人」，
			// 登记只作订单上的「跟进中」标记，不进待办
			{"recharge_handoffs", `SELECT count(*), COALESCE(sum(o.amount), 0)::bigint, min(h.created_at) FROM recharge_order_handoffs h
				JOIN recharge_orders o ON o.id = h.order_id WHERE h.closed_at IS NULL AND $1`, "/admin/recharge-orders?tab=all&handoff=open",
				[]any{!approval.SingleAdmin(ctx, q)}},
			// 起点是进入待付款的时间（审核通过或失败重试），不是卖家发起时间（审查修正）。待付款状态下只有改状态的更新，updated_at 即进入时间
			{"settlement_payouts", `SELECT count(*), COALESCE(sum(amount), 0)::bigint, min(updated_at) FROM settlement_requests WHERE status = $1`,
				"/admin/settlements?tab=requests&sub=approved", []any{enum.SettleApproved}},
			{"income_transfer_reviews", `SELECT count(*), COALESCE(sum(amount), 0)::bigint, min(created_at) FROM income_transfers WHERE status = $1`,
				"/admin/settlements?tab=requests&sub=transfer_review", []any{enum.TransferReview}},
			{"statements_disputed", `SELECT count(*), COALESCE(sum(payable_amount), 0)::bigint, min(created_at) FROM statements WHERE status = $1`,
				"/admin/settlements?tab=statements&status=disputed", []any{enum.StatementDisputed}},
			// 按未关闭的对账差异计（系统自动关闭判过、15 分钟后仍开着的才是要人看的），不按每轮对账的差异条数
			{"reconcile_mismatches", `SELECT count(*), 0::bigint, min(created_at) FROM reconcile_diffs WHERE status = 1 AND created_at < $1`,
				"/admin/system-status?tab=engine", []any{now.Add(-15 * time.Minute)}},
			// 付款失败的结算申请——只失败一次、卖家更正账户后系统自动重试；失败两次及以上或原因是账户冻结、销户等、
			// 或系统判定自动重试不了（户名变了，fail_reason 带「须人工处理」标记）的才进待办
			// （关键词与 settlement.failedRetryBlock / failManualMarker 同一组）
			{"settlement_failed", `SELECT count(*), COALESCE(sum(amount), 0)::bigint, min(COALESCE(failed_at, updated_at)) FROM settlement_requests sr
				WHERE status = $1 AND (fail_count >= 2 OR fail_reason ~ '冻结|销户|注销|止付|司法|查封|挂失' OR fail_reason LIKE '%须人工处理%')`,
				"/admin/settlements?tab=requests&sub=failed", []any{enum.SettleFailed}},
		} {
			n, amt, oldest, err := countAmt(x.sql, x.args...)
			if err != nil {
				return nil, err
			}
			a := amt
			add(AdminTodo{Type: x.typ, Count: n, AmountMicros: &a, OldestAt: oldest, Target: x.target})
		}
	}
	if view.money {
		// 关联交易线索待财务确认或排除（单管理员模式下发起即生效，不再有「关联交易复核」）
		n, _, oldest, err := countAmt(`SELECT count(*), 0::bigint, min(detected_at) FROM related_party_links WHERE status = 1 AND pending_action IS NULL`)
		if err != nil {
			return nil, err
		}
		add(AdminTodo{Type: "related_party_leads", Count: n, OldestAt: oldest, Target: "/admin/risk?tab=links&status=pending"})
	}
	if err := h.financeBatch3Todos(ctx, now, view, add); err != nil { // 视为确认后异议、银行文件配对、关单后到账、集中度自动放行月报
		return nil, err
	}
	if err := h.kycBillingTodos(ctx, now, view, add); err != nil { // 买家开票
		return nil, err
	}
	if err := h.approvalTodos(ctx, view, me, add); err != nil {
		return nil, err
	}
	if view.super {
		// 平台自己（自营、托管账号）货源的待确认事项——降幅异常待确认、系统没有代为改价的挂牌；落到管理端「上游平台」页。
		// 只给超管（成本、倍率、利润只给超管看）；处理仍在卖家中心（经托管账号进入）
		items, err := asset.LoadUpstreamPending(ctx, q, now)
		if err != nil {
			return nil, err
		}
		t := AdminTodo{Type: "upstream_pending", Count: int64(len(items)), Target: UpstreamNoteTarget + "?focus=pending"}
		if len(items) > 0 {
			bd := map[string]int64{}
			for _, it := range items {
				bd[it.Kind]++
			}
			at := items[0].At
			t.OldestAt, t.Breakdown = &at, bd
		}
		add(t)
		// 平台自有货源暂停满 2 小时的挂牌（卖家自己暂停的除外）；时限 24 小时（todoLimits），落到「上游平台」暂停区
		paused, err := asset.LoadSelfOpPaused(ctx, q)
		if err != nil {
			return nil, err
		}
		pt := AdminTodo{Type: "selfop_paused", Target: UpstreamNoteTarget + "?focus=paused"}
		bd := map[string]int64{}
		for _, it := range paused {
			if now.Sub(it.PausedAt) < asset.SelfOpPausedGrace {
				continue
			}
			pt.Count++
			bd[it.PauseReason]++
			if pt.OldestAt == nil {
				at := it.PausedAt
				pt.OldestAt = &at
			}
		}
		if pt.Count > 0 {
			pt.Breakdown = bd
		}
		add(pt)
	}
	markDue(out, now)
	return out, nil
}

// settlementReviewTodo 是「结算申请待审核」：待首审与待复核是两个子页签（sub=first / second），直达有单的那个。
// 待复核那一步排除我自己做的首审（复核人不能是首审人）。
func (h *handlers) settlementReviewTodo(ctx context.Context, me int64, add func(AdminTodo)) error {
	var n, first, amt, recheck int64
	var oldest *time.Time
	// 起点是进入当前这一步的时间（审查修正）：待首审从卖家上传发票算，待复核从首审通过算；不用发起申请的时间（卖家最多有 30 天开票期）
	// recheck = 卖家对系统自动退回的发票申请了人工查验
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE sr.reviewer_id IS NULL), COALESCE(sum(sr.amount), 0)::bigint,
		min(CASE WHEN sr.reviewer_id IS NULL THEN COALESCE(si.created_at, sr.updated_at) ELSE COALESCE(sr.reviewed_at, sr.updated_at) END),
		count(*) FILTER (WHERE si.recheck_requested_at IS NOT NULL AND sr.reviewer_id IS NULL)
		FROM settlement_requests sr LEFT JOIN seller_invoices si ON si.id = sr.invoice_id WHERE sr.status = $1 AND sr.reviewer_id IS DISTINCT FROM $2`,
		enum.SettleReviewing, me).Scan(&n, &first, &amt, &oldest, &recheck); err != nil {
		return err
	}
	t := AdminTodo{Type: "settlement_reviews", Count: n, AmountMicros: &amt, OldestAt: oldest, Target: "/admin/settlements?tab=requests&sub=first",
		Breakdown: map[string]int64{"first": first, "second": n - first}}
	if recheck > 0 {
		t.Breakdown["recheck"] = recheck
	}
	if first == 0 {
		t.Target = "/admin/settlements?tab=requests&sub=second"
	}
	add(t)
	return nil
}

// financeTodos 是加进财务待办的几类（资金类都带金额与最长等待）：平台采购的复核、付款登记与复核、扣款复核、待开票 / 待付款、逾期追偿；
// 对账单已确认待锁定（含系统检查被拦的）；收款账户待验证；重复支付待退回；每日核对不平（会计、采购不变式，原来只进运营的风控待办）。
func (h *handlers) financeTodos(ctx context.Context, add func(AdminTodo)) error {
	q := h.d.DB
	for _, x := range []struct {
		typ, sql, target string
		args             []any
	}{
		{"po_payments_due", `SELECT count(*), COALESCE(sum(amount), 0)::bigint, min(COALESCE(due_at, created_at)) FROM po_payments
			WHERE status = $1 AND (requested_by IS NULL OR approved_at IS NOT NULL)`, "/admin/procurement?tab=payments&status=due", []any{enum.POPayDue}},
		{"po_statements_disputed", `SELECT count(*), COALESCE(sum(net_payable), 0)::bigint, min(updated_at) FROM po_statements WHERE status = $1`,
			"/admin/procurement?tab=approvals&sub=stmt_disputed", []any{enum.POStmtDisputed}},
		// 等的是供应商开票（卖家待办 + 每 3 天站内信提醒），确认超过 30 天仍没开票的才回到员工待办
		{"po_statements_to_invoice", `SELECT count(*), COALESCE(sum(net_payable), 0)::bigint, min(COALESCE(confirmed_at, created_at)) FROM po_statements
			WHERE status = $1 AND net_payable > 0 AND COALESCE(confirmed_at, created_at) < now() - interval '30 days'`,
			"/admin/procurement?tab=approvals&sub=stmt_invoice", []any{enum.POStmtConfirmed}},
		// 登记发票时系统自动建付款批次，这里只剩没建成的（超应付余额、已有进行中的批次，原因见采购单时间线）
		{"po_statements_to_pay", `SELECT count(*), COALESCE(sum(net_payable), 0)::bigint, min(invoice_registered_at) FROM po_statements
			WHERE status = $1 AND payment_id IS NULL`, "/admin/procurement?tab=approvals&sub=stmt_pay", []any{enum.POStmtInvoiced}},
		// 逾期后系统先自动抵扣（暂挂收入、保证金），抵扣后仍有余额且逾期超过 7 天的才找人
		{"po_overdue_recovery", `SELECT count(*), COALESCE(sum(to_receivable - recovered), 0)::bigint, min(overdue_at) FROM po_deductions
			WHERE status = $1 AND recovered < to_receivable AND overdue_at IS NOT NULL AND overdue_at < now() - interval '7 days'`,
			"/admin/procurement?tab=deductions&sub=overdue", []any{enum.PODedEffective}},
		// 等待时长从最近一次保存（新增或改账户）算；核验渠道不一致、退票、不可用的都在这里等财务人工核验
		{"payout_accounts_pending", `SELECT count(*), 0::bigint, min(changed_at) FROM payout_accounts WHERE status = $1`,
			"/admin/settlements?tab=payouts&status=pending", []any{enum.PayoutPending}},
		// 待退回的由系统自动原路退回，排着自动重试的也不计；只计退回失败转人工的（不可重试或已重试 3 次）与防御拦下的
		{"recharge_duplicates", `SELECT count(*), COALESCE(sum(r.amount), 0)::bigint, min(r.created_at) FROM recharge_returns r WHERE r.kind = 2
			AND ((r.status = 4 AND r.next_retry_at IS NULL) OR (r.status = 1 AND r.created_at < now() - interval '10 minutes'))`,
			"/admin/recharge-orders?tab=abnormal&sub=duplicates", nil},
	} {
		var n, amt int64
		var oldest *time.Time
		if err := q.QueryRow(ctx, x.sql, x.args...).Scan(&n, &amt, &oldest); err != nil {
			return err
		}
		a := amt
		add(AdminTodo{Type: x.typ, Count: n, AmountMicros: &a, OldestAt: oldest, Target: x.target})
	}
	// 已确认待锁定的对账单。系统每分钟自动锁定、被拦的每小时重试，只计被硬原因拦下的（关联交易命中、暂挂明细、
	// 集中度未复核）；新卖家待抽查、旧的欠款 / 争议等软拦截由系统重试，不进待办
	var n, amt, blocked int64
	var oldest *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(payable_amount), 0)::bigint, min(COALESCE(confirmed_at, created_at)), count(*)
		FROM statements WHERE status = $1 AND (lock_check->>'blocked')::boolean IS TRUE
		  AND lock_check->'new_seller_audits' IS NULL AND (lock_check->>'auto_soft_block')::boolean IS NOT TRUE`, enum.StatementConfirmed).Scan(&n, &amt, &oldest, &blocked); err != nil {
		return err
	}
	t := AdminTodo{Type: "statements_to_lock", Count: n, AmountMicros: &amt, OldestAt: oldest, Target: "/admin/settlements?tab=statements&status=confirmed"}
	if blocked > 0 {
		t.Breakdown = map[string]int64{"blocked": blocked}
	}
	add(t)
	// 每日核对不平（会计凭证与台账 acct_invariant、采购单台账 po_invariant）：财务看核对明细。
	// 审查修正：两类分成两项、各有入口——会计去会计页「每日核对」，采购去风控页按 po_invariant 筛（human=false：「只看需人判断」不含它）。
	var acct, po int64
	var acctOldest, poOldest *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE rule_code = 'acct_invariant'), count(*) FILTER (WHERE rule_code = 'po_invariant'),
			min(created_at) FILTER (WHERE rule_code = 'acct_invariant'), min(created_at) FILTER (WHERE rule_code = 'po_invariant')
		FROM risk_events WHERE status = 1 AND rule_code = ANY($1)`, riskcore.FinanceInvariantRules).Scan(&acct, &po, &acctOldest, &poOldest); err != nil {
		return err
	}
	add(AdminTodo{Type: "invariant_mismatches", Count: acct, OldestAt: acctOldest, Target: "/admin/accounting?tab=days"})
	add(AdminTodo{Type: "po_invariant_mismatches", Count: po, OldestAt: poOldest, Target: "/admin/risk?tab=events&status=pending&rule_code=po_invariant&human=false"})
	// 疑似重复退回：已人工登记「已在商户后台退回」后渠道又报原路退款成功
	var dn, damt int64
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum((evidence->>'amount_micros')::bigint), 0)::bigint, min(created_at)
		FROM risk_events WHERE status = 1 AND rule_code = $1`, riskcore.RuleDoubleReturn).Scan(&dn, &damt, &oldest); err != nil {
		return err
	}
	add(AdminTodo{Type: "recharge_double_returns", Count: dn, AmountMicros: &damt, OldestAt: oldest,
		Target: "/admin/risk?tab=events&status=pending&rule_code=" + riskcore.RuleDoubleReturn + "&human=false"})
	// 上月凭证导出包备好、导出后有改动自动重备，只发员工通知一次（monthPackageNotes），不进待办
	// 扣款单申辩期满未申辩的由系统每分钟自动生效（内置规则，原「申辩期满待生效」待办删除）
	return nil
}

// TrialCreditStats 是运营总览「近 7 天体验额度」一行：固定看近 7 天，不跟随页面时间范围。
// Used 是赠送余额净消耗（消费减去不结算退回、争议退回，审查修正），按每人最多算到发放额（同一账号可能另有充值赠送）；Converted 是领了额度且之后有充值到账的人数；Skipped 是没发的次数（按原因）。
type TrialCreditStats struct {
	GrantedUsers  int64            `json:"granted_users"`
	GrantedMicros int64            `json:"granted_micros"`
	UsedMicros    int64            `json:"used_micros"`
	Converted     int64            `json:"converted_users"`
	Skipped       map[string]int64 `json:"skipped"`
}

func (h *handlers) trialCreditStats(ctx context.Context, now time.Time) (*TrialCreditStats, error) {
	since := now.Add(-7 * 24 * time.Hour)
	out := &TrialCreditStats{Skipped: map[string]int64{}}
	if err := h.d.DB.QueryRow(ctx, `
		WITH g AS (SELECT user_id, amount, created_at FROM trial_credit_grants WHERE created_at >= $1 AND amount > 0)
		SELECT count(*), COALESCE(sum(g.amount), 0)::bigint,
		       COALESCE(sum(LEAST(g.amount, GREATEST(0, COALESCE((SELECT -sum(t.amount) FROM wallet_transactions t
		                 WHERE t.user_id = g.user_id AND t.ledger = $2 AND t.type IN ($3, $4, $5)), 0)))), 0)::bigint,
		       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM recharge_orders o WHERE o.user_id = g.user_id AND o.paid_at IS NOT NULL AND o.paid_at >= g.created_at))
		  FROM g`, since, enum.LedgerGift, enum.WTxConsume, enum.WTxVoidReturn, enum.WTxDisputeReturn).Scan(&out.GrantedUsers, &out.GrantedMicros, &out.UsedMicros, &out.Converted); err != nil {
		return nil, err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT skip_reason, count(*) FROM trial_credit_grants
		WHERE created_at >= $1 AND amount = 0 GROUP BY skip_reason`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out.Skipped[k] = n
	}
	return out, rows.Err()
}
