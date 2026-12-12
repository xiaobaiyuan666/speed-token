package risk

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement/settletest"
)

func sig(k *settletest.Kit, user int64, kind int16, hash string) {
	k.Exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, ids.New(), user, kind, hash)
}

// aged 把账号的注册时间与信号的首次出现时间往前挪 10 天：给「24 小时内先后首次出现在同一网络」「两小时内注册」加分，
// 测试里同一时刻建的账号天然满足这两项；只测原有分值的用例先把它们拉开。
func aged(k *settletest.Kit, users ...int64) {
	k.Exec(`UPDATE users SET created_at = created_at - interval '10 days' WHERE id = ANY($1)`, users)
	k.Exec(`UPDATE identity_signals SET first_seen_at = first_seen_at - interval '10 days' WHERE user_id = ANY($1)`, users)
}

func groupOf(k *settletest.Kit, user int64) int64 {
	var g int64
	err := k.DB.QueryRow(k.Ctx, `SELECT group_id FROM account_group_members WHERE node_kind = 1 AND node_id = $1`, user).Scan(&g)
	if db.IsNoRows(err) {
		return 0
	}
	if err != nil {
		k.T.Fatal(err)
	}
	return g
}

func refreshNodes(t *testing.T, k *settletest.Kit, r *Service, full bool, nodes ...acctgroup.Node) *acctgroup.Result {
	t.Helper()
	var res *acctgroup.Result
	err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error {
		var err error
		res, _, err = r.refresh(k.Ctx, tx, acctgroup.Options{Nodes: nodes, Full: full})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func un(id int64) acctgroup.Node { return acctgroup.Node{Kind: acctgroup.NodeUser, ID: id} }

// 强信号并组、增量与全量一致、忽略公共信号后拆组、员工绑定手机号与本人账号。
func TestAccountGroupsStrong(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(enum.KYCIndividual, "ida", false)
	b := k.User(enum.KYCIndividual, "idb", false)
	c := k.User(0, "", false)
	d := k.User(0, "", false)
	sig(k, a, enum.SignalDevice, "dev-1")
	sig(k, b, enum.SignalDevice, "dev-1")
	res := refreshNodes(t, k, r, false, un(a))
	if res.Formed != 1 || groupOf(k, a) == 0 || groupOf(k, a) != groupOf(k, b) || groupOf(k, c) != 0 {
		t.Fatalf("device group: %+v a=%d b=%d", res, groupOf(k, a), groupOf(k, b))
	}
	g := groupOf(k, a)
	// c 的收款账户 = b 的充值付款账户（同一 HMAC 标签）→ 增量从 c 出发并进同一组
	payout(k, c, "acct-x")
	k.Exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 3, 'acct-x')`, ids.New(), b)
	res = refreshNodes(t, k, r, false, un(c))
	if groupOf(k, c) != g || res.Joined != 1 || res.Formed != 0 {
		t.Fatalf("payout join: %+v", res)
	}
	// d 是企业，法定代表人证件号 = a 的证件号（实名 APPROVED）
	k.Exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, legal_person_hash, status)
		VALUES ($1, $2, 2, 'x', '\x00', '1', 'uscc-d', 'ida', 3)`, ids.New(), d)
	refreshNodes(t, k, r, false, un(d))
	if groupOf(k, d) != g {
		t.Fatal("identity join")
	}
	if n := k.Int64(`SELECT user_count FROM account_groups WHERE id = $1`, g); n != 4 {
		t.Fatalf("user_count %d", n)
	}
	// 全量重建结果不变（组 ID 稳定）
	res = refreshNodes(t, k, r, true)
	if groupOf(k, a) != g || groupOf(k, d) != g || res.Formed != 0 || res.Joined != 0 || res.Left != 0 {
		t.Fatalf("full rebuild changed: %+v", res)
	}
	// 设备判为公共信号 → a 只剩证件号与 d 相连；b、c 经账户相连另成一组
	k.Exec(`INSERT INTO account_signal_exclusions (signal_key, category, reason, created_by) VALUES ('device:dev-1', 'device', '网吧', $1)`, insertStaff(k, 3))
	refreshNodes(t, k, r, false, un(a))
	if groupOf(k, a) != groupOf(k, d) || groupOf(k, b) != groupOf(k, c) || groupOf(k, a) == groupOf(k, b) || groupOf(k, b) == 0 {
		t.Fatalf("split: a=%d b=%d c=%d d=%d", groupOf(k, a), groupOf(k, b), groupOf(k, c), groupOf(k, d))
	}
	if n := k.Int64(`SELECT count(*) FROM account_group_events WHERE action = 'left'`); n < 2 {
		t.Fatalf("left events %d", n)
	}

	// 员工：手机号与 e 相同 → 同组；绑定本人账号 f → f 也进来
	e := k.User(0, "", false)
	f := k.User(0, "", false)
	sig(k, e, enum.SignalPhone, "ph-e")
	st := insertStaff(k, 1)
	k.Exec(`INSERT INTO staff_identities (staff_id, phone_hash, phone_tail, linked_user_id, updated_by) VALUES ($1, 'ph-e', '0000', $2, $1)`, st, f)
	refreshNodes(t, k, r, false, acctgroup.Node{Kind: acctgroup.NodeStaff, ID: st})
	hits, err := acctgroup.StaffHits(k.Ctx, k.DB, e, []int64{st})
	if err != nil || len(hits) != 1 || len(hits[0].Via) == 0 || hits[0].Via[0] != acctgroup.CatPhone {
		t.Fatalf("staff hits %+v %v", hits, err)
	}
	if hits, _ := acctgroup.StaffHits(k.Ctx, k.DB, f, []int64{st}); len(hits) != 1 || len(hits[0].Via) != 2 || hits[0].Via[1] != acctgroup.CatUser {
		t.Fatalf("linked user %+v", hits)
	}
	if hits, _ := acctgroup.StaffHits(k.Ctx, k.DB, a, []int64{st}); len(hits) != 0 {
		t.Fatal("unrelated staff")
	}
}

var staffSeq int64 = 500

func insertStaff(k *settletest.Kit, role int16) int64 {
	staffSeq++
	k.Exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', $3)`, staffSeq, "s"+ids.Encode(staffSeq), role)
	return staffSeq
}

// 弱信号计分：同 IP + 同 UA = 60 → 疑似；同网段 + UA = 45 不够；公共信号（超过 20 个账号共用）不计分；驳回后只有得分更高才重新待确认；
// 确认后两人并组。
func TestSuspectScoring(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(0, "", false)
	b := k.User(0, "", false)
	c := k.User(0, "", false)
	sig(k, a, enum.SignalLoginIP, "ip-1")
	sig(k, b, enum.SignalCallIP, "ip-1") // 登录 IP 与调用 IP 同一类
	sig(k, a, enum.SignalUA, "ua-1")
	sig(k, b, enum.SignalUA, "ua-1")
	sig(k, a, enum.SignalIPPrefix, "net-1")
	sig(k, c, enum.SignalIPPrefix, "net-1")
	sig(k, c, enum.SignalUA, "ua-1")
	// 公共 UA：再来 21 个账号共用 ua-pub，a 与 c 都有，不应计分
	sig(k, a, enum.SignalUA, "ua-pub")
	sig(k, c, enum.SignalUA, "ua-pub")
	for i := 0; i < 21; i++ {
		x := k.User(0, "", false)
		sig(k, x, enum.SignalUA, "ua-pub")
	}
	aged(k, b, c)
	res := refreshNodes(t, k, r, false, un(a))
	if res.Suspects != 1 {
		t.Fatalf("suspects %+v", res)
	}
	lo, hi := min(a, b), max(a, b)
	if n := k.Int64(`SELECT score FROM account_suspects WHERE user_a = $1 AND user_b = $2 AND status = 1`, lo, hi); n != 60 {
		t.Fatalf("score %d", n)
	}
	if n := k.Int64(`SELECT count(*) FROM account_suspects WHERE $1 IN (user_a, user_b)`, c); n != 0 {
		t.Fatalf("subnet+ua should not be suspect: %d", n)
	}
	// 再跑一次不重复写、不刷新 updated_at
	before := k.Int64(`SELECT extract(epoch FROM updated_at)::bigint FROM account_suspects`)
	refreshNodes(t, k, r, false, un(a))
	if n := k.Int64(`SELECT count(*) FROM account_suspects`); n != 1 || k.Int64(`SELECT extract(epoch FROM updated_at)::bigint FROM account_suspects`) != before {
		t.Fatal("rewrite")
	}
	// 驳回 → 得分不变不再出现；加邀请关系后 90 分重新待确认
	k.Exec(`UPDATE account_suspects SET status = 3, dismissed_score = score`)
	refreshNodes(t, k, r, true)
	if n := k.Int64(`SELECT count(*) FROM account_suspects WHERE status = 1`); n != 0 {
		t.Fatal("dismissed reopened without new evidence")
	}
	k.Exec(`UPDATE users SET invited_by = $1 WHERE id = $2`, a, b)
	refreshNodes(t, k, r, true)
	if n := k.Int64(`SELECT score FROM account_suspects WHERE status = 1`); n != 90 {
		t.Fatalf("reopen score %d", n)
	}
	// 确认（同一事务里并组）
	k.Exec(`UPDATE account_suspects SET status = 2`)
	refreshNodes(t, k, r, false, un(a), un(b))
	if groupOf(k, a) == 0 || groupOf(k, a) != groupOf(k, b) {
		t.Fatal("confirmed suspect not merged")
	}
}

// 同组买卖（视同自买）：成交打剔除标记、在原桶上累加 reversed_related_n、立即按 account_group 暂挂；
// 财务确认冲正后撤标记（不重复剔除）；拆组后撤标记并减回。
func TestSelfGroupTrades(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	seller := k.User(enum.KYCEnterprise, "S", true)
	buyer := k.User(enum.KYCIndividual, "B", false)
	other := k.User(enum.KYCIndividual, "O", false)
	ended := time.Now().Add(-time.Hour).Truncate(time.Minute)
	e1, u1, _ := k.Deal(seller, buyer, 10_000_000, ended)
	_, _, _ = k.Deal(seller, other, 10_000_000, ended)
	bucket := k.Int64(`SELECT extract(epoch FROM date_bin('5 minutes', request_time, TIMESTAMPTZ '2000-01-01 00:00:00+00'))::bigint FROM usage_records WHERE id = $1`, u1)
	k.Exec(`INSERT INTO listing_stats_5m (listing_id, bucket_start, req_n, success_n) VALUES (42, to_timestamp($1), 2, 2)`, bucket)
	stat := func() (int64, int64) {
		var n, tok int64
		if err := k.DB.QueryRow(context.Background(), `SELECT reversed_related_n, reversed_related_tokens FROM listing_stats_5m WHERE listing_id = 42 AND bucket_start = to_timestamp($1)`, bucket).Scan(&n, &tok); err != nil {
			t.Fatal(err)
		}
		return n, tok
	}
	sig(k, seller, enum.SignalDevice, "same-device")
	sig(k, buyer, enum.SignalDevice, "same-device")
	res := refreshNodes(t, k, r, false, un(buyer))
	if res.MarkedAdd != 1 || len(res.NewSelfPairs) != 1 {
		t.Fatalf("marked %+v", res)
	}
	if n, tok := stat(); n != 1 || tok != 300 {
		t.Fatalf("stats after mark %d %d", n, tok)
	}
	// 立即暂挂：MatchPair 命中 account_group → related_party_links + 风控事件 + hold
	ms, _ := riskcore.MatchPair(k.Ctx, k.DB, buyer, seller)
	if len(ms) != 1 || ms[0].Signal != enum.RelAccountGroup {
		t.Fatalf("match %v", ms)
	}
	if n := k.Int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND hold_flags & $2 <> 0`, e1, enum.HoldRelatedParty); n != 1 {
		t.Fatal("not held")
	}
	if n := k.Int64(`SELECT count(*) FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2 AND signal = 8`, buyer, seller); n != 1 {
		t.Fatal("no link")
	}
	// 再跑不重复
	if res := refreshNodes(t, k, r, true); res.MarkedAdd != 0 || res.MarkedDrop != 0 {
		t.Fatalf("idempotent %+v", res)
	}
	// 财务确认 → 冲正（settlement 累加一次）→ 撤标记减回：总共仍是 1
	err := db.InTx(k.Ctx, k.DB, func(tx pgx.Tx) error { _, err := r.reversePair(k.Ctx, tx, buyer, seller); return err })
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := stat(); n != 1 {
		t.Fatalf("double exclusion after reversal: %d", n)
	}
	if n := k.Int64(`SELECT count(*) FROM account_group_trades`); n != 0 {
		t.Fatalf("marker left %d", n)
	}

	// 另一笔：拆组后撤标记
	e2, _, _ := k.Deal(seller, buyer, 5_000_000, ended)
	refreshNodes(t, k, r, false, un(buyer))
	if n := k.Int64(`SELECT count(*) FROM account_group_trades WHERE entry_id = $1`, e2); n != 1 {
		t.Fatal("second marker")
	}
	k.Exec(`INSERT INTO account_signal_exclusions (signal_key, category, reason, created_by) VALUES ('device:same-device', 'device', '共用电脑', $1)`, insertStaff(k, 3))
	res = refreshNodes(t, k, r, false, un(buyer))
	if res.MarkedDrop != 1 || groupOf(k, buyer) != 0 {
		t.Fatalf("drop after split %+v", res)
	}
	if n, _ := stat(); n != 1 {
		t.Fatalf("stats after split %d", n)
	}
}

// 同网段 + 同 UA（45，不报）再叠上「24 小时内先后首次出现」（+10）与「两小时内注册」（+10）= 65，列为疑似，证据带注册相隔分钟数。
func TestSuspectTimeProximity(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(0, "", false)
	b := k.User(0, "", false)
	k.Exec(`UPDATE users SET created_at = now() - interval '40 minutes' WHERE id = $1`, b)
	for _, u := range []int64{a, b} {
		sig(k, u, enum.SignalIPPrefix, "net-t")
		sig(k, u, enum.SignalUA, "ua-t")
	}
	refreshNodes(t, k, r, false, un(a))
	lo, hi := min(a, b), max(a, b)
	if n := k.Int64(`SELECT score FROM account_suspects WHERE user_a = $1 AND user_b = $2 AND status = 1`, lo, hi); n != 65 {
		t.Fatalf("score %d", n)
	}
	var ev string
	if err := k.DB.QueryRow(k.Ctx, `SELECT evidence::text FROM account_suspects WHERE user_a = $1 AND user_b = $2`, lo, hi).Scan(&ev); err != nil ||
		!strings.Contains(ev, acctgroup.WeakWindow) || !strings.Contains(ev, "注册时间相隔 ") {
		t.Fatalf("evidence %s %v", ev, err)
	}
}
