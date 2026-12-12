package risk

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/settlement/settletest"
)

// 以某个员工身份调管理端接口，返回状态码与响应体。
func adminCall(r *Service, h httpx.HandlerFunc, method, body string, staffID int64, role int16, pv map[string]string) (int, string) {
	req := httptest.NewRequest(method, "/x", strings.NewReader(body)).
		WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: staffID, Role: role}))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func suspectStatusOf(k *settletest.Kit, a, b int64) int64 {
	return k.Int64(`SELECT COALESCE((SELECT status FROM account_suspects WHERE user_a = $1 AND user_b = $2), 0)`, min(a, b), max(a, b))
}

// 待确认的疑似关联在两人已同组、或得分降到阈值以下时自动失效（不再挡卖家升优选）；之后再满足条件时重新待确认。
func TestSuspectAutoExpire(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(0, "", true)
	b := k.User(0, "", false)
	sig(k, a, enum.SignalLoginIP, "ip-x")
	sig(k, b, enum.SignalLoginIP, "ip-x")
	sig(k, a, enum.SignalUA, "ua-x")
	sig(k, b, enum.SignalUA, "ua-x")
	aged(k, b) // 只测原有分值（不计时间接近加分）
	refreshNodes(t, k, r, false, un(a))
	if suspectStatusOf(k, a, b) != 1 {
		t.Fatal("no pending suspect")
	}
	// 之后同设备登录 → 强信号并组 → 待确认自动失效
	sig(k, a, enum.SignalDevice, "dev-shared-x")
	sig(k, b, enum.SignalDevice, "dev-shared-x")
	res := refreshNodes(t, k, r, false, un(b))
	if suspectStatusOf(k, a, b) != 4 || res.Expired != 1 {
		t.Fatalf("same group not expired: %d %+v", suspectStatusOf(k, a, b), res)
	}
	if n := k.Int64(`SELECT count(*) FROM account_suspects WHERE status = 4 AND decision_note = $1`, acctgroup.ExpiredSameGroup); n != 1 {
		t.Fatal("expire note")
	}
	// 设备判为公共信号 → 拆组 → 不同组、得分仍 60 → 重新待确认
	k.Exec(`INSERT INTO account_signal_exclusions (signal_key, category, reason, created_by) VALUES ('device:dev-shared-x', 'device', '共用电脑', $1)`, insertStaff(k, 3))
	refreshNodes(t, k, r, false, un(a))
	if groupOf(k, a) != 0 || suspectStatusOf(k, a, b) != 1 {
		t.Fatalf("reopen after split: g=%d st=%d", groupOf(k, a), suspectStatusOf(k, a, b))
	}
	if n := k.Int64(`SELECT count(*) FROM account_suspects WHERE status = 1 AND decided_at IS NULL AND decision_note IS NULL`); n != 1 {
		t.Fatal("reopen should clear decision")
	}
	// UA 被超过 20 个账号共用 → 只剩同 IP 40 分 → 得分低于阈值，自动失效
	for i := 0; i < 20; i++ {
		sig(k, k.User(0, "", false), enum.SignalUA, "ua-x")
	}
	refreshNodes(t, k, r, false, un(a))
	if suspectStatusOf(k, a, b) != 4 {
		t.Fatalf("low score not expired: %d", suspectStatusOf(k, a, b))
	}
	if n := k.Int64(`SELECT count(*) FROM account_suspects WHERE status = 4 AND decision_note = $1`, acctgroup.ExpiredLowScore); n != 1 {
		t.Fatal("low score note")
	}
}

// 老用户（上线前注册、之后没登录，没有手机号信号）——超管给员工绑定同一手机号时当场补写信号并并组；
// 每日全量补录按 id 分页走完全部用户，不被手机号无效的账号卡住。
func TestPhoneBackfillForOldUsers(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	old := k.User(0, "", true)
	k.Exec(`UPDATE users SET phone = '13900001111' WHERE id = $1`, old)
	super := insertStaff(k, enum.RoleSuper)
	ops := insertStaff(k, enum.RoleOperator)
	code, body := adminCall(r, r.handleStaffIdentityPut, "PUT", `{"phone":"13900001111","reason":"入职登记"}`, super, enum.RoleSuper,
		map[string]string{"staff_id": ids.Format(ids.Staff, ops)})
	if code != 200 {
		t.Fatalf("bind: %d %s", code, body)
	}
	if n := k.Int64(`SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = 8`, old); n != 1 {
		t.Fatal("phone signal not backfilled")
	}
	if hits, err := acctgroup.StaffHits(k.Ctx, k.DB, old, []int64{ops}); err != nil || len(hits) != 1 {
		t.Fatalf("old supplier not grouped with staff: %+v %v", hits, err)
	}
	// 超管不能改自己的绑定
	if code, body := adminCall(r, r.handleStaffIdentityPut, "PUT", `{"phone":"","reason":"清除"}`, super, enum.RoleSuper,
		map[string]string{"staff_id": ids.Format(ids.Staff, super)}); code != 403 || !strings.Contains(body, "自己") {
		t.Fatalf("self edit: %d %s", code, body)
	}

	// 全量补录：5001 个手机号无效的账号排在前面（id 小），后面那个有效老用户也要补上
	k.Exec(`INSERT INTO users (id, phone) SELECT g, 'bad-' || g FROM generate_series(1, 5001) g`)
	late := k.User(0, "", false)
	k.Exec(`UPDATE users SET phone = '13900002222' WHERE id = $1`, late)
	refreshNodes(t, k, r, true)
	if n := k.Int64(`SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = 8 AND value_hash = $2`, late,
		signals.Hash(k.S.Hasher, enum.SignalPhone, "13900002222")); n != 1 {
		t.Fatal("full backfill did not reach later users")
	}
	// 增量（采购提交时的同步刷新）也给起点里的老用户补
	late2 := k.User(0, "", false)
	k.Exec(`UPDATE users SET phone = '13900003333' WHERE id = $1`, late2)
	err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		_, err := acctgroup.Refresh(k.Ctx, tx, acctgroup.Options{Nodes: []acctgroup.Node{un(late2)}, Hasher: k.S.Hasher, SkipTrades: true})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := k.Int64(`SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = 8`, late2); n != 1 {
		t.Fatal("incremental backfill")
	}
}

// 采购路径的同步刷新只并组不打剔除标记（SkipTrades），下一轮增量任务按新并入成员选中，补打标记并立即暂挂。
func TestSkipTradesThenTickHolds(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := time.Now().Truncate(time.Second)
	k.Clk.Set(now)
	seller := k.User(enum.KYCEnterprise, "S2", true)
	buyer := k.User(enum.KYCIndividual, "B2", false)
	// 5 小时前的成交：增量任务「全平台最近 2 小时」那一段扫不到，只能靠新并入成员（joined_at）把这两人选进闭包
	e1, _, _ := k.Deal(seller, buyer, 10_000_000, now.Add(-5*time.Hour).Truncate(time.Minute))
	k.Exec(`UPDATE settlement_entries SET created_at = $2 WHERE id = $1`, e1, now.Add(-5*time.Hour))
	// 先让增量任务有水位
	if _, err := r.AccountGroupsTick(k.Ctx); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	sig(k, seller, enum.SignalDevice, "dev-skip-1")
	sig(k, buyer, enum.SignalDevice, "dev-skip-1")
	err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		_, err := acctgroup.Refresh(k.Ctx, tx, acctgroup.Options{Nodes: []acctgroup.Node{un(seller)}, SkipTrades: true, Now: later})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if groupOf(k, seller) == 0 || groupOf(k, seller) != groupOf(k, buyer) {
		t.Fatal("not grouped")
	}
	if n := k.Int64(`SELECT count(*) FROM account_group_trades`); n != 0 {
		t.Fatal("procurement path should not mark trades")
	}
	// 增量任务在 1 小时后才跑：信号、实名等变化都早于水位，只留「新并入成员」这一条触发路径
	k.Exec(`UPDATE account_group_state SET watermark = $1`, later.Add(-time.Minute))
	k.Clk.Set(later.Add(time.Minute))
	res, err := r.AccountGroupsTick(k.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.MarkedAdd != 1 {
		t.Fatalf("tick did not mark: %+v", res)
	}
	if n := k.Int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND hold_flags & $2 <> 0`, e1, enum.HoldRelatedParty); n != 1 {
		t.Fatal("not held after tick")
	}
}

// 疑似关联的回避与撤销——涉及本人绑定账号的员工不能确认 / 驳回；已确认的可由另一位超管撤销，撤销后拆组、撤标记，
// 关联暂挂留给财务复核；确认人自己不能撤销；超管不能在自己所在的组里忽略信号。
func TestSuspectRecusalAndRevoke(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(0, "", true)
	b := k.User(0, "", false)
	sig(k, a, enum.SignalLoginIP, "ip-r")
	sig(k, b, enum.SignalLoginIP, "ip-r")
	sig(k, a, enum.SignalUA, "ua-r")
	sig(k, b, enum.SignalUA, "ua-r")
	e1, _, _ := k.Deal(a, b, 10_000_000, time.Now().Add(-time.Hour).Truncate(time.Minute))
	refreshNodes(t, k, r, false, un(a))
	sid := k.Int64(`SELECT id FROM account_suspects WHERE status = 1`)
	ref := ids.Format(ids.AccountSuspect, sid)
	ops := insertStaff(k, enum.RoleOperator)
	super1 := insertStaff(k, enum.RoleSuper)
	super2 := insertStaff(k, enum.RoleSuper)
	k.Exec(`INSERT INTO staff_identities (staff_id, linked_user_id, updated_by) VALUES ($1, $2, $3)`, ops, b, super1)
	if code, body := adminCall(r, r.handleSuspectDecide(false), "POST", `{"note":"看着像同事共用网络"}`, ops, enum.RoleOperator, map[string]string{"id": ref}); code != 403 {
		t.Fatalf("recusal dismiss: %d %s", code, body)
	}
	if code, body := adminCall(r, r.handleSuspectDecide(true), "POST", `{"note":"同一办公室的小号"}`, super1, enum.RoleSuper, map[string]string{"id": ref}); code != 200 {
		t.Fatalf("confirm: %d %s", code, body)
	}
	if groupOf(k, a) == 0 || groupOf(k, a) != groupOf(k, b) {
		t.Fatal("not merged after confirm")
	}
	if n := k.Int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND hold_flags & $2 <> 0`, e1, enum.HoldRelatedParty); n != 1 {
		t.Fatal("not held after confirm")
	}
	g := groupOf(k, a)
	// 运营 ops 现在和 a、b 同组（绑定了 b）：超管 super2 也绑定 b → 在组里，不能忽略组内信号
	k.Exec(`INSERT INTO staff_identities (staff_id, linked_user_id, updated_by) VALUES ($1, $2, $3)`, super2, b, super1)
	refreshNodes(t, k, r, false, acctgroup.Node{Kind: acctgroup.NodeStaff, ID: super2})
	if code, body := adminCall(r, r.handleExclude, "POST", `{"ref":"x","reason":"随便写写的"}`, super2, enum.RoleSuper,
		map[string]string{"id": ids.Format(ids.AccountGroup, g)}); code != 403 {
		t.Fatalf("exclude in own group: %d %s", code, body)
	}
	// 确认人自己不能撤销；涉及本人的超管不能撤销
	if code, _ := adminCall(r, r.handleSuspectRevoke, "POST", `{"note":"误点了确认"}`, super1, enum.RoleSuper, map[string]string{"id": ref}); code != 403 {
		t.Fatal("confirmer revoke")
	}
	if code, _ := adminCall(r, r.handleSuspectRevoke, "POST", `{"note":"误点了确认"}`, super2, enum.RoleSuper, map[string]string{"id": ref}); code != 403 {
		t.Fatal("involved revoke")
	}
	k.Exec(`DELETE FROM staff_identities WHERE staff_id IN ($1, $2)`, ops, super2)
	code, body := adminCall(r, r.handleSuspectRevoke, "POST", `{"note":"核实是同公司同事，误确认"}`, super2, enum.RoleSuper, map[string]string{"id": ref})
	if code != 200 || !strings.Contains(body, `"status":"dismissed"`) {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if groupOf(k, a) != 0 || groupOf(k, b) != 0 {
		t.Fatal("not split after revoke")
	}
	if n := k.Int64(`SELECT count(*) FROM account_group_trades`); n != 0 {
		t.Fatal("marker not dropped after revoke")
	}
	if n := k.Int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND hold_flags & $2 <> 0`, e1, enum.HoldRelatedParty); n != 1 {
		t.Fatal("hold should stay for finance review")
	}
	if code, _ := adminCall(r, r.handleSuspectRevoke, "POST", `{"note":"再撤一次看看"}`, super2, enum.RoleSuper, map[string]string{"id": ref}); code != 409 {
		t.Fatal("revoke twice")
	}
	// 得分不变不会重新待确认
	refreshNodes(t, k, r, true)
	if suspectStatusOf(k, a, b) != 3 {
		t.Fatal("revoked reopened")
	}
}
