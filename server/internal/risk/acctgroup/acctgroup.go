// Package acctgroup 是关联账户识别：把强信号相同的账号（与绑定了个人信息的员工）并成「关联账户组」，
// 弱信号按得分列出「疑似关联」待人工确认，并维护同组买卖（视同自买）的统计剔除标记。
//
// 它只依赖 platform，供 risk（定时任务、管理端「关联账户」页、关联比对 MatchPair）、market（等级买家分散度、可信报告样本）、
// procurement（采购单提交 / 复核 / 审批时的发起人关联拦截）共用，避免 import 环。
//
// 强信号（命中即并组）：
//
//	identity  实名证件号（个人 id_no、企业法定代表人、员工绑定的身份证号；同一 HMAC 标签 id_no）
//	uscc      企业统一社会信用代码
//	account   付款账户（充值回调的付款人标识）与结算收款账户（同一 HMAC 标签 account_no，付款账户 = 别人的收款账户也算）
//	device    前端生成并持久化的设备 ID（X-ST-Device-Id）
//	phone     注册手机号 = 员工绑定的手机号
//	user      员工绑定的本人平台账号
//	manual    疑似关联经人工确认
//
// 弱信号（只计分，达到 SuspectThreshold 才列为疑似，需人工确认）：同一 IP（登录或调用）40、同一网段 25（与同 IP 不叠加）、
// 同一 UA 摘要 20、邀请关系 30。一个弱信号值被超过 PublicSignalMax 个账号共用时视为公共信号（大型 NAT、常见浏览器），不计分。
//
// 只存 HMAC 与脱敏提示，不存明文；并查集在内存里算，结果写 account_group_members（只存成员 ≥ 2 的组）。
// 增量（Refresh 给定节点，按强信号与现有组员扩成闭包后重算）与全量（每日兜底）走同一段对账逻辑；全过程持有事务级咨询锁。
package acctgroup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 节点类型（account_group_members.node_kind）。
const (
	NodeUser  int16 = 1
	NodeStaff int16 = 2
)

// 组状态（account_groups.status）。
const (
	GroupActive    int16 = 1
	GroupDissolved int16 = 2
)

// 疑似关联状态（account_suspects.status）。
const (
	SuspectPending   int16 = 1
	SuspectConfirmed int16 = 2
	SuspectDismissed int16 = 3
	// SuspectExpired：待确认期间两个账号已因强信号同组，或得分降到阈值以下（某个弱信号变成公共信号），系统自动结案。
	// 之后再次满足条件（不同组且得分达到阈值）时重新待确认。
	SuspectExpired int16 = 4
)

// 强信号类别。
const (
	CatIdentity = "identity"
	CatUSCC     = "uscc"
	CatAccount  = "account"
	CatDevice   = "device"
	CatPhone    = "phone"
	CatUser     = "user"
	CatManual   = "manual"
)

// 弱信号类别与分值。
const (
	WeakIP     = "ip"
	WeakSubnet = "ip_prefix"
	WeakUA     = "user_agent"
	WeakInvite = "invite"

	WeightIP         = 40
	WeightSubnet     = 25
	WeightUA         = 20
	WeightInvite     = 30
	SuspectThreshold = 60
	PublicSignalMax  = 20
)

// 新增的两项弱信号加分（都要先有其他弱信号才加，单独出现不计分）：
//
//	ip_window  同一 IP / 同一网段，且两个账号第一次出现在这个网络上的时间相隔不超过 WindowGap（24 小时）+10
//	reg_close  两个账号注册时间相隔不超过 RegCloseGap（2 小时）+10
//
// 理由：批量注册的小号是同一时段在同一网络上冒出来、先后注册的；办公室同事长期共用出口，但「第一次出现」与注册时间通常相隔很久。
// 只看「第一次出现」而不看最近使用时间：最近使用时间随每次登录、调用刷新，长期共用出口的人几乎总是重叠，会把不报的
// 「同网段 + 同 UA」（45）普遍抬到 60。现在它要再叠上「同一天首次出现」和「两小时内注册」两项（65）才报。
const (
	WeakWindow   = "ip_window"
	WeakRegClose = "reg_close"

	WeightWindow   = 10
	WeightRegClose = 10
	WindowGap      = 24 * time.Hour
	RegCloseGap    = 2 * time.Hour
)

// CatLabel 是类别的中文名（管理端展示）。
var CatLabel = map[string]string{
	CatIdentity: "实名证件号", CatUSCC: "统一社会信用代码", CatAccount: "付款 / 收款账户", CatDevice: "设备 ID", CatPhone: "手机号",
	CatUser: "员工本人账号", CatManual: "人工确认", WeakIP: "同一 IP", WeakSubnet: "同一网段", WeakUA: "同一浏览器 UA", WeakInvite: "邀请关系",
	WeakWindow: "同一网络 24 小时内先后首次出现", WeakRegClose: "注册时间接近",
}

// lockKey 是并组对账的事务级咨询锁（增量、全量、人工确认、采购提交时的同步刷新互斥）。
const lockKey = 46_000_001

// Node 是并查集的一个节点（用户或员工）。
type Node struct {
	Kind int16
	ID   int64
}

// Ref 是对外 ID（用户 usr_、员工 stf_）。
func (n Node) Ref() string {
	if n.Kind == NodeStaff {
		return ids.Format(ids.Staff, n.ID)
	}
	return ids.Format(ids.User, n.ID)
}

// KeyRef 是一个强信号键的对外指纹（sha256 前 12 位十六进制），管理端用它指认「忽略哪个信号」，不暴露 HMAC 本身。
func KeyRef(key string) string {
	s := sha256.Sum256([]byte(key))
	return hex.EncodeToString(s[:6])
}

// Category 返回键的类别（键形如 类别:值）。
func Category(key string) string {
	c, _, _ := strings.Cut(key, ":")
	return c
}

// source 是一类强信号的来源：byNode 取给定节点的值，byValue 取持有给定值的节点。$1 是 ID 或值数组，$2 为真时不过滤（全量）。
type source struct {
	cat     string
	kind    int16
	byNode  string
	byValue string
}

func sigSource(cat string, kind int16) source {
	k := strconv.Itoa(int(kind))
	return source{cat: cat, kind: NodeUser,
		byNode:  `SELECT user_id, value_hash FROM identity_signals WHERE kind = ` + k + ` AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, value_hash FROM identity_signals WHERE kind = ` + k + ` AND value_hash = ANY($1::text[])`}
}

var sources = []source{
	sigSource(CatDevice, enum.SignalDevice),
	sigSource(CatAccount, enum.SignalPayAccount),
	sigSource(CatPhone, enum.SignalPhone),
	{cat: CatAccount, kind: NodeUser,
		byNode:  `SELECT user_id, payer_account_hash FROM recharge_orders WHERE payer_account_hash IS NOT NULL AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, payer_account_hash FROM recharge_orders WHERE payer_account_hash = ANY($1::text[])`},
	{cat: CatAccount, kind: NodeUser,
		byNode:  `SELECT user_id, account_no_hash FROM payout_accounts WHERE status <> 4 AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, account_no_hash FROM payout_accounts WHERE status <> 4 AND account_no_hash = ANY($1::text[])`},
	{cat: CatIdentity, kind: NodeUser,
		byNode:  `SELECT user_id, id_no_hash FROM identity_verifications WHERE status = 3 AND kind = 1 AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, id_no_hash FROM identity_verifications WHERE status = 3 AND kind = 1 AND id_no_hash = ANY($1::text[])`},
	{cat: CatUSCC, kind: NodeUser,
		byNode:  `SELECT user_id, id_no_hash FROM identity_verifications WHERE status = 3 AND kind = 2 AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, id_no_hash FROM identity_verifications WHERE status = 3 AND kind = 2 AND id_no_hash = ANY($1::text[])`},
	{cat: CatIdentity, kind: NodeUser,
		byNode:  `SELECT user_id, legal_person_hash FROM identity_verifications WHERE status = 3 AND legal_person_hash IS NOT NULL AND ($2 OR user_id = ANY($1::bigint[]))`,
		byValue: `SELECT user_id, legal_person_hash FROM identity_verifications WHERE status = 3 AND legal_person_hash = ANY($1::text[])`},
	{cat: CatManual, kind: NodeUser,
		byNode: `SELECT user_a, id::text FROM account_suspects WHERE status = 2 AND ($2 OR user_a = ANY($1::bigint[]))
			UNION ALL SELECT user_b, id::text FROM account_suspects WHERE status = 2 AND ($2 OR user_b = ANY($1::bigint[]))`,
		byValue: `SELECT user_a, id::text FROM account_suspects WHERE status = 2 AND id::text = ANY($1::text[])
			UNION ALL SELECT user_b, id::text FROM account_suspects WHERE status = 2 AND id::text = ANY($1::text[])`},
	{cat: CatPhone, kind: NodeStaff,
		byNode:  `SELECT staff_id, phone_hash FROM staff_identities WHERE phone_hash IS NOT NULL AND ($2 OR staff_id = ANY($1::bigint[]))`,
		byValue: `SELECT staff_id, phone_hash FROM staff_identities WHERE phone_hash = ANY($1::text[])`},
	{cat: CatIdentity, kind: NodeStaff,
		byNode:  `SELECT staff_id, id_no_hash FROM staff_identities WHERE id_no_hash IS NOT NULL AND ($2 OR staff_id = ANY($1::bigint[]))`,
		byValue: `SELECT staff_id, id_no_hash FROM staff_identities WHERE id_no_hash = ANY($1::text[])`},
	{cat: CatUser, kind: NodeStaff,
		byNode:  `SELECT staff_id, linked_user_id::text FROM staff_identities WHERE linked_user_id IS NOT NULL AND ($2 OR staff_id = ANY($1::bigint[]))`,
		byValue: `SELECT staff_id, linked_user_id::text FROM staff_identities WHERE linked_user_id::text = ANY($1::text[])`},
}

type keyset map[Node]map[string]bool

func (k keyset) add(n Node, key string) bool {
	m := k[n]
	if m == nil {
		m = map[string]bool{}
		k[n] = m
	}
	if m[key] {
		return false
	}
	m[key] = true
	return true
}

func split(nodes []Node) (users, staff []int64) {
	users, staff = []int64{}, []int64{}
	for _, n := range nodes {
		if n.Kind == NodeStaff {
			staff = append(staff, n.ID)
		} else {
			users = append(users, n.ID)
		}
	}
	return
}

func scanPairs(ctx context.Context, q db.Querier, sql string, args ...any) ([][2]string, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var vals [][2]string
	var owners []int64
	for rows.Next() {
		var id int64
		var v *string
		if err := rows.Scan(&id, &v); err != nil {
			return nil, nil, err
		}
		if v == nil || *v == "" {
			continue
		}
		owners = append(owners, id)
		vals = append(vals, [2]string{"", *v})
	}
	return vals, owners, rows.Err()
}

// keysOf 取节点的强信号键（all 为真时取全部节点）。用户节点另有隐含键 user:<id>（员工绑定本人账号时相连）。
func keysOf(ctx context.Context, q db.Querier, nodes []Node, all bool, out keyset) error {
	users, staff := split(nodes)
	for _, s := range sources {
		arg := users
		if s.kind == NodeStaff {
			arg = staff
		}
		if !all && len(arg) == 0 {
			continue
		}
		vals, owners, err := scanPairs(ctx, q, s.byNode, arg, all)
		if err != nil {
			return err
		}
		for i, v := range vals {
			n := Node{s.kind, owners[i]}
			out.add(n, s.cat+":"+v[1])
			if n.Kind == NodeUser {
				out.add(n, CatUser+":"+strconv.FormatInt(n.ID, 10))
			} else if s.cat == CatUser {
				// 员工绑定的本人账号：直接把那个用户带进来（外键保证存在）
				if uid, err := strconv.ParseInt(v[1], 10, 64); err == nil {
					out.add(Node{NodeUser, uid}, CatUser+":"+v[1])
				}
			}
		}
	}
	for _, u := range users {
		out.add(Node{NodeUser, u}, CatUser+":"+strconv.FormatInt(u, 10))
	}
	return nil
}

// nodesOf 取持有给定键的节点（写进 out）。
func nodesOf(ctx context.Context, q db.Querier, keys []string, out keyset) error {
	byCat := map[string][]string{}
	for _, k := range keys {
		c, v, _ := strings.Cut(k, ":")
		byCat[c] = append(byCat[c], v)
	}
	for _, s := range sources {
		vs := byCat[s.cat]
		if len(vs) == 0 {
			continue
		}
		vals, owners, err := scanPairs(ctx, q, s.byValue, vs)
		if err != nil {
			return err
		}
		for i, v := range vals {
			out.add(Node{s.kind, owners[i]}, s.cat+":"+v[1])
		}
	}
	// user:<id> 指向用户本人
	for _, v := range byCat[CatUser] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			var ok bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&ok); err != nil {
				return err
			}
			if ok {
				out.add(Node{NodeUser, id}, CatUser+":"+v)
			}
		}
	}
	return nil
}

// members 取现有组员：all 为真时取全部，否则取给定节点所在组的全部组员。返回 节点 → 组。
func members(ctx context.Context, q db.Querier, nodes []Node, all bool) (map[Node]int64, error) {
	users, staff := split(nodes)
	rows, err := q.Query(ctx, `SELECT node_kind, node_id, group_id FROM account_group_members
		WHERE $3 OR group_id IN (SELECT group_id FROM account_group_members
		                          WHERE (node_kind = 1 AND node_id = ANY($1)) OR (node_kind = 2 AND node_id = ANY($2)))`, users, staff, all)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Node]int64{}
	for rows.Next() {
		var n Node
		var g int64
		if err := rows.Scan(&n.Kind, &n.ID, &g); err != nil {
			return nil, err
		}
		out[n] = g
	}
	return out, rows.Err()
}

func exclusions(ctx context.Context, q db.Querier) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT signal_key FROM account_signal_exclusions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// Result 是一次对账的结果。
type Result struct {
	Nodes      int `json:"nodes"`       // 参与计算的节点数（闭包大小）
	Groups     int `json:"groups"`      // 计算后有效的组数（闭包内）
	Formed     int `json:"formed"`      // 新成组
	Joined     int `json:"joined"`      // 并入某组的节点次数
	Left       int `json:"left"`        // 移出某组的节点次数
	Dissolved  int `json:"dissolved"`   // 解散的组
	Suspects   int `json:"suspects"`    // 新增或重新待确认的疑似关联
	MarkedAdd  int `json:"marked_add"`  // 新增的同组成交剔除标记
	MarkedDrop int `json:"marked_drop"` // 撤掉的剔除标记
	Expired    int `json:"expired"`     // 自动失效的待确认疑似关联
	// NewSelfPairs 是本次新打上剔除标记的（买家, 卖家）对，risk 据此立即做关联暂挂。
	NewSelfPairs [][2]int64 `json:"-"`

	// deferStats 为真时 listing_stats_5m 的剔除数累加先记在 pending，由 FlushStats 在事务最后一步写（缩短与入账 flushStats 的行锁交叠）。
	deferStats bool
	pending    map[bucket][2]int64
}

// Options 是一次对账的参数。
type Options struct {
	Nodes  []Node         // 增量：从这些节点出发（Full 为真时忽略）
	Full   bool           // 全量重建
	Hasher *crypto.Hasher // 全量时给老用户补手机号信号；可为 nil
	Now    time.Time
	// ActorType / ActorID 写进组事件（系统任务为 ActorSystem）
	ActorType int16
	ActorID   int64
	// TradesSince：同组成交剔除标记从这个时间之后的成交算起（零值 = Now 前 40 天）
	TradesSince time.Time
	// SkipTrades：只重算组与疑似关联，不动同组成交剔除标记（采购提交 / 复核 / 审批、人工处理前的回避检查用；
	// 新并入的成员由下一轮增量任务按 joined_at 选中，补打标记并立即暂挂）。
	SkipTrades bool
	// DeferStats：剔除数累加推迟到调用方 FlushStats（risk 在暂挂之后、提交之前调）。
	DeferStats bool
}

// FlushStats 把推迟的 listing_stats_5m 剔除数累加写进去（DeferStats 时由调用方在事务最后调；没有推迟的什么也不做）。
func FlushStats(ctx context.Context, q db.Querier, res *Result) error {
	if res == nil || len(res.pending) == 0 {
		return nil
	}
	agg := res.pending
	res.pending = nil
	return bump(ctx, q, agg, 1)
}

// Refresh 重算节点所在的关联组（增量）或全部（全量），再更新疑似关联与同组成交剔除标记。q 必须是事务。
func Refresh(ctx context.Context, q db.Querier, o Options) (*Result, error) {
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return nil, err
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.ActorType == 0 {
		o.ActorType = enum.ActorSystem
	}
	if o.Hasher != nil {
		if o.Full {
			if err := backfillPhones(ctx, q, o.Hasher, o.Now); err != nil {
				return nil, err
			}
		} else if users, _ := split(o.Nodes); len(users) > 0 {
			// 增量也给起点里的老用户补手机号信号（上线前注册、之后没再登录的供应商）
			if err := backfillPhonesFor(ctx, q, o.Hasher, users, o.Now); err != nil {
				return nil, err
			}
		}
	}
	keys := keyset{}
	var cur map[Node]int64
	var err error
	if o.Full {
		if err := keysOf(ctx, q, nil, true, keys); err != nil {
			return nil, err
		}
		if cur, err = members(ctx, q, nil, true); err != nil {
			return nil, err
		}
	} else {
		if cur, err = closure(ctx, q, o.Nodes, keys); err != nil {
			return nil, err
		}
	}
	excl, err := exclusions(ctx, q)
	if err != nil {
		return nil, err
	}
	res := &Result{deferStats: o.DeferStats}
	if err := reconcile(ctx, q, keys, cur, excl, o, res); err != nil {
		return nil, err
	}
	var touched []int64
	if !o.Full {
		touched, _ = split(o.Nodes)
	}
	if err := scoreSuspects(ctx, q, touched, o.Full, o.Now, res); err != nil {
		return nil, err
	}
	if o.SkipTrades {
		return res, nil
	}
	since := o.TradesSince
	if since.IsZero() {
		since = o.Now.AddDate(0, 0, -40)
	}
	if o.Full {
		if err := reconcileTrades(ctx, q, since, nil, nil, res); err != nil {
			return nil, err
		}
		return res, nil
	}
	var closureUsers []int64
	for n := range keys {
		if n.Kind == NodeUser {
			closureUsers = append(closureUsers, n.ID)
		}
	}
	sort.Slice(closureUsers, func(i, j int) bool { return closureUsers[i] < closureUsers[j] })
	if len(closureUsers) > 0 {
		if err := reconcileTrades(ctx, q, since, closureUsers, nil, res); err != nil {
			return nil, err
		}
	}
	recent := o.Now.Add(-2 * time.Hour)
	if recent.Before(since) {
		recent = since
	}
	if err := reconcileTrades(ctx, q, recent, nil, nil, res); err != nil {
		return nil, err
	}
	return res, nil
}

// closure 从起点出发，沿强信号与现有组员扩到闭包；keys 里写入闭包内每个节点的全部强信号键。返回闭包内节点的现有组。
func closure(ctx context.Context, q db.Querier, start []Node, keys keyset) (map[Node]int64, error) {
	in := map[Node]bool{}
	cur := map[Node]int64{}
	seenKey := map[string]bool{}
	frontier := []Node{}
	push := func(n Node) {
		if !in[n] {
			in[n] = true
			frontier = append(frontier, n)
		}
	}
	for _, n := range start {
		push(n)
	}
	for round := 0; len(frontier) > 0 && round < 50; round++ {
		batch := frontier
		frontier = nil
		mates, err := members(ctx, q, batch, false)
		if err != nil {
			return nil, err
		}
		for n, g := range mates {
			cur[n] = g
			push(n)
		}
		fresh := keyset{}
		if err := keysOf(ctx, q, batch, false, fresh); err != nil {
			return nil, err
		}
		var newKeys []string
		for n, ks := range fresh {
			for k := range ks {
				keys.add(n, k)
				if !seenKey[k] {
					seenKey[k] = true
					newKeys = append(newKeys, k)
				}
			}
		}
		if len(newKeys) == 0 {
			continue
		}
		holders := keyset{}
		if err := nodesOf(ctx, q, newKeys, holders); err != nil {
			return nil, err
		}
		for n, ks := range holders {
			for k := range ks {
				keys.add(n, k)
			}
			push(n)
		}
	}
	// 闭包里新进来的节点（一轮还没取它的键）在下一轮已处理；最后一轮加进来的再补一次键
	if len(frontier) > 0 {
		if err := keysOf(ctx, q, frontier, false, keys); err != nil {
			return nil, err
		}
	}
	for n := range in {
		if _, ok := keys[n]; !ok {
			keys[n] = map[string]bool{}
		}
	}
	return cur, nil
}

// uf 是并查集。
type uf struct{ p map[Node]Node }

func (u *uf) find(n Node) Node {
	if _, ok := u.p[n]; !ok {
		u.p[n] = n
	}
	for u.p[n] != n {
		u.p[n] = u.p[u.p[n]]
		n = u.p[n]
	}
	return n
}

func (u *uf) union(a, b Node) {
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	if less(rb, ra) {
		ra, rb = rb, ra
	}
	u.p[rb] = ra
}

func less(a, b Node) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.ID < b.ID
}

// Components 是并查集的结果（纯函数，便于测试）：按键把节点连起来，忽略 excl 里的键；返回成员 ≥ 2 的组件（组内按节点排序，组件按大小降序）。
func Components(keys map[Node]map[string]bool, excl map[string]bool) [][]Node {
	u := &uf{p: map[Node]Node{}}
	first := map[string]Node{}
	for n, ks := range keys {
		u.find(n)
		for k := range ks {
			if excl[k] {
				continue
			}
			if f, ok := first[k]; ok {
				u.union(f, n)
			} else {
				first[k] = n
			}
		}
	}
	byRoot := map[Node][]Node{}
	for n := range keys {
		r := u.find(n)
		byRoot[r] = append(byRoot[r], n)
	}
	var out [][]Node
	for _, c := range byRoot {
		if len(c) < 2 {
			continue
		}
		sort.Slice(c, func(i, j int) bool { return less(c[i], c[j]) })
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return less(out[i][0], out[j][0])
	})
	return out
}

// AssignGroups 给每个组件挑组 ID（纯函数）：沿用组件里现有成员最多的那个旧组（并列取小的），一个旧组只给一个组件；
// 没有可沿用的返回 0（调用方新建）。返回与 comps 同序。
func AssignGroups(comps [][]Node, cur map[Node]int64) []int64 {
	used := map[int64]bool{}
	out := make([]int64, len(comps))
	for i, c := range comps {
		cnt := map[int64]int{}
		for _, n := range c {
			if g := cur[n]; g != 0 {
				cnt[g]++
			}
		}
		best := int64(0)
		for g, k := range cnt {
			if used[g] {
				continue
			}
			if best == 0 || k > cnt[best] || (k == cnt[best] && g < best) {
				best = g
			}
		}
		if best != 0 {
			used[best] = true
		}
		out[i] = best
	}
	return out
}

func event(ctx context.Context, q db.Querier, gid int64, action string, n *Node, detail any, o Options) error {
	b, _ := json.Marshal(detail)
	if detail == nil {
		b = []byte(`{}`)
	}
	var nk, nid any
	if n != nil {
		nk, nid = n.Kind, n.ID
	}
	var actor any
	if o.ActorID != 0 {
		actor = o.ActorID
	}
	_, err := q.Exec(ctx, `INSERT INTO account_group_events (id, group_id, action, node_kind, node_id, detail, actor_type, actor_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, ids.New(), gid, action, nk, nid, b, o.ActorType, actor, o.Now)
	return err
}

// Event 写一条组事件（risk 的人工操作用）。
func Event(ctx context.Context, q db.Querier, gid int64, action string, n *Node, detail any, actorType int16, actorID int64, now time.Time) error {
	return event(ctx, q, gid, action, n, detail, Options{ActorType: actorType, ActorID: actorID, Now: now})
}

func reconcile(ctx context.Context, q db.Querier, keys keyset, cur map[Node]int64, excl map[string]bool, o Options, res *Result) error {
	for n := range cur {
		if _, ok := keys[n]; !ok {
			keys[n] = map[string]bool{}
		}
	}
	res.Nodes = len(keys)
	comps := Components(keys, excl)
	gids := AssignGroups(comps, cur)
	next := map[Node]int64{}
	used := map[int64]bool{}
	for i, c := range comps {
		gid := gids[i]
		var nu, ns int
		for _, n := range c {
			if n.Kind == NodeStaff {
				ns++
			} else {
				nu++
			}
		}
		if gid == 0 {
			gid = ids.New()
			if _, err := q.Exec(ctx, `INSERT INTO account_groups (id, status, user_count, staff_count, created_at, updated_at)
				VALUES ($1, 1, $2, $3, $4, $4)`, gid, nu, ns, o.Now); err != nil {
				return err
			}
			res.Formed++
			if err := event(ctx, q, gid, "formed", nil, map[string]any{"members": len(c)}, o); err != nil {
				return err
			}
		} else if _, err := q.Exec(ctx, `UPDATE account_groups SET status = 1, dissolved_at = NULL, user_count = $2, staff_count = $3,
				updated_at = CASE WHEN user_count <> $2 OR staff_count <> $3 OR status <> 1 THEN $4 ELSE updated_at END WHERE id = $1`,
			gid, nu, ns, o.Now); err != nil {
			return err
		}
		used[gid] = true
		// 组内每个键出现几次：并入说明只写与组内其他成员相同的类别
		kc := map[string]int{}
		for _, n := range c {
			for k := range keys[n] {
				if !excl[k] {
					kc[k]++
				}
			}
		}
		for _, n := range c {
			next[n] = gid
			if cur[n] == gid {
				continue
			}
			via := map[string]bool{}
			for k := range keys[n] {
				if kc[k] > 1 && !excl[k] {
					via[Category(k)] = true
				}
			}
			cats := make([]string, 0, len(via))
			for k := range via {
				cats = append(cats, k)
			}
			sort.Strings(cats)
			if _, err := q.Exec(ctx, `INSERT INTO account_group_members (node_kind, node_id, group_id, joined_at) VALUES ($1, $2, $3, $4)
				ON CONFLICT (node_kind, node_id) DO UPDATE SET group_id = EXCLUDED.group_id, joined_at = EXCLUDED.joined_at`,
				n.Kind, n.ID, gid, o.Now); err != nil {
				return err
			}
			nn := n
			if g := cur[n]; g != 0 {
				res.Left++
				if err := event(ctx, q, g, "left", &nn, map[string]any{"to_group": ids.Format(ids.AccountGroup, gid)}, o); err != nil {
					return err
				}
			}
			res.Joined++
			if err := event(ctx, q, gid, "joined", &nn, map[string]any{"via": cats}, o); err != nil {
				return err
			}
		}
	}
	res.Groups = len(comps)
	old := map[int64]bool{}
	for n, g := range cur {
		old[g] = true
		if next[n] != 0 {
			continue
		}
		if _, err := q.Exec(ctx, `DELETE FROM account_group_members WHERE node_kind = $1 AND node_id = $2`, n.Kind, n.ID); err != nil {
			return err
		}
		res.Left++
		nn := n
		if err := event(ctx, q, g, "left", &nn, map[string]any{"reason": "no_shared_signal"}, o); err != nil {
			return err
		}
	}
	for g := range old {
		if used[g] {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE account_groups SET status = 2, user_count = 0, staff_count = 0, dissolved_at = $2, updated_at = $2
			WHERE id = $1 AND status = 1`, g, o.Now); err != nil {
			return err
		}
		res.Dissolved++
		if err := event(ctx, q, g, "dissolved", nil, nil, o); err != nil {
			return err
		}
	}
	return nil
}

// backfillPhones 给还没有手机号信号的用户补一条（老用户；新用户注册 / 登录时 account 已写）。
// 按 id 分页走完全部用户（原来不排序 LIMIT 5000，手机号无效的老用户每天占满名额，后面的用户一直轮不到）。
func backfillPhones(ctx context.Context, q db.Querier, h *crypto.Hasher, now time.Time) error {
	var after int64
	for {
		list, err := phonesToFill(ctx, q, `SELECT u.id, u.phone FROM users u WHERE u.id > $2
			AND NOT EXISTS (SELECT 1 FROM identity_signals s WHERE s.user_id = u.id AND s.kind = $1) ORDER BY u.id LIMIT 5000`, enum.SignalPhone, after)
		if err != nil {
			return err
		}
		for _, x := range list {
			if err := signals.Record(ctx, q, h, x.id, enum.SignalPhone, x.phone, now); err != nil {
				return err
			}
		}
		if len(list) < 5000 {
			return nil
		}
		after = list[len(list)-1].id
	}
}

// backfillPhonesFor 给指定用户补手机号信号（没有的才补）。
func backfillPhonesFor(ctx context.Context, q db.Querier, h *crypto.Hasher, users []int64, now time.Time) error {
	list, err := phonesToFill(ctx, q, `SELECT u.id, u.phone FROM users u WHERE u.id = ANY($2)
		AND NOT EXISTS (SELECT 1 FROM identity_signals s WHERE s.user_id = u.id AND s.kind = $1)`, enum.SignalPhone, users)
	if err != nil {
		return err
	}
	for _, x := range list {
		if err := signals.Record(ctx, q, h, x.id, enum.SignalPhone, x.phone, now); err != nil {
			return err
		}
	}
	return nil
}

// RecordUserPhone 在员工绑定手机号时，给注册手机号就是这个号的用户补写手机号信号（不管他上线后是否登录过）。
// phone 是规范化后的 11 位手机号。返回补写的用户（可能为空）。
func RecordUserPhone(ctx context.Context, q db.Querier, h *crypto.Hasher, phone string, now time.Time) ([]int64, error) {
	if h == nil || phone == "" {
		return nil, nil
	}
	list, err := phonesToFill(ctx, q, `SELECT id, phone FROM users WHERE phone IN ($1, '+86' || $1, '86' || $1)`, phone)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, x := range list {
		if err := signals.Record(ctx, q, h, x.id, enum.SignalPhone, x.phone, now); err != nil {
			return nil, err
		}
		out = append(out, x.id)
	}
	return out, nil
}

type userPhone struct {
	id    int64
	phone string
}

func phonesToFill(ctx context.Context, q db.Querier, sql string, args ...any) ([]userPhone, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []userPhone
	for rows.Next() {
		var x userPhone
		if err := rows.Scan(&x.id, &x.phone); err != nil {
			return nil, err
		}
		list = append(list, x)
	}
	return list, rows.Err()
}
