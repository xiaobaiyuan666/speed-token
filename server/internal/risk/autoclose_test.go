package risk

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement/settletest"
	"speedtoken/server/migrations"
)

func evt(k *settletest.Kit, rule string, st, sid int64, action int16, created time.Time, evidence string) int64 {
	k.T.Helper()
	id := ids.New()
	k.Exec(`INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status, created_at) VALUES ($1, $2, $3, $4, $5, $6, 1, $7)`,
		id, rule, st, sid, evidence, action, created)
	return id
}

func evStatus(k *settletest.Kit, id int64) (int16, *string, *time.Time) {
	k.T.Helper()
	var st int16
	var rule *string
	var rep *time.Time
	if err := k.DB.QueryRow(k.Ctx, `SELECT status, auto_rule, auto_repeat_at FROM risk_events WHERE id = $1`, id).Scan(&st, &rule, &rep); err != nil {
		k.T.Fatal(err)
	}
	return st, rule, rep
}

// 仅记录类生成即归档；探针预算过了当天、Key 突增安静 1 小时（并已通知 Key 所有人）、DNS 变化后指纹抽检通过才关闭；
// 暂停挂牌类（质量类与认定类）在挂牌系统恢复或下架后关闭；同一对象 7 天第 4 次转人工。内置，没有开关。
func TestRiskAutoClose(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	u := k.User(0, "", true)

	rec := evt(k, riskcore.RuleSelfPurchase, int64(enum.SubjectUser), u, enum.RiskRecordOnly, now, `{}`)
	pbOld := evt(k, "probe_budget_exceeded", int64(enum.SubjectListing), 11, enum.RiskAlert, now.Add(-30*time.Hour), `{}`)
	pbToday := evt(k, "probe_budget_exceeded", int64(enum.SubjectListing), 12, enum.RiskAlert, now.Add(-time.Minute), `{}`)
	key := testfx.APIKey(t, k.DB, u, "生产", 1, nil, nil)
	ks := evt(k, RuleKeySpikeCode, int64(enum.SubjectKey), key, enum.RiskAlert, now.Add(-2*time.Hour), `{}`)
	other := evt(k, "related_party", int64(enum.SubjectUser), u, enum.RiskPauseSettlement, now, `{}`)

	// 暂停挂牌类：挂牌被系统恢复；认定类（指纹）同样关闭
	testfx.Model(t, k.DB, "m-auto", "v", 1, 1, 1)
	aid := testfx.Asset(t, k.DB, u, "资产", "relay-auto.example.com", false)
	lid, _ := testfx.Listing(t, k.DB, aid, testfx.ListingOpt{Model: "m-auto", PriceIn: 1_000_000, PriceOut: 2_000_000})
	low := evt(k, "low_success", int64(enum.SubjectListing), lid, enum.RiskPauseListing, now.Add(-time.Hour), `{}`)
	fp := evt(k, "fingerprint_mismatch", int64(enum.SubjectListing), lid, enum.RiskPauseListing, now.Add(-time.Hour), `{}`)
	k.Exec(`INSERT INTO audit_logs (id, actor_type, action, object_type, object_id, created_at) VALUES ($1, 3, 'listing.system_resume', 'listing', $2, $3)`,
		ids.New(), ids.Format(ids.Listing, lid), now.Add(-time.Minute))

	// DNS 变化：之后有一次通过的指纹抽检
	dns := evt(k, "dns_change", int64(enum.SubjectListing), lid, enum.RiskAlert, now.Add(-3*time.Hour), `{}`)

	// 待办口径：告警类只通知、关联交易在业务队列，都不算
	var needs int64
	_ = k.DB.QueryRow(k.Ctx, `SELECT count(*) FROM risk_events WHERE `+riskcore.NeedsHumanSQL()).Scan(&needs)
	if needs != 2 { // low_success、fingerprint
		t.Fatalf("needs human %d", needs)
	}

	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, finished_at, created_at, updated_at)
		VALUES ($1, $2, 2, 4, 3, 1, $3, $3, $3)`, ids.New(), lid, now.Add(-time.Hour))

	res, err := r.AutoClose(k.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Archived != 1 || res.Recovered != 3 || res.Lifted != 2 || res.Notified != 1 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range []struct {
		id   int64
		want int16
		rule string
	}{{rec, enum.RiskDismissed, "risk.record_only_archive"}, {pbOld, enum.RiskDismissed, "risk.alert_recovered"}, {pbToday, enum.RiskPending, ""},
		{ks, enum.RiskDismissed, "risk.alert_recovered"}, {other, enum.RiskPending, ""}, {low, enum.RiskDismissed, "risk.pause_lifted"},
		{fp, enum.RiskDismissed, "risk.pause_lifted"}, {dns, enum.RiskDismissed, "risk.alert_recovered"}} {
		st, rule, _ := evStatus(k, c.id)
		got := ""
		if rule != nil {
			got = *rule
		}
		if st != c.want || got != c.rule {
			t.Fatalf("event %d status=%d rule=%s want %d %s", c.id, st, got, c.want, c.rule)
		}
	}
	// Key 突增：关闭前已给 Key 所有人发站内信
	if n := k.Int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 65`, u); n != 1 {
		t.Fatalf("key spike notice %d", n)
	}
	// 审计：actor=system + 规则 + 依据
	if n := k.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'risk_event.auto_close' AND actor_type = 3 AND auto_rule IS NOT NULL AND auto_basis ? 'recovered'`); n != 5 {
		t.Fatalf("audit rows %d", n)
	}

	// 反复出现：同一挂牌探针预算 7 天内已自动关闭 3 次，第 4 次转人工
	for i := 0; i < 3; i++ {
		evt(k, "probe_budget_exceeded", int64(enum.SubjectListing), 99, enum.RiskAlert, now.Add(-time.Duration(30+i)*time.Hour), `{}`)
	}
	if res, err := r.AutoClose(k.Ctx); err != nil || res.Recovered != 3 {
		t.Fatalf("three closes %+v %v", res, err)
	}
	fourth := evt(k, "probe_budget_exceeded", int64(enum.SubjectListing), 99, enum.RiskAlert, now.Add(-40*time.Hour), `{}`)
	if res, err := r.AutoClose(k.Ctx); err != nil || res.Repeated != 1 {
		t.Fatalf("fourth %+v %v", res, err)
	}
	if st, _, rep := evStatus(k, fourth); st != enum.RiskPending || rep == nil {
		t.Fatalf("fourth should stay pending with repeat mark: %d %v", st, rep)
	}
	_ = k.DB.QueryRow(k.Ctx, `SELECT count(*) FROM risk_events WHERE `+riskcore.NeedsHumanSQL()).Scan(&needs)
	if needs != 1 { // 只剩 fourth（反复出现）；pbToday 是告警类不算，related_party 在业务队列，暂停类已关闭
		t.Fatalf("needs human after repeat %d", needs)
	}
	// 管理端列表带「系统自动」规则名与只看需人判断
	sctx := auth.WithStaff(context.Background(), &auth.Session{SubjectID: 1, Role: enum.RoleSuper})
	req := httptest.NewRequest("GET", "/api/admin/risk-events?status=pending&human=true", nil).WithContext(sctx)
	rr := httptest.NewRecorder()
	httpx.Handle(r.handleAdminEvents).ServeHTTP(rr, req)
	var out struct {
		Items []EventDTO `json:"items"`
		Total int64      `json:"total"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || rr.Code != 200 || out.Total != 1 {
		t.Fatalf("human list %d %s", rr.Code, rr.Body)
	}
	req = httptest.NewRequest("GET", "/api/admin/risk-events?status=dismissed", nil).WithContext(sctx)
	rr = httptest.NewRecorder()
	httpx.Handle(r.handleAdminEvents).ServeHTTP(rr, req)
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if len(out.Items) == 0 || out.Items[0].AutoRuleLabel == nil {
		t.Fatalf("auto label missing %s", rr.Body)
	}
}

// 无成交的疑似关联只进观察、不进待办；出现成交即升为待确认（内置，没有开关）。
func TestSuspectWatchQueue(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a, b, c := k.User(0, "", true), k.User(0, "", true), k.User(0, "", false)
	pair := func(x, y int64) int64 {
		if x > y {
			x, y = y, x
		}
		id := ids.New()
		k.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status) VALUES ($1, $2, $3, 60, 1)`, id, x, y)
		return id
	}
	pair(a, c)
	pair(b, c)
	k.Deal(a, c, 5_000_000, k.Clk.Now().Add(-time.Hour))   // a 卖给 c：5 元，不到门槛（默认 500 元）→ 观察
	k.Deal(b, c, 600_000_000, k.Clk.Now().Add(-time.Hour)) // b 卖给 c：600 元，到门槛 → 待确认
	sctx := auth.WithStaff(context.Background(), &auth.Session{SubjectID: 1, Role: enum.RoleSuper})
	list := func(q string) []SuspectDTO {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/admin/account-suspects?"+q, nil).WithContext(sctx)
		rr := httptest.NewRecorder()
		httpx.Handle(r.handleSuspects).ServeHTTP(rr, req)
		var out struct {
			Items []SuspectDTO `json:"items"`
		}
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("%s %d %s", q, rr.Code, rr.Body)
		}
		return out.Items
	}
	conf := list("status=pending&queue=confirm")
	if len(conf) != 1 || !conf[0].ADealsWithB || conf[0].TradeMicros != 600_000_000 || conf[0].Watch {
		t.Fatalf("confirm queue %+v", conf)
	}
	watch := list("status=pending&queue=watch")
	if len(watch) != 1 || watch[0].TradeMicros != 5_000_000 || !watch[0].ADealsWithB || !watch[0].Watch {
		t.Fatalf("watch queue %+v", watch)
	}
	if n := k.Int64(`SELECT count(*) FROM account_suspects a WHERE ` + SuspectNeedsHumanSQL(DefaultSuspectReviewMinAmount)); n != 1 {
		t.Fatalf("todo count %d", n)
	}
}

// 对倒（wash_trade）虽是仅记录类，但它是卖家升优选拦截的依据，不自动归档、留在需人判断的待办里。
func TestRiskAutoCloseKeepsWashTrade(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	u := k.User(0, "", true)
	wash := evt(k, riskcore.RuleWashTrade, int64(enum.SubjectUser), u, enum.RiskRecordOnly, now, `{}`)
	self := evt(k, riskcore.RuleSelfPurchase, int64(enum.SubjectUser), u, enum.RiskRecordOnly, now, `{}`)
	res, err := r.AutoClose(k.Ctx)
	if err != nil || res.Archived != 1 {
		t.Fatalf("archive %+v %v", res, err)
	}
	if st, rule, _ := evStatus(k, wash); st != enum.RiskPending || rule != nil {
		t.Fatalf("wash trade should stay pending: %d %v", st, rule)
	}
	if st, _, _ := evStatus(k, self); st != enum.RiskDismissed {
		t.Fatalf("self purchase should be archived: %d", st)
	}
	if n := k.Int64(`SELECT count(*) FROM risk_events WHERE ` + riskcore.NeedsHumanSQL()); n != 1 {
		t.Fatalf("wash trade should count as needs human, got %d", n)
	}
}

// 关联交易与集中度事件跟着业务结论关闭、每日核对不平在之后核对已平时关闭（不计反复出现）；
// 告警类只通知：熔断告警到北京时间次日关闭、其余满 7 天关闭；疑似重复退回与持续不平的核对事件留给财务。
func TestRiskAutoCloseSyncedAndNotified(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	seller := k.User(0, "", true)
	buyer := k.User(0, "", false)

	// 关联线索：已排除的关闭（已解除），待处理的不动
	link, err := riskcore.UpsertLink(k.Ctx, k.DB, buyer, seller, riskcore.Match{Signal: enum.RelPayoutAcct, Detail: "同一收款账户"})
	if err != nil {
		t.Fatal(err)
	}
	linkExt := ids.Format(ids.RelatedParty, link.ID)
	rpDone := evt(k, riskcore.RuleRelatedParty, int64(enum.SubjectUser), seller, enum.RiskPauseSettlement, now, `{"link_id":"`+linkExt+`"}`)
	other := k.User(0, "", false)
	link2, _ := riskcore.UpsertLink(k.Ctx, k.DB, other, seller, riskcore.Match{Signal: enum.RelPayoutAcct, Detail: "同一收款账户"})
	rpOpen := evt(k, riskcore.RuleRelatedParty, int64(enum.SubjectUser), seller, enum.RiskPauseSettlement, now, `{"link_id":"`+ids.Format(ids.RelatedParty, link2.ID)+`"}`)
	k.Exec(`UPDATE related_party_links SET status = 3 WHERE id = $1`, link.ID)

	// 集中度：对账单已复核放行的关闭；还没复核的不动
	stDone, stOpen := ids.New(), ids.New()
	k.Exec(`INSERT INTO statements (id, statement_no, seller_id, period_start, period_end, payable_amount, status, concentration_reviewed_at)
		VALUES ($1, 'ST-A', $3, '2026-10-01', '2026-10-31', 0, 2, now()), ($2, 'ST-B', $3, '2026-09-01', '2026-09-30', 0, 2, NULL)`, stDone, stOpen, seller)
	ccDone := evt(k, riskcore.RuleConcentration, int64(enum.SubjectUser), seller, enum.RiskPauseSettlement, now, `{"statement_id":"`+ids.Format(ids.Statement, stDone)+`"}`)
	ccOpen := evt(k, riskcore.RuleConcentration, int64(enum.SubjectUser), seller, enum.RiskPauseSettlement, now, `{"statement_id":"`+ids.Format(ids.Statement, stOpen)+`"}`)

	// 每日核对不平：之后最近一次核对已平 → 关闭
	acct := evt(k, "acct_invariant", int64(enum.SubjectUser), seller, enum.RiskAlert, now.Add(-2*time.Hour), `{}`)
	k.Exec(`INSERT INTO acct_days (day, cutoff, partial, vouchers, lines, debit, credit, source_rows, generated_at, check_ok, checked_at)
		VALUES ('2026-10-01', now(), false, 0, 0, 0, 0, 0, now(), true, $1)`, now.Add(-time.Hour))

	// 告警类：熔断告警昨天的关闭、今天的不关；其余满 7 天关闭；疑似重复退回满 7 天也不关
	brkOld := evt(k, "auto_breaker_tripped", int64(enum.SubjectUser), buyer, enum.RiskAlert, now.Add(-30*time.Hour), `{}`)
	brkNew := evt(k, "auto_breaker_tripped", int64(enum.SubjectUser), buyer, enum.RiskAlert, now.Add(-time.Minute), `{}`)
	oldAlert := evt(k, "buyer_overspend", int64(enum.SubjectUser), buyer, enum.RiskAlert, now.Add(-8*24*time.Hour), `{}`)
	newAlert := evt(k, "egress_denied", int64(enum.SubjectUser), buyer, enum.RiskAlert, now.Add(-24*time.Hour), `{}`)
	dbl := evt(k, riskcore.RuleDoubleReturn, int64(enum.SubjectUser), buyer, enum.RiskAlert, now.Add(-8*24*time.Hour), `{}`)

	// 待办口径：关联、集中度、告警类都不算
	if n := k.Int64(`SELECT count(*) FROM risk_events WHERE ` + riskcore.OpsNeedsHumanSQL()); n != 0 {
		t.Fatalf("ops needs human %d", n)
	}
	res, err := r.AutoClose(k.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Synced != 3 || res.Notice != 2 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range []struct {
		id   int64
		want int16
	}{{rpDone, enum.RiskDismissed}, {rpOpen, enum.RiskPending}, {ccDone, enum.RiskDismissed}, {ccOpen, enum.RiskPending},
		{acct, enum.RiskDismissed}, {brkOld, enum.RiskDismissed}, {brkNew, enum.RiskPending}, {oldAlert, enum.RiskDismissed},
		{newAlert, enum.RiskPending}, {dbl, enum.RiskPending}} {
		if st, _, _ := evStatus(k, c.id); st != c.want {
			t.Fatalf("event %d status %d want %d", c.id, st, c.want)
		}
	}
	// 关联线索确认 → 事件记已确认
	k.Exec(`UPDATE related_party_links SET status = 2 WHERE id = $1`, link2.ID)
	if res, err := r.AutoClose(k.Ctx); err != nil || res.Synced != 1 {
		t.Fatalf("confirm sync %+v %v", res, err)
	}
	if st, rule, _ := evStatus(k, rpOpen); st != enum.RiskConfirmed || rule == nil || *rule != "risk.queue_synced" {
		t.Fatalf("confirmed link event %d %v", st, rule)
	}
	// 核对又不平：新的事件留着（最近一次核对不平）
	k.Exec(`UPDATE acct_days SET check_ok = false, checked_at = $1`, now.Add(time.Minute))
	acct2 := evt(k, "acct_invariant", int64(enum.SubjectUser), seller, enum.RiskAlert, now, `{}`)
	if _, err := r.AutoClose(k.Ctx); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := evStatus(k, acct2); st != enum.RiskPending {
		t.Fatalf("still unbalanced should stay %d", st)
	}
}

// 一次性迁移（20261202000701_risk_builtin）：单管理员模式开着时，存量的待复核中间状态退回或关闭；关着时不动。
func TestRiskBuiltinMigration(t *testing.T) {
	k := settletest.New(t)
	seller := k.User(0, "", true)
	buyer := k.User(0, "", false)
	k.Exec(`INSERT INTO staff (id, username, password_hash, role, display_name) VALUES (41, 'fin41', 'x', 2, '财务甲')`)
	link, err := riskcore.UpsertLink(k.Ctx, k.DB, buyer, seller, riskcore.Match{Signal: enum.RelPayoutAcct, Detail: "同一收款账户"})
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE related_party_links SET pending_action = 1, applicant_id = 41, requested_at = now(), requested_note = '确认' WHERE id = $1`, link.ID)
	k.Exec(`INSERT INTO system_settings (key, value, description) VALUES ('mig_test_key', 'false', 't')`)
	k.Exec(`INSERT INTO setting_change_requests (id, key, old_value, new_value, reason, requested_by) VALUES ($1, 'mig_test_key', 'false', 'true', 'x', 41)`, ids.New())
	run := func() {
		t.Helper()
		src, err := migrations.FS.ReadFile("archive/20261202000701_risk_builtin.sql")
		if err != nil {
			t.Fatal(err)
		}
		tx, err := k.DB.Begin(k.Ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(k.Ctx, string(src)); err != nil {
			_ = tx.Rollback(k.Ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(k.Ctx); err != nil {
			t.Fatal(err)
		}
	}
	// 单管理员模式关着（测试默认）：不动
	run()
	if n := k.Int64(`SELECT count(*) FROM related_party_links WHERE pending_action IS NOT NULL`); n != 1 {
		t.Fatalf("off: link pending %d", n)
	}
	k.Exec(`UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`)
	run()
	if n := k.Int64(`SELECT count(*) FROM related_party_links WHERE id = $1 AND status = 1 AND pending_action IS NULL AND applicant_id IS NULL AND requested_note = '确认'`, link.ID); n != 1 {
		t.Fatal("pending link should go back to leads, keeping the note")
	}
	if n := k.Int64(`SELECT count(*) FROM setting_change_requests WHERE status = 3 AND reviewed_by = requested_by`); n != 1 {
		t.Fatalf("setting change closed %d", n)
	}
	// 员工通知新类别 alert 写得进去
	k.Exec(`INSERT INTO staff_notifications (id, staff_id, kind, title, dedupe_key) VALUES ($1, 41, 'alert', '风控告警', 'alert:x')`, ids.New())
}

// 系统重测恢复（asset.ResumeAfterVerification，含指纹、附加量暂停通过后的恢复）写的审计动作是
// listing.resume_after_verify（不是 listing.system_resume）；暂停类风控事件必须照样自动关闭，
// 否则「暂停待复核」的事件会永远留在风控待办里。
func TestRiskAutoCloseAfterVerifyResume(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	u := k.User(0, "", true)
	testfx.Model(t, k.DB, "m-rv", "v", 1, 1, 1)
	aid := testfx.Asset(t, k.DB, u, "资产", "relay-rv.example.com", false)
	lid, _ := testfx.Listing(t, k.DB, aid, testfx.ListingOpt{Model: "m-rv", PriceIn: 1_000_000, PriceOut: 2_000_000})
	ev := evt(k, "fingerprint_gray", int64(enum.SubjectListing), lid, enum.RiskPauseListing, now.Add(-time.Hour), `{}`)
	k.Exec(`INSERT INTO audit_logs (id, actor_type, action, object_type, object_id, created_at) VALUES ($1, 3, 'listing.resume_after_verify', 'listing', $2, $3)`,
		ids.New(), ids.Format(ids.Listing, lid), now.Add(-time.Minute))
	res, err := r.AutoClose(k.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Lifted != 1 {
		t.Fatalf("lifted %d", res.Lifted)
	}
	if st, _, _ := evStatus(k, ev); st != enum.RiskDismissed {
		t.Fatalf("event status %d (must auto-close after system retest resume)", st)
	}
}

// 30 天没有新的关联信号的待确认疑似关联自动失效（status=4）；有近期信号的保留。
func TestSuspectStaleExpires(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	a, b, c := k.User(0, "", true), k.User(0, "", true), k.User(0, "", true)
	stale, fresh := ids.New(), ids.New()
	k.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status, updated_at) VALUES ($1, $2, $3, 60, 1, $4)`,
		stale, a, b, now.AddDate(0, 0, -31))
	k.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status, updated_at) VALUES ($1, $2, $3, 60, 1, $4)`,
		fresh, a, c, now.AddDate(0, 0, -29))
	n, err := r.ExpireStaleSuspects(k.Ctx, now)
	if err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	var st int16
	var note *string
	if err := k.DB.QueryRow(k.Ctx, `SELECT status, decision_note FROM account_suspects WHERE id = $1`, stale).Scan(&st, &note); err != nil {
		t.Fatal(err)
	}
	if st != acctgroup.SuspectExpired || note == nil || *note != acctgroup.ExpiredStale {
		t.Fatalf("stale %d %v", st, note)
	}
	if err := k.DB.QueryRow(k.Ctx, `SELECT status FROM account_suspects WHERE id = $1`, fresh).Scan(&st); err != nil || st != 1 {
		t.Fatalf("fresh %d %v", st, err)
	}
}
