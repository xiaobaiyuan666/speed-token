package settlement

import (
	"context"
	"errors"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/concclear"
)

// pendingStatement 建一张待确认的 2026-10 对账单（出单时间 = 2026-11-10 03:00 北京）。
func (k *kit) pendingStatement(gross int64) (seller int64, st *Statement) {
	k.t.Helper()
	seller = k.user(enum.KYCIndividual, "s"+ids.Encode(ids.New()), true)
	buyer := k.user(enum.KYCIndividual, "b"+ids.Encode(ids.New()), false)
	k.deal(seller, buyer, gross, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if _, err := k.s.Generate(k.ctx, Period{2026, 10}, seller); err != nil {
		k.t.Fatal(err)
	}
	return seller, k.statementOf(seller, Period{2026, 10})
}

func (k *kit) setJSON(key, val string) {
	k.exec(`INSERT INTO system_settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, val)
	k.s.Settings.Invalidate()
}

// sellerAgreement 建一版卖家协议并让 seller 签过。
func (k *kit) sellerAgreement(version string, effective time.Time, signers ...int64) {
	k.t.Helper()
	aid := ids.New()
	k.exec(`INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES ($1, 2, $2, 'agreement/x.md', $3)`, aid, version, effective)
	for _, u := range signers {
		k.exec(`INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at) VALUES ($1, $2, $3, $4)`, ids.New(), aid, u, effective)
	}
}

// （内置）：协议版本没填、没生效、卖家没签都不视为确认；条件齐了第 7 天视为确认（审计 actor=系统 + 规则 + 依据、站内信），
// 接着自动锁定；5 个工作日内可提异议（同时只能一条），财务处理后通知卖家；过期不能再提。维持原单退回待确认后重新起算。
func TestStatementDeemedConfirm(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	k.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES (51, 'fin51', 'x', 2)`)
	seller, st := k.pendingStatement(100_000_000)
	other, st2 := func() (int64, *Statement) { // 另一个卖家没签新版协议
		s2 := k.user(enum.KYCIndividual, "s2"+ids.Encode(ids.New()), true)
		b2 := k.user(enum.KYCIndividual, "b2"+ids.Encode(ids.New()), false)
		k.deal(s2, b2, 50_000_000, bj(2026, 10, 4, 1))
		k.post()
		k.release()
		if _, err := k.s.Generate(k.ctx, Period{2026, 10}, s2); err != nil {
			t.Fatal(err)
		}
		return s2, k.statementOf(s2, Period{2026, 10})
	}()
	_ = other
	k.sellerAgreement("2.0", bj(2026, 11, 1, 0), seller)

	// 规则内置；没填协议版本：照旧不触发
	k.clk.Set(bj(2026, 11, 18, 3))
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 0 {
		t.Fatalf("no agreement version: %d %v", n, err)
	}
	// 填了还没生效的版本：不触发
	k.setJSON("statement_deemed_agreement_version", `"3.0"`)
	k.sellerAgreement("3.0", bj(2026, 12, 1, 0), seller)
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 0 {
		t.Fatalf("agreement not effective: %d %v", n, err)
	}
	k.setJSON("statement_deemed_agreement_version", `"2.0"`)
	// 第 6 天还没到期：提醒文案写明到期视为确认
	k.clk.Set(bj(2026, 11, 16, 4))
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 0 {
		t.Fatalf("day 6: %d %v", n, err)
	}
	if err := k.s.SendReminders(ctx); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND body LIKE '%视为确认%'`, seller) != 2 { // 第 3 天、第 6 天
		t.Fatalf("deemed reminders: %d", k.int64(`SELECT count(*) FROM messages WHERE user_id = $1`, seller))
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND body LIKE '%视为确认%'`, other) != 0 {
		t.Fatal("unsigned seller must get the old reminder text")
	}
	d, err := k.s.statementDTO(ctx, k.db, st, false)
	if err != nil || d.DeemedDeadline == nil || !d.DeemedDeadline.Equal(bj(2026, 11, 17, 3)) {
		t.Fatalf("deadline %+v %v", d.DeemedDeadline, err)
	}
	// 第 7 天：签了的视为确认，没签的不动
	k.clk.Set(bj(2026, 11, 17, 4))
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 1 {
		t.Fatalf("deemed: %d %v", n, err)
	}
	got, _ := getStmt(ctx, k.db, st.ID, false)
	if got.Status != enum.StatementConfirmed || got.DeemedConfirmedAt == nil {
		t.Fatalf("not deemed %+v", got)
	}
	if g2, _ := getStmt(ctx, k.db, st2.ID, false); g2.Status != enum.StatementPendingConfirm {
		t.Fatal("unsigned seller statement must stay pending")
	}
	oid := ids.Format(ids.Statement, st.ID)
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'statement.confirm' AND object_id = $1 AND actor_type = $2 AND auto_rule = 'statement.deemed_confirm'
		AND auto_basis ? 'agreement_version' AND auto_basis ? 'deadline' AND auto_basis ? 'late_dispute_until'`, oid, enum.ActorSystem) != 1 {
		t.Fatal("deemed audit")
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '对账单已视为确认'`, seller) != 1 {
		t.Fatal("deemed notification")
	}
	// 接着自动锁定
	if n, err := k.s.RunAutoLock(ctx); err != nil || n != 1 {
		t.Fatalf("auto lock after deemed: %d %v", n, err)
	}
	if got, _ = getStmt(ctx, k.db, st.ID, false); got.Status != enum.StatementLocked {
		t.Fatalf("not locked %+v", got.Status)
	}
	// 5 个工作日内提异议：11-17（周二）+ 5 个工作日 = 11-24
	if until := k.s.LateDisputeUntil(ctx, got); !until.Equal(bj(2026, 11, 24, 4)) {
		t.Fatalf("until %v", until)
	}
	if _, err := k.s.SellerLateDispute(ctx, seller, st.ID, ""); err == nil {
		t.Fatal("note required")
	}
	if _, err := k.s.SellerLateDispute(ctx, other, st.ID, "x"); err == nil {
		t.Fatal("other seller")
	}
	if _, err := k.s.SellerLateDispute(ctx, seller, st.ID, "10 月 5 日有 3 笔失败请求被计费"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.SellerLateDispute(ctx, seller, st.ID, "再提一次"); err == nil {
		t.Fatal("only one open late dispute")
	}
	if got, _ = getStmt(ctx, k.db, st.ID, false); got.Status != enum.StatementLocked {
		t.Fatal("late dispute must not change status")
	}
	d, _ = k.s.statementDTO(ctx, k.db, got, true)
	if d.LateDispute == nil || d.LateDispute.Status != "pending" || d.CanLateDispute {
		t.Fatalf("dto %+v", d.LateDispute)
	}
	fin := Staff{ID: 51, Role: enum.RoleFinance}
	if _, err := k.s.ResolveLateDispute(ctx, fin, st.ID, "correct", "", ""); err == nil {
		t.Fatal("note required")
	}
	if _, err := k.s.ResolveLateDispute(ctx, fin, st.ID, "correct", "核实属实，已调账 ¥3", "adj_bad"); err == nil {
		t.Fatal("bad adjustment id")
	}
	if _, err := k.s.ResolveLateDispute(ctx, fin, st.ID, "correct", "核实属实，差额调账计入下期", ""); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM statement_late_disputes WHERE statement_id = $1 AND status = 2 AND resolved_by = 51`, st.ID) != 1 {
		t.Fatal("resolved")
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '对账单异议已处理' AND body LIKE '%计入下一期%'`, seller) != 1 {
		t.Fatal("resolve notice")
	}
	// 过了期限不能再提
	k.clk.Set(bj(2026, 11, 25, 4))
	if _, err := k.s.SellerLateDispute(ctx, seller, st.ID, "又发现问题"); err == nil {
		t.Fatal("window closed")
	}
	// 卖家自己确认的单子不能走「确认后异议」
	if _, err := k.s.SellerLateDispute(ctx, other, st2.ID, "x"); err == nil {
		t.Fatal("not deemed")
	}
}

// 财务「维持原单」退回待确认后，视为确认从退回时重新起算 7 天。
func TestStatementDeemedRestartAfterMaintain(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	k.setJSON("statement_deemed_agreement_version", `"2.0"`)
	seller, st := k.pendingStatement(60_000_000)
	k.sellerAgreement("2.0", bj(2026, 11, 1, 0), seller)
	k.clk.Set(bj(2026, 11, 12, 3))
	if _, err := k.s.SellerDispute(ctx, seller, st.ID, "金额不对"); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 11, 16, 3))
	if _, err := k.s.ResolveDispute(ctx, st.ID, "maintain", "核对无误"); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 11, 18, 3)) // 出单第 8 天，但退回后才 2 天
	if n, _ := k.s.RunDeemedConfirm(ctx); n != 0 {
		t.Fatal("must restart clock after maintain")
	}
	k.clk.Set(bj(2026, 11, 23, 4))
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 1 {
		t.Fatalf("deemed after restart %d %v", n, err)
	}
}

// concentratedStatement 建 seller × big 集中度命中的已确认对账单（big 占 90%）。
func (k *kit) concentratedStatement(seller, big, small int64, p Period, bigGross int64) *Statement {
	k.t.Helper()
	day := time.Date(p.Year, p.Month, 3, 1, 0, 0, 0, time.UTC)
	k.deal(seller, big, bigGross, day)
	k.deal(seller, small, bigGross/9, day.Add(time.Hour))
	k.post()
	k.clk.Set(p.EndExclusive().AddDate(0, 0, 9).Add(3 * time.Hour))
	k.release()
	if _, err := k.s.Generate(k.ctx, p, seller); err != nil {
		k.t.Fatal(err)
	}
	st := k.statementOf(seller, p)
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		k.t.Fatal(err)
	}
	return st
}

// 人工复核放行记下结论；30 天内同一买卖对再命中、本笔 ≤ 1.5 倍、累计 ≤ 3 倍、没有新关联信号的由系统引用结论放行
// （审计 actor=系统）；超 1.5 倍、出现关联线索都照旧人工。多人模式下只认两人结论（单管理员模式见 d84_test.go）。
func TestConcentrationAutoClear(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	ctx := context.Background()
	k.exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	// 10 月：人工两人复核放行
	sep := k.concentratedStatement(seller, big, small, Period{2026, 10}, 90_000_000)
	var lb *LockBlocked
	if _, err := k.s.Lock(ctx, 7, sep.ID); !errors.As(err, &lb) {
		t.Fatalf("want block %v", err)
	}
	if _, err := k.s.RequestConcentrationReview(ctx, Staff{ID: 7, Role: enum.RoleFinance}, sep.ID, "pass", "老客户", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ReviewConcentration(ctx, Staff{ID: 8, Role: enum.RoleSuper}, sep.ID, Decision{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM concentration_clearances WHERE seller_id = $1 AND buyer_id = $2 AND amount = 90000000 AND reviewer_id = 8 AND applicant_id = 7`,
		seller, big) != 1 {
		t.Fatal("clearance not recorded")
	}
	if _, err := k.s.Lock(ctx, 7, sep.ID); err != nil {
		t.Fatal(err)
	}
	// 11 月：同一买卖对又命中（规则内置）→ 系统引用结论放行
	oct := k.concentratedStatement(seller, big, small, Period{2026, 11}, 120_000_000)
	locked, err := k.s.Lock(ctx, 7, oct.ID)
	if err != nil {
		t.Fatalf("auto clear: %v", err)
	}
	if locked.ConcAutoAt == nil || locked.Status != enum.StatementLocked {
		t.Fatalf("%+v", locked)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'concentration.auto_clear' AND object_id = $1 AND actor_type = $2
		AND auto_rule = 'concentration.auto_clear' AND auto_basis ? 'clearance_id' AND auto_basis ? 'single_cap_micros'`,
		ids.Format(ids.Statement, oct.ID), enum.ActorSystem) != 2 { // 单一买家与前三名合计都命中：两个买家各引用一条结论
		var dump string
		_ = k.db.QueryRow(ctx, `SELECT string_agg(action || '|' || object_id || '|' || actor_type || '|' || COALESCE(auto_rule, '') || '|' || COALESCE(auto_basis::text, ''), E'\n') FROM audit_logs WHERE auto_rule = 'concentration.auto_clear'`).Scan(&dump)
		t.Fatal("auto clear audit: " + dump)
	}
	if k.int64(`SELECT count(*) FROM auto_actions WHERE rule = 'concentration.auto_clear' AND fund AND amount = 120000000`) != 1 {
		t.Fatal("fund action")
	}
	if k.int64(`SELECT used_amount FROM concentration_clearances WHERE seller_id = $1 AND buyer_id = $2`, seller, big) != 120_000_000 {
		t.Fatal("used amount")
	}
	// 同一时间再来：超过原放行 1.5 倍 → 人工；1.5 倍以内、累计不超 3 倍 → 可以
	if ok, err := evalClear(ctx, k, seller, big, 140_000_000); err != nil || ok {
		t.Fatalf("over 1.5x must not clear: %v %v", ok, err)
	}
	if ok, err := evalClear(ctx, k, seller, big, 130_000_000); err != nil || !ok {
		t.Fatalf("within caps should clear: %v %v", ok, err)
	}
	k.exec(`UPDATE concentration_clearances SET used_amount = 200000000 WHERE seller_id = $1`, seller)
	if ok, err := evalClear(ctx, k, seller, big, 80_000_000); err != nil || ok {
		t.Fatalf("cumulative over 3x must not clear: %v %v", ok, err)
	}
	k.exec(`UPDATE concentration_clearances SET used_amount = 120000000 WHERE seller_id = $1`, seller)
	// 出现关联线索 → 金额合规也人工
	k.exec(`INSERT INTO related_party_links (id, buyer_id, seller_id, signal, status) VALUES ($1, $2, $3, 6, 1)`, ids.New(), big, seller)
	if ok, err := evalClear(ctx, k, seller, big, 80_000_000); err != nil || ok {
		t.Fatalf("related link must block: %v %v", ok, err)
	}
	// 超出有效天数 → 人工
	k.exec(`DELETE FROM related_party_links WHERE buyer_id = $1`, big)
	k.clk.Set(bj(2026, 12, 20, 3))
	if ok, err := evalClear(ctx, k, seller, big, 80_000_000); err != nil || ok {
		t.Fatalf("expired clearance must not clear: %v %v", ok, err)
	}
}

func evalClear(ctx context.Context, k *kit, seller, buyer, amount int64) (bool, error) {
	d, err := concclear.Evaluate(ctx, k.db, k.s.Settings, concclear.Input{SellerID: seller, BuyerID: buyer, Amount: amount, ObjectType: "statement", ObjectID: "stm_test"}, k.clk.Now())
	return d.OK, err
}

// 审查修正：收入转入的一人复核结论不能拿来放行对账单（对账单原本两人复核）；拿去放行收入转入可以。
func TestConcentrationOnePersonClearanceNotForStatement(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false) // 多人模式：发起与复核分两步
	ctx := context.Background()
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b1", false)
	k.exec(`INSERT INTO concentration_clearances (id, seller_id, buyer_id, source, source_id, amount, applicant_id, reviewer_id, decided_at)
		VALUES ($1, $2, $3, 2, $4, 1500000000, NULL, 8, $5)`, ids.New(), seller, buyer, ids.New(), k.clk.Now().Add(-24*time.Hour))
	d, err := concclear.Evaluate(ctx, k.db, k.s.Settings, concclear.Input{SellerID: seller, BuyerID: buyer, Amount: 1_000_000_000,
		ObjectType: concclear.ObjectStatement, ObjectID: "stm_test"}, k.clk.Now())
	if err != nil || d.OK || d.Reason == "" {
		t.Fatalf("one-person clearance must not clear a statement: %+v %v", d, err)
	}
	d, err = concclear.Evaluate(ctx, k.db, k.s.Settings, concclear.Input{SellerID: seller, BuyerID: buyer, Amount: 1_000_000_000,
		ObjectType: "income_transfer", ObjectID: "itr_test"}, k.clk.Now())
	if err != nil || !d.OK {
		t.Fatalf("one-person clearance may clear a transfer: %+v %v", d, err)
	}
	// 发起人与复核人是同一人，也不算两人
	k.exec(`UPDATE concentration_clearances SET source = 1, applicant_id = 8 WHERE seller_id = $1`, seller)
	d, err = concclear.Evaluate(ctx, k.db, k.s.Settings, concclear.Input{SellerID: seller, BuyerID: buyer, Amount: 1_000_000_000,
		ObjectType: concclear.ObjectStatement, ObjectID: "stm_test"}, k.clk.Now())
	if err != nil || d.OK {
		t.Fatalf("same applicant and reviewer must not count as two: %+v %v", d, err)
	}
	k.exec(`UPDATE concentration_clearances SET applicant_id = 7 WHERE seller_id = $1`, seller)
	d, err = concclear.Evaluate(ctx, k.db, k.s.Settings, concclear.Input{SellerID: seller, BuyerID: buyer, Amount: 1_000_000_000,
		ObjectType: concclear.ObjectStatement, ObjectID: "stm_test"}, k.clk.Now())
	if err != nil || !d.OK {
		t.Fatalf("two-person clearance should clear: %+v %v", d, err)
	}
}
