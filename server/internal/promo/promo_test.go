package promo

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// ---- 纯函数 ----

func TestCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c, err := NewCode()
		if err != nil || len(c) != CodeLen || NormalizeCode(c) != c {
			t.Fatalf("code %q %v", c, err)
		}
		if seen[c] {
			t.Fatal("duplicate code")
		}
		seen[c] = true
		f := FormatCode(c)
		if len(f) != CodeLen+3 || NormalizeCode(strings.ToLower(f)) != c || NormalizeCode(" "+f+" ") != c {
			t.Fatalf("format %q", f)
		}
	}
	for _, bad := range []string{"", "ABCD", "ABCD-EFGH-JKMN-PQR0", "ABCD-EFGH-JKMN-PQRSX", "ABCD-EFGH-JKMN-PQR!"} {
		if NormalizeCode(bad) != "" {
			t.Fatalf("bad %q accepted", bad)
		}
	}
	if CodeTail("ABCDEFGHJKMNPQRS") != "PQRS" || CodeHash("A") == CodeHash("B") {
		t.Fatal("tail / hash")
	}
}

func TestBatchValidate(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	ok := CreateBatchReq{Name: " 双十一 ", AmountMicros: 5_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(24 * time.Hour)}
	v, err := ok.Validate()
	if err != nil || v.Name != "双十一" || v.NewUserDays != 30 || v.RequirePaid == nil || !*v.RequirePaid {
		t.Fatalf("validate %+v %v", v, err)
	}
	bad := []CreateBatchReq{
		{Name: "x", AmountMicros: 5_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(time.Hour)},
		{Name: "ok name", AmountMicros: 5_000_001, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(time.Hour)},
		{Name: "ok name", AmountMicros: 101_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(time.Hour)},
		{Name: "ok name", AmountMicros: 5_000_000, TotalCount: 0, ValidFrom: now, ValidTo: now.Add(time.Hour)},
		{Name: "ok name", AmountMicros: 5_000_000, TotalCount: 10001, ValidFrom: now, ValidTo: now.Add(time.Hour)},
		{Name: "ok name", AmountMicros: 5_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now},
		{Name: "ok name", AmountMicros: 5_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(400 * 24 * time.Hour)},
		{Name: "ok name", AmountMicros: 5_000_000, TotalCount: 10, ValidFrom: now, ValidTo: now.Add(time.Hour), NewUserDays: 400},
	}
	for i, b := range bad {
		if _, err := b.Validate(); err == nil {
			t.Fatalf("bad %d accepted", i)
		}
	}
	h := time.Hour
	for _, c := range []struct {
		st              int16
		from, to        time.Time
		redeemed, total int
		want            string
	}{
		{1, now.Add(h), now.Add(2 * h), 0, 1, "not_started"},
		{1, now.Add(-h), now.Add(h), 0, 1, "running"},
		{1, now.Add(-2 * h), now, 0, 1, "ended"},
		{1, now.Add(-h), now.Add(h), 1, 1, "exhausted"},
		{2, now.Add(-h), now.Add(h), 0, 1, "disabled"},
	} {
		if got := BatchState(c.st, c.from, c.to, now, c.redeemed, c.total); got != c.want {
			t.Fatalf("state %v want %s", got, c.want)
		}
	}
}

func TestDecide(t *testing.T) {
	cfg := ReferralConfig{InviterReward: 2_000_000, InviteeReward: 2_000_000, MinRecharge: 10_000_000, InviterDaily: 2, InviterMonth: 3, DailyTotal: 10_000_000}
	base := Facts{InviterActive: true, InviteeActive: true, InviterPaid: true}
	cases := []struct {
		name string
		cfg  ReferralConfig
		f    Facts
		want Decision
	}{
		{"ok", cfg, base, Decision{InviterAmount: 2_000_000, InviteeAmount: 2_000_000}},
		{"disabled", ReferralConfig{DailyTotal: 1}, base, Decision{Skip: SkipDisabled}},
		{"related", cfg, Facts{InviterActive: true, InviteeActive: true, InviterPaid: true, Related: true}, Decision{Skip: SkipRelated}},
		{"inviter off", cfg, Facts{InviteeActive: true, InviterPaid: true}, Decision{Skip: SkipInviterInactive}},
		{"invitee off", cfg, Facts{InviterActive: true, InviterPaid: true}, Decision{Skip: SkipInviteeInactive}},
		{"daily", cfg, Facts{InviterActive: true, InviteeActive: true, InviterPaid: true, InviterToday: 2}, Decision{Skip: SkipInviterDaily}},
		{"monthly", cfg, Facts{InviterActive: true, InviteeActive: true, InviterPaid: true, InviterToday: 1, InviterMonth: 3}, Decision{Skip: SkipInviterMonthly}},
		{"platform", cfg, Facts{InviterActive: true, InviteeActive: true, InviterPaid: true, PlatformToday: 6_000_001}, Decision{Skip: SkipDailyTotal}},
		// 邀请人没充过：只发被邀请人
		{"unpaid", cfg, Facts{InviterActive: true, InviteeActive: true}, Decision{InviteeAmount: 2_000_000, InviterSkip: SkipInviterUnpaid}},
		// 没充过的邀请人也受每日 / 每月对数上限（否则一个链接刷光平台预算）
		{"unpaid daily", cfg, Facts{InviterActive: true, InviteeActive: true, InviterToday: 2}, Decision{Skip: SkipInviterDaily}},
		{"unpaid monthly", cfg, Facts{InviterActive: true, InviteeActive: true, InviterMonth: 3}, Decision{Skip: SkipInviterMonthly}},
		{"unpaid only inviter reward", ReferralConfig{InviterReward: 1, DailyTotal: 10, InviterDaily: 1, InviterMonth: 1}, Facts{InviterActive: true, InviteeActive: true}, Decision{Skip: SkipDisabled}},
	}
	for _, c := range cases {
		if got := Decide(c.cfg, c.f); got != c.want {
			t.Fatalf("%s: %+v want %+v", c.name, got, c.want)
		}
	}
	if BuyerReason(SkipRelated, "") != "不符合活动规则" || BuyerReason("", SkipInviterUnpaid) == "" || BuyerReason("", "") != "" {
		t.Fatal("buyer reason")
	}
	if maskPhone("13812345678") != "138****5678" {
		t.Fatal(maskPhone("13812345678"))
	}
}

// ---- 数据库 ----

type env struct {
	t   *testing.T
	ctx context.Context
	db  *pgxpool.Pool
	s   *Service
	clk *clock.Fake
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := dbtest.New(t)
	clk := clock.NewFake(time.Now().UTC())
	return &env{t: t, ctx: context.Background(), db: pool, clk: clk, s: &Service{DB: pool, Settings: settings.New(pool), Clock: clk}}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *env) user(created time.Time, inviter int64) int64 {
	e.t.Helper()
	id := ids.New()
	var inv any
	if inviter != 0 {
		inv = inviter
	}
	e.exec(`INSERT INTO users (id, phone, created_at, updated_at, invited_by) VALUES ($1, $2, $3, $3, $4)`,
		id, fmt.Sprintf("139%08d", rand.IntN(100000000)), created, inv)
	return id
}

func (e *env) staff() int64 {
	id := ids.New()
	e.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', 1)`, id, fmt.Sprintf("ops%d", id))
	return id
}

// paid 写一笔已到账的充值单。
func (e *env) paid(uid int64, amount int64, at time.Time) int64 {
	id := ids.New()
	e.exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at, paid_amount, created_at)
		VALUES ($1, $2, $3, $4, 1, $5, $6, $4, $6)`, id, fmt.Sprintf("R%d", id), uid, amount, enum.RechargePaid, at)
	return id
}

// signal 写一条关联信号（直接给 HMAC 值）。
func (e *env) signal(uid int64, kind int16, hash string, at time.Time) {
	e.exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash, first_seen_at, last_seen_at) VALUES ($1, $2, $3, $4, $5, $5)`,
		ids.New(), uid, kind, hash, at)
}

func (e *env) gift(uid int64) int64 {
	var g int64
	if err := e.db.QueryRow(e.ctx, `SELECT COALESCE((SELECT gift FROM wallets WHERE user_id = $1), 0)`, uid).Scan(&g); err != nil {
		e.t.Fatal(err)
	}
	return g
}

func code(err error) httpx.Code {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Code
	}
	return ""
}

// 兑换码：建批次只返回一次明文；一码一次、每人每批一次；须首次实付；只限新用户；同设备的账号同批只能一个兑；停用后不能兑。
func TestCouponRedeem(t *testing.T) {
	e := newEnv(t)
	now := e.clk.Now()
	ops := e.staff()
	b, codes, err := e.s.CreateBatch(e.ctx, ops, CreateBatchReq{Name: "测试批次", AmountMicros: 3_000_000, TotalCount: 5,
		ValidFrom: now.Add(-time.Hour), ValidTo: now.Add(24 * time.Hour)})
	if err != nil || len(codes) != 5 || b.State != "running" || b.TotalCount != 5 {
		t.Fatalf("create %+v %d %v", b, len(codes), err)
	}
	var stored int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM coupon_codes WHERE code_hash = ANY($1)`,
		[]string{CodeHash(NormalizeCode(codes[0])), codes[0]}).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("only hash stored: %d %v", stored, err)
	}

	a := e.user(now.Add(-48*time.Hour), 0)
	// 没有充值到账：不能兑
	if _, err := e.s.Redeem(e.ctx, a, codes[0]); code(err) != httpx.CodeForbidden {
		t.Fatalf("unpaid %v", err)
	}
	// 全额退款的单、低于 referral_min_recharge 的单都不算首次实付
	ra := e.paid(a, 10_000_000, now.Add(-2*time.Hour))
	e.exec(`UPDATE recharge_orders SET status = $2, refunded_amount = amount WHERE id = $1`, ra, enum.RechargeRefunded)
	e.paid(a, 10_000, now.Add(-2*time.Hour))
	if _, err := e.s.Redeem(e.ctx, a, codes[0]); code(err) != httpx.CodeForbidden {
		t.Fatalf("refunded / tiny paid %v", err)
	}
	e.paid(a, 10_000_000, now.Add(-time.Hour))
	r, err := e.s.Redeem(e.ctx, a, strings.ToLower(codes[0]))
	if err != nil || r.AmountMicros != 3_000_000 || r.GiftMicros != 3_000_000 || e.gift(a) != 3_000_000 {
		t.Fatalf("redeem %+v %v gift=%d", r, err, e.gift(a))
	}
	var ref int16
	var remark string
	if err := e.db.QueryRow(e.ctx, `SELECT ref_type, remark FROM wallet_transactions WHERE user_id = $1 AND ledger = $2 AND type = $3`,
		a, enum.LedgerGift, enum.WTxGift).Scan(&ref, &remark); err != nil || ref != enum.RefCoupon || !strings.Contains(remark, "测试批次") {
		t.Fatalf("tx %d %q %v", ref, remark, err)
	}
	if _, err := e.s.Redeem(e.ctx, a, codes[0]); code(err) != httpx.CodeConflict {
		t.Fatalf("again %v", err)
	}
	if _, err := e.s.Redeem(e.ctx, a, codes[1]); code(err) != httpx.CodeConflict {
		t.Fatalf("per user once %v", err)
	}
	if _, err := e.s.Redeem(e.ctx, a, "AAAA-BBBB-CCCC-DDDD"); code(err) != httpx.CodeNotFound {
		t.Fatalf("unknown %v", err)
	}

	// 另一个账号与 a 同设备：同批不能兑，记被拦；换一个不相关的账号照常兑
	c := e.user(now.Add(-48*time.Hour), 0)
	e.paid(c, 10_000_000, now.Add(-time.Hour))
	e.signal(a, enum.SignalDevice, "dev-hash-1", now)
	e.signal(c, enum.SignalDevice, "dev-hash-1", now)
	if _, err := e.s.Redeem(e.ctx, c, codes[1]); code(err) != httpx.CodeForbidden {
		t.Fatalf("related %v", err)
	}
	var reason, ev string
	if err := e.db.QueryRow(e.ctx, `SELECT reason, evidence::text FROM coupon_denials WHERE user_id = $1`, c).Scan(&reason, &ev); err != nil ||
		reason != DenyRelated || !strings.Contains(ev, "device") {
		t.Fatalf("denial %q %q %v", reason, ev, err)
	}
	d := e.user(now.Add(-48*time.Hour), 0)
	e.paid(d, 10_000_000, now.Add(-time.Hour))
	if _, err := e.s.Redeem(e.ctx, d, codes[1]); err != nil {
		t.Fatalf("unrelated %v", err)
	}
	// 同网段 + 同 UA + 24 小时内 + 注册接近：现算弱信号得分 ≥ 60，也挡
	f := e.user(now.Add(-48*time.Hour+30*time.Minute), 0)
	e.paid(f, 10_000_000, now.Add(-time.Hour))
	for _, u := range []int64{d, f} {
		e.signal(u, enum.SignalIPPrefix, "net-1", now)
		e.signal(u, enum.SignalUA, "ua-1", now)
	}
	if _, err := e.s.Redeem(e.ctx, f, codes[2]); code(err) != httpx.CodeForbidden {
		t.Fatalf("weak related %v", err)
	}

	// 只限新用户的批次：注册超过 N 天的不能兑
	b2, codes2, err := e.s.CreateBatch(e.ctx, ops, CreateBatchReq{Name: "新人专享", AmountMicros: 1_000_000, TotalCount: 2,
		ValidFrom: now.Add(-time.Hour), ValidTo: now.Add(time.Hour), NewUsersOnly: true, NewUserDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Redeem(e.ctx, d, codes2[0]); code(err) != httpx.CodeForbidden {
		t.Fatalf("not new %v", err)
	}
	g := e.user(now.Add(-time.Hour), 0)
	e.paid(g, 10_000_000, now.Add(-time.Minute))
	if _, err := e.s.Redeem(e.ctx, g, codes2[0]); err != nil {
		t.Fatalf("new user %v", err)
	}
	// 停用后不能兑
	bid, _ := ids.Parse(ids.CouponBatch, b2.ID)
	if err := e.s.DisableBatch(e.ctx, ops, bid, "活动提前结束"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DisableBatch(e.ctx, ops, bid, "活动提前结束"); code(err) != httpx.CodeConflict {
		t.Fatalf("disable twice %v", err)
	}
	h := e.user(now.Add(-time.Hour), 0)
	e.paid(h, 10_000_000, now.Add(-time.Minute))
	if _, err := e.s.Redeem(e.ctx, h, codes2[1]); code(err) != httpx.CodeForbidden {
		t.Fatalf("disabled %v", err)
	}
	var redeemed int
	if err := e.db.QueryRow(e.ctx, `SELECT redeemed_count FROM coupon_batches WHERE id = $1`, bid).Scan(&redeemed); err != nil || redeemed != 1 {
		t.Fatalf("redeemed_count %d %v", redeemed, err)
	}
}

// 邀请奖励：首次实付 10 分钟后双方发；邀请人与被邀请人相关的不发；邀请人没充过只发被邀请人；单人每天上限；开关关掉不发。
func TestReferralRewards(t *testing.T) {
	e := newEnv(t)
	now := e.clk.Now()
	inviter := e.user(now.Add(-72*time.Hour), 0)
	e.paid(inviter, 50_000_000, now.Add(-48*time.Hour))

	b := e.user(now.Add(-24*time.Hour), inviter)
	e.paid(b, 5_000_000, now.Add(-time.Hour))           // 低于 10 元下限，不算
	o := e.paid(b, 20_000_000, now.Add(-5*time.Minute)) // 还不满 10 分钟
	res, err := e.s.ProcessReferrals(e.ctx)
	if err != nil || res.Rewarded+res.Skipped != 0 {
		t.Fatalf("too early %+v %v", res, err)
	}
	e.clk.Advance(6 * time.Minute)
	res, err = e.s.ProcessReferrals(e.ctx)
	if err != nil || res.Rewarded != 1 {
		t.Fatalf("reward %+v %v", res, err)
	}
	if e.gift(inviter) != 2_000_000 || e.gift(b) != 2_000_000 {
		t.Fatalf("gift inviter=%d invitee=%d", e.gift(inviter), e.gift(b))
	}
	var order int64
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT order_id, (SELECT count(*) FROM wallet_transactions WHERE ref_type = $2 AND ref_id = r.id) FROM referral_rewards r WHERE invitee_id = $1`,
		b, enum.RefReferral).Scan(&order, &n); err != nil || order != o || n != 2 {
		t.Fatalf("row order=%d tx=%d %v", order, n, err)
	}
	var msgs int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM messages WHERE user_id = ANY($1)`, []int64{inviter, b}).Scan(&msgs); err != nil || msgs != 2 {
		t.Fatalf("messages %d %v", msgs, err)
	}
	// 再跑一次不重复发
	if res, err := e.s.ProcessReferrals(e.ctx); err != nil || res.Rewarded+res.Skipped != 0 {
		t.Fatalf("idempotent %+v %v", res, err)
	}

	// 与邀请人同一 IP（40）+ 邀请关系（30）≥ 60：不发
	c := e.user(now.Add(-24*time.Hour), inviter)
	e.signal(inviter, enum.SignalLoginIP, "ip-1", now.Add(-48*time.Hour))
	e.signal(c, enum.SignalLoginIP, "ip-1", now)
	e.paid(c, 20_000_000, now.Add(-time.Hour))
	if res, err := e.s.ProcessReferrals(e.ctx); err != nil || res.Skipped != 1 {
		t.Fatalf("related %+v %v", res, err)
	}
	var skip, ev string
	if err := e.db.QueryRow(e.ctx, `SELECT skip_reason, evidence::text FROM referral_rewards WHERE invitee_id = $1`, c).Scan(&skip, &ev); err != nil ||
		skip != SkipRelated || !strings.Contains(ev, "invite") || !strings.Contains(ev, `"ip"`) {
		t.Fatalf("related row %q %q %v", skip, ev, err)
	}
	if e.gift(c) != 0 {
		t.Fatal("related got gift")
	}

	// 单人每天上限 1：今天邀请人已拿过一次，下一对整对不发
	e.exec(`UPDATE system_settings SET value = '1'::jsonb WHERE key = $1`, settings.ReferralInviterDailyMax)
	e.s.Settings = settings.New(e.db)
	d := e.user(now.Add(-24*time.Hour), inviter)
	e.paid(d, 20_000_000, now.Add(-time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(e.ctx, `SELECT skip_reason FROM referral_rewards WHERE invitee_id = $1`, d).Scan(&skip); err != nil || skip != SkipInviterDaily {
		t.Fatalf("daily %q %v", skip, err)
	}

	// 邀请人自己没充过：只发被邀请人
	poor := e.user(now.Add(-72*time.Hour), 0)
	f := e.user(now.Add(-24*time.Hour), poor)
	e.paid(f, 20_000_000, now.Add(-time.Hour))
	if res, err := e.s.ProcessReferrals(e.ctx); err != nil || res.Rewarded != 1 {
		t.Fatalf("unpaid inviter %+v %v", res, err)
	}
	if e.gift(poor) != 0 || e.gift(f) != 2_000_000 {
		t.Fatalf("unpaid inviter gift=%d invitee=%d", e.gift(poor), e.gift(f))
	}
	// 没充过的邀请人同样受每日上限（今天已促成 1 对，上限 1）
	f2 := e.user(now.Add(-24*time.Hour), poor)
	e.paid(f2, 20_000_000, now.Add(-time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(e.ctx, `SELECT skip_reason FROM referral_rewards WHERE invitee_id = $1`, f2).Scan(&skip); err != nil || skip != SkipInviterDaily || e.gift(f2) != 0 {
		t.Fatalf("unpaid inviter daily %q %v gift=%d", skip, err, e.gift(f2))
	}
	// 邀请人唯一一笔充值已全额退款，不算「充过」
	refunder := e.user(now.Add(-72*time.Hour), 0)
	ro := e.paid(refunder, 50_000_000, now.Add(-48*time.Hour))
	e.exec(`UPDATE recharge_orders SET status = $2, refunded_amount = amount WHERE id = $1`, ro, enum.RechargeRefunded)
	f3 := e.user(now.Add(-24*time.Hour), refunder)
	e.paid(f3, 20_000_000, now.Add(-time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	var invSkip string
	if err := e.db.QueryRow(e.ctx, `SELECT COALESCE(inviter_skip_reason, '') FROM referral_rewards WHERE invitee_id = $1`, f3).Scan(&invSkip); err != nil || invSkip != SkipInviterUnpaid || e.gift(refunder) != 0 {
		t.Fatalf("refunded inviter %q %v gift=%d", invSkip, err, e.gift(refunder))
	}

	// 关闭：两份金额都填 0
	e.exec(`UPDATE system_settings SET value = '0'::jsonb WHERE key IN ($1, $2)`, settings.ReferralInviterReward, settings.ReferralInviteeReward)
	e.s.Settings = settings.New(e.db)
	g := e.user(now.Add(-24*time.Hour), poor)
	e.paid(g, 20_000_000, now.Add(-time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(e.ctx, `SELECT skip_reason FROM referral_rewards WHERE invitee_id = $1`, g).Scan(&skip); err != nil || skip != SkipDisabled {
		t.Fatalf("disabled %q %v", skip, err)
	}
	// 到账超过 3 天的老单不补发
	old := e.user(now.Add(-240*time.Hour), poor)
	e.paid(old, 20_000_000, now.Add(-100*time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM referral_rewards WHERE invitee_id = $1`, old).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("lookback %d %v", cnt, err)
	}
}
