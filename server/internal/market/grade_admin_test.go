package market

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 工作日期限（跳过周六周日）与「剩 1 个工作日内」。
func TestAppealWorkdays(t *testing.T) {
	fri := time.Date(2026, 11, 13, 10, 0, 0, 0, clock.Shanghai) // 星期五
	if got := AddWorkdays(fri.UTC(), 5).In(clock.Shanghai); got.Day() != 20 || got.Weekday() != time.Friday || got.Hour() != 10 {
		t.Fatalf("5 workdays after Fri = %v", got)
	}
	mon := time.Date(2026, 11, 16, 10, 0, 0, 0, clock.Shanghai)
	if got := prevWorkday(mon.UTC()).In(clock.Shanghai); got.Day() != 13 {
		t.Fatalf("prev workday of Mon = %v", got)
	}
}

// 初审草案的校验（结论、理由、标注说明、剔除时段的长度与范围、指标与对象对应）。
func TestValidateProposal(t *testing.T) {
	now := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	tp := func(d time.Duration) *time.Time { x := now.Add(d); return &x }
	cases := []struct {
		name   string
		p      AppealProposal
		target string
		ok     bool
	}{
		{"maintain", AppealProposal{Decision: "maintain", Reason: "核实后数据无误"}, "stability", true},
		{"bad decision", AppealProposal{Decision: "accept", Reason: "核实后数据无误"}, "stability", false},
		{"short reason", AppealProposal{Decision: "reject", Reason: "不"}, "stability", false},
		{"reject with note", AppealProposal{Decision: "reject", Reason: "证据与对象无关", PublicNote: "不应该有"}, "stability", false},
		{"correct no note", AppealProposal{Decision: "correct", Reason: "确有平台故障"}, "stability", false},
		{"correct note only", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障"}, "capacity", true},
		{"capacity period", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour), ExcludeTo: tp(-time.Hour)}, "capacity", false},
		{"period ok", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour), ExcludeTo: tp(-time.Hour)}, "stability", true},
		{"period > 7d", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-9 * 24 * time.Hour), ExcludeTo: tp(-time.Hour)}, "stability", false},
		{"period future", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-time.Hour), ExcludeTo: tp(time.Hour)}, "stability", false},
		{"period too old", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-32 * 24 * time.Hour), ExcludeTo: tp(-31 * 24 * time.Hour)}, "stability", false},
		{"period reversed", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-time.Hour), ExcludeTo: tp(-2 * time.Hour)}, "stability", false},
		{"wrong criteria", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour), ExcludeTo: tp(-time.Hour), ExcludeCriteria: []string{CritMeter}}, "stability", false},
		{"grade needs criteria", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour), ExcludeTo: tp(-time.Hour)}, "grade", false},
		{"grade criteria", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour), ExcludeTo: tp(-time.Hour), ExcludeCriteria: []string{CritSuccess, CritMeter}}, "grade", true},
		{"half period", AppealProposal{Decision: "correct", Reason: "确有平台故障", PublicNote: "平台出口故障", ExcludeFrom: tp(-2 * time.Hour)}, "stability", false},
	}
	for _, c := range cases {
		p := c.p
		err := validateProposal(&p, c.target, now, 30)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v want ok=%v", c.name, err, c.ok)
		}
	}
}

// 从每日历史找等级变化与原因。
func TestGradeChanges(t *testing.T) {
	h := []AdminGradeDay{
		{Day: "2026-11-01", Grade: GradeNormal, FormulaGrade: GradeNormal},
		{Day: "2026-11-02", Grade: GradeWatch, FormulaGrade: GradeWatch, Hits: []string{CritSuccess}},
		{Day: "2026-11-03", Grade: GradeNormal, FormulaGrade: GradeWatch, Manual: true, Hits: []string{CritSuccess}},
		{Day: "2026-11-04", Grade: GradeWatch, FormulaGrade: GradeWatch, Hits: []string{CritSuccess}},
		{Day: "2026-11-05", Grade: GradeSuspended, FormulaGrade: GradeSuspended, Suspend: "seller_frozen"},
	}
	ch := gradeChanges(h)
	if len(ch) != 4 || ch[0].Reasons[0] != CritSuccess || ch[1].Reasons[0] != "manual" || ch[2].Reasons[0] != "manual" || ch[3].Reasons[0] != "seller_frozen" {
		t.Fatalf("changes %+v", ch)
	}
}

type gradeWorld struct {
	*trustWorld
	ops1, ops2, super1, super2 context.Context
}

func buildGradeWorld(t *testing.T) *gradeWorld {
	w := buildTrust(t)
	mustExec(t, w, `INSERT INTO staff (id, username, password_hash, role) VALUES (81, 'op81', 'x', 1), (82, 'op82', 'x', 1), (91, 'su91', 'x', 3), (92, 'su92', 'x', 3)
		ON CONFLICT (id) DO NOTHING`)
	ctx := context.Background()
	return &gradeWorld{trustWorld: w, ops1: testfx.StaffCtx(ctx, 81, enum.RoleOperator), ops2: testfx.StaffCtx(ctx, 82, enum.RoleOperator),
		super1: testfx.StaffCtx(ctx, 91, enum.RoleSuper), super2: testfx.StaffCtx(ctx, 92, enum.RoleSuper)}
}

// newSeller 开一个有在售挂牌、近 30 天 n 次请求（成功 ok 次）的卖家，返回 (卖家, 挂牌, 短码)。
func (w *gradeWorld) newSeller(t *testing.T, host string, n, ok int) (int64, int64, string) {
	p := w.h.d.DB
	s := testfx.Seller(t, p, enum.KYCIndividual, false)
	a := testfx.Asset(t, p, s, "测站", host, false)
	l, sh := testfx.Listing(t, p, a, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	mustExec(t, w.trustWorld, `UPDATE listings SET listed_at = $2 WHERE id = $1`, l, w.now.Add(-40*24*time.Hour))
	for i := 0; i < 5; i++ {
		testfx.Stats(t, p, l, testfx.Stat{Bucket: w.now.Add(-time.Duration(i+1) * time.Hour), Req: n / 5, Success: ok / 5})
	}
	return s, l, sh
}

func (w *gradeWorld) storedGrade(t *testing.T, sid int64) (grade, formula string, override bool, g SellerGrade) {
	t.Helper()
	var gs, fs int16
	var ov *int64
	var raw []byte
	if err := w.h.d.DB.QueryRow(context.Background(), `SELECT grade, COALESCE(formula_grade, grade), override_id, metrics FROM seller_grades WHERE seller_id = $1`, sid).
		Scan(&gs, &fs, &ov, &raw); err != nil {
		t.Fatalf("stored grade: %v", err)
	}
	_ = json.Unmarshal(raw, &g)
	return string(gradeBySmall[gs]), string(gradeBySmall[fs]), ov != nil, g
}

func msgCount(t *testing.T, w *gradeWorld, uid int64, kind int16) int64 {
	var n int64
	if err := w.h.d.DB.QueryRow(context.Background(), `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, uid, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 申诉全流程——提交即由系统受理，运营出结论一次生效（维持 / 驳回 / 更正）；更正剔除时段并立即重算；
// 卖家看到的进度不含内部备注；站内信；超期标记；管理端详情的原始数据。
func TestAppealReviewFlow(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	// 卖家 S：近 5 小时 1000 次请求只成功 600 次，加上更早的 1000 次全成功，合计 80% → 观察；这 5 小时是平台出口故障（系统没有记录）
	s, l, sh := w.newSeller(t, "relay21.example.com", 1000, 600)
	for i := 0; i < 5; i++ { // 另有更早的 1000 次全成功（不在故障时段）
		testfx.Stats(t, w.h.d.DB, l, testfx.Stat{Bucket: now.Add(-time.Duration(48+i) * time.Hour), Req: 200, Success: 200})
	}
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	if g, _, _, _ := w.storedGrade(t, s); g != "watch" {
		t.Fatalf("seller should start in watch: %s", g)
	}
	cs := testfx.UserCtx(ctx, s)
	lid := ids.Format(ids.Listing, l)

	// 1) 稳定组申诉：系统受理（草案维持，留给运营）→ 运营一次出结论「更正 + 剔除故障 5 小时 + 立即重算」
	r := post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "stability", "statement": "近 5 小时的失败是平台出口故障导致"})
	if r.Code != 201 || r.Body["status"] != "processing" || r.Body["stage"] != "accepted" {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	aid := r.Body["id"].(string)
	dl, _ := time.Parse(time.RFC3339, r.Body["reply_deadline"].(string))
	if want := AddWorkdays(now, 5); !dl.Equal(want) {
		t.Fatalf("deadline %v want %v", dl, want)
	}
	pv := map[string]string{"id": aid}
	if n := msgCount(t, w, s, 58); n != 1 {
		t.Fatalf("accept message %d", n)
	}
	if r := post(t, w.h.concludeAppeal, w.ops1, pv, map[string]any{"decision": "maintain", "reason": "短"}); r.Code != 400 {
		t.Fatalf("short reason %d", r.Code)
	}
	r = post(t, w.h.concludeAppeal, w.ops1, pv, map[string]any{"decision": "correct", "reason": "出口日志证实故障", "public_note": "该时段失败系平台出口故障",
		"exclude_from": now.Add(-6 * time.Hour), "exclude_to": now, "recompute": true, "note": "核对了出口日志"})
	if r.Code != 200 || r.Body["status"] != "corrected" || r.Body["recomputed_at"] == nil || r.Body["reviewer_name"] != "op81" {
		t.Fatalf("conclude %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.concludeAppeal, w.ops2, pv, map[string]any{"decision": "maintain", "reason": "再出一次结论"}); r.Code != 409 {
		t.Fatalf("conclude twice %d", r.Code)
	}
	// 立即重算：故障时段剔除后只剩更早的 1000 次全成功 → 不再观察；每项注明剔除了 1 段
	g, f, _, sg := w.storedGrade(t, s)
	if g == "watch" || f == "watch" || crit(&sg, CritSuccess).ExcludedPeriods != 1 || crit(&sg, CritSuccess).SampleN != 1000 {
		t.Fatalf("after correction %s %s %+v", g, f, crit(&sg, CritSuccess))
	}
	if n := msgCount(t, w, s, 58); n != 2 {
		t.Fatalf("conclude message %d", n)
	}
	// 报告页公示更正说明；数字不改
	rep, _ := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, sh)
	if len(rep.Appeals.Corrections) != 1 || rep.Appeals.Corrections[0].Note != "该时段失败系平台出口故障" {
		t.Fatalf("report corrections %+v", rep.Appeals)
	}
	// 卖家视角：有进度、看不到内部备注与经办人
	r = call(t, w.h.myAppeals, cs, "/", nil, nil)
	item := r.Body["items"].([]any)[0].(map[string]any)
	var actions []string
	for _, e := range item["events"].([]any) {
		em := e.(map[string]any)
		actions = append(actions, em["action"].(string))
		if em["actor"] != nil || (em["action"] == "conclude" && em["note"] != nil) {
			t.Fatalf("seller sees internal %v", em)
		}
	}
	if item["review_note"] != nil || item["proposal"] != nil || item["handler_name"] != nil || item["stage"] != "concluded" {
		t.Fatalf("seller item leaks %v", item)
	}
	if want := []string{"submit", "accept", "conclude", "recompute"}; len(actions) != len(want) {
		t.Fatalf("seller events %v", actions)
	}
	// 管理端看完整时间线
	r = call(t, w.h.adminAppeal, w.ops1, "/", pv, nil)
	ap := r.Body["appeal"].(map[string]any)
	if r.Code != 200 || len(ap["events"].([]any)) != 4 || r.Body["report"] == nil || len(r.Body["daily"].([]any)) < 30 {
		t.Fatalf("admin detail %d %s", r.Code, r.Raw[:min(len(r.Raw), 800)])
	}
	var reqSum float64
	for _, d := range r.Body["daily"].([]any) {
		reqSum += d.(map[string]any)["requests"].(float64)
	}
	if reqSum != 2000 {
		t.Fatalf("daily requests %v", reqSum)
	}

	// 2) 等级类申诉：剔除时段不选指标 → 400；驳回（证据无关）一次生效
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"target": "grade", "statement": "觉得等级算得不对，请复核"})
	gid := r.Body["id"].(string)
	gpv := map[string]string{"id": gid}
	if r := post(t, w.h.concludeAppeal, w.ops1, gpv, map[string]any{"decision": "correct", "reason": "x 理由够长", "public_note": "标注说明",
		"exclude_from": now.Add(-2 * time.Hour), "exclude_to": now.Add(-time.Hour)}); r.Code != 400 {
		t.Fatalf("grade correct without criteria %d", r.Code)
	}
	if r := post(t, w.h.concludeAppeal, w.super1, gpv, map[string]any{"decision": "reject", "reason": "申诉没有附任何与等级相关的依据"}); r.Code != 200 || r.Body["status"] != "rejected" {
		t.Fatalf("reject %d %s", r.Code, r.Raw)
	}
	// 3) 超期：把期限改到过去 → 列表与「只看超期」标出；撤回
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"listing_id": lid, "target": "metering", "statement": "计量一致率偏低是统计口径问题"})
	mid := r.Body["id"].(string)
	mdb, _ := ids.Parse(TrustAppealKind, mid)
	mustExec(t, w.trustWorld, `UPDATE trust_appeals SET reply_deadline = $2 WHERE id = $1`, mdb, now.Add(-time.Hour))
	r = call(t, w.h.adminAppeals, w.ops1, "/?overdue=true", nil, nil)
	if items := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["overdue"] != true {
		t.Fatalf("overdue list %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.adminAppeals, w.ops1, "/?status=pending&target=metering&short_code="+sh, nil, nil)
	if items := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 {
		t.Fatalf("filter list %d %s", r.Code, r.Raw)
	}
	mustExec(t, w.trustWorld, `UPDATE trust_appeals SET reply_deadline = $2 WHERE id = $1`, mdb, now.Add(12*time.Hour))
	r = call(t, w.h.adminAppeals, w.ops1, "/?status=processing", nil, nil)
	if items := r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["due_soon"] != true {
		t.Fatalf("due soon %s", r.Raw)
	}
	if r := post(t, w.h.withdrawAppeal, cs, map[string]string{"id": mid}, nil); r.Code != 200 {
		t.Fatalf("withdraw %d", r.Code)
	}
	if r := call(t, w.h.adminAppeals, w.ops1, "/?status=bogus", nil, nil); r.Code != 400 {
		t.Fatalf("bad status %d", r.Code)
	}
	var audits int64
	_ = w.h.d.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'trust_appeal' AND object_id = $1`, aid).Scan(&audits)
	if audits < 3 {
		t.Fatalf("audit rows %d", audits)
	}
}

// 人工调整——发起、审批（审批人 ≠ 发起人）、生效等级与公式结果分开、公开标「人工调整」、到期自动回落；撤销；
// 硬暂停不能被调高（发起时、审批时按实时数据判断；撤销冻结后可以调）；违规观察不能调到正常；生效中遇到冻结自动结束；
// 待审批 7 天作废；单卖家重算不挡每日全量重算。
func TestGradeOverrideFlow(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	s, _, sh := w.newSeller(t, "relay31.example.com", 1000, 1000) // 正常（抽检不足、买家不足，到不了优选）
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	if g, _, _, _ := w.storedGrade(t, s); g != "normal" {
		t.Fatalf("start %s", g)
	}
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	if r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "suspended", "days": 3, "reason": "测试人工设暂停应被拒绝"}); r.Code != 400 {
		t.Fatalf("suspended target %d", r.Code)
	}
	if r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 31, "reason": "有效期超过三十天应被拒绝"}); r.Code != 400 {
		t.Fatalf("days 31 %d", r.Code)
	}
	if r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "normal", "days": 3, "reason": "调到与公式相同的等级没有意义"}); r.Code != 409 {
		t.Fatalf("same grade %d", r.Code)
	}
	r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 3, "reason": "大客户迁移期间临时上调，已核实服务稳定"})
	if r.Code != 201 || r.Body["status"] != "pending" || r.Body["from_grade"] != "normal" {
		t.Fatalf("request %d %s", r.Code, r.Raw)
	}
	oid := r.Body["id"].(string)
	opv := map[string]string{"id": oid}
	if r := post(t, w.h.requestOverride, w.ops2, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "同时再发一条应该冲突"}); r.Code != 409 {
		t.Fatalf("second pending %d", r.Code)
	}
	// 超管发起的不能自己审批
	if r := post(t, w.h.approveOverride, w.ops1, opv, map[string]any{}); r.Code != 403 {
		t.Fatalf("self approve %d", r.Code)
	}
	r = post(t, w.h.approveOverride, w.super1, opv, map[string]any{"note": "同意"})
	if r.Code != 200 || r.Body["status"] != "active" || r.Body["expires_at"] == nil {
		t.Fatalf("approve %d %s", r.Code, r.Raw)
	}
	g, f, ov, sg := w.storedGrade(t, s)
	if g != "preferred" || f != "normal" || !ov || sg.Override == nil || sg.FormulaGrade != GradeNormal || sg.Grade != GradePreferred {
		t.Fatalf("after approve %s %s %v %+v", g, f, ov, sg.Override)
	}
	if n := msgCount(t, w, s, 59); n != 1 {
		t.Fatalf("activate message %d", n)
	}
	rep, _ := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, sh)
	if rep.SellerGrade.Grade != GradePreferred || !rep.SellerGrade.Manual {
		t.Fatalf("public badge %+v", rep.SellerGrade)
	}
	r = call(t, w.h.myGrade, testfx.UserCtx(ctx, s), "/", nil, nil)
	if off := r.Body["official"].(map[string]any); off["grade"] != "preferred" || off["formula_grade"] != "normal" || off["override"] == nil {
		t.Fatalf("seller view %s", r.Raw[:min(len(r.Raw), 600)])
	}
	// 每日重算照常算公式，生效等级仍是调整后的
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	if g, f, _, _ := w.storedGrade(t, s); g != "preferred" || f != "normal" {
		t.Fatalf("daily keeps override %s %s", g, f)
	}
	r = call(t, w.h.adminGrades, w.ops1, "/?manual=true", nil, nil)
	if items := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["formula_grade"] != "normal" {
		t.Fatalf("admin manual filter %d %s", r.Code, r.Raw)
	}
	// 到期：把到期时间改到过去，任务回落到公式结果
	odb, _ := ids.Parse(ids.GradeOverride, oid)
	mustExec(t, w.trustWorld, `UPDATE seller_grade_overrides SET expires_at = $2 WHERE id = $1`, odb, now.Add(-time.Minute))
	if err := w.h.agg.GradeOverridesJob(ctx); err != nil {
		t.Fatal(err)
	}
	if g, _, ov, _ := w.storedGrade(t, s); g != "normal" || ov {
		t.Fatalf("after expiry %s %v", g, ov)
	}
	var st int16
	var reason string
	_ = w.h.d.DB.QueryRow(ctx, `SELECT status, end_reason FROM seller_grade_overrides WHERE id = $1`, odb).Scan(&st, &reason)
	if st != OverrideEnded || reason != "expired" || msgCount(t, w, s, 59) != 2 {
		t.Fatalf("expired row %d %s", st, reason)
	}
	var hg int16
	_ = w.h.d.DB.QueryRow(ctx, `SELECT grade FROM seller_grade_history WHERE seller_id = $1 AND grade_day = $2::date`, s, GradeDay(now)).Scan(&hg)
	if hg != 2 {
		t.Fatalf("history after expiry %d", hg)
	}

	// 撤销：调到观察再撤销
	r = post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "watch", "days": 7, "reason": "调查期间临时降为观察"})
	o2 := map[string]string{"id": r.Body["id"].(string)}
	post(t, w.h.approveOverride, w.super1, o2, map[string]any{})
	if g, _, _, _ := w.storedGrade(t, s); g != "watch" {
		t.Fatalf("watch override %s", g)
	}
	if r := post(t, w.h.revokeOverride, w.ops2, o2, map[string]any{}); r.Code != 400 {
		t.Fatalf("revoke without note %d", r.Code)
	}
	// 撤销限发起人或超管：别的运营不能一个人撤销
	if r := post(t, w.h.revokeOverride, w.ops2, o2, map[string]any{"note": "调查结束，撤销"}); r.Code != 403 {
		t.Fatalf("revoke by other operator %d", r.Code)
	}
	if r := post(t, w.h.revokeOverride, w.ops1, o2, map[string]any{"note": "调查结束，撤销"}); r.Code != 200 || r.Body["end_reason"] != "revoked" {
		t.Fatalf("revoke %d %s", r.Code, r.Raw)
	}
	if g, _, _, _ := w.storedGrade(t, s); g != "normal" {
		t.Fatalf("after revoke %s", g)
	}

	// 硬暂停：冻结后发起被拒；先发起、再冻结 → 审批时按实时数据拒绝；解冻后能批
	r = post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 3, "reason": "冻结前发起，审批时再判断"})
	o3 := map[string]string{"id": r.Body["id"].(string)}
	mustExec(t, w.trustWorld, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, s, enum.SellerFrozen)
	if r := post(t, w.h.approveOverride, w.super1, o3, map[string]any{}); r.Code != 409 {
		t.Fatalf("approve while frozen %d %s", r.Code, r.Raw)
	}
	post(t, w.h.rejectOverride, w.super1, o3, map[string]any{"note": "卖家已冻结，驳回"})
	if r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "冻结时调到观察也算调高"}); r.Code != 409 {
		t.Fatalf("request while frozen %d %s", r.Code, r.Raw)
	}
	mustExec(t, w.trustWorld, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, s, enum.SellerApproved)
	r = post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 3, "reason": "已解冻，按实时数据可以调"})
	if r.Code != 201 {
		t.Fatalf("request after unfreeze %d %s", r.Code, r.Raw)
	}
	o4 := map[string]string{"id": r.Body["id"].(string)}
	if r := post(t, w.h.approveOverride, w.super2, o4, map[string]any{}); r.Code != 200 {
		t.Fatalf("approve after unfreeze %d %s", r.Code, r.Raw)
	}
	// 生效中再被冻结：当次重算自动结束（硬规则），等级为暂停
	mustExec(t, w.trustWorld, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, s, enum.SellerFrozen)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	g, f, ov, _ = w.storedGrade(t, s)
	o4db, _ := ids.Parse(ids.GradeOverride, o4["id"])
	_ = w.h.d.DB.QueryRow(ctx, `SELECT status, end_reason FROM seller_grade_overrides WHERE id = $1`, o4db).Scan(&st, &reason)
	if g != "suspended" || f != "suspended" || ov || st != OverrideEnded || reason != "hard_rule" {
		t.Fatalf("hard rule end %s %s %v %d %s", g, f, ov, st, reason)
	}
	mustExec(t, w.trustWorld, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, s, enum.SellerApproved)

	// 违规观察：确认的 L3 处置 → 观察；不能调到正常
	mustExec(t, w.trustWorld, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action, status) VALUES ($1, 'metering_mismatch', 1, $2, 3, 2)`, ids.New(), s)
	if r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "normal", "days": 3, "reason": "违规导致的观察不能被人工调高"}); r.Code != 409 {
		t.Fatalf("violation watch raise %d %s", r.Code, r.Raw)
	}

	// 待审批 7 天作废
	s2, _, _ := w.newSeller(t, "relay32.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	r = post(t, w.h.requestOverride, w.ops1, map[string]string{"seller_id": ids.Format(ids.User, s2)}, map[string]any{"target_grade": "watch", "days": 3, "reason": "放着不批，七天后作废"})
	o5, _ := ids.Parse(ids.GradeOverride, r.Body["id"].(string))
	mustExec(t, w.trustWorld, `UPDATE seller_grade_overrides SET created_at = $2 WHERE id = $1`, o5, now.Add(-8*24*time.Hour))
	if err := w.h.agg.GradeOverridesJob(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.h.d.DB.QueryRow(ctx, `SELECT status, end_reason FROM seller_grade_overrides WHERE id = $1`, o5).Scan(&st, &reason)
	if st != OverrideVoid || reason != "lapsed" {
		t.Fatalf("lapse %d %s", st, reason)
	}

	// 详情：历史、调整记录、买家分散度、汇总
	r = call(t, w.h.adminGradeDetail, w.ops1, "/", spv, nil)
	if r.Code != 200 || len(r.Body["overrides"].([]any)) != 4 || len(r.Body["history"].([]any)) < 1 || r.Body["live"] == nil {
		t.Fatalf("detail %d %s", r.Code, r.Raw[:min(len(r.Raw), 800)])
	}
	r = call(t, w.h.adminGradeSummary, w.ops1, "/", nil, nil)
	if r.Code != 200 || r.Body["last_run"] == nil {
		t.Fatalf("summary %d %s", r.Code, r.Raw)
	}
	var audits int64
	_ = w.h.d.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'grade_override'`).Scan(&audits)
	if audits < 10 {
		t.Fatalf("override audits %d", audits)
	}
}

// 单卖家重算（更正后、审批时）写当天的 seller_grades，但不挡当天的每日全量重算。
func TestSingleRecomputeKeepsDailyRun(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	s, _, _ := w.newSeller(t, "relay41.example.com", 1000, 1000)
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	if r := post(t, w.h.adminRecomputeSeller, w.ops1, spv, map[string]any{}); r.Code != 200 {
		t.Fatalf("recompute one %d %s", r.Code, r.Raw)
	}
	mustExec(t, w.trustWorld, `DELETE FROM seller_grade_runs WHERE grade_day = $1::date`, GradeDay(w.now))
	n, _, err := w.h.agg.RecomputeGrades(ctx, false)
	if err != nil || n == 0 {
		t.Fatalf("daily run skipped after single recompute: %d %v", n, err)
	}
	if n, _, _ := w.h.agg.RecomputeGrades(ctx, false); n != 0 {
		t.Fatalf("second daily run should skip, got %d", n)
	}
}

// 取消只给发起人；撤销给发起人或超管；结束人记在 ended_by。
func TestOverrideCancelRevokePermission(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	s, _, _ := w.newSeller(t, "relay51.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "运营甲发起，运营乙不能取消"})
	o := map[string]string{"id": r.Body["id"].(string)}
	if r := post(t, w.h.cancelOverride, w.ops2, o, map[string]any{}); r.Code != 403 {
		t.Fatalf("cancel by other operator %d", r.Code)
	}
	if r := post(t, w.h.cancelOverride, w.super1, o, map[string]any{}); r.Code != 403 {
		t.Fatalf("cancel by super (should reject instead) %d", r.Code)
	}
	if r := post(t, w.h.cancelOverride, w.ops1, o, map[string]any{}); r.Code != 200 || r.Body["end_reason"] != "canceled" || r.Body["ended_by_name"] != "op81" {
		t.Fatalf("cancel by requester %d %s", r.Code, r.Raw)
	}
	// 超管可以撤销别人发起的
	r = post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "处罚性降级，超管可以撤销"})
	o = map[string]string{"id": r.Body["id"].(string)}
	if r := post(t, w.h.approveOverride, w.super1, o, map[string]any{}); r.Code != 200 {
		t.Fatalf("approve %d %s", r.Code, r.Raw)
	}
	if r := post(t, w.h.revokeOverride, w.ops2, o, map[string]any{"note": "运营乙想放回去"}); r.Code != 403 {
		t.Fatalf("revoke by other operator %d", r.Code)
	}
	if g, _, _, _ := w.storedGrade(t, s); g != "watch" {
		t.Fatalf("still watch %s", g)
	}
	if r := post(t, w.h.revokeOverride, w.super2, o, map[string]any{"note": "超管核实后撤销"}); r.Code != 200 || r.Body["ended_by_name"] != "su92" {
		t.Fatalf("revoke by super %d %s", r.Code, r.Raw)
	}
	if g, _, _, _ := w.storedGrade(t, s); g != "normal" {
		t.Fatalf("after revoke %s", g)
	}
}

// 违规处置已移出 30 天窗口、存库明细还没更新时，审批按实时明细写库，调整不会被当场按硬规则结束，也不会发两条矛盾的站内信。
func TestApproveUsesLiveMetrics(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	s, _, _ := w.newSeller(t, "relay52.example.com", 1000, 600) // 成功率 60% → 观察
	ev := ids.New()
	mustExec(t, w.trustWorld, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action, status, created_at) VALUES ($1, 'metering_mismatch', 1, $2, 3, 2, $3)`,
		ev, s, now.Add(-29*24*time.Hour))
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	if g, _, _, sg := w.storedGrade(t, s); g != "watch" || hardFloorOf(&sg) != 3 {
		t.Fatalf("start %s floor %d", g, hardFloorOf(&sg))
	}
	// 处置滑出窗口（每日重算还没跑）：实时结果仍是观察（成功率），但不再是违规观察
	mustExec(t, w.trustWorld, `UPDATE risk_events SET created_at = $2 WHERE id = $1`, ev, now.Add(-31*24*time.Hour))
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "normal", "days": 3, "reason": "违规处置已过窗口，临时调回正常"})
	if r.Code != 201 {
		t.Fatalf("request %d %s", r.Code, r.Raw)
	}
	o := map[string]string{"id": r.Body["id"].(string)}
	if r := post(t, w.h.approveOverride, w.super1, o, map[string]any{}); r.Code != 200 || r.Body["status"] != "active" {
		t.Fatalf("approve %d %s", r.Code, r.Raw)
	}
	g, f, ov, sg := w.storedGrade(t, s)
	if g != "normal" || f != "watch" || !ov || hardFloorOf(&sg) != 1 {
		t.Fatalf("after approve %s %s %v floor %d", g, f, ov, hardFloorOf(&sg))
	}
	if n := msgCount(t, w, s, 59); n != 1 {
		t.Fatalf("override messages %d (want only 已生效)", n)
	}
}

func hardFloorOf(g *SellerGrade) int16 { f, _ := hardFloor(g); return f }

// 每日重算前（存的 grade_day 还是昨天）到期回落，只写今天的历史行，不改昨天那一行。
func TestExpiryWritesTodayHistory(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	s, _, _ := w.newSeller(t, "relay53.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 3, "reason": "临时上调，验证到期不改昨天"})
	o := map[string]string{"id": r.Body["id"].(string)}
	if r := post(t, w.h.approveOverride, w.super1, o, map[string]any{}); r.Code != 200 {
		t.Fatalf("approve %d %s", r.Code, r.Raw)
	}
	// 模拟「昨天算的、今天还没跑每日重算」：历史行和 grade_day 都挪到昨天
	mustExec(t, w.trustWorld, `UPDATE seller_grade_history SET grade_day = grade_day - 1 WHERE seller_id = $1`, s)
	mustExec(t, w.trustWorld, `UPDATE seller_grades SET grade_day = grade_day - 1 WHERE seller_id = $1`, s)
	odb, _ := ids.Parse(ids.GradeOverride, o["id"])
	mustExec(t, w.trustWorld, `UPDATE seller_grade_overrides SET expires_at = $2 WHERE id = $1`, odb, now.Add(-time.Minute))
	if err := w.h.agg.GradeOverridesJob(ctx); err != nil {
		t.Fatal(err)
	}
	var yg int16
	var yov *int64
	if err := w.h.d.DB.QueryRow(ctx, `SELECT grade, override_id FROM seller_grade_history WHERE seller_id = $1 AND grade_day = $2::date - 1`, s, GradeDay(now)).
		Scan(&yg, &yov); err != nil {
		t.Fatal(err)
	}
	if yg != 1 || yov == nil {
		t.Fatalf("yesterday row changed: grade %d override %v", yg, yov)
	}
	var tg int16
	var tov *int64
	if err := w.h.d.DB.QueryRow(ctx, `SELECT grade, override_id FROM seller_grade_history WHERE seller_id = $1 AND grade_day = $2::date`, s, GradeDay(now)).
		Scan(&tg, &tov); err != nil {
		t.Fatal(err)
	}
	if tg != 2 || tov != nil {
		t.Fatalf("today row %d %v", tg, tov)
	}
}

// 到期任务与 SaveGrades 加锁顺序一致（先调整行、再等级行）。另一个事务按 SaveGrades 的顺序先锁住调整行时，
// 到期任务只能等在调整行上，不会先占住等级行；那个事务随后能拿到等级行，不会死锁。
func TestExpiryLockOrder(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	now := w.now
	s, _, _ := w.newSeller(t, "relay54.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	r := post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "preferred", "days": 3, "reason": "验证到期任务的加锁顺序"})
	o := map[string]string{"id": r.Body["id"].(string)}
	post(t, w.h.approveOverride, w.super1, o, map[string]any{})
	odb, _ := ids.Parse(ids.GradeOverride, o["id"])
	mustExec(t, w.trustWorld, `UPDATE seller_grade_overrides SET expires_at = $2 WHERE id = $1`, odb, now.Add(-time.Minute))

	tx, err := w.h.d.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM seller_grade_overrides WHERE seller_id = $1 AND status = 2 FOR UPDATE`, s); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- w.h.agg.GradeOverridesJob(ctx) }()
	// 等到期任务真的卡在锁上（最多 5 秒）
	for i := 0; i < 50; i++ {
		var n int
		_ = w.h.d.DB.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		if n > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// 卡在调整行上的到期任务不能已经占着等级表（否则就是反向加锁，会和每日重算死锁；数据库报死锁后靠重试才掩盖过去）
	var held int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
		WHERE c.relname = 'seller_grades' AND l.pid <> pg_backend_pid()`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("expiry job already holds seller_grades while waiting for the override row (%d locks)", held)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM seller_grades WHERE seller_id = $1 FOR UPDATE`, s); err != nil {
		t.Fatalf("grade row held by expiry job (lock order inverted): %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("job: %v", err)
	}
	if g, _, ov, _ := w.storedGrade(t, s); g != "normal" || ov {
		t.Fatalf("after expiry %s %v", g, ov)
	}
}

// 超管发起的人工调整、以及单管理员模式下运营发起的，发起即生效（记 approval.one_step）；硬规则照样在发起时拦。
func TestGradeOverrideOneStep(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	s, _, _ := w.newSeller(t, "relay95.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	spv := map[string]string{"seller_id": ids.Format(ids.User, s)}
	// 超管发起：即刻生效
	r := post(t, w.h.requestOverride, w.super1, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "超管发起的临时降级，发起即生效"})
	if r.Code != 201 || r.Body["status"] != "active" || r.Body["expires_at"] == nil {
		t.Fatalf("super one step %d %s", r.Code, r.Raw)
	}
	if g, _, ov, _ := w.storedGrade(t, s); g != "watch" || !ov {
		t.Fatalf("grade after one step %s %v", g, ov)
	}
	if n := msgCount(t, w, s, 59); n != 1 {
		t.Fatalf("activate message %d", n)
	}
	var n int64
	oid := r.Body["id"].(string)
	if err := w.h.d.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_type = 'grade_override' AND object_id = $1`, oid).
		Scan(&n); err != nil || n != 1 {
		t.Fatalf("one_step audit %d %v", n, err)
	}
	if r := post(t, w.h.revokeOverride, w.super1, map[string]string{"id": oid}, map[string]any{"note": "测试结束撤销"}); r.Code != 200 {
		t.Fatalf("revoke %d %s", r.Code, r.Raw)
	}
	// 单管理员模式：运营发起也即刻生效
	mustExec(t, w.trustWorld, `UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`)
	r = post(t, w.h.requestOverride, w.ops1, spv, map[string]any{"target_grade": "watch", "days": 3, "reason": "单管理员模式下运营发起，发起即生效"})
	if r.Code != 201 || r.Body["status"] != "active" {
		t.Fatalf("single admin one step %d %s", r.Code, r.Raw)
	}
	// 多人模式：运营发起的仍待超管审批
	mustExec(t, w.trustWorld, `UPDATE system_settings SET value = 'false' WHERE key = 'approval_single_admin'`)
	s2, _, _ := w.newSeller(t, "relay96.example.com", 1000, 1000)
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	r = post(t, w.h.requestOverride, w.ops1, map[string]string{"seller_id": ids.Format(ids.User, s2)}, map[string]any{"target_grade": "watch", "days": 3, "reason": "多人模式下运营发起，等超管审批"})
	if r.Code != 201 || r.Body["status"] != "pending" {
		t.Fatalf("multi staff pending %d %s", r.Code, r.Raw)
	}
}
