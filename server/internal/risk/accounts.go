package risk

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/batch"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

// 关联账户识别（「关联账户」）：定时任务、管理端接口、员工个人信息绑定。
// 并组与计分在 risk/acctgroup；这里负责事务、关联暂挂（同组买卖新成交立即按 related_party 暂挂）与审计。

// refresh 在事务里重算并对新出现的同组买卖对做关联暂挂（MatchPair 的 account_group 命中 → related_party_links + 暂挂）。
// listing_stats_5m 的剔除数累加推迟到暂挂之后、本函数返回前才写（入账 flushStats 也写当前 5 分钟桶，缩短行锁交叠）。
func (s *Service) refresh(ctx context.Context, tx pgx.Tx, o acctgroup.Options) (*acctgroup.Result, []int64, error) {
	if o.Now.IsZero() {
		o.Now = s.Clock.Now()
	}
	if o.Hasher == nil {
		o.Hasher = s.Hasher
	}
	o.DeferStats = true
	res, err := acctgroup.Refresh(ctx, tx, o)
	if err != nil {
		return nil, nil, err
	}
	var buyers []int64
	for _, p := range res.NewSelfPairs {
		n, err := s.HoldRelatedPair(ctx, tx, p[0], p[1], 0)
		if err != nil {
			return nil, nil, err
		}
		if n > 0 {
			buyers = append(buyers, p[0])
		}
	}
	if err := acctgroup.FlushStats(ctx, tx, res); err != nil {
		return nil, nil, err
	}
	return res, buyers, nil
}

func addResult(a, b *acctgroup.Result) *acctgroup.Result {
	if a == nil {
		return b
	}
	a.Nodes += b.Nodes
	a.Groups += b.Groups
	a.Formed += b.Formed
	a.Joined += b.Joined
	a.Left += b.Left
	a.Dissolved += b.Dissolved
	a.Suspects += b.Suspects
	a.Expired += b.Expired
	a.MarkedAdd += b.MarkedAdd
	a.MarkedDrop += b.MarkedDrop
	return a
}

// AccountGroupsTick 是 risk.account_groups（每分钟）：水位之后有变化的节点做增量重算；从没全量算过时先全量。
func (s *Service) AccountGroupsTick(ctx context.Context) (*acctgroup.Result, error) {
	wm, _, err := acctgroup.Watermark(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	if wm == nil {
		return s.AccountGroupsFull(ctx, 0)
	}
	now := s.Clock.Now()
	nodes, err := acctgroup.TouchedSince(ctx, s.DB, wm.Add(-2*time.Minute)) // 回看 2 分钟，覆盖提交晚于读取的事务
	if err != nil {
		return nil, err
	}
	// 变化的节点不截断；太多（例如 worker 停了很久）直接全量，否则每 TouchedBatch 个起点一个事务，最后一批才推水位
	if len(nodes) > acctgroup.TouchedFullMax {
		return s.AccountGroupsFull(ctx, 0)
	}
	var res *acctgroup.Result
	var buyers []int64
	for i := 0; i == 0 || i < len(nodes); i += acctgroup.TouchedBatch {
		batch := nodes[i:min(i+acctgroup.TouchedBatch, len(nodes))]
		last := i+acctgroup.TouchedBatch >= len(nodes)
		err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			r, bs, err := s.refresh(ctx, tx, acctgroup.Options{Nodes: batch, Now: now})
			if err != nil {
				return err
			}
			res = addResult(res, r)
			buyers = append(buyers, bs...)
			if !last {
				return nil
			}
			return acctgroup.SetWatermark(ctx, tx, now, false, res)
		})
		if err != nil {
			return res, err
		}
	}
	wallet.NotifyChanged(ctx, s.Redis, buyers...)
	return res, nil
}

// AccountGroupsFull 是 risk.account_groups_full（每日兜底）与管理端「立即重建」：全量重算全部关联组、疑似关联与同组成交标记。
func (s *Service) AccountGroupsFull(ctx context.Context, staffID int64) (*acctgroup.Result, error) {
	now := s.Clock.Now()
	var res *acctgroup.Result
	var buyers []int64
	o := acctgroup.Options{Full: true, Now: now}
	if staffID != 0 {
		o.ActorType, o.ActorID = enum.ActorStaff, staffID
	}
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		if res, buyers, err = s.refresh(ctx, tx, o); err != nil {
			return err
		}
		if err := acctgroup.SetWatermark(ctx, tx, now, true, res); err != nil {
			return err
		}
		if staffID != 0 {
			return audit.Write(ctx, tx, audit.Entry{Action: "account_group.rebuild", ObjectType: "account_group", ObjectID: "all", After: res})
		}
		return nil
	})
	if err == nil {
		wallet.NotifyChanged(ctx, s.Redis, buyers...)
	}
	return res, err
}

// ---- 管理端接口 ----

func registerAccountRoutes(r interface {
	Admin(string, []int16, http.Handler)
}, s *Service, ops, opsFin, super []int16) {
	h := httpx.Handle
	r.Admin("GET /api/admin/account-groups/summary", opsFin, h(s.handleGroupSummary))
	r.Admin("GET /api/admin/account-groups", opsFin, h(s.handleGroups))
	r.Admin("GET /api/admin/account-groups/{id}", opsFin, h(s.handleGroup))
	r.Admin("POST /api/admin/account-groups/rebuild", super, h(s.handleRebuild))
	r.Admin("POST /api/admin/account-groups/{id}/exclude-signal", super, h(s.handleExclude))
	r.Admin("GET /api/admin/account-signal-exclusions", opsFin, h(s.handleExclusions))
	r.Admin("POST /api/admin/account-signal-exclusions/{ref}/restore", super, h(s.handleRestore))
	r.Admin("GET /api/admin/account-suspects", opsFin, h(s.handleSuspects))
	r.Admin("POST /api/admin/account-suspects/{id}/confirm", opsFin, h(s.handleSuspectDecide(true)))
	r.Admin("POST /api/admin/account-suspects/{id}/dismiss", opsFin, h(s.handleSuspectDecide(false)))
	r.Admin("POST /api/admin/account-suspects/batch-dismiss", opsFin, h(s.handleSuspectBatchDismiss))
	r.Admin("POST /api/admin/account-suspects/{id}/revoke", super, h(s.handleSuspectRevoke))
	r.Admin("GET /api/admin/staff-identities", super, h(s.handleStaffIdentities))
	r.Admin("PUT /api/admin/staff-identities/{staff_id}", super, h(s.handleStaffIdentityPut))
	_ = ops
}

// GroupSummary 是 GET /api/admin/account-groups/summary。
type GroupSummary struct {
	Groups          int64      `json:"groups"`
	Users           int64      `json:"users"`
	Staff           int64      `json:"staff"`
	GroupsWithStaff int64      `json:"groups_with_staff"`
	PendingSuspects int64      `json:"pending_suspects"`
	SuspectConfirm  int64      `json:"suspects_to_confirm"` // 待确认里需要人确认的（有成交；开关关掉时 = 全部待确认）
	SuspectWatch    int64      `json:"suspects_watching"`   // 待确认里只观察的（没有成交）
	SelfTrades30d   int64      `json:"self_trades_30d"`
	Exclusions      int64      `json:"exclusions"`
	Watermark       *time.Time `json:"watermark"`
	LastFullAt      *time.Time `json:"last_full_at"`
	Rules           any        `json:"rules"`
}

func accountRules() map[string]any {
	return map[string]any{
		"strong":            []string{acctgroup.CatIdentity, acctgroup.CatUSCC, acctgroup.CatAccount, acctgroup.CatDevice, acctgroup.CatPhone, acctgroup.CatUser, acctgroup.CatManual},
		"weak":              map[string]int{acctgroup.WeakIP: acctgroup.WeightIP, acctgroup.WeakSubnet: acctgroup.WeightSubnet, acctgroup.WeakUA: acctgroup.WeightUA, acctgroup.WeakInvite: acctgroup.WeightInvite, acctgroup.WeakWindow: acctgroup.WeightWindow, acctgroup.WeakRegClose: acctgroup.WeightRegClose}, // 加 ip_window、reg_close
		"suspect_threshold": acctgroup.SuspectThreshold,
		"public_signal_max": acctgroup.PublicSignalMax,
		"labels":            acctgroup.CatLabel,
	}
}

func (s *Service) handleGroupSummary(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var o GroupSummary
	if err := s.DB.QueryRow(ctx, `SELECT
		  (SELECT count(*) FROM account_groups WHERE status = 1),
		  (SELECT count(*) FROM account_group_members WHERE node_kind = 1),
		  (SELECT count(*) FROM account_group_members WHERE node_kind = 2),
		  (SELECT count(*) FROM account_groups WHERE status = 1 AND staff_count > 0),
		  (SELECT count(*) FROM account_suspects WHERE status = 1),
		  (SELECT count(*) FROM account_group_trades WHERE created_at > $1),
		  (SELECT count(*) FROM account_signal_exclusions)`, s.Clock.Now().AddDate(0, 0, -30)).
		Scan(&o.Groups, &o.Users, &o.Staff, &o.GroupsWithStaff, &o.PendingSuspects, &o.SelfTrades30d, &o.Exclusions); err != nil {
		return err
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM account_suspects a WHERE `+SuspectNeedsHumanSQL(SuspectReviewMinAmount(ctx, s.Settings))).
		Scan(&o.SuspectConfirm); err != nil {
		return err
	}
	o.SuspectWatch = o.PendingSuspects - o.SuspectConfirm
	var err error
	if o.Watermark, o.LastFullAt, err = acctgroup.Watermark(ctx, s.DB); err != nil {
		return err
	}
	o.Rules = accountRules()
	httpx.OK(w, o)
	return nil
}

// GroupRow 是关联组列表的一行。
type GroupRow struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"` // active / dissolved
	UserCount   int64      `json:"user_count"`
	StaffCount  int64      `json:"staff_count"`
	SellerCount int64      `json:"seller_count"`
	Members     []string   `json:"member_names"` // 前 5 个成员的显示名（脱敏）
	Categories  []string   `json:"categories"`   // 组内现有成员之间当前仍有效的强信号类别（已移出成员、判为公共信号、已撤销 / 失效的不算；历史见详情的变更记录）
	SelfTrades  int64      `json:"self_trades"`  // 同组买卖被剔除的成交笔数（近 40 天对账范围）
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Dissolved   *time.Time `json:"dissolved_at"`
}

// memberLabels 把成员名称补全：没有名称的用对外 ID（usr_ / stf_），不再整条丢掉。
func memberLabels(names []*string, kinds []int16, nids []int64) []string {
	out := []string{}
	for i, n := range names {
		switch {
		case n != nil && strings.TrimSpace(*n) != "":
			out = append(out, *n)
		case i < len(kinds) && i < len(nids):
			out = append(out, acctgroup.Node{Kind: kinds[i], ID: nids[i]}.Ref())
		}
	}
	return out
}

// groupCategories 算每个组「相连原因」：组内现有成员之间当前仍有效、至少两人共有的强信号类别（与详情「相同的强信号」同口径）。
// 已移出的成员不在成员表里、判为公共信号的键被排除、撤销或失效的人工确认与已注销的收款账户不再产生键，所以都不算。
func (s *Service) groupCategories(ctx context.Context, q db.Querier, gids []int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	for _, g := range gids {
		out[g] = []string{}
	}
	if len(gids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT group_id, node_kind, node_id FROM account_group_members WHERE group_id = ANY($1) ORDER BY group_id, node_kind, node_id`, gids)
	if err != nil {
		return nil, err
	}
	byGroup := map[int64][]acctgroup.Node{}
	var all []acctgroup.Node
	for rows.Next() {
		var g int64
		var n acctgroup.Node
		if err := rows.Scan(&g, &n.Kind, &n.ID); err != nil {
			rows.Close()
			return nil, err
		}
		byGroup[g] = append(byGroup[g], n)
		all = append(all, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return out, nil
	}
	keys, err := acctgroup.KeysOf(ctx, q, all)
	if err != nil {
		return nil, err
	}
	excl, err := acctgroup.Exclusions(ctx, q)
	if err != nil {
		return nil, err
	}
	for g, nodes := range byGroup {
		out[g] = categoriesOf(sharedHolders(keys, excl, nodes, true))
	}
	return out, nil
}

// categoriesOf 返回持有人表里出现的类别（去重、排序）。
func categoriesOf(holders map[string][]string) []string {
	seen := map[string]bool{}
	out := []string{}
	for k := range holders {
		if c := acctgroup.Category(k); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

func memberNameSQL(kindCol, idCol string) string {
	return `(CASE WHEN ` + kindCol + ` = 2 THEN '员工 ' || ` + staffNameSQL(idCol) + ` ELSE ` + market.AdminAccountNameSQL(idCol) + ` END)`
}

func (s *Service) handleGroups(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &where{}
	switch q.Get("status") {
	case "", "active":
		f.conds = append(f.conds, "g.status = 1")
	case "dissolved":
		f.conds = append(f.conds, "g.status = 2")
	case "all":
	default:
		return httpx.BadParam("status 取 active、dissolved 或 all")
	}
	if uid, err := settlement.ParseOptionalID(r, "user_id", ids.User); err != nil {
		return err
	} else if uid != 0 {
		f.add("g.id IN (SELECT group_id FROM account_group_members WHERE node_kind = 1 AND node_id = ?)", uid)
	}
	if v := strings.TrimSpace(q.Get("phone")); v != "" {
		f.add("g.id IN (SELECT m.group_id FROM account_group_members m JOIN users u ON u.id = m.node_id WHERE m.node_kind = 1 AND u.phone = ?)", v)
	}
	if q.Get("has_staff") == "true" {
		f.conds = append(f.conds, "g.staff_count > 0")
	}
	if q.Get("has_seller") == "true" {
		f.conds = append(f.conds, "EXISTS (SELECT 1 FROM account_group_members m JOIN users u ON u.id = m.node_id WHERE m.group_id = g.id AND m.node_kind = 1 AND u.can_sell)")
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM account_groups g`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.status, g.user_count, g.staff_count,
			(SELECT count(*) FROM account_group_members m JOIN users u ON u.id = m.node_id WHERE m.group_id = g.id AND m.node_kind = 1 AND u.can_sell),
			ARRAY(SELECT `+memberNameSQL("m.node_kind", "m.node_id")+` FROM account_group_members m WHERE m.group_id = g.id ORDER BY m.node_kind, m.joined_at, m.node_id LIMIT 5),
			ARRAY(SELECT m.node_kind FROM account_group_members m WHERE m.group_id = g.id ORDER BY m.node_kind, m.joined_at, m.node_id LIMIT 5),
			ARRAY(SELECT m.node_id FROM account_group_members m WHERE m.group_id = g.id ORDER BY m.node_kind, m.joined_at, m.node_id LIMIT 5),
			(SELECT count(*) FROM account_group_trades t WHERE t.group_id = g.id),
			g.created_at, g.updated_at, g.dissolved_at
		  FROM account_groups g`+f.sql()+` ORDER BY g.updated_at DESC, g.id DESC`+lim, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []GroupRow{}
	gids := []int64{}
	for rows.Next() {
		var g GroupRow
		var id int64
		var st int16
		var names []*string
		var kinds []int16
		var nids []int64
		if err := rows.Scan(&id, &st, &g.UserCount, &g.StaffCount, &g.SellerCount, &names, &kinds, &nids, &g.SelfTrades, &g.CreatedAt, &g.UpdatedAt, &g.Dissolved); err != nil {
			return err
		}
		g.ID = ids.Format(ids.AccountGroup, id)
		g.Status = map[int16]string{1: "active", 2: "dissolved"}[st]
		g.Members = memberLabels(names, kinds, nids)
		g.Categories = []string{}
		items = append(items, g)
		gids = append(gids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	cats, err := s.groupCategories(ctx, s.DB, gids)
	if err != nil {
		return err
	}
	for i := range items {
		items[i].Categories = cats[gids[i]]
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// GroupMember 是组详情的一个成员。
type GroupMember struct {
	Node      string    `json:"node"` // user / staff
	ID        string    `json:"id"`
	Name      *string   `json:"name"`
	IsSeller  bool      `json:"is_seller"`
	KYCType   *string   `json:"kyc_type"`
	JoinedAt  time.Time `json:"joined_at"`
	Via       []string  `json:"via"`
	StaffRole *string   `json:"staff_role"`
}

// GroupSignal 是组内成员之间相同的一个强信号（脱敏：只给类别、指纹与提示）。
type GroupSignal struct {
	Ref      string   `json:"ref"`
	Category string   `json:"category"`
	Label    string   `json:"label"`
	Hint     string   `json:"hint"`
	Members  []string `json:"members"`
}

// GroupEvent 是组的一条事件。
type GroupEvent struct {
	Action    string          `json:"action"`
	Node      *string         `json:"node_id"`
	NodeName  *string         `json:"node_name"`
	Detail    json.RawMessage `json:"detail"`
	Actor     string          `json:"actor_type"`
	ActorName *string         `json:"actor_name"`
	CreatedAt time.Time       `json:"created_at"`
}

// SelfTrade 是一个卖家在同组买卖里被剔除的成交汇总。
type SelfTrade struct {
	SellerID   string  `json:"seller_id"`
	SellerName *string `json:"seller_name"`
	BuyerID    string  `json:"buyer_id"`
	BuyerName  *string `json:"buyer_name"`
	Trades     int64   `json:"trades"`
	Tokens     int64   `json:"tokens"`
	Held       int64   `json:"held_entries"` // 其中已按关联交易暂挂、待财务复核的
}

// GroupDetail 是 GET /api/admin/account-groups/{id}。
type GroupDetail struct {
	Group      GroupRow      `json:"group"`
	Members    []GroupMember `json:"members"`
	Signals    []GroupSignal `json:"signals"`
	Suspects   []SuspectDTO  `json:"suspects"`
	SelfTrades []SelfTrade   `json:"self_trades"`
	Events     []GroupEvent  `json:"events"`
}

func (s *Service) loadGroupRow(ctx context.Context, q db.Querier, id int64) (*GroupRow, error) {
	var g GroupRow
	var st int16
	err := q.QueryRow(ctx, `SELECT status, user_count, staff_count, created_at, updated_at, dissolved_at,
		(SELECT count(*) FROM account_group_trades t WHERE t.group_id = g.id)
		FROM account_groups g WHERE id = $1`, id).Scan(&st, &g.UserCount, &g.StaffCount, &g.CreatedAt, &g.UpdatedAt, &g.Dissolved, &g.SelfTrades)
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("关联组不存在")
	}
	if err != nil {
		return nil, err
	}
	g.ID, g.Status, g.Members, g.Categories = ids.Format(ids.AccountGroup, id), map[int16]string{1: "active", 2: "dissolved"}[st], []string{}, []string{}
	return &g, nil
}

func (s *Service) groupNodes(ctx context.Context, q db.Querier, gid int64) ([]acctgroup.Node, error) {
	rows, err := q.Query(ctx, `SELECT node_kind, node_id FROM account_group_members WHERE group_id = $1 ORDER BY node_kind, node_id`, gid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []acctgroup.Node
	for rows.Next() {
		var n acctgroup.Node
		if err := rows.Scan(&n.Kind, &n.ID); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Service) handleGroup(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.AccountGroup)
	if err != nil {
		return err
	}
	ctx := r.Context()
	g, err := s.loadGroupRow(ctx, s.DB, id)
	if err != nil {
		return err
	}
	out := GroupDetail{Group: *g, Members: []GroupMember{}, Signals: []GroupSignal{}, Suspects: []SuspectDTO{}, SelfTrades: []SelfTrade{}, Events: []GroupEvent{}}
	rows, err := s.DB.Query(ctx, `SELECT m.node_kind, m.node_id, `+memberNameSQL("m.node_kind", "m.node_id")+`,
			COALESCE((SELECT u.can_sell FROM users u WHERE m.node_kind = 1 AND u.id = m.node_id), false),
			(SELECT u.kyc_type FROM users u WHERE m.node_kind = 1 AND u.id = m.node_id),
			(SELECT st.role FROM staff st WHERE m.node_kind = 2 AND st.id = m.node_id),
			m.joined_at,
			COALESCE((SELECT e.detail->'via' FROM account_group_events e WHERE e.group_id = m.group_id AND e.action = 'joined'
			           AND e.node_kind = m.node_kind AND e.node_id = m.node_id ORDER BY e.created_at DESC LIMIT 1), '[]')
		  FROM account_group_members m WHERE m.group_id = $1 ORDER BY m.node_kind, m.joined_at, m.node_id`, id)
	if err != nil {
		return err
	}
	var nodes []acctgroup.Node
	for rows.Next() {
		var m GroupMember
		var n acctgroup.Node
		var kt, role *int16
		var via []byte
		if err := rows.Scan(&n.Kind, &n.ID, &m.Name, &m.IsSeller, &kt, &role, &m.JoinedAt, &via); err != nil {
			rows.Close()
			return err
		}
		nodes = append(nodes, n)
		m.ID, m.Node = n.Ref(), map[int16]string{1: "user", 2: "staff"}[n.Kind]
		if kt != nil {
			c := enum.KYCType(*kt).Code()
			m.KYCType = &c
		}
		if role != nil {
			c := enum.StaffRole(*role).Code()
			m.StaffRole = &c
		}
		_ = json.Unmarshal(via, &m.Via)
		if m.Via == nil {
			m.Via = []string{}
		}
		out.Members = append(out.Members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if out.Signals, err = s.groupSignals(ctx, s.DB, nodes, true); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, sg := range out.Signals {
		if !seen[sg.Category] {
			seen[sg.Category] = true
			out.Group.Categories = append(out.Group.Categories, sg.Category)
		}
	}
	sort.Strings(out.Group.Categories)
	users := []int64{}
	for _, n := range nodes {
		if n.Kind == acctgroup.NodeUser {
			users = append(users, n.ID)
		}
	}
	if out.Suspects, err = s.loadSuspects(ctx, s.DB, `(a.user_a = ANY($1) OR a.user_b = ANY($1))`, []any{users}, 50, 0); err != nil {
		return err
	}
	trows, err := s.DB.Query(ctx, `SELECT t.seller_id, `+market.AdminAccountNameSQL("t.seller_id")+`, t.buyer_id, `+market.AdminAccountNameSQL("t.buyer_id")+`,
			count(*), COALESCE(sum(t.tokens), 0)::bigint,
			count(*) FILTER (WHERE EXISTS (SELECT 1 FROM settlement_entries e WHERE e.id = t.entry_id AND e.hold_flags & $2 <> 0))
		  FROM account_group_trades t WHERE t.group_id = $1 GROUP BY t.seller_id, t.buyer_id ORDER BY count(*) DESC LIMIT 50`, id, enum.HoldRelatedParty)
	if err != nil {
		return err
	}
	for trows.Next() {
		var x SelfTrade
		var sid, bid int64
		if err := trows.Scan(&sid, &x.SellerName, &bid, &x.BuyerName, &x.Trades, &x.Tokens, &x.Held); err != nil {
			trows.Close()
			return err
		}
		x.SellerID, x.BuyerID = ids.Format(ids.User, sid), ids.Format(ids.User, bid)
		out.SelfTrades = append(out.SelfTrades, x)
	}
	trows.Close()
	erows, err := s.DB.Query(ctx, `SELECT e.action, e.node_kind, e.node_id, CASE WHEN e.node_id IS NULL THEN NULL ELSE `+memberNameSQL("e.node_kind", "e.node_id")+` END,
			e.detail, e.actor_type, CASE WHEN e.actor_type = 2 THEN `+staffNameSQL("e.actor_id")+` END, e.created_at
		  FROM account_group_events e WHERE e.group_id = $1 ORDER BY e.created_at DESC, e.id DESC LIMIT 200`, id)
	if err != nil {
		return err
	}
	defer erows.Close()
	for erows.Next() {
		var e GroupEvent
		var nk *int16
		var nid *int64
		var at int16
		if err := erows.Scan(&e.Action, &nk, &nid, &e.NodeName, &e.Detail, &at, &e.ActorName, &e.CreatedAt); err != nil {
			return err
		}
		if nk != nil && nid != nil {
			v := acctgroup.Node{Kind: *nk, ID: *nid}.Ref()
			e.Node = &v
		}
		e.Actor = enum.ActorType(at).Code()
		out.Events = append(out.Events, e)
	}
	if err := erows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// groupSignals 列出这些节点之间相同的强信号（被至少两个节点持有；sharedOnly 为假时也列只有一个节点的）。
func (s *Service) groupSignals(ctx context.Context, q db.Querier, nodes []acctgroup.Node, sharedOnly bool) ([]GroupSignal, error) {
	keys, err := acctgroup.KeysOf(ctx, q, nodes)
	if err != nil {
		return nil, err
	}
	excl, err := acctgroup.Exclusions(ctx, q)
	if err != nil {
		return nil, err
	}
	out := []GroupSignal{}
	for k, hs := range sharedHolders(keys, excl, nodes, sharedOnly) {
		c := acctgroup.Category(k)
		out = append(out, GroupSignal{Ref: acctgroup.KeyRef(k), Category: c, Label: acctgroup.CatLabel[c], Hint: s.signalHint(ctx, q, k), Members: hs})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Ref < out[j].Ref
	})
	return out, nil
}

// sharedHolders 按这些节点当前的强信号键算出 键 → 持有人（对外 ID，已排序）：去掉判为公共信号的键；sharedOnly 时只留至少两人共有的。
// 员工绑定的本人账号（user:用户ID）只在那个用户也在 nodes 里时才算两人共有。
func sharedHolders(keys map[acctgroup.Node]map[string]bool, excl map[string]bool, nodes []acctgroup.Node, sharedOnly bool) map[string][]string {
	holders := map[string][]string{}
	for _, n := range nodes {
		for k := range keys[n] {
			if acctgroup.Category(k) == acctgroup.CatUser && n.Kind == acctgroup.NodeUser {
				// 用户本人的隐含键：只有员工绑定了这个账号时才有意义
				continue
			}
			holders[k] = append(holders[k], n.Ref())
		}
	}
	// 员工绑定的本人账号：把那个用户补进持有人
	for k, hs := range holders {
		if acctgroup.Category(k) == acctgroup.CatUser {
			_, v, _ := strings.Cut(k, ":")
			for _, n := range nodes {
				if n.Kind == acctgroup.NodeUser && n.Ref() == ids.Format(ids.User, parseInt(v)) {
					holders[k] = append(hs, n.Ref())
				}
			}
		}
	}
	for k, hs := range holders {
		if excl[k] || (sharedOnly && len(hs) < 2) {
			delete(holders, k)
			continue
		}
		sort.Strings(hs)
	}
	return holders
}

func parseInt(s string) int64 {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int64(c-'0')
	}
	return n
}

// signalHint 给一个强信号键找脱敏提示：设备只给指纹，手机号给前 3 后 4 位，证件号 / 信用代码 / 账户给尾号。
func (s *Service) signalHint(ctx context.Context, q db.Querier, key string) string {
	c, v, _ := strings.Cut(key, ":")
	var hint *string
	switch c {
	case acctgroup.CatDevice:
		return "设备指纹 " + acctgroup.KeyRef(key)[:8]
	case acctgroup.CatPhone:
		_ = q.QueryRow(ctx, `SELECT COALESCE((SELECT value_hint FROM identity_signals WHERE kind = 8 AND value_hash = $1 AND value_hint IS NOT NULL LIMIT 1),
			(SELECT '尾号 ' || phone_tail FROM staff_identities WHERE phone_hash = $1 AND phone_tail IS NOT NULL LIMIT 1))`, v).Scan(&hint)
	case acctgroup.CatIdentity, acctgroup.CatUSCC:
		_ = q.QueryRow(ctx, `SELECT COALESCE((SELECT '尾号 ' || id_no_tail FROM identity_verifications WHERE id_no_hash = $1 LIMIT 1),
			(SELECT '尾号 ' || id_no_tail FROM staff_identities WHERE id_no_hash = $1 AND id_no_tail IS NOT NULL LIMIT 1),
			(SELECT '法定代表人证件' FROM identity_verifications WHERE legal_person_hash = $1 LIMIT 1))`, v).Scan(&hint)
	case acctgroup.CatAccount:
		_ = q.QueryRow(ctx, `SELECT COALESCE((SELECT bank_name || ' 尾号 ' || account_no_tail FROM payout_accounts WHERE account_no_hash = $1 LIMIT 1),
			'充值付款账户')`, v).Scan(&hint)
	case acctgroup.CatUser:
		return "员工绑定的本人账号"
	case acctgroup.CatManual:
		return "疑似关联经人工确认"
	}
	if hint != nil {
		return *hint
	}
	return ""
}

type excludeBody struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

func reasonOK(s string, min int) (string, error) {
	s = strings.TrimSpace(s)
	if n := utf8.RuneCountInString(s); n < min || n > 500 {
		return "", httpx.BadRequest("请写明理由（" + itoa(min) + "～500 字）")
	}
	return s, nil
}

// POST /api/admin/account-groups/{id}/exclude-signal（超管）：把组内某个强信号判为公共信号（网吧电脑、共用的对公账户等），并组时忽略，立即重算。
func (s *Service) handleExclude(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.AccountGroup)
	if err != nil {
		return err
	}
	var b excludeBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	reason, err := reasonOK(b.Reason, 5)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var res *acctgroup.Result
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		nodes, err := s.groupNodes(ctx, tx, id)
		if err != nil {
			return err
		}
		// 回避——操作人自己在这个组里（或本人账号在组里）不能忽略组内信号，否则可以一步把自己移出组、绕开采购审批回避
		var users []int64
		involved := false
		for _, n := range nodes {
			if n.Kind == acctgroup.NodeStaff && n.ID == staff.ID {
				involved = true
			}
			if n.Kind == acctgroup.NodeUser {
				users = append(users, n.ID)
			}
		}
		if !involved {
			if involved, err = s.staffInvolved(ctx, tx, staff.ID, users...); err != nil {
				return err
			}
		}
		if involved {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "你自己在这个关联组里，需回避，请另一位超管处理"),
				"account_group.related_recusal", "account_group", ids.Format(ids.AccountGroup, id)); err != nil {
				return err
			}
		}
		keys, err := acctgroup.KeysOf(ctx, tx, nodes)
		if err != nil {
			return err
		}
		var key string
		for _, ks := range keys {
			for k := range ks {
				if acctgroup.KeyRef(k) == b.Ref {
					key = k
				}
			}
		}
		if key == "" {
			return httpx.NotFound("组内没有这个信号")
		}
		c := acctgroup.Category(key)
		if c == acctgroup.CatUser || c == acctgroup.CatManual {
			return httpx.BadRequest("员工绑定与人工确认不能按公共信号忽略：请改员工绑定，或在疑似关联「已确认」里撤销确认")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_signal_exclusions (signal_key, category, reason, created_by, created_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (signal_key) DO NOTHING`, key, c, reason, staff.ID, s.Clock.Now()); err != nil {
			return err
		}
		if err := acctgroup.Event(ctx, tx, id, "signal_excluded", nil, map[string]any{"ref": b.Ref, "category": c, "reason": reason},
			enum.ActorStaff, staff.ID, s.Clock.Now()); err != nil {
			return err
		}
		if res, _, err = s.refresh(ctx, tx, acctgroup.Options{Nodes: nodes, ActorType: enum.ActorStaff, ActorID: staff.ID}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "account_group.exclude_signal", ObjectType: "account_group", ObjectID: ids.Format(ids.AccountGroup, id),
			After: map[string]any{"ref": b.Ref, "category": c, "reason": reason, "result": res}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"result": res})
	return nil
}

// Exclusion 是一条被忽略的公共信号。
type Exclusion struct {
	Ref       string    `json:"ref"`
	Category  string    `json:"category"`
	Label     string    `json:"label"`
	Reason    string    `json:"reason"`
	CreatedBy *string   `json:"created_by_name"`
	CreatedAt time.Time `json:"created_at"`
	Holders   int64     `json:"holders"`
}

func (s *Service) handleExclusions(w http.ResponseWriter, r *http.Request) error {
	rows, err := s.DB.Query(r.Context(), `SELECT signal_key, category, reason, `+staffNameSQL("created_by")+`, created_at FROM account_signal_exclusions ORDER BY created_at DESC LIMIT 500`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []Exclusion{}
	for rows.Next() {
		var e Exclusion
		var key string
		if err := rows.Scan(&key, &e.Category, &e.Reason, &e.CreatedBy, &e.CreatedAt); err != nil {
			return err
		}
		e.Ref, e.Label = acctgroup.KeyRef(key), acctgroup.CatLabel[e.Category]
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

// POST /api/admin/account-signal-exclusions/{ref}/restore（超管）：取消忽略，立即全量重算。
func (s *Service) handleRestore(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	ref := r.PathValue("ref")
	var b excludeBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	reason, err := reasonOK(b.Reason, 5)
	if err != nil {
		return err
	}
	ctx := r.Context()
	excl, err := acctgroup.Exclusions(ctx, s.DB)
	if err != nil {
		return err
	}
	var key string
	for k := range excl {
		if acctgroup.KeyRef(k) == ref {
			key = k
		}
	}
	if key == "" {
		return httpx.NotFound("没有这条忽略记录")
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM account_signal_exclusions WHERE signal_key = $1`, key); err != nil {
		return err
	}
	if err := audit.Write(ctx, s.DB, audit.Entry{Action: "account_group.restore_signal", ObjectType: "account_group", ObjectID: "signal:" + ref,
		After: map[string]any{"reason": reason}}); err != nil {
		return err
	}
	res, err := s.AccountGroupsFull(ctx, staff.ID)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"result": res})
	return nil
}

// POST /api/admin/account-groups/rebuild（超管）：立即全量重建。
func (s *Service) handleRebuild(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	res, err := s.AccountGroupsFull(r.Context(), staff.ID)
	if err != nil {
		return err
	}
	httpx.OK(w, res)
	return nil
}

// ---- 疑似关联 ----

// SuspectDTO 是一条疑似关联。
type SuspectDTO struct {
	ID           string               `json:"id"`
	UserA        string               `json:"user_a"`
	UserAName    *string              `json:"user_a_name"`
	UserB        string               `json:"user_b"`
	UserBName    *string              `json:"user_b_name"`
	Score        int64                `json:"score"`
	Threshold    int                  `json:"threshold"`
	Evidence     []acctgroup.Evidence `json:"evidence"`
	Status       string               `json:"status"` // pending / confirmed / dismissed / expired（系统自动失效）
	SameGroup    bool                 `json:"same_group"`
	ADealsWithB  bool                 `json:"has_trades"`          // 两者之间（任一方向）有成交
	TradeMicros  int64                `json:"trade_amount_micros"` // 两者之间（任一方向）成交的买家实付合计
	Watch        bool                 `json:"watch"`               // 系统分流到「观察」（待确认、无成交；内置），不进待办
	DecidedBy    *string              `json:"decided_by_name"`
	DecidedAt    *time.Time           `json:"decided_at"`
	DecisionNote *string              `json:"decision_note"`
	DetectedAt   time.Time            `json:"detected_at"`
}

var suspectStatus = map[int16]string{1: "pending", 2: "confirmed", 3: "dismissed", 4: "expired"}

// suspectTradeSQL 是两个账号之间（任一方向）有成交的条件（观察 / 待确认按它现算，不另建任务）。
const suspectTradeSQL = `EXISTS (SELECT 1 FROM settlement_entries e WHERE e.type = 1 AND ((e.buyer_id = a.user_a AND e.seller_id = a.user_b) OR (e.buyer_id = a.user_b AND e.seller_id = a.user_a)))`

// suspectTradeAmountSQL 是两者之间成交的买家实付合计（微元，未冲正的）。
const suspectTradeAmountSQL = `(SELECT COALESCE(sum(e.gross_amount), 0)::bigint FROM settlement_entries e WHERE e.type = 1 AND e.status <> 4
	AND ((e.buyer_id = a.user_a AND e.seller_id = a.user_b) OR (e.buyer_id = a.user_b AND e.seller_id = a.user_a)))`

// ruleSuspectWatch 对疑似关联进行分流：没有成交、或成交合计不到门槛的疑似关联只进观察（不改数据，列表与待办现算，所以不写审计；
// 观察名单仍是 status = 1 的疑似关联，自动退款与关联回避照旧把它们算作拦截依据）。不自动确认并组。
var ruleSuspectWatch = automation.Define(automation.Rule{Name: "risk.suspect_watch", Version: 1, Desc: "没有成交、或成交合计不到门槛的疑似关联仅进入观察列表，不生成待办。",
	Label: "无成交或金额小的疑似关联只进观察、不进待办"})

// DefaultSuspectReviewMinAmount 是「疑似关联待确认」进待办的成交金额门槛（微元，默认 500 元）。
// 两账号之间成交合计不到它只进观察——软信号误报多，有成交但金额小的看了也没有实际动作（资金出口另有检查）。
const DefaultSuspectReviewMinAmount int64 = 500_000_000

// SuspectReviewMinAmount 读门槛设置 suspect_review_min_amount（没有这一行或读不出来用默认 500 元）。
func SuspectReviewMinAmount(ctx context.Context, st *settings.Store) int64 {
	if st != nil {
		if v, err := st.Int64(ctx, "suspect_review_min_amount"); err == nil && v >= 0 {
			return v
		}
	}
	return DefaultSuspectReviewMinAmount
}

// suspectQualifiesSQL 是「两者之间有成交且成交合计达到门槛」的条件（表别名 a）。
func suspectQualifiesSQL(minMicros int64) string {
	return suspectTradeSQL + ` AND ` + suspectTradeAmountSQL + ` >= ` + strconv.FormatInt(minMicros, 10)
}

// SuspectNeedsHumanSQL 是「待确认、需要人看」的疑似关联条件（表别名 a）：两者之间有成交且成交合计达到门槛；
// 没有成交或金额不到门槛的只进观察（内置规则，不再有开关）。
func SuspectNeedsHumanSQL(minMicros int64) string {
	return `a.status = 1 AND ` + suspectQualifiesSQL(minMicros)
}

// SuspectWatchSQL 是「观察」列表的条件（表别名 a）：待确认、但之间有成交的金额不到门槛或没有成交。
func SuspectWatchSQL(minMicros int64) string {
	return `a.status = 1 AND NOT (` + suspectQualifiesSQL(minMicros) + `)`
}

// suspectStaleDays 是「30 天没有新的关联信号」自动失效的天数。
const suspectStaleDays = 30

// ExpireStaleSuspects 把 30 天没有新信号的待确认疑似关联标为失效（status=4，任务 risk.suspect_expire）；返回处理条数。
// 得分或证据变化时 account_suspects.updated_at 才会刷新，所以同一批旧信号不会每小时把它重新唤回待确认。
func (s *Service) ExpireStaleSuspects(ctx context.Context, now time.Time) (int, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE account_suspects SET status = $2, decided_by = NULL, decided_at = $1, decision_note = $3, updated_at = $1
		WHERE status = 1 AND updated_at < $4`, now, acctgroup.SuspectExpired, acctgroup.ExpiredStale,
		now.AddDate(0, 0, -suspectStaleDays))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (s *Service) loadSuspects(ctx context.Context, q db.Querier, cond string, args []any, limit, offset int) ([]SuspectDTO, error) {
	return s.loadSuspectsOrdered(ctx, q, cond, args, `a.status, a.score DESC, a.detected_at DESC`, limit, offset)
}

func (s *Service) loadSuspectsOrdered(ctx context.Context, q db.Querier, cond string, args []any, order string, limit, offset int) ([]SuspectDTO, error) {
	minAmount := SuspectReviewMinAmount(ctx, s.Settings)
	n := len(args)
	rows, err := q.Query(ctx, `SELECT a.id, a.user_a, `+market.AdminAccountNameSQL("a.user_a")+`, a.user_b, `+market.AdminAccountNameSQL("a.user_b")+`,
			a.score, a.evidence, a.status,
			EXISTS (SELECT 1 FROM account_group_members x JOIN account_group_members y ON y.group_id = x.group_id
			         WHERE x.node_kind = 1 AND x.node_id = a.user_a AND y.node_kind = 1 AND y.node_id = a.user_b),
			`+suspectTradeSQL+`, `+suspectTradeAmountSQL+`,
			`+staffNameSQL("a.decided_by")+`, a.decided_at, a.decision_note, a.detected_at
		  FROM account_suspects a WHERE `+cond+` ORDER BY `+order+` LIMIT $`+itoa(n+1)+` OFFSET $`+itoa(n+2),
		append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SuspectDTO{}
	for rows.Next() {
		var x SuspectDTO
		var id, a, b int64
		var st int16
		var ev []byte
		if err := rows.Scan(&id, &a, &x.UserAName, &b, &x.UserBName, &x.Score, &ev, &st, &x.SameGroup, &x.ADealsWithB, &x.TradeMicros, &x.DecidedBy, &x.DecidedAt,
			&x.DecisionNote, &x.DetectedAt); err != nil {
			return nil, err
		}
		// 「需确认」= 有成交且成交合计达到门槛；其余待确认（没有成交或金额太小）都在「观察」
		x.Watch = st == acctgroup.SuspectPending && !(x.ADealsWithB && x.TradeMicros >= minAmount)
		x.ID, x.UserA, x.UserB, x.Status, x.Threshold = ids.Format(ids.AccountSuspect, id), ids.Format(ids.User, a), ids.Format(ids.User, b), suspectStatus[st], acctgroup.SuspectThreshold
		_ = json.Unmarshal(ev, &x.Evidence)
		if x.Evidence == nil {
			x.Evidence = []acctgroup.Evidence{}
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Service) handleSuspects(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	cond, args := "true", []any{}
	order := `a.status, a.score DESC, a.detected_at DESC`
	ctx := r.Context()
	switch v := r.URL.Query().Get("status"); v {
	case "", "pending":
		cond = "a.status = 1"
		// 待确认拆成「需确认」（有成交且成交合计达到门槛，按分数和涉及金额排序，进待办）与「观察」（没有成交或金额小）
		switch r.URL.Query().Get("queue") {
		case "", "all":
		case "confirm":
			cond = SuspectNeedsHumanSQL(SuspectReviewMinAmount(ctx, s.Settings))
			order = `a.score DESC, ` + suspectTradeAmountSQL + ` DESC, a.detected_at`
		case "watch":
			cond = SuspectWatchSQL(SuspectReviewMinAmount(ctx, s.Settings))
		default:
			return httpx.BadParam("queue 取 confirm、watch 或 all")
		}
	case "confirmed":
		cond = "a.status = 2"
	case "dismissed":
		cond = "a.status = 3"
	case "expired":
		cond = "a.status = 4"
	case "all":
	default:
		return httpx.BadParam("status 取 pending、confirmed、dismissed、expired 或 all")
	}
	if uid, err := settlement.ParseOptionalID(r, "user_id", ids.User); err != nil {
		return err
	} else if uid != 0 {
		args = append(args, uid)
		cond += " AND (a.user_a = $1 OR a.user_b = $1)"
	}
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM account_suspects a WHERE `+cond, args...).Scan(&total); err != nil {
		return err
	}
	items, err := s.loadSuspectsOrdered(ctx, s.DB, cond, args, order, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

type decideBody struct {
	Note string `json:"note"`
}

// POST /api/admin/account-suspects/{id}/confirm | dismiss（运营、财务、超管；必须写依据）。
// 确认：视同强信号，两个账号（连同各自已在的组）立即并组，之后两者之间的成交按同组处理（统计剔除 + 关联暂挂待财务复核）；
// 驳回：记下当时的得分，之后只有出现新的弱信号、得分更高才重新待确认。
func (s *Service) handleSuspectDecide(confirm bool) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		staff, err := settlement.StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.AccountSuspect)
		if err != nil {
			return err
		}
		var b decideBody
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
		note, err := reasonOK(b.Note, 5)
		if err != nil {
			return err
		}
		out, err := s.decideSuspect(r.Context(), staff.ID, id, confirm, note, false)
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	}
}

// decideSuspect 确认或驳回一条待确认的疑似关联（单条与批量驳回共用）。onlyNoTrade 为真时两者之间有成交的拒绝（批量只驳回无成交的）。
func (s *Service) decideSuspect(ctx context.Context, staffID, id int64, confirm bool, note string, onlyNoTrade bool) (*SuspectDTO, error) {
	var out []SuspectDTO
	var buyers []int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		buyers = nil
		var st int16
		var a, bb int64
		var score int64
		var traded bool
		if err := tx.QueryRow(ctx, `SELECT status, user_a, user_b, score, `+suspectTradeSQL+` FROM account_suspects a WHERE id = $1 FOR UPDATE`, id).
			Scan(&st, &a, &bb, &score, &traded); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("疑似关联不存在")
			}
			return err
		}
		if st != acctgroup.SuspectPending {
			return httpx.Conflict("这条疑似关联已处理")
		}
		if onlyNoTrade && traded {
			return httpx.Conflict("两个账号之间存在交易，不支持批量驳回，需逐条处理")
		}
		if inv, err := s.staffInvolved(ctx, tx, staffID, a, bb); err != nil {
			return err
		} else if inv {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "这条疑似关联涉及你本人绑定的账号或你所在关联组的成员，需回避，请其他同事处理"),
				"account_suspect.related_recusal", "account_suspect", ids.Format(ids.AccountSuspect, id)); err != nil {
				return err
			}
		}
		now := s.Clock.Now()
		action := "dismiss"
		if confirm {
			action = "confirm"
			if _, err := tx.Exec(ctx, `UPDATE account_suspects SET status = 2, decided_by = $2, decided_at = $3, decision_note = $4, updated_at = $3 WHERE id = $1`,
				id, staffID, now, note); err != nil {
				return err
			}
			res, bs, err := s.refresh(ctx, tx, acctgroup.Options{Nodes: []acctgroup.Node{{Kind: acctgroup.NodeUser, ID: a}, {Kind: acctgroup.NodeUser, ID: bb}},
				Now: now, ActorType: enum.ActorStaff, ActorID: staffID})
			if err != nil {
				return err
			}
			buyers = bs
			if g, err := acctgroup.SameGroup(ctx, tx, acctgroup.Node{Kind: acctgroup.NodeUser, ID: a}, acctgroup.Node{Kind: acctgroup.NodeUser, ID: bb}); err != nil {
				return err
			} else if g != 0 {
				if err := acctgroup.Event(ctx, tx, g, "suspect_confirmed", nil, map[string]any{"suspect_id": ids.Format(ids.AccountSuspect, id), "note": note,
					"score": score}, enum.ActorStaff, staffID, now); err != nil {
					return err
				}
			}
			_ = res
		} else if _, err := tx.Exec(ctx, `UPDATE account_suspects SET status = 3, dismissed_score = score, decided_by = $2, decided_at = $3, decision_note = $4,
				updated_at = $3 WHERE id = $1`, id, staffID, now, note); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "account_suspect." + action, ObjectType: "account_suspect", ObjectID: ids.Format(ids.AccountSuspect, id),
			Before: map[string]any{"status": "pending", "score": score}, After: map[string]any{"status": map[bool]string{true: "confirmed", false: "dismissed"}[confirm], "note": note}}); err != nil {
			return err
		}
		var err error
		out, err = s.loadSuspects(ctx, tx, "a.id = $1", []any{id}, 1, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	wallet.NotifyChanged(ctx, s.Redis, buyers...)
	return &out[0], nil
}

// POST /api/admin/account-suspects/batch-dismiss {ids, note}（运营、财务、超管）：批量驳回没有成交的疑似关联。
// 每条照单条驳回的全部检查（待确认、回避），两者之间有成交的这一条失败（需逐条确认）；依据必填 5～500 字，每条审计记处理人。
func (s *Service) handleSuspectBatchDismiss(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	b, err := batch.Read(w, r, 5, 500)
	if err != nil {
		return err
	}
	httpx.OK(w, batch.Run(r.Context(), b.IDs, func(ctx context.Context, ext string) error {
		id, err := ids.Parse(ids.AccountSuspect, ext)
		if err != nil {
			return httpx.BadRequest("编号格式错误")
		}
		_, err = s.decideSuspect(ctx, staff.ID, id, false, b.Note, true)
		return err
	}))
	return nil
}

// staffInvolved 报告员工 staffID 与这些用户是否有关：绑定的本人账号就是其中之一，或员工所在关联组里有其中之一（回避）。
// 判断前只重算这名员工所在的组（不动成交标记），用最新的绑定。q 必须是事务。
func (s *Service) staffInvolved(ctx context.Context, q pgx.Tx, staffID int64, users ...int64) (bool, error) {
	if staffID == 0 || len(users) == 0 {
		return false, nil
	}
	if _, err := acctgroup.Refresh(ctx, q, acctgroup.Options{Nodes: []acctgroup.Node{{Kind: acctgroup.NodeStaff, ID: staffID}}, Now: s.Clock.Now(),
		SkipTrades: true}); err != nil {
		return false, err
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM staff_identities WHERE staff_id = $1 AND linked_user_id = ANY($2))
		OR EXISTS (SELECT 1 FROM account_group_members ms JOIN account_group_members mu ON mu.group_id = ms.group_id
		            WHERE ms.node_kind = 2 AND ms.node_id = $1 AND mu.node_kind = 1 AND mu.node_id = ANY($2))`, staffID, users).Scan(&ok)
	return ok, err
}

// POST /api/admin/account-suspects/{id}/revoke（超管；必须写理由）：撤销一条已确认的疑似关联（误确认的纠正途径）。
// 改为已驳回（记下当时得分，之后得分更高才重新待确认），立即重算两个账号：没有别的强信号相连的就拆开，同组成交剔除标记随之撤回；
// 已打的关联暂挂不自动放行，仍由财务在关联交易复核里处理。确认人本人、涉及自己的超管不能撤销。
func (s *Service) handleSuspectRevoke(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.AccountSuspect)
	if err != nil {
		return err
	}
	var b decideBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	note, err := reasonOK(b.Note, 5)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out []SuspectDTO
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		var a, bb, score int64
		var decidedBy *int64
		if err := tx.QueryRow(ctx, `SELECT status, user_a, user_b, score, decided_by FROM account_suspects WHERE id = $1 FOR UPDATE`, id).
			Scan(&st, &a, &bb, &score, &decidedBy); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("疑似关联不存在")
			}
			return err
		}
		if st != acctgroup.SuspectConfirmed {
			return httpx.Conflict("只有已确认的疑似关联可以撤销")
		}
		if decidedBy != nil && *decidedBy == staff.ID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "确认人不能自己撤销，请另一位超管处理"),
				"account_suspect.revoke", "account_suspect", ids.Format(ids.AccountSuspect, id)); err != nil {
				return err
			}
		}
		if inv, err := s.staffInvolved(ctx, tx, staff.ID, a, bb); err != nil {
			return err
		} else if inv {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "这条疑似关联涉及你本人绑定的账号或你所在关联组的成员，需回避，请另一位超管处理"),
				"account_suspect.related_recusal", "account_suspect", ids.Format(ids.AccountSuspect, id)); err != nil {
				return err
			}
		}
		now := s.Clock.Now()
		g, err := acctgroup.SameGroup(ctx, tx, acctgroup.Node{Kind: acctgroup.NodeUser, ID: a}, acctgroup.Node{Kind: acctgroup.NodeUser, ID: bb})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE account_suspects SET status = 3, dismissed_score = score, decided_by = $2, decided_at = $3, decision_note = $4,
			updated_at = $3 WHERE id = $1`, id, staff.ID, now, "撤销确认："+note); err != nil {
			return err
		}
		if g != 0 {
			if err := acctgroup.Event(ctx, tx, g, "suspect_revoked", nil, map[string]any{"suspect_id": ids.Format(ids.AccountSuspect, id), "note": note},
				enum.ActorStaff, staff.ID, now); err != nil {
				return err
			}
		}
		res, _, err := s.refresh(ctx, tx, acctgroup.Options{Nodes: []acctgroup.Node{{Kind: acctgroup.NodeUser, ID: a}, {Kind: acctgroup.NodeUser, ID: bb}},
			Now: now, ActorType: enum.ActorStaff, ActorID: staff.ID})
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "account_suspect.revoke", ObjectType: "account_suspect", ObjectID: ids.Format(ids.AccountSuspect, id),
			Before: map[string]any{"status": "confirmed", "score": score}, After: map[string]any{"status": "dismissed", "note": note, "result": res}}); err != nil {
			return err
		}
		out, err = s.loadSuspects(ctx, tx, "a.id = $1", []any{id}, 1, 0)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out[0])
	return nil
}

// ---- 员工个人信息绑定（超管） ----

// StaffIdentity 是一个后台账号绑定的个人信息（只给尾号）。
type StaffIdentity struct {
	StaffID      string     `json:"staff_id"`
	Username     string     `json:"username"`
	DisplayName  string     `json:"display_name"`
	Role         string     `json:"role"`
	Status       string     `json:"status"`
	PhoneTail    *string    `json:"phone_tail"`
	IDNoTail     *string    `json:"id_no_tail"`
	LinkedUserID *string    `json:"linked_user_id"`
	LinkedName   *string    `json:"linked_user_name"`
	GroupID      *string    `json:"group_id"`
	UpdatedBy    *string    `json:"updated_by_name"`
	UpdatedAt    *time.Time `json:"updated_at"`
}

func (s *Service) loadStaffIdentities(ctx context.Context, q db.Querier, staffID int64) ([]StaffIdentity, error) {
	rows, err := q.Query(ctx, `SELECT st.id, st.username, COALESCE(st.display_name, ''), st.role, st.status, si.phone_tail, si.id_no_tail, si.linked_user_id,
			CASE WHEN si.linked_user_id IS NOT NULL THEN `+market.AdminAccountNameSQL("si.linked_user_id")+` END,
			(SELECT m.group_id FROM account_group_members m WHERE m.node_kind = 2 AND m.node_id = st.id), `+staffNameSQL("si.updated_by")+`, si.updated_at
		  FROM staff st LEFT JOIN staff_identities si ON si.staff_id = st.id WHERE $1::bigint = 0 OR st.id = $1::bigint ORDER BY st.id`, staffID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaffIdentity{}
	for rows.Next() {
		var x StaffIdentity
		var id int64
		var role, st int16
		var linked, gid *int64
		if err := rows.Scan(&id, &x.Username, &x.DisplayName, &role, &st, &x.PhoneTail, &x.IDNoTail, &linked, &x.LinkedName, &gid, &x.UpdatedBy, &x.UpdatedAt); err != nil {
			return nil, err
		}
		x.StaffID, x.Role, x.Status = ids.Format(ids.Staff, id), enum.StaffRole(role).Code(), enum.StaffStatus(st).Code()
		if linked != nil {
			v := ids.Format(ids.User, *linked)
			x.LinkedUserID = &v
		}
		if gid != nil {
			v := ids.Format(ids.AccountGroup, *gid)
			x.GroupID = &v
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Service) handleStaffIdentities(w http.ResponseWriter, r *http.Request) error {
	out, err := s.loadStaffIdentities(r.Context(), s.DB, 0)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

type staffIdentityBody struct {
	Phone        *string `json:"phone"`          // 不传 = 不改；"" = 清除
	IDNo         *string `json:"id_no"`          // 身份证号
	LinkedUserID *string `json:"linked_user_id"` // usr_xxx；"" = 清除
	Reason       string  `json:"reason"`
}

// PUT /api/admin/staff-identities/{staff_id}（超管）：绑定员工本人的手机号、身份证号、平台账号（只存 HMAC 与尾号），立即重算关联组。
func (s *Service) handleStaffIdentityPut(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	sid, err := httpx.PathID(r, "staff_id", ids.Staff)
	if err != nil {
		return err
	}
	var b staffIdentityBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	reason, err := reasonOK(b.Reason, 2)
	if err != nil {
		return err
	}
	if sid == staff.ID {
		// 回避不能由当事人自己解除（清掉自己的手机号、证件号、本人账号就能移出与供应商同组的关联组）；
		// 单管理员模式放行并写审计
		if err := approval.Self(r.Context(), s.DB, httpx.E(httpx.CodeForbidden, "不能修改自己的绑定，请另一位超管操作"),
			"staff_identity.self_edit", "staff", ids.Format(ids.Staff, sid)); err != nil {
			return err
		}
	}
	if s.Hasher == nil {
		return httpx.E(httpx.CodeUnavailable, "哈希服务未配置")
	}
	ctx := r.Context()
	var out []StaffIdentity
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM staff WHERE id = $1)`, sid).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return httpx.NotFound("后台账号不存在")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO staff_identities (staff_id, updated_by, updated_at) VALUES ($1, $2, $3) ON CONFLICT (staff_id) DO NOTHING`,
			sid, staff.ID, s.Clock.Now()); err != nil {
			return err
		}
		changed := map[string]any{}
		if b.Phone != nil {
			var hash, tail any
			if p := strings.TrimSpace(*b.Phone); p != "" {
				np, err := auth.NormalizePhone(p)
				if err != nil {
					return httpx.BadRequest("手机号格式错误")
				}
				hash, tail = signals.Hash(s.Hasher, enum.SignalPhone, np), np[len(np)-4:]
				changed["phone"] = auth.MaskPhone(np)
				// 注册手机号就是这个号的老用户可能还没有手机号信号（上线后没登录过），当场补写，免得漏并组
				if _, err := acctgroup.RecordUserPhone(ctx, tx, s.Hasher, np, s.Clock.Now()); err != nil {
					return err
				}
			} else {
				changed["phone"] = nil
			}
			if _, err := tx.Exec(ctx, `UPDATE staff_identities SET phone_hash = $2, phone_tail = $3 WHERE staff_id = $1`, sid, hash, tail); err != nil {
				return err
			}
		}
		if b.IDNo != nil {
			var hash, tail any
			if v := strings.ToUpper(strings.Join(strings.Fields(*b.IDNo), "")); v != "" {
				if len(v) != 18 {
					return httpx.BadRequest("身份证号应为 18 位")
				}
				hash, tail = s.Hasher.Hash("id_no", v), v[len(v)-4:]
				changed["id_no"] = "尾号 " + v[len(v)-4:]
			} else {
				changed["id_no"] = nil
			}
			if _, err := tx.Exec(ctx, `UPDATE staff_identities SET id_no_hash = $2, id_no_tail = $3 WHERE staff_id = $1`, sid, hash, tail); err != nil {
				return err
			}
		}
		if b.LinkedUserID != nil {
			var uid any
			if v := strings.TrimSpace(*b.LinkedUserID); v != "" {
				id, err := ids.Parse(ids.User, v)
				if err != nil {
					return httpx.BadRequest("linked_user_id 不对")
				}
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return httpx.NotFound("平台账号不存在")
				}
				uid = id
				changed["linked_user_id"] = v
			} else {
				changed["linked_user_id"] = nil
			}
			if _, err := tx.Exec(ctx, `UPDATE staff_identities SET linked_user_id = $2 WHERE staff_id = $1`, sid, uid); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE staff_identities SET updated_by = $2, updated_at = $3 WHERE staff_id = $1`, sid, staff.ID, s.Clock.Now()); err != nil {
			return err
		}
		if _, _, err := s.refresh(ctx, tx, acctgroup.Options{Nodes: []acctgroup.Node{{Kind: acctgroup.NodeStaff, ID: sid}}, ActorType: enum.ActorStaff, ActorID: staff.ID}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "staff_identity.update", ObjectType: "staff", ObjectID: ids.Format(ids.Staff, sid),
			After: map[string]any{"changed": changed, "reason": reason}}); err != nil {
			return err
		}
		var err error
		out, err = s.loadStaffIdentities(ctx, tx, sid)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out[0])
	return nil
}
