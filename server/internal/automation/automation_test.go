package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

var testRule = Define(Rule{Name: "test.auto", Version: 2, Label: "测试规则", Desc: "测试用的内置规则。"})
var testFund = Define(Rule{Name: "test.fund", Version: 1, Label: "测试资金类", Fund: true, Breaker: BreakerDisputeRefund, Adverse: true})

func user(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	id := ids.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, "1"+ids.Encode(id)); err != nil {
		t.Fatal(err)
	}
	return id
}

// 第 2 节第 1、2、4 条：审计带规则名 / 版本 / 依据、actor=system；内置规则一律内置（没有开关）；7 天 3 次后第 4 次转人工。
func TestDoneRepeatBuiltin(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	st := settings.New(pool)
	uid := user(t, pool)
	now := time.Now().UTC()

	if !Enabled(ctx, st, testRule) || !Enabled(ctx, nil, Rule{Name: "x"}) {
		t.Fatal("D84：规则一律内置，恒为执行")
	}
	// 在用户会话里发生的系统动作，审计仍记系统
	uctx := auth.WithUser(ctx, &auth.Session{SubjectID: uid})
	act := Action{Rule: testRule, ObjectType: "thing", ObjectID: "thg_1", RepeatKey: "k1", UserID: uid, Basis: map[string]any{"threshold": 3}}
	for i := 0; i < 3; i++ {
		info, err := Repeated(ctx, pool, st, testRule, "k1", now)
		if err != nil || info.Over() || info.Count != int64(i) {
			t.Fatalf("round %d info=%+v err=%v", i, info, err)
		}
		if _, err := Done(uctx, pool, act, now); err != nil {
			t.Fatal(err)
		}
	}
	info, err := Repeated(ctx, pool, st, testRule, "k1", now)
	if err != nil || !info.Over() || info.Count != 3 || info.Max != 3 || info.WindowDays != 7 {
		t.Fatalf("4th should escalate: %+v %v", info, err)
	}
	if err := Escalate(ctx, pool, act, info, now); err != nil {
		t.Fatal(err)
	}
	// 窗口外的不算
	if info, _ := Repeated(ctx, pool, st, testRule, "k1", now.Add(8*24*time.Hour)); info.Over() {
		t.Fatalf("outside window: %+v", info)
	}
	var at int16
	var actor *int64
	var rule string
	var ver int
	var basis []byte
	if err := pool.QueryRow(ctx, `SELECT actor_type, actor_id, auto_rule, auto_rule_version, auto_basis FROM audit_logs WHERE action = 'test.auto' LIMIT 1`).
		Scan(&at, &actor, &rule, &ver, &basis); err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	_ = json.Unmarshal(basis, &b)
	if at != enum.ActorSystem || actor != nil || rule != "test.auto" || ver != 2 || b["threshold"] != float64(3) || b["auto_action_id"] == nil {
		t.Fatalf("audit at=%d actor=%v rule=%s ver=%d basis=%s", at, actor, rule, ver, basis)
	}
	var esc int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE outcome = 2 AND repeat_key = 'k1'`).Scan(&esc); err != nil || esc != 1 {
		t.Fatalf("escalation rows %d %v", esc, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'automation.repeat_escalate' AND auto_rule = 'test.auto'`).Scan(&esc); err != nil || esc != 1 {
		t.Fatalf("escalation audit %d %v", esc, err)
	}
}

// 第 8 条：单日总额熔断，当天第一次超过写熔断记录与风控告警，其余转人工；第二天恢复。
func TestBreaker(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	st := settings.New(pool)
	uid := user(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE system_settings SET value = '1000' WHERE key = 'dispute_auto_refund_daily_total'`); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, clock.Shanghai).UTC() // 周二
	run := func(amount int64, at time.Time) bool {
		t.Helper()
		var ok bool
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			a := Action{Rule: testFund, ObjectType: "dispute", ObjectID: "dsp_" + ids.Encode(ids.New()), UserID: uid, Amount: amount}
			var err error
			if ok, err = Reserve(ctx, tx, st, a, at); err != nil || !ok {
				return err
			}
			_, err = Done(ctx, tx, a, at)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !run(600, now) || !run(400, now) {
		t.Fatal("within cap should pass")
	}
	if run(1, now) {
		t.Fatal("over cap should trip")
	}
	if run(0, now.Add(time.Minute)) {
		t.Fatal("tripped day stays manual")
	}
	var trips, alerts, tripped int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM auto_breaker_trips WHERE breaker_group = 'dispute_refund'`).Scan(&trips)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM risk_events WHERE rule_code = $1`, RuleBreakerTripped).Scan(&alerts)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE outcome = 3`).Scan(&tripped)
	if trips != 1 || alerts != 1 || tripped != 2 {
		t.Fatalf("trips=%d alerts=%d tripped=%d", trips, alerts, tripped)
	}
	bs, err := Breakers(ctx, pool, st, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bs {
		if b.Group == BreakerDisputeRefund && (!b.Tripped || b.Used != 1000 || b.Cap != 1000) {
			t.Fatalf("breaker state %+v", b)
		}
	}
	// 第二天（北京）自动恢复
	if !run(500, now.Add(24*time.Hour)) {
		t.Fatal("next day should pass")
	}
}

func call(t *testing.T, h httpx.HandlerFunc, ctx context.Context, method, path string, pv map[string]string, body any, out any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err, rec.Body.String())
		}
	}
	return rec.Code
}

// 第 9 条：对系统自动结论申请人工复核（只能对涉及本人的系统已办动作），人工结论覆盖并通知；规则清单只读汇总处理情况。
func TestReviewRequestsAndSummary(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	h := &handlers{d: &app.Deps{DB: pool, Settings: settings.New(pool)}}
	uid, other := user(t, pool), user(t, pool)
	var staff int64 = ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO staff (id, username, password_hash, role) VALUES ($1, 'st1', 'x', 1)`, staff); err != nil {
		t.Fatal(err)
	}
	aid, err := Done(ctx, pool, Action{Rule: testFund, ObjectType: "invoice", ObjectID: "inv_1", UserID: uid, Amount: 10}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	uctx := auth.WithUser(ctx, &auth.Session{SubjectID: uid})
	octx := auth.WithUser(ctx, &auth.Session{SubjectID: other})
	if c := call(t, h.createReview, octx, "POST", "/", nil, map[string]string{"object_type": "invoice", "object_id": "inv_1", "reason": "不是我的单子"}, nil); c != 404 {
		t.Fatalf("other user should 404, got %d", c)
	}
	// 有利的系统处理（规则没标 Adverse，如自动受理）不开放复核申请，也不出现在可申请列表里
	if _, err := Done(ctx, pool, Action{Rule: testRule, ObjectType: "trust_appeal", ObjectID: "ta_1", UserID: uid}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if c := call(t, h.createReview, uctx, "POST", "/", nil, map[string]string{"object_type": "trust_appeal", "object_id": "ta_1", "reason": "对受理申请复核"}, nil); c != 404 {
		t.Fatalf("favorable rule should 404, got %d", c)
	}
	var el struct{ Items []EligibleDTO }
	if c := call(t, h.myEligible, uctx, "GET", "/", nil, nil, &el); c != 200 || len(el.Items) != 1 || el.Items[0].ObjectID != "inv_1" || el.Items[0].RuleLabel != "测试资金类" {
		t.Fatalf("eligible %d %+v", c, el)
	}
	var rv ReviewDTO
	if c := call(t, h.createReview, uctx, "POST", "/", nil, map[string]string{"object_type": "invoice", "object_id": "inv_1", "reason": "发票是真的，请人工查"}, &rv); c != 201 {
		t.Fatalf("create %d", c)
	}
	if c := call(t, h.createReview, uctx, "POST", "/", nil, map[string]string{"object_type": "invoice", "object_id": "inv_1", "reason": "再申请一次试试"}, nil); c != 409 {
		t.Fatalf("duplicate %d", c)
	}
	if c := call(t, h.myEligible, uctx, "GET", "/", nil, nil, &el); c != 200 || len(el.Items) != 0 {
		t.Fatalf("eligible after apply %d %+v", c, el)
	}
	sctx := auth.WithStaff(ctx, &auth.Session{SubjectID: staff, Role: enum.RoleSuper})
	var done ReviewDTO
	if c := call(t, h.adminDecide, sctx, "POST", "/", map[string]string{"id": rv.ID}, map[string]string{"decision": "overturn", "conclusion": "人工核对发票为真，改判"}, &done); c != 200 || done.Status != "overturned" {
		t.Fatalf("decide %d %+v", c, done)
	}
	var msgs int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE user_id = $1`, uid).Scan(&msgs)
	if msgs != 2 {
		t.Fatalf("messages %d", msgs)
	}
	_ = aid
	var sum Summary
	if c := call(t, h.adminSummary, sctx, "GET", "/", nil, nil, &sum); c != 200 || len(sum.Breakers) != 3 {
		t.Fatalf("summary %d %+v", c, sum)
	}
	var fund *RuleSummary
	for i := range sum.Rules {
		if sum.Rules[i].Name == "test.fund" {
			fund = &sum.Rules[i]
		}
	}
	if fund == nil || fund.DoneToday != 1 || fund.Done7d != 1 || fund.LastAt == nil || !fund.Adverse {
		t.Fatalf("rule summary %+v", fund)
	}
}

// 不利结论的站内信统一带复核入口（正文 + 跳转预填）。
func TestWithReviewEntry(t *testing.T) {
	m := WithReviewEntry(notify.Message{Title: "发票已驳回", Body: "系统核对发票号不一致。", Target: "/x"}, "invoice", "inv_1")
	if m.Target != "/account?tab=auto-reviews&object_type=invoice&object_id=inv_1" || !strings.Contains(m.Body, "申请人工复核") {
		t.Fatalf("%+v", m)
	}
}

// 同一 repeatKey 的并发自动处理经 advisory lock 排队，后一个能看到前一个提交的次数。
func TestRepeatedSerialized(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	st := settings.New(pool)
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		if _, err := Done(ctx, pool, Action{Rule: testRule, ObjectType: "thing", ObjectID: "thg_s", RepeatKey: "ks"}, now); err != nil {
			t.Fatal(err)
		}
	}
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := Repeated(ctx, tx1, st, testRule, "ks", now); err != nil || info.Over() {
		t.Fatalf("tx1 %+v %v", info, err)
	}
	if _, err := Done(ctx, tx1, Action{Rule: testRule, ObjectType: "thing", ObjectID: "thg_s", RepeatKey: "ks"}, now); err != nil {
		t.Fatal(err)
	}
	got := make(chan RepeatInfo, 1)
	go func() {
		_ = db.InTx(ctx, pool, func(tx2 pgx.Tx) error {
			info, err := Repeated(ctx, tx2, st, testRule, "ks", now)
			if err != nil {
				t.Error(err)
			}
			got <- info
			return nil
		})
	}()
	select {
	case info := <-got:
		t.Fatalf("tx2 should wait for tx1, got %+v", info)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if info := <-got; !info.Over() || info.Count != 3 {
		t.Fatalf("tx2 should see 3 and be over: %+v", info)
	}
}
