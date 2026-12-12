package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 管理端减负（2026-11-25）：单管理员模式下「有新待办」只推群机器人、不写铃铛；核对不平、已超期照常写；
// 某类待办清零时该类未读的「有新待办」「已超期」自动标为已读（核对不平不动；记录不删）。
func TestStaffNotifyTodoSingleAdminAndClear(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	n := &staffNotifier{h: f.h}
	persist := func(notes []staffNote) {
		t.Helper()
		for _, x := range notes {
			if _, err := n.save(bg, x, f.now); err != nil {
				t.Fatal(err)
			}
		}
	}
	type row struct {
		kind, dedupe string
		read         bool
	}
	rowsOf := func() []row {
		t.Helper()
		rs, err := p.Query(bg, `SELECT kind, dedupe_key, read_at IS NOT NULL FROM staff_notifications WHERE staff_id = $1 ORDER BY dedupe_key`, sup)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.kind, &r.dedupe, &r.read); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	due := f.now.Add(-time.Hour)
	// 第一次只记基线
	notes, err := n.todoNotes(bg, sup, []AdminTodo{{Type: "listing_reviews", Count: 1, Target: "/admin/reviews"}}, true)
	if err != nil || len(notes) != 0 {
		t.Fatalf("baseline %v %+v", err, notes)
	}
	// 单管理员：新待办只推不写；核对不平与超期照常写
	notes, err = n.todoNotes(bg, sup, []AdminTodo{
		{Type: "listing_reviews", Count: 2, Target: "/admin/reviews", Overdue: true, DueAt: &due},
		{Type: "invariant_mismatches", Count: 1, Target: "/admin/accounting"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var push, write int
	for _, x := range notes {
		if x.pushOnly {
			push++
			if x.kind != "new_todo" {
				t.Fatalf("only new_todo is push-only %+v", x)
			}
		} else {
			write++
		}
	}
	if push != 1 || write != 2 {
		t.Fatalf("single admin notes %+v", notes)
	}
	persist(notes)
	if rs := rowsOf(); len(rs) != 2 || rs[0].kind != "mismatch" || rs[1].kind != "overdue" { // 按去重键排序：new: 在 overdue: 前
		t.Fatalf("rows %+v", rs)
	}
	// 多人模式：新待办照常写铃铛
	notes, err = n.todoNotes(bg, sup, []AdminTodo{
		{Type: "listing_reviews", Count: 3, Target: "/admin/reviews", Overdue: true, DueAt: &due},
		{Type: "invariant_mismatches", Count: 1, Target: "/admin/accounting"},
		{Type: "kyc_reviews", Count: 1, Target: "/admin/kyc"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	persist(notes)
	if rs := rowsOf(); len(rs) != 4 {
		t.Fatalf("multi admin rows %+v", rs)
	}
	// 上架审核清零（从列表消失）、实名审核件数变 0 → 两类的新待办与超期自动已读；核对不平仍未读
	if _, err := n.todoNotes(bg, sup, []AdminTodo{
		{Type: "kyc_reviews", Count: 0, Target: "/admin/kyc"},
		{Type: "invariant_mismatches", Count: 1, Target: "/admin/accounting"},
	}, false); err != nil {
		t.Fatal(err)
	}
	rs := rowsOf()
	if len(rs) != 4 {
		t.Fatalf("records must not be deleted %+v", rs)
	}
	for _, r := range rs {
		if want := r.kind != "mismatch"; r.read != want {
			t.Fatalf("read state %+v", rs)
		}
	}
	// 上线前留下的未读「有新待办」：该类件数早已是 0（不是这次才变 0）也要标为已读；凭证导出包等其他通知不动
	for _, k := range []struct{ kind, dedupe string }{
		{"new_todo", "new:kyc_reviews:5:202611010000"},
		{"new_todo", "new:withdrawals:2:202611010000"},
		{"new_todo", "acct_month:2026-10:x"},
	} {
		if _, err := p.Exec(bg, `INSERT INTO staff_notifications (id, staff_id, kind, title, dedupe_key) VALUES ($1, $2, $3, '有新待办', $4)`,
			ids.New(), sup, k.kind, k.dedupe); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.todoNotes(bg, sup, []AdminTodo{
		{Type: "kyc_reviews", Count: 0, Target: "/admin/kyc"},
		{Type: "invariant_mismatches", Count: 1, Target: "/admin/accounting"},
	}, false); err != nil {
		t.Fatal(err)
	}
	for _, r := range rowsOf() {
		if want := r.kind != "mismatch" && r.dedupe != "acct_month:2026-10:x"; r.read != want {
			t.Fatalf("backlog read state %+v", rowsOf())
		}
	}
}

// 「被复核」只在复核人不是发起人时通知：单管理员一步生效（复核人 = 发起人）的不通知，另一人处理的照常通知。
func TestStaffNotifyReviewedSkipsSelf(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	dbtest.SingleAdmin(t, p, true)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	self, other := ids.New(), ids.New()
	for _, x := range []struct{ id, applicant, reviewer int64 }{{self, sup, sup}, {other, fin, sup}} {
		if _, err := p.Exec(bg, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, reviewer_id, status, created_at, decided_at)
			VALUES ($1, 1, $2, 1, 100000, '测试', $3, $4, $5, $6, $6)`, x.id, f.buyer, x.applicant, x.reviewer, enum.ApprovalApproved, f.now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// 采购单：自己提交、自己退回不通知；别人退回照常
	po1 := insertPO(t, f, sup, enum.PODraft, 1_000_000)
	poEvent(t, f, po1, "returned", sup, f.now.Add(-time.Hour))
	po2 := insertPO(t, f, fin, enum.PODraft, 1_000_000)
	poEvent(t, f, po2, "returned", sup, f.now.Add(-time.Hour))
	// 付款登记：同一人登记并复核不通知
	if _, err := p.Exec(bg, `INSERT INTO po_payments (id, po_id, batch_no, kind, amount, status, registered_by, registered_at, reviewed_by, reviewed_at)
		VALUES ($1, $2, 9, 1, 1000000, $3, $4, $5, $4, $5)`, ids.New(), insertPO(t, f, sup, enum.POActive, 1_000_000), enum.POPayPlanned, sup, f.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	n := &staffNotifier{h: f.h}
	notes, err := n.reviewedNotes(bg, f.now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, x := range notes {
		got[x.title] = x.staff
		if x.staff == sup {
			t.Fatalf("self-reviewed must not notify %+v", x)
		}
	}
	if got["你发起的调账单已通过"] != fin || got["你发起的采购单被退回草稿"] != fin || len(notes) != 2 {
		t.Fatalf("notes %+v", notes)
	}
}

// 风控告警同一规则同一小时合并为一条；件数变多时更新这一条并重新置为未读；改版前按单条通知过的事件不再计入。
func TestStaffNotifyAlertAggregate(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	staff := []staffMember{{id: ops, role: enum.RoleOperator}}
	n := &staffNotifier{h: f.h}
	hour := f.now.Add(-3 * time.Hour).Truncate(time.Hour)
	add := func(rule string, subject int16, at time.Time) int64 {
		t.Helper()
		id := ids.New()
		if _, err := p.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status, created_at)
			VALUES ($1, $2, $3, $4, '{}', $5, $6, $7)`, id, rule, subject, ids.New(), enum.RiskAlert, enum.RiskPending, at); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := 0; i < 3; i++ {
		add("verification_failed_listed", enum.SubjectListing, hour.Add(time.Duration(10+i)*time.Minute))
	}
	// 另一小时的同规则单独一条；已按旧口径（alert:<事件号>）通知过的不再提醒
	old := add("verification_failed_listed", enum.SubjectListing, hour.Add(-2*time.Hour))
	if _, err := p.Exec(bg, `INSERT INTO staff_notifications (id, staff_id, kind, title, dedupe_key) VALUES ($1, $2, 'alert', '风控告警：verification_failed_listed', $3)`,
		ids.New(), ops, "alert:"+ids.Format(ids.RiskEvent, old)); err != nil {
		t.Fatal(err)
	}
	single := add("engine_cost_mismatch", enum.SubjectListing, hour.Add(5*time.Minute))
	notes, err := n.alertNotes(bg, staff, f.now)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]staffNote{}
	for _, x := range notes {
		byKey[x.dedupe] = x
	}
	key := "alert:verification_failed_listed:" + hour.UTC().Format("2006010215")
	g, ok := byKey[key]
	if len(notes) != 2 || !ok || g.title != "风控告警：在售挂牌检测未通过 · 3 个挂牌" ||
		g.target != "/admin/risk?tab=events&rule_code=verification_failed_listed&human=false&status=pending" ||
		g.body != "仅提醒，无需处理；情况恢复或满 7 天后自动关闭" {
		t.Fatalf("aggregate notes %+v", notes)
	}
	one := byKey["alert:engine_cost_mismatch:"+hour.UTC().Format("2006010215")]
	if one.title != "风控告警：计费金额与挂牌价不一致" || one.target != "/admin/risk?tab=events&id="+ids.Format(ids.RiskEvent, single) {
		t.Fatalf("single note %+v", one)
	}
	if ins, err := n.save(bg, g, f.now); err != nil || !ins {
		t.Fatalf("first save %v %v", ins, err)
	}
	if _, err := p.Exec(bg, `UPDATE staff_notifications SET read_at = now() WHERE staff_id = $1 AND dedupe_key = $2`, ops, key); err != nil {
		t.Fatal(err)
	}
	// 同一小时又来一条 → 同一条通知更新为 4 个挂牌、重新未读，不算新写入（不再推群机器人）
	add("verification_failed_listed", enum.SubjectListing, hour.Add(30*time.Minute))
	notes, err = n.alertNotes(bg, staff, f.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range notes {
		if x.dedupe != key {
			continue
		}
		if ins, err := n.save(bg, x, f.now); err != nil || ins {
			t.Fatalf("refresh save %v %v", ins, err)
		}
		// 内容没变时什么都不做
		if ins, err := n.save(bg, x, f.now); err != nil || ins {
			t.Fatalf("same save %v %v", ins, err)
		}
	}
	var c int64
	var title string
	var unread bool
	var at time.Time
	if err := p.QueryRow(bg, `SELECT count(*) OVER (), title, read_at IS NULL, created_at FROM staff_notifications WHERE staff_id = $1 AND dedupe_key = $2`, ops, key).Scan(&c, &title, &unread, &at); err != nil {
		t.Fatal(err)
	}
	if c != 1 || title != "风控告警：在售挂牌检测未通过 · 4 个挂牌" || !unread {
		t.Fatalf("refreshed %d %s %v", c, title, unread)
	}
	// 件数变多重新未读时，时间挪到本次（铃铛按时间倒序，要排到最前）
	later := f.now.Add(10 * time.Minute)
	g4 := byKeyOf(t, n, staff, f.now)[key]
	if _, err := p.Exec(bg, `UPDATE staff_notifications SET read_at = now() WHERE staff_id = $1 AND dedupe_key = $2`, ops, key); err != nil {
		t.Fatal(err)
	}
	add("verification_failed_listed", enum.SubjectListing, hour.Add(40*time.Minute))
	g5 := byKeyOf(t, n, staff, f.now)[key]
	if ins, err := n.save(bg, g5, later); err != nil || ins {
		t.Fatalf("refresh save %v %v", ins, err)
	}
	if err := p.QueryRow(bg, `SELECT read_at IS NULL, created_at FROM staff_notifications WHERE staff_id = $1 AND dedupe_key = $2`, ops, key).Scan(&unread, &at); err != nil {
		t.Fatal(err)
	}
	if !unread || !at.Equal(later) || g4.title == g5.title {
		t.Fatalf("bump %v %v %s", unread, at, g5.title)
	}
	// 事件关闭了一部分：标题不变、链接里的状态变为全部 → 只更新链接，已读状态与时间不动
	if _, err := p.Exec(bg, `UPDATE staff_notifications SET read_at = now() WHERE staff_id = $1 AND dedupe_key = $2`, ops, key); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `UPDATE risk_events SET status = $1 WHERE id = (SELECT id FROM risk_events WHERE rule_code = 'verification_failed_listed' AND created_at >= $2 ORDER BY created_at LIMIT 1)`,
		enum.RiskDismissed, hour); err != nil {
		t.Fatal(err)
	}
	g6 := byKeyOf(t, n, staff, f.now)[key]
	if g6.title != g5.title || g6.target != "/admin/risk?tab=events&rule_code=verification_failed_listed&human=false&status=all" {
		t.Fatalf("mixed status note %+v", g6)
	}
	if ins, err := n.save(bg, g6, later.Add(time.Hour)); err != nil || ins {
		t.Fatalf("target save %v %v", ins, err)
	}
	var target string
	if err := p.QueryRow(bg, `SELECT read_at IS NULL, created_at, target FROM staff_notifications WHERE staff_id = $1 AND dedupe_key = $2`, ops, key).Scan(&unread, &at, &target); err != nil {
		t.Fatal(err)
	}
	if unread || !at.Equal(later) || target != g6.target {
		t.Fatalf("target-only refresh %v %v %s", unread, at, target)
	}
}

func byKeyOf(t *testing.T, n *staffNotifier, staff []staffMember, now time.Time) map[string]staffNote {
	t.Helper()
	notes, err := n.alertNotes(context.Background(), staff, now)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]staffNote{}
	for _, x := range notes {
		out[x.dedupe] = x
	}
	return out
}

// 合并告警的链接：事件状态一致时带该状态；状态不一（如一部分已关闭）时带 status=all，列出全部状态。
func TestAlertTitleTargetStatus(t *testing.T) {
	ev := func(st int16) alertEvent {
		return alertEvent{id: ids.New(), subjectID: ids.New(), subjectType: enum.SubjectListing, status: st, ext: "x"}
	}
	base := "/admin/risk?tab=events&rule_code=verification_failed_listed&human=false&status="
	for _, c := range []struct {
		evs  []alertEvent
		want string
	}{
		{[]alertEvent{ev(enum.RiskPending), ev(enum.RiskPending)}, "pending"},
		{[]alertEvent{ev(enum.RiskDismissed), ev(enum.RiskDismissed)}, "dismissed"},
		{[]alertEvent{ev(enum.RiskPending), ev(enum.RiskDismissed)}, "all"},
		{[]alertEvent{ev(enum.RiskConfirmed), ev(enum.RiskPending), ev(enum.RiskConfirmed)}, "all"},
	} {
		if _, got := alertTitleTarget("verification_failed_listed", c.evs); got != base+c.want {
			t.Errorf("target %s, want status=%s", got, c.want)
		}
	}
}
