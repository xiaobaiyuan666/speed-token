package procurement

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 可用性质量扣款自动起草。
//
// 每个考核期（北京自然月，按采购单上线验真时刻与关闭 / 终止时刻截断）结束 2 小时后（给迟到的用量记录入账留时间），
// 对每张已上线的采购单按平台数据算一次实测可用率（po_availability_checks 一单一期一行，不重复起草）：
//
//	观测对象：采购单各行的平台采购挂牌（platform_listing_id）。
//	按 5 分钟一格（与现有探活间隔相同）：一格里有探活（verification_probe_calls purpose = 3）或计入的真实请求就算「有观测」，
//	这一格的可用率 = 成功次数 ÷ 计入次数；整期可用率 = 各有观测格的可用率平均（按时间算，不让流量大的时段压过其余时段），
//	向上取整到 ppm（对供应商有利的方向）。
//	网关请求只把上游原因的失败算失败：billing_state = 2（失败）且状态码 ≥ 500、为空（超时 / 连不上）或为上游 401 / 402 / 429；
//	买家请求本身的 4xx（400、404、413、422…）不计入，平台拦截（billing_state = 3：余额不足、403、平台限流）本来就不进来，
//	买家中途断开的不计入。探活由 verification 只在卖家侧失败时记失败（平台侧通道问题不落库），直接计入。
//	剔除：平台自身故障时段（出站名单未同步拦截、引擎同步异常、探针预算停测、对账水位卡住，与申诉草案同一口径
//	market.PlatformFaults），覆盖到的格既不算分母也不算应有格数。
//	样本门槛：有观测的格不到「应有格数」（考核期格数 − 剔除格数）的 po_availability_min_sample_ppm（80%）不起草——
//	探活在近 5 分钟已有成功真实请求时会跳过，所以「有真实流量的格」也算一次观测（调整：原稿写「实际探活次数」）。
//	低于合同目标且样本够：按 quality_rules.availability 公式（与运营手工发起同一 calcDeduction）起草「待财务复核」扣款单，
//	created_by 为空（系统起草，auto = true），证据自动附计算明细。起草后直接通知供应商、进 7 天申辩期（申辩由财务裁定）；
//	金额超过 po_deduction_super_threshold，或同一采购单 30 天内系统起草的可用率扣款单已有 2 张（本张是第 3 张起，反复出现）的，
//	留「待财务复核」由人确认一次。规则内置、没有开关。
//	故障响应超时类仍由运营填。
var ruleAvailabilityDraft = automation.Define(automation.Rule{Name: "po_deduction.availability_draft", Version: 2, Desc: "每个考核期结束后，按平台连通性检查与网关成功率计算采购单可用率；低于合同目标且样本充足时，起草扣款单并直接通知供应商进入申辩期；金额超过扣款审批门槛或同一采购单 30 天内第 3 次起的，转财务确认。",
	Label: "考核期可用率不达标自动起草扣款单"})

// 可用率结果（po_availability_checks.outcome）。
const (
	availOK             int16 = 1 // 达标
	availDrafted        int16 = 2 // 已起草扣款单
	availFewSamples     int16 = 3 // 样本不足，不起草
	availNoListing      int16 = 4 // 没有平台采购挂牌
	availNoCost         int16 = 5 // 低于目标，但时段内没有采购成本（扣款为 0）
	availSwitchOff      int16 = 6 // 开关关着，只记结果（规则内置、不再产生，只留给旧记录显示）
	availCovered        int16 = 7 // 低于目标，但本单已有时段重叠的可用率扣款单（运营手工发起或之前起草的），不重复起草
	availSlot                 = 5 * time.Minute
	availSettleDelay          = 2 * time.Hour
	defaultMinSamplePPM       = 800_000
)

var availOutcomeCodes = map[int16]string{availOK: "ok", availDrafted: "drafted", availFewSamples: "few_samples", availNoListing: "no_listing",
	availNoCost: "no_cost", availSwitchOff: "switch_off", availCovered: "covered"}

// AvailabilityMeasure 是一次可用率计算（扣款单证据、预览接口、po_availability_checks.basis 同一结构）。
type AvailabilityMeasure struct {
	PeriodFrom     time.Time            `json:"period_from"`
	PeriodTo       time.Time            `json:"period_to"`
	Listings       []string             `json:"listings"`
	TargetPPM      int64                `json:"target_ppm"`
	SlotMinutes    int                  `json:"slot_minutes"`
	TotalSlots     int64                `json:"total_slots"`
	ExcludedSlots  int64                `json:"excluded_slots"`
	ExpectedSlots  int64                `json:"expected_slots"`
	ObservedSlots  int64                `json:"observed_slots"`
	MinSamplePPM   int64                `json:"min_sample_ppm"`
	SampleOK       bool                 `json:"sample_ok"`
	MeasuredPPM    *int64               `json:"measured_ppm"`
	ProbeCalls     int64                `json:"probe_calls"`
	ProbeSuccess   int64                `json:"probe_success"`
	GatewaySuccess int64                `json:"gateway_success"`
	GatewayFailed  int64                `json:"gateway_upstream_failed"` // 计入的上游原因失败
	BuyerSideSkip  int64                `json:"gateway_buyer_side_skipped"`
	DownSlots      int64                `json:"paused_down_slots"`   // 挂牌因上游原因被平台暂停、记作不可用的格
	DownWindows    []downWindow         `json:"paused_down_windows"` // 这些暂停时段
	Faults         []market.AppealFault `json:"platform_faults"`
	Explain        string               `json:"explain"`
}

type slotStat struct{ n, ok int64 }

// measureAvailability 按平台数据算采购单在 [from, to) 的实测可用率。
func measureAvailability(ctx context.Context, q db.Querier, p *PO, from, to time.Time, minSamplePPM int64) (*AvailabilityMeasure, error) {
	rs := rulesOf(p)
	m := &AvailabilityMeasure{PeriodFrom: from.UTC(), PeriodTo: to.UTC(), Listings: []string{}, TargetPPM: rs.Availability.TargetPPM,
		SlotMinutes: int(availSlot / time.Minute), MinSamplePPM: minSamplePPM, Faults: []market.AppealFault{}, DownWindows: []downWindow{}}
	if !to.After(from) {
		return m, httpx.BadRequest("认定时段 period_to 要晚于 period_from")
	}
	if to.Sub(from) > 92*24*time.Hour {
		return m, httpx.BadRequest("一次最多算 92 天")
	}
	rows, err := q.Query(ctx, `SELECT platform_listing_id FROM purchase_order_items WHERE po_id = $1 AND platform_listing_id IS NOT NULL ORDER BY 1`, p.ID)
	if err != nil {
		return m, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return m, err
	}
	for _, id := range list {
		m.Listings = append(m.Listings, ids.Format(ids.Listing, id))
	}
	origin := from.Truncate(availSlot)
	slotOf := func(t time.Time) int64 { return int64(t.Sub(origin) / availSlot) }
	last := slotOf(to.Add(-time.Nanosecond))
	m.TotalSlots = last - slotOf(from) + 1
	if len(list) == 0 {
		m.ExpectedSlots = m.TotalSlots
		m.Explain = "这张采购单还没有平台采购挂牌，没有可用的观测数据"
		return m, nil
	}
	faults, err := market.PlatformFaults(ctx, q, list, from, to)
	if err != nil {
		return m, err
	}
	excluded := map[int64]bool{}
	for _, f := range faults {
		if !f.To.After(from) || !f.From.Before(to) {
			continue
		}
		m.Faults = append(m.Faults, f)
		a, b := slotOf(maxTime(f.From, from)), slotOf(minTime(f.To, to).Add(-time.Nanosecond))
		for i := a; i <= b; i++ {
			excluded[i] = true
		}
	}
	m.ExcludedSlots = int64(len(excluded))
	m.ExpectedSlots = m.TotalSlots - m.ExcludedSlots
	stats := map[int64]*slotStat{}
	add := func(slot, n, ok int64) {
		if excluded[slot] || n <= 0 {
			return
		}
		x := stats[slot]
		if x == nil {
			x = &slotStat{}
			stats[slot] = x
		}
		x.n += n
		x.ok += ok
	}
	type agg struct {
		at        time.Time
		n, ok, bs int64
	}
	scan := func(sql string, args ...any) ([]agg, error) {
		rows, err := q.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (agg, error) {
			var x agg
			return x, r.Scan(&x.at, &x.n, &x.ok, &x.bs)
		})
	}
	probes, err := scan(`SELECT date_bin('5 minutes', created_at, $4), count(*), count(*) FILTER (WHERE success), 0::bigint
		FROM verification_probe_calls WHERE listing_id = ANY($1) AND purpose = 3 AND created_at >= $2 AND created_at < $3 GROUP BY 1`, list, from, to, origin)
	if err != nil {
		return m, err
	}
	for _, x := range probes {
		s := slotOf(x.at)
		if !excluded[s] {
			m.ProbeCalls += x.n
			m.ProbeSuccess += x.ok
		}
		add(s, x.n, x.ok)
	}
	gw, err := scan(`SELECT date_bin('5 minutes', request_time, $4),
			count(*) FILTER (WHERE billing_state = 1 OR (billing_state = 2 AND NOT client_disconnected
				AND (status_code IS NULL OR status_code >= 500 OR status_code IN (401, 402, 429)))),
			count(*) FILTER (WHERE billing_state = 1),
			count(*) FILTER (WHERE billing_state = 2 AND (client_disconnected OR (status_code BETWEEN 400 AND 499 AND status_code NOT IN (401, 402, 429))))
		FROM usage_records WHERE request_time >= $2 AND request_time < $3 AND billing_state IN (1, 2)
			AND (listing_id = ANY($1) OR (listing_attribution IS NOT NULL AND attributed_listing_ids && $1)) GROUP BY 1`, list, from, to, origin)
	if err != nil {
		return m, err
	}
	for _, x := range gw {
		s := slotOf(x.at)
		if !excluded[s] {
			m.GatewaySuccess += x.ok
			m.GatewayFailed += x.n - x.ok
			m.BuyerSideSkip += x.bs
		}
		add(s, x.n, x.ok)
	}
	// 挂牌因上游原因被平台暂停（探活连续失败 unavailable、上游鉴权失败 upstream_auth）期间不再探活、也没有路由流量，
	// 这些格记作「观测到不可用」（每个暂停的挂牌每格记一次失败），否则断供越久越像「样本不足」、断得短又被平均掉。
	// 平台自身故障覆盖的格照旧剔除（add 里跳过）。
	down, err := upstreamDownWindows(ctx, q, list, from, to)
	if err != nil {
		return m, err
	}
	downSlots := map[int64]bool{}
	for _, w := range down {
		m.DownWindows = append(m.DownWindows, w)
		for i := slotOf(w.From); i <= slotOf(w.To.Add(-time.Nanosecond)); i++ {
			if excluded[i] {
				continue
			}
			downSlots[i] = true
			add(i, 1, 0)
		}
	}
	m.DownSlots = int64(len(downSlots))
	m.ObservedSlots = int64(len(stats))
	m.SampleOK = m.ExpectedSlots > 0 && m.ObservedSlots*1_000_000 >= m.ExpectedSlots*minSamplePPM
	if m.ObservedSlots > 0 {
		keys := make([]int64, 0, len(stats))
		for k := range stats {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		var sum int64 // 各格可用率（ppm，向上取整）之和
		for _, k := range keys {
			x := stats[k]
			sum += (x.ok*1_000_000 + x.n - 1) / x.n
		}
		v := (sum + m.ObservedSlots - 1) / m.ObservedSlots
		m.MeasuredPPM = &v
	}
	pct := func(v int64) string { return fmt.Sprintf("%.4f%%", float64(v)/1e4) }
	measured := "无观测"
	if m.MeasuredPPM != nil {
		measured = pct(*m.MeasuredPPM)
	}
	m.Explain = fmt.Sprintf("平台实测可用率 %s（合同目标 %s）：%d 个 5 分钟格里有观测 %d 格（应有 %d 格，平台自身故障剔除 %d 格，样本门槛 %s）；连通性检查 %d 次、成功 %d 次，网关请求成功 %d 次、上游原因失败 %d 次（买家侧错误 %d 次不计入）",
		measured, pct(m.TargetPPM), m.TotalSlots, m.ObservedSlots, m.ExpectedSlots, m.ExcludedSlots, pct(minSamplePPM),
		m.ProbeCalls, m.ProbeSuccess, m.GatewaySuccess, m.GatewayFailed, m.BuyerSideSkip)
	if m.DownSlots > 0 {
		m.Explain += fmt.Sprintf("；挂牌因上游不可用被平台暂停 %d 段、共 %d 格，按不可用计", len(m.DownWindows), m.DownSlots)
	}
	if !m.SampleOK {
		m.Explain += "；样本不足，不能据此扣款"
	}
	return m, nil
}

// downWindow 是挂牌因上游原因被平台暂停的一段时间（已截到考核期内）。
type downWindow struct {
	Listing string    `json:"listing_id"`
	Reason  string    `json:"pause_reason"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
}

// upstreamDownWindows 按 audit_logs 里挂牌的状态变更（asset 状态机与 verification 默认暂停都会记 after.status / after.pause_reason）
// 重建 [from, to) 内挂牌处于「因上游原因被平台暂停」的时段。卖家自己暂停、运营暂停、预付用完等不算（不是上游断供的证据）。
func upstreamDownWindows(ctx context.Context, q db.Querier, list []int64, from, to time.Time) ([]downWindow, error) {
	if len(list) == 0 {
		return nil, nil
	}
	strIDs := make([]string, len(list))
	for i, id := range list {
		strIDs[i] = ids.Format(ids.Listing, id)
	}
	rows, err := q.Query(ctx, `SELECT object_id, created_at, after->>'status', COALESCE(after->>'pause_reason', '') FROM audit_logs
		WHERE object_type = 'listing' AND object_id = ANY($1) AND created_at < $2 AND after ? 'status' ORDER BY object_id, created_at, id`, strIDs, to)
	if err != nil {
		return nil, err
	}
	type ev struct {
		obj, status, reason string
		at                  time.Time
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ev, error) {
		var x ev
		return x, r.Scan(&x.obj, &x.at, &x.status, &x.reason)
	})
	if err != nil {
		return nil, err
	}
	var out []downWindow
	emit := func(obj, reason string, a, b time.Time) {
		a, b = maxTime(a, from), minTime(b, to)
		if b.After(a) {
			out = append(out, downWindow{Listing: obj, Reason: reason, From: a.UTC(), To: b.UTC()})
		}
	}
	var cur string
	var downSince *time.Time
	var downReason string
	for i, e := range evs {
		if i == 0 || e.obj != cur {
			if downSince != nil {
				emit(cur, downReason, *downSince, to)
			}
			cur, downSince = e.obj, nil
		}
		isDown := e.status == "paused" && (e.reason == enum.PauseUnavailable || e.reason == enum.PauseUpstreamAuth)
		switch {
		case isDown && downSince == nil:
			t := e.at
			downSince, downReason = &t, e.reason
		case !isDown && downSince != nil:
			emit(cur, downReason, *downSince, e.at)
			downSince = nil
		}
	}
	if downSince != nil {
		emit(cur, downReason, *downSince, to)
	}
	return out, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *Service) minSamplePPM(ctx context.Context) int64 {
	v := settingInt(ctx, s.settings(), "po_availability_min_sample_ppm", defaultMinSamplePPM)
	if v <= 0 || v > 1_000_000 {
		return defaultMinSamplePPM
	}
	return v
}

// AvailabilityPreview 是弹窗「按平台数据计算」的返回：实测明细 + 可用时按合同公式试算的扣款。
type AvailabilityPreview struct {
	Measure *AvailabilityMeasure `json:"measure"`
	Calc    *Calc                `json:"calc"`          // 低于目标且样本够时的试算（金额按公式）
	Note    string               `json:"note"`          // 不能试算时的原因
	Text    string               `json:"evidence_text"` // 预填进证据说明
}

// GET /api/admin/purchase-orders/{id}/availability?period_from=&period_to=（运营：按平台数据算可用率，不落库）
func (s *Service) handleAvailabilityPreview(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	parse := func(k string) (time.Time, error) {
		t, err := time.Parse(time.RFC3339, r.URL.Query().Get(k))
		if err != nil {
			return t, httpx.BadRequest(k + " 要用 RFC3339 时间")
		}
		return t, nil
	}
	from, err := parse("period_from")
	if err != nil {
		return err
	}
	to, err := parse("period_to")
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := s.now()
	if to.After(now) {
		to = now
	}
	p, err := GetPO(ctx, s.d.DB, id, false)
	if err != nil {
		return mapErr(err)
	}
	m, err := measureAvailability(ctx, s.d.DB, p, from, to, s.minSamplePPM(ctx))
	if err != nil {
		return err
	}
	out := AvailabilityPreview{Measure: m, Text: m.Explain}
	switch {
	case m.MeasuredPPM == nil:
		out.Note = "认定时段内没有观测数据"
	case !m.SampleOK:
		out.Note = "样本不足，不建议据此扣款；如有其他证据请另行填写"
	case *m.MeasuredPPM >= m.TargetPPM:
		out.Note = "实测可用率不低于合同目标，不扣款"
	default:
		c, err := calcDeduction(ctx, s.d.DB, p, enum.PODedAvailability, from, to, DeductionInputs{MeasuredPPM: m.MeasuredPPM}, now)
		if err != nil {
			return err
		}
		out.Calc = &c
	}
	httpx.OK(w, out)
	return nil
}

// AvailabilityCheckDTO 是 po_availability_checks 的一行（采购单详情「可用率考核」）。
type AvailabilityCheckDTO struct {
	PeriodFrom    time.Time `json:"period_from"`
	PeriodTo      time.Time `json:"period_to"`
	Outcome       string    `json:"outcome"`
	MeasuredPPM   *int64    `json:"measured_ppm"`
	TargetPPM     int64     `json:"target_ppm"`
	ObservedSlots int64     `json:"observed_slots"`
	ExpectedSlots int64     `json:"expected_slots"`
	ExcludedSlots int64     `json:"excluded_slots"`
	DeductionID   *string   `json:"deduction_id"`
	CreatedAt     time.Time `json:"created_at"`
}

// GET /api/admin/purchase-orders/{id}/availability-checks：各考核期的系统核算结果（新的在前，最多 24 期）
func (s *Service) handleAvailabilityChecks(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	rows, err := s.d.DB.Query(r.Context(), `SELECT period_from, period_to, outcome, measured_ppm, target_ppm, observed_slots, expected_slots, excluded_slots,
		deduction_id, created_at FROM po_availability_checks WHERE po_id = $1 ORDER BY period_from DESC LIMIT 24`, id)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AvailabilityCheckDTO, error) {
		var x AvailabilityCheckDTO
		var oc int16
		var did *int64
		var mp *int32
		var tp int32
		if err := row.Scan(&x.PeriodFrom, &x.PeriodTo, &oc, &mp, &tp, &x.ObservedSlots, &x.ExpectedSlots, &x.ExcludedSlots, &did, &x.CreatedAt); err != nil {
			return x, err
		}
		x.Outcome, x.TargetPPM = availOutcomeCodes[oc], int64(tp)
		if mp != nil {
			v := int64(*mp)
			x.MeasuredPPM = &v
		}
		if did != nil {
			v := ids.Format(ids.PODeduction, *did)
			x.DeductionID = &v
		}
		return x, nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": list})
	return nil
}

// assessPeriod 返回 now 时可以核算的考核期：上一个北京自然月（月末后 2 小时起）。
func assessPeriod(now time.Time) (time.Time, time.Time, bool) {
	b := now.In(clock.Shanghai)
	end := time.Date(b.Year(), b.Month(), 1, 0, 0, 0, 0, clock.Shanghai)
	start := end.AddDate(0, -1, 0)
	return start.UTC(), end.UTC(), !now.Before(end.Add(availSettleDelay))
}

// RunAvailability 是 procurement.availability 的一轮：对上一个考核期还没核算的已上线采购单各算一次。返回起草的扣款单数。
func (s *Service) RunAvailability(ctx context.Context) (int, error) {
	now := s.now()
	mStart, mEnd, ready := assessPeriod(now)
	if !ready {
		return 0, nil
	}
	rows, err := s.d.DB.Query(ctx, `SELECT p.id FROM purchase_orders p WHERE p.status IN ($1, $2, $3, $4, $5, $6)
		AND p.going_live_at IS NOT NULL AND p.going_live_at < $8
		AND COALESCE(LEAST(p.terminated_at, p.closed_at), 'infinity') > $7
		AND NOT EXISTS (SELECT 1 FROM po_availability_checks c WHERE c.po_id = p.id AND c.period_to > $7 AND c.period_from < $8)
		ORDER BY p.id LIMIT 200`, enum.POGoingLive, enum.POActive, enum.POExhausted, enum.POSettling, enum.POTerminated, enum.POClosed, mStart, mEnd)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, id := range list {
		drafted, err := s.assessOne(ctx, id, mStart, mEnd, now)
		if err != nil {
			s.log().Error("procurement.availability", "po", id, "err", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if drafted {
			n++
		}
	}
	return n, firstErr
}

// assessOne 在一个事务里核算一张采购单的一期：写 po_availability_checks；该起草就起草扣款单。
func (s *Service) assessOne(ctx context.Context, poID int64, mStart, mEnd, now time.Time) (bool, error) {
	drafted := false
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, poID, true)
		if err != nil {
			return err
		}
		from, to := mStart, mEnd
		if p.GoingLiveAt != nil && p.GoingLiveAt.After(from) {
			from = *p.GoingLiveAt
		}
		for _, t := range []*time.Time{p.TerminatedAt, p.ClosedAt} {
			if t != nil && t.Before(to) {
				to = *t
			}
		}
		if !to.After(from) {
			return nil
		}
		m, err := measureAvailability(ctx, tx, p, from, to, s.minSamplePPM(ctx))
		if err != nil {
			return err
		}
		outcome := availOK
		switch {
		case len(m.Listings) == 0:
			outcome = availNoListing
		case !m.SampleOK:
			outcome = availFewSamples
		case m.MeasuredPPM != nil && *m.MeasuredPPM < m.TargetPPM:
			outcome = availDrafted
		}
		var calc Calc
		if outcome == availDrafted {
			calc, err = calcDeduction(ctx, tx, p, enum.PODedAvailability, from, to, DeductionInputs{MeasuredPPM: m.MeasuredPPM}, now)
			if err != nil {
				return err
			}
			// 同一段成本不扣两次：本单已有时段重叠的可用率扣款单（运营按手工发起的、之前起草的，驳回、撤销的除外）就不再起草
			covered, err := ruleCovered(ctx, tx, p.ID, enum.PODedAvailability, from, to)
			if err != nil {
				return err
			}
			switch {
			case covered != nil:
				outcome = availCovered
			case calc.Amount <= 0:
				outcome = availNoCost
			}
		}
		checkID := ids.New()
		var mp any
		if m.MeasuredPPM != nil {
			mp = *m.MeasuredPPM
		}
		tag, err := tx.Exec(ctx, `INSERT INTO po_availability_checks (id, po_id, period_from, period_to, outcome, measured_ppm, target_ppm, observed_slots,
			expected_slots, excluded_slots, basis, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT (po_id, period_from) DO NOTHING`,
			checkID, p.ID, from, to, outcome, mp, m.TargetPPM, m.ObservedSlots, m.ExpectedSlots, m.ExcludedSlots, jsonb(m), now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if outcome != availDrafted {
			return nil
		}
		evidence := map[string]any{"text": "系统按平台数据核算：" + m.Explain, "files": []string{}, "availability": m}
		reason := fmt.Sprintf("考核期 %s～%s 平台实测可用率 %.4f%% 低于合同目标 %.4f%%（系统按平台数据起草）",
			from.In(clock.Shanghai).Format("2006-01-02"), to.Add(-time.Second).In(clock.Shanghai).Format("2006-01-02"),
			float64(*m.MeasuredPPM)/1e4, float64(m.TargetPPM)/1e4)
		did, err := insertDeduction(ctx, tx, p, enum.PODedAvailability, calc, calc.Amount, reason, evidence, 0, nil, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE po_availability_checks SET deduction_id = $2 WHERE id = $1`, checkID, did); err != nil {
			return err
		}
		drafted = true
		// 直接通知供应商；大额、反复出现的留财务确认一次
		th := settingInt(ctx, s.d.Settings, "po_deduction_super_threshold", 50_000_000_000)
		var recent int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = $2 AND auto AND id <> $3
			AND created_at >= $4 AND status NOT IN ($5, $6)`, p.ID, enum.PODedAvailability, did, now.Add(-30*24*time.Hour),
			enum.PODedRejected, enum.PODedWithdrawn).Scan(&recent); err != nil {
			return err
		}
		status, why := "notified", ""
		switch {
		case calc.Amount > th:
			status, why = "pending_review", "金额超过扣款审批门槛，转财务确认"
		case recent >= 2:
			status, why = "pending_review", "同一采购单 30 天内第 3 次起草，转财务确认"
		default:
			d, err := GetDeduction(ctx, tx, did, true)
			if err != nil {
				return err
			}
			if err := notifyDeduction(ctx, tx, p, d, settingInt(ctx, s.d.Settings, "po_deduction_appeal_days", 7), now); err != nil {
				return err
			}
		}
		if why != "" {
			if err := event(ctx, tx, p.ID, 0, 0, "deduction_manual", enum.ActorSystem, 0, why); err != nil {
				return err
			}
		}
		_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleAvailabilityDraft, ObjectType: "po_deduction", ObjectID: ids.Format(ids.PODeduction, did),
			UserID: p.SupplierID, Amount: calc.Amount, AuditAction: "po_deduction.create",
			After: map[string]any{"po_id": ids.Format(ids.PurchaseOrder, p.ID), "rule": enum.PODeductionRule(enum.PODedAvailability), "amount_micros": calc.Amount,
				"period_from": from, "period_to": to, "status": status},
			Basis: map[string]any{"measured_ppm": *m.MeasuredPPM, "target_ppm": m.TargetPPM, "observed_slots": m.ObservedSlots, "expected_slots": m.ExpectedSlots,
				"excluded_slots": m.ExcludedSlots, "min_sample_ppm": m.MinSamplePPM, "base_cost_micros": calc.BaseCost, "ratio_ppm": calc.RatioPPM,
				"amount_yuan": money.FormatYuan(money.Micros(calc.Amount), 2), "super_threshold_micros": th, "recent_auto_drafts_30d": recent}}, now)
		return err
	})
	return drafted, err
}
