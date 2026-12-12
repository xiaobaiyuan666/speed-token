package market

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func crit(g *SellerGrade, key string) GradeCriterion {
	for _, c := range g.Criteria {
		if c.Key == key {
			return c
		}
	}
	return GradeCriterion{}
}

// 卖家评级规则（纯函数）：暂停、观察、优选、新上架、样本不足、申诉暂不计算。
func TestEvaluateGrade(t *testing.T) {
	r := DefaultGradeRules()
	now := time.Date(2026, 11, 14, 4, 0, 0, 0, time.UTC)
	old := now.Add(-60 * 24 * time.Hour)
	good := func() *sellerAgg {
		return &sellerAgg{sellerStatus: enum.SellerApproved, userStatus: enum.UserActive, firstListed: &old, listedNow: 2,
			ok: 1990, den: 2000, req: 2000, cons: 1995, judged: 2000, sampN: 10, sampPass: 10, excluded: map[string]bool{}, buyers: 10}
	}
	if g := evaluateGrade(good(), r, now); g.Grade != GradePreferred || g.IsNew || g.GradeDay != "2026-11-14" {
		t.Fatalf("preferred %+v", g)
	}
	// 距离阈值：成功率 99.5%，观察阈值 90% → 余量 95000；优选 99% → 差 -5000（已达到）
	g := evaluateGrade(good(), r, now)
	if c := crit(g, CritSuccess); c.WatchMargin == nil || *c.WatchMargin != 95_000 || c.PreferredGap == nil || *c.PreferredGap != -5_000 || !c.PreferredMet {
		t.Fatalf("margin %+v", c)
	}
	// 冻结 → 暂停（不管指标多好）
	a := good()
	a.sellerStatus = enum.SellerFrozen
	if g := evaluateGrade(a, r, now); g.Grade != GradeSuspended || g.SuspendReason != "seller_frozen" {
		t.Fatalf("frozen %+v", g)
	}
	a = good()
	a.userStatus = enum.UserDisabled
	if g := evaluateGrade(a, r, now); g.Grade != GradeSuspended || g.SuspendReason != "account_disabled" {
		t.Fatalf("disabled %+v", g)
	}
	// 成功率 85% → 观察
	a = good()
	a.ok = 1700
	if g := evaluateGrade(a, r, now); g.Grade != GradeWatch || !crit(g, CritSuccess).WatchHit {
		t.Fatalf("watch success %+v", g)
	}
	// 申诉成立暂不计算成功率 → 不再观察（但成功率也不满足优选的条件被跳过）
	a.excluded[CritSuccess] = true
	if g := evaluateGrade(a, r, now); g.Grade != GradePreferred || !crit(g, CritSuccess).Excluded {
		t.Fatalf("excluded %+v", g)
	}
	// 争议成立 3 笔 → 观察；1 笔 → 正常（不能优选）
	a = good()
	a.decided, a.upheld = 3, 3
	if g := evaluateGrade(a, r, now); g.Grade != GradeWatch || !crit(g, CritDisputeUpheld).WatchHit || !crit(g, CritDisputeRate).WatchHit {
		t.Fatalf("dispute watch %+v", g)
	}
	a.decided, a.upheld = 1, 1
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal || !crit(g, CritDisputeRate).Insufficient {
		t.Fatalf("dispute normal %+v", g)
	}
	// 确认违规 1 次 → 观察，新上架也一样
	a = good()
	recent := now.Add(-3 * 24 * time.Hour)
	a.firstListed, a.req, a.ok, a.den, a.violations = &recent, 10, 10, 10, 1
	if g := evaluateGrade(a, r, now); g.Grade != GradeWatch || !g.IsNew {
		t.Fatalf("new + violation %+v", g)
	}
	// 新上架：样本不足的项不判，固定正常 + is_new
	a.violations = 0
	a.ok = 1 // 10% 成功率，但样本只有 10 条
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal || !g.IsNew || !crit(g, CritSuccess).Insufficient {
		t.Fatalf("new %+v", g)
	}
	// 计量只记录（judged = 0）：不影响优选
	a = good()
	a.cons, a.judged = 0, 0
	if g := evaluateGrade(a, r, now); g.Grade != GradePreferred || !crit(g, CritMeter).Insufficient {
		t.Fatalf("meter record-only %+v", g)
	}
	// 抽检不足 3 次：不能优选
	a = good()
	a.sampN, a.sampPass = 2, 2
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal {
		t.Fatalf("sampling insufficient %+v", g)
	}
	// 没有在售挂牌：不能优选
	a = good()
	a.listedNow = 0
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal {
		t.Fatalf("no listed %+v", g)
	}
	// 不同买家不足 3 个、或有待复核的关联 / 集中度线索：不能优选
	a = good()
	a.buyers = 2
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal || crit(g, CritBuyers).PreferredMet {
		t.Fatalf("few buyers %+v", g)
	}
	a = good()
	a.pendingRisk = 1
	if g := evaluateGrade(a, r, now); g.Grade != GradeNormal || crit(g, CritPendingRisk).PreferredMet {
		t.Fatalf("pending risk %+v", g)
	}
	// 规则覆盖：系统设置里只改一项，其他取默认；负数忽略
	d, _ := testfx.Deps(t, now)
	if _, err := d.DB.Exec(context.Background(), `UPDATE system_settings SET value = '{"watch_success_below_ppm": 950000, "min_requests": -5, "watch_violations_above": 0}' WHERE key = 'seller_grade_rules'`); err != nil {
		t.Fatal(err)
	}
	lr := LoadGradeRules(context.Background(), d.Settings)
	if lr.WatchSuccessBelowPPM != 950_000 || lr.MinRequests != 200 || lr.PreferredSuccessPPM != 990_000 {
		t.Fatalf("rules %+v", lr)
	}
}

// 按库里数据算全部卖家、每日一次写库、报价表 / 挂牌详情 / 卖家列表 / 卖家后台显示，观察降权，申诉流程。
func TestSellerGradesDB(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	p := w.h.d.DB
	now := w.now
	// 卖家 A（w.seller）：近 30 天 2000 次请求全成功、计量 300 条一致、抽检 3 次通过 → 优选
	for i := 0; i < 20; i++ {
		testfx.Stats(t, p, w.l, testfx.Stat{Bucket: now.Add(-time.Duration(i) * time.Hour), Req: 100, Success: 100})
	}
	mustExec(t, w, `INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, request_time, source, meter_state)
		SELECT g, 'req_g' || g, 900000 + g % 5, $1, $2, 'gpt-4o', 1, 1, 1, $3::timestamptz - (g % 100) * interval '1 hour', 1, 1 FROM generate_series(1, 300) g`, w.seller, w.l, now)
	for i := 0; i < 3; i++ {
		insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictPass, nil, now.Add(-time.Duration(i+1)*24*time.Hour), itemsJSON("pass", nil))
	}
	// 卖家 B：成功率 80% → 观察
	sB := testfx.Seller(t, p, enum.KYCIndividual, false)
	aB := testfx.Asset(t, p, sB, "小站", "relay9.example.com", false)
	lB, shB := testfx.Listing(t, p, aB, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	for i := 0; i < 5; i++ {
		testfx.Stats(t, p, lB, testfx.Stat{Bucket: now.Add(-time.Duration(i) * time.Hour), Req: 100, Success: 80})
	}
	// 卖家 C：冻结 → 暂停（挂牌已经被现有机制暂停）
	sC := testfx.Seller(t, p, enum.KYCIndividual, false)
	aC := testfx.Asset(t, p, sC, "冻结站", "relay8.example.com", false)
	testfx.Listing(t, p, aC, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000, Status: enum.ListingPaused, PauseReason: enum.PauseSellerFrozen, PausedBy: enum.PausedBySystem})
	mustExec(t, w, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, sC, enum.SellerFrozen)
	// 卖家 D：刚上架 → 正常 + 新上架
	sD := testfx.Seller(t, p, enum.KYCIndividual, false)
	aD := testfx.Asset(t, p, sD, "新站", "relay7.example.com", false)
	lD, _ := testfx.Listing(t, p, aD, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	mustExec(t, w, `UPDATE listings SET listed_at = $2 WHERE id = $1`, lD, now.Add(-2*24*time.Hour))
	// 没有挂牌的已开通卖家不进等级
	sE := testfx.Seller(t, p, enum.KYCIndividual, false)

	grades, err := ComputeGrades(ctx, p, now, DefaultGradeRules(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if grades[w.seller].Grade != GradePreferred || grades[sB].Grade != GradeWatch || grades[sC].Grade != GradeSuspended ||
		grades[sD].Grade != GradeNormal || !grades[sD].IsNew || grades[sE] != nil {
		t.Fatalf("grades A=%+v B=%+v C=%+v D=%+v E=%v", grades[w.seller], grades[sB], grades[sC], grades[sD], grades[sE])
	}
	if c := crit(grades[w.seller], CritMeter); c.SampleN != 300 || c.Value == nil || *c.Value != 1_000_000 {
		t.Fatalf("meter %+v", c)
	}
	// 每日一次：第一次写库，第二次（同一天、不强制）跳过
	n, changed, err := w.h.agg.RecomputeGrades(ctx, false)
	if err != nil || n != 4 || changed != 4 {
		t.Fatalf("recompute %d %d %v", n, changed, err)
	}
	if n, _, _ := w.h.agg.RecomputeGrades(ctx, false); n != 0 {
		t.Fatalf("same day should skip, got %d", n)
	}
	n, changed, _ = w.h.agg.RecomputeGrades(ctx, true)
	if n != 4 || changed != 0 {
		t.Fatalf("forced %d %d", n, changed)
	}
	var hist int64
	_ = p.QueryRow(ctx, `SELECT count(*) FROM seller_grade_history WHERE grade_day = $1::date`, GradeDay(now)).Scan(&hist)
	if hist != 4 {
		t.Fatalf("history %d", hist)
	}

	// 报价表、挂牌详情带等级；按等级过滤
	r := call(t, w.h.quotes, ctx, "/?seller_grade=watch", map[string]string{"code": "gpt-4o"}, nil)
	items, _ := r.Body["items"].([]any)
	if r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["short_code"] != shB ||
		items[0].(map[string]any)["seller_grade"].(map[string]any)["grade"] != "watch" {
		t.Fatalf("quotes filter %d %s", r.Code, r.Raw)
	}
	if r := call(t, w.h.quotes, ctx, "/?seller_grade=bogus", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatalf("bad grade %d", r.Code)
	}
	r = call(t, w.h.listing, ctx, "/", map[string]string{"short_code": w.sh}, nil)
	if g, _ := r.Body["seller_grade"].(map[string]any); g == nil || g["grade"] != "preferred" || g["is_new"] != false {
		t.Fatalf("listing grade %s", r.Raw)
	}
	// 卖家列表：只列有在售挂牌的卖家（C 的挂牌暂停，不出现）；按等级筛选；计数
	r = call(t, w.h.sellers, ctx, "/", nil, nil)
	items, _ = r.Body["items"].([]any)
	counts, _ := r.Body["grade_counts"].(map[string]any)
	if r.Code != 200 || len(items) != 3 || num(counts["preferred"]) != 1 || num(counts["watch"]) != 1 || num(counts["normal"]) != 1 || num(counts["suspended"]) != 0 {
		t.Fatalf("sellers %d %s", r.Code, r.Raw)
	}
	first := items[0].(map[string]any)
	if first["grade"].(map[string]any)["grade"] != "preferred" || first["seller_ref"] != SellerRef(w.seller) || len(first["listings"].([]any)) != 2 {
		t.Fatalf("seller row %v", first)
	}
	r = call(t, w.h.sellers, ctx, "/?grade=normal,watch&page_size=1", nil, nil)
	if items, _ := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 || num(r.Body["total"]) != 2 {
		t.Fatalf("sellers filter %d %s", r.Code, r.Raw)
	}
	// 卖家后台：正式等级 + 实时重算 + 历史
	r = call(t, w.h.myGrade, testfx.UserCtx(ctx, sB), "/", nil, nil)
	if r.Code != 200 || r.Body["official"].(map[string]any)["grade"] != "watch" || r.Body["live"].(map[string]any)["grade"] != "watch" ||
		len(r.Body["history"].([]any)) != 1 {
		t.Fatalf("my grade %d %s", r.Code, r.Raw)
	}
	if r := call(t, w.h.myGrade, testfx.UserCtx(ctx, sE), "/", nil, nil); r.Code != 404 {
		t.Fatalf("no listing seller %d", r.Code)
	}

	// 申诉：B 对稳定（成功率）申诉 → 同一项重复 409 → 运营成立并暂不计算 30 天 → 重算后 B 不再是观察；报告页公示更正说明
	ctxB := testfx.UserCtx(ctx, sB)
	lid := ids.Format(ids.Listing, lB)
	r = post(t, w.h.createAppeal, ctxB, nil, map[string]any{"listing_id": lid, "target": "stability", "statement": "那几个小时是平台出口故障导致的失败"})
	if r.Code != 201 || r.Body["status"] != "processing" { // 提交即由系统受理；没有平台故障记录，留给运营出结论
		t.Fatalf("create appeal %d %s", r.Code, r.Raw)
	}
	appealID, _ := r.Body["id"].(string)
	if r := post(t, w.h.createAppeal, ctxB, nil, map[string]any{"listing_id": lid, "target": "stability", "statement": "再提交一次同样的申诉内容"}); r.Code != 409 {
		t.Fatalf("dup appeal %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.createAppeal, ctxB, nil, map[string]any{"listing_id": ids.Format(ids.Listing, w.l), "target": "stability", "statement": "别人的挂牌也来申诉一下"}); r.Code != 404 {
		t.Fatalf("other's listing %d", r.Code)
	}
	if r := post(t, w.h.createAppeal, ctxB, nil, map[string]any{"target": "grade", "listing_id": lid, "statement": "等级申诉不该带挂牌编号"}); r.Code != 400 {
		t.Fatalf("grade with listing %d", r.Code)
	}
	mustExec(t, w, `INSERT INTO staff (id, username, password_hash, role) VALUES (77, 'op77', 'x', 1), (78, 'op78', 'x', 1)`)
	ctxS := testfx.StaffCtx(ctx, 77, enum.RoleOperator)
	ctxS2 := testfx.StaffCtx(ctx, 78, enum.RoleOperator)
	pv := map[string]string{"id": appealID}
	// 出结论一次生效（旧口径 exclude_days 不再接受；这里用剔除时段覆盖 B 的全部流量）
	if r := post(t, w.h.concludeAppeal, ctxS, pv, map[string]any{"decision": "correct", "reason": "核对出口日志属实"}); r.Code != 400 {
		t.Fatalf("correct without note %d", r.Code)
	}
	r = post(t, w.h.concludeAppeal, ctxS, pv, map[string]any{"decision": "correct", "reason": "核对出口日志属实", "public_note": "11 月 13 日部分失败系平台出口故障，与卖家无关",
		"exclude_from": now.Add(-6 * time.Hour), "exclude_to": now.Add(30 * time.Second), "recompute": false})
	if r.Code != 200 || r.Body["status"] != "corrected" || r.Body["exclude_from"] == nil || r.Body["recomputed_at"] != nil {
		t.Fatalf("conclude %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.concludeAppeal, ctxS2, pv, map[string]any{"decision": "maintain", "reason": "再出一次结论"}); r.Code != 409 {
		t.Fatalf("conclude twice %d", r.Code)
	}
	if r := post(t, w.h.withdrawAppeal, ctxB, pv, nil); r.Code != 409 {
		t.Fatalf("withdraw decided %d", r.Code)
	}
	grades, _ = ComputeGrades(ctx, p, now, DefaultGradeRules(), []int64{sB})
	if g := grades[sB]; g.Grade == GradeWatch || crit(g, CritSuccess).ExcludedPeriods != 1 || !crit(g, CritSuccess).Insufficient {
		t.Fatalf("after appeal %+v", g)
	}
	rep, _ := BuildTrustReport(ctx, p, w.h.d.Settings, now, shB)
	if len(rep.Appeals.Corrections) != 1 || rep.Appeals.Corrections[0].Target != "stability" || rep.Appeals.OpenN != 0 {
		t.Fatalf("report appeals %+v", rep.Appeals)
	}
	// 撤回：新提交一条再撤回
	r = post(t, w.h.createAppeal, ctxB, nil, map[string]any{"target": "grade", "statement": "对等级整体有异议，请复核"})
	gid, _ := r.Body["id"].(string)
	if r.Code != 201 {
		t.Fatalf("grade appeal %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.withdrawAppeal, ctxB, map[string]string{"id": gid}, nil); r.Code != 200 || r.Body["status"] != "withdrawn" {
		t.Fatalf("withdraw %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.adminAppeals, ctxS, "/?status=corrected", nil, nil)
	if items, _ := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 {
		t.Fatalf("admin appeals %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.myAppeals, ctxB, "/", nil, nil)
	if items, _ := r.Body["items"].([]any); r.Code != 200 || len(items) != 2 {
		t.Fatalf("my appeals %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.adminGrades, ctxS, "/?grade=watch", nil, nil)
	if items, _ := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 {
		t.Fatalf("admin grades %d %s", r.Code, r.Raw)
	}
	var raw []byte
	_ = p.QueryRow(ctx, `SELECT metrics FROM seller_grades WHERE seller_id = $1`, sB).Scan(&raw)
	var sg SellerGrade
	if json.Unmarshal(raw, &sg) != nil || sg.Grade != GradeWatch || len(sg.Criteria) == 0 {
		t.Fatalf("stored metrics %s", raw)
	}
	// 申诉只剔除被申诉的挂牌；同一卖家另一个挂牌的差表现照样计入
	aB2 := testfx.Asset(t, p, sB, "小站二号", "relay10.example.com", false)
	lB2, _ := testfx.Listing(t, p, aB2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	for i := 0; i < 5; i++ {
		testfx.Stats(t, p, lB2, testfx.Stat{Bucket: now.Add(-time.Duration(i) * time.Hour), Req: 100, Success: 70})
	}
	grades, _ = ComputeGrades(ctx, p, now, DefaultGradeRules(), []int64{sB})
	if g := grades[sB]; g.Grade != GradeWatch || !crit(g, CritSuccess).WatchHit || crit(g, CritSuccess).SampleN != 500 {
		t.Fatalf("other listing still counts %+v", g)
	}
}

// 自己开小号刷成功请求——主导买家的请求在成功率里另算一遍「去掉后」的值取低，有效请求里最多按 30% 计入。
func TestBuyerSpreadGrade(t *testing.T) {
	r := DefaultGradeRules()
	now := time.Date(2026, 11, 14, 4, 0, 0, 0, time.UTC)
	old := now.Add(-60 * 24 * time.Hour)
	// 真实流量 800 次（10 个买家各 80 次，成功 88%），小号刷 2000 次全成功
	rows := []buyerRow{{ok: 2000, den: 2000, cons: 2000, judged: 2000}}
	for i := 0; i < 10; i++ {
		rows = append(rows, buyerRow{ok: 70, den: 80, cons: 80, judged: 80})
	}
	rows[1].ok = 74 // 合计 704 / 800 = 88%
	a := &sellerAgg{sellerStatus: enum.SellerApproved, userStatus: enum.UserActive, firstListed: &old, listedNow: 1,
		ok: 2704, den: 2800, req: 2800, cons: 2800, judged: 2800, sampN: 10, sampPass: 10, excluded: map[string]bool{}}
	a.applyBuyerSpread(rows, r)
	g := evaluateGrade(a, r, now)
	c := crit(g, CritSuccess)
	if g.Grade != GradeWatch || !c.WatchHit || !c.DominantAdjusted || c.Value == nil || *c.Value != 880_000 {
		t.Fatalf("wash traffic should not mask real success rate: %+v %+v", g.Grade, c)
	}
	// 有效请求：小号最多计入 800 × 30% ÷ 70% = 342 次
	if rq := crit(g, CritRequests); rq.Value == nil || *rq.Value != 800+342 {
		t.Fatalf("requests %+v", rq)
	}
	if a.buyers != 11 {
		t.Fatalf("buyers %d", a.buyers)
	}
	// 没有主导买家（买家分散）：不调整
	b := &sellerAgg{sellerStatus: enum.SellerApproved, userStatus: enum.UserActive, firstListed: &old, listedNow: 1,
		ok: 1990, den: 2000, req: 2000, cons: 2000, judged: 2000, sampN: 10, sampPass: 10, excluded: map[string]bool{}}
	var even []buyerRow
	for i := 0; i < 10; i++ {
		even = append(even, buyerRow{ok: 199, den: 200, cons: 200, judged: 200})
	}
	b.applyBuyerSpread(even, r)
	if g := evaluateGrade(b, r, now); g.Grade != GradePreferred || crit(g, CritSuccess).DominantAdjusted || b.reqExcess != 0 {
		t.Fatalf("spread buyers %+v", g)
	}
	// 只有一个买家：有效请求全部按封顶扣掉 → 样本不足 = 新上架（正常），不会凭一个买家拿到优选
	c1 := &sellerAgg{sellerStatus: enum.SellerApproved, userStatus: enum.UserActive, firstListed: &old, listedNow: 1,
		ok: 2000, den: 2000, req: 2000, cons: 2000, judged: 2000, sampN: 10, sampPass: 10, excluded: map[string]bool{}}
	c1.applyBuyerSpread([]buyerRow{{ok: 2000, den: 2000, cons: 2000, judged: 2000}}, r)
	if g := evaluateGrade(c1, r, now); g.Grade != GradeNormal || !g.IsNew {
		t.Fatalf("single buyer %+v", g)
	}
}

// 申诉更正剔除了某段成功率样本时，请求量与主导买家封顶照常按真实发生的请求算（剔除只作用于质量指标）。
func TestBuyerSpreadVolumeIgnoresExclusion(t *testing.T) {
	r := DefaultGradeRules()
	// 两个买家的样本都落在剔除时段里（den = 0），真实请求一个 900 次、一个 100 次
	rows := []buyerRow{{all: 900}, {all: 100}}
	a := &sellerAgg{excluded: map[string]bool{}}
	a.applyBuyerSpread(rows, r)
	// 主导买家最多计入 100 × 30% ÷ 70% = 42 次，超出 858 次
	if a.buyers != 2 || a.reqExcess != 900-42 || a.successAlt != nil {
		t.Fatalf("buyers %d excess %d alt %v", a.buyers, a.reqExcess, a.successAlt)
	}
	// 合并后（MergeBuyerRows）all 一起累加
	m := MergeBuyerRows([]rawBuyer{{1, 2, buyerRow{all: 3, den: 1}}, {1, 3, buyerRow{all: 4, den: 2}}}, map[int64]int64{2: 9, 3: 9})
	if len(m[1]) != 1 || m[1][0].all != 7 || m[1][0].den != 3 {
		t.Fatalf("merged %+v", m)
	}
}

// 三个小号各占 25% 时单个都不算主导买家；按关联账户组合并成一个买家后占 75%，成为主导买家、有效请求封顶、不同买家数不够优选；
// 与卖家同组的买家视同自买，整行不计入。
func TestBuyerSpreadMergedByGroup(t *testing.T) {
	r := DefaultGradeRules()
	now := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	old := now.Add(-60 * 24 * time.Hour)
	const seller, real, x1, x2, x3, self = 1, 10, 21, 22, 23, 30
	rows := []rawBuyer{
		{seller, real, buyerRow{ok: 300, den: 400, cons: 400, judged: 400}}, // 真实买家 25%，成功 75%
		{seller, x1, buyerRow{ok: 400, den: 400, cons: 400, judged: 400}},
		{seller, x2, buyerRow{ok: 400, den: 400, cons: 400, judged: 400}},
		{seller, x3, buyerRow{ok: 400, den: 400, cons: 400, judged: 400}},
		{seller, self, buyerRow{ok: 900, den: 900, cons: 900, judged: 900}}, // 卖家自己的小号
	}
	agg := func() *sellerAgg {
		return &sellerAgg{sellerStatus: enum.SellerApproved, userStatus: enum.UserActive, firstListed: &old, listedNow: 1,
			ok: 1500, den: 1600, req: 1600, cons: 1600, judged: 1600, sampN: 10, sampPass: 10, excluded: map[string]bool{}}
	}
	// 不分组：自买那行（同组判断不了）先拿掉，四个买家各 25%，没有主导买家
	plain := MergeBuyerRows(rows[:4], map[int64]int64{})
	a := agg()
	a.applyBuyerSpread(plain[seller], r)
	if a.buyers != 4 || a.reqExcess != 0 || a.successAlt != nil {
		t.Fatalf("before merge %+v", a)
	}
	// 三个小号同组（组 7），卖家与 self 同组（组 8）
	groups := map[int64]int64{x1: 7, x2: 7, x3: 7, seller: 8, self: 8}
	merged := MergeBuyerRows(rows, groups)
	if len(merged[seller]) != 2 {
		t.Fatalf("merged rows %+v", merged[seller])
	}
	b := agg()
	b.applyBuyerSpread(merged[seller], r)
	// 合并后小号组占 1200 / 1600 = 75% > 30%：封顶后最多计入 400 × 30% ÷ 70% = 171，超出 1029
	if b.buyers != 2 || b.reqExcess != 1200-171 {
		t.Fatalf("after merge buyers=%d excess=%d", b.buyers, b.reqExcess)
	}
	g := evaluateGrade(b, r, now)
	if c := crit(g, CritBuyers); c.Value == nil || *c.Value != 2 || c.PreferredMet {
		t.Fatalf("buyers criterion %+v", c)
	}
	if g.Grade == GradePreferred {
		t.Fatalf("should not be preferred after merge: %v", g.Grade)
	}
}

// 待复核风险里，关联线索只算四项硬信号；设备 / IP / 上游主机名这类弱信号不暂挂资金，也不再压卖家等级（否则共享出口 IP
// 的正常卖家永远升不到优选，而这条线索没有人会去处理）。
func TestPendingRiskIgnoresSoftRelatedLinks(t *testing.T) {
	w := buildTrust(t)
	ctx, p, now := context.Background(), w.h.d.DB, w.now
	buyer := testfx.User(t, p)
	// 建两个指标全部达标的卖家（与 TestSellerGradesDB 同口径：2000 次全成功、300 条计量一致、抽检 3 次通过）
	mk := func(host string, base int64) (int64, int64) {
		s := testfx.Seller(t, p, enum.KYCIndividual, false)
		l, _ := testfx.Listing(t, p, testfx.Asset(t, p, s, host, host+".example.com", false),
			testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
		for i := 0; i < 20; i++ {
			testfx.Stats(t, p, l, testfx.Stat{Bucket: now.Add(-time.Duration(i) * time.Hour), Req: 100, Success: 100})
		}
		mustExec(t, w, `INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type,
			billing_state, request_time, source, meter_state)
			SELECT $4::bigint + g, 'req_' || $1::bigint || '_' || g, 900000 + g % 5, $1, $2, 'gpt-4o', 1, 1, 1, $3::timestamptz - (g % 100) * interval '1 hour', 1, 1
			FROM generate_series(1, 300) g`, s, l, now, base)
		for i := 0; i < 3; i++ {
			insertReport(t, w, l, enum.TriggerSample, 4, enum.VerdictPass, nil, now.Add(-time.Duration(i+1)*24*time.Hour), itemsJSON("pass", nil))
		}
		return s, l
	}
	sSoft, _ := mk("软信号站", 1_000_000)
	sHard, _ := mk("硬信号站", 2_000_000)
	// sSoft 只有弱信号线索（IP）；sHard 有硬信号线索（实名主体相同）
	mustExec(t, w, `INSERT INTO related_party_links (id, buyer_id, seller_id, signal, status) VALUES ($1, $2, $3, $4, 1)`,
		ids.New(), buyer, sSoft, enum.RelIP)
	mustExec(t, w, `INSERT INTO related_party_links (id, buyer_id, seller_id, signal, status) VALUES ($1, $2, $3, $4, 1)`,
		ids.New(), buyer, sHard, enum.RelIdentity)

	grades, err := ComputeGrades(ctx, p, now, DefaultGradeRules(), nil)
	if err != nil {
		t.Fatal(err)
	}
	pending := func(g *SellerGrade) int64 {
		if c := crit(g, CritPendingRisk); c.Value != nil {
			return *c.Value
		}
		return -1
	}
	if g := grades[sSoft]; g == nil || g.Grade != GradePreferred || pending(g) != 0 {
		t.Fatalf("soft link must not block preferred: %+v", g)
	}
	if g := grades[sHard]; g == nil || g.Grade == GradePreferred || pending(g) != 1 {
		t.Fatalf("hard link must count as pending risk: %+v", g)
	}
}
