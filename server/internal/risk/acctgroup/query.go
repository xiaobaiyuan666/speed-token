package acctgroup

import (
	"context"
	"sort"
	"time"

	"speedtoken/server/internal/platform/db"
)

// SameGroup 返回两个节点共同所在的组（不同组或任一方不在组里返回 0）。
func SameGroup(ctx context.Context, q db.Querier, a, b Node) (int64, error) {
	var g int64
	err := q.QueryRow(ctx, `SELECT ma.group_id FROM account_group_members ma JOIN account_group_members mb ON mb.group_id = ma.group_id
		WHERE ma.node_kind = $1 AND ma.node_id = $2 AND mb.node_kind = $3 AND mb.node_id = $4`, a.Kind, a.ID, b.Kind, b.ID).Scan(&g)
	if db.IsNoRows(err) {
		return 0, nil
	}
	return g, err
}

// UserGroups 返回用户 → 组（只含在组里的用户）。买家分散度、自买判断用。
func UserGroups(ctx context.Context, q db.Querier, users []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(users) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT node_id, group_id FROM account_group_members WHERE node_kind = 1 AND node_id = ANY($1)`, users)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u, g int64
		if err := rows.Scan(&u, &g); err != nil {
			return nil, err
		}
		out[u] = g
	}
	return out, rows.Err()
}

// StaffHit 是一个与供应商同组的员工。
type StaffHit struct {
	StaffID int64    `json:"-"`
	GroupID int64    `json:"-"`
	Via     []string `json:"via"` // 员工与组内成员直接相同的强信号类别（phone / identity / user …）
}

// StaffHits 返回 staffIDs 里与 userID（供应商）在同一关联组的员工。调用前应先 Refresh 这些节点（采购提交时同步刷新）。
func StaffHits(ctx context.Context, q db.Querier, userID int64, staffIDs []int64) ([]StaffHit, error) {
	if len(staffIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT ms.node_id, mu.group_id FROM account_group_members mu
		JOIN account_group_members ms ON ms.group_id = mu.group_id AND ms.node_kind = 2 AND ms.node_id = ANY($2)
		WHERE mu.node_kind = 1 AND mu.node_id = $1 ORDER BY ms.node_id`, userID, staffIDs)
	if err != nil {
		return nil, err
	}
	var out []StaffHit
	for rows.Next() {
		var h StaffHit
		if err := rows.Scan(&h.StaffID, &h.GroupID); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		ks := keyset{}
		if err := keysOf(ctx, q, []Node{{NodeStaff, out[i].StaffID}}, false, ks); err != nil {
			return nil, err
		}
		mine := ks[Node{NodeStaff, out[i].StaffID}]
		var list []string
		for k := range mine {
			list = append(list, k)
		}
		holders := keyset{}
		if err := nodesOf(ctx, q, list, holders); err != nil {
			return nil, err
		}
		mates, err := members(ctx, q, []Node{{NodeStaff, out[i].StaffID}}, false)
		if err != nil {
			return nil, err
		}
		via := map[string]bool{}
		for n, hk := range holders {
			if n.Kind == NodeStaff && n.ID == out[i].StaffID {
				continue
			}
			if mates[n] != out[i].GroupID {
				continue
			}
			for k := range hk {
				if mine[k] {
					via[Category(k)] = true
				}
			}
		}
		for k := range via {
			out[i].Via = append(out[i].Via, k)
		}
		sort.Strings(out[i].Via)
	}
	return out, nil
}

// ---- 同组成交（视同自买）的统计剔除标记 ----

const bumpSQL = `UPDATE listing_stats_5m SET reversed_related_n = GREATEST(reversed_related_n + $3, 0),
	reversed_related_tokens = GREATEST(reversed_related_tokens + $4, 0) WHERE listing_id = $1 AND bucket_start = $2`

type bucket struct {
	listing int64
	start   time.Time
}

func bump(ctx context.Context, q db.Querier, agg map[bucket][2]int64, sign int64) error {
	keys := make([]bucket, 0, len(agg))
	for b := range agg {
		keys = append(keys, b)
	}
	// 固定加锁顺序（与 settlement 冲正时的单行更新不会互相等成环）
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].listing != keys[j].listing {
			return keys[i].listing < keys[j].listing
		}
		return keys[i].start.Before(keys[j].start)
	})
	for _, b := range keys {
		v := agg[b]
		if _, err := q.Exec(ctx, bumpSQL, b.listing, b.start, sign*v[0], sign*v[1]); err != nil {
			return err
		}
	}
	return nil
}

// bump 写剔除数累加；DeferStats 时先合并进 pending（净额），由 FlushStats 最后写。
func (r *Result) bump(ctx context.Context, q db.Querier, agg map[bucket][2]int64, sign int64) error {
	if !r.deferStats {
		return bump(ctx, q, agg, sign)
	}
	if r.pending == nil {
		r.pending = map[bucket][2]int64{}
	}
	for b, v := range agg {
		p := r.pending[b]
		r.pending[b] = [2]int64{p[0] + sign*v[0], p[1] + sign*v[1]}
	}
	return nil
}

func collect(ctx context.Context, q db.Querier, sql string, args ...any) (map[bucket][2]int64, [][2]int64, int, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	agg := map[bucket][2]int64{}
	seen := map[[2]int64]bool{}
	var pairs [][2]int64
	n := 0
	for rows.Next() {
		var b bucket
		var tok, buyer, seller int64
		if err := rows.Scan(&b.listing, &b.start, &tok, &buyer, &seller); err != nil {
			return nil, nil, 0, err
		}
		v := agg[b]
		agg[b] = [2]int64{v[0] + 1, v[1] + tok}
		p := [2]int64{buyer, seller}
		if !seen[p] {
			seen[p] = true
			pairs = append(pairs, p)
		}
		n++
	}
	return agg, pairs, n, rows.Err()
}

// reconcileTrades 对账同组成交剔除标记：买卖双方同组、未全额冲正的成交加标记并在 listing_stats_5m 原桶上累加剔除数；
// 不再同组的、或已因关联交易 / 自买被全额冲正（settlement 冲正时已经累加过）的撤标记并减回。entryIDs 非空时只处理这些明细的撤销。
// restrict 非空时新增标记只看这些用户作为买家或卖家的成交（增量：闭包内的用户看 40 天，其余只看最近 2 小时的新成交）。
func reconcileTrades(ctx context.Context, q db.Querier, since time.Time, restrict []int64, entryIDs []int64, res *Result) error {
	if entryIDs == nil {
		agg, pairs, n, err := collect(ctx, q, `
			INSERT INTO account_group_trades (usage_record_id, entry_id, listing_id, bucket_start, tokens, seller_id, buyer_id, group_id)
			SELECT u.id, e.id, u.listing_id, date_bin('5 minutes', u.request_time, TIMESTAMPTZ '2000-01-01 00:00:00+00'),
			       u.in_tokens + u.out_tokens, e.seller_id, e.buyer_id, mb.group_id
			  FROM settlement_entries e
			  JOIN account_group_members mb ON mb.node_kind = 1 AND mb.node_id = e.buyer_id
			  JOIN account_group_members ms ON ms.node_kind = 1 AND ms.node_id = e.seller_id AND ms.group_id = mb.group_id
			  JOIN usage_records u ON u.id = e.usage_record_id AND u.request_time >= $1::timestamptz - interval '1 day'
			 WHERE e.type = 1 AND e.status <> 4 AND e.buyer_id <> e.seller_id AND e.created_at >= $1
			   AND u.listing_id IS NOT NULL AND u.billing_state = 1
			   AND ($2::bigint[] IS NULL OR e.buyer_id = ANY($2) OR e.seller_id = ANY($2))
			ON CONFLICT (usage_record_id) DO NOTHING
			RETURNING listing_id, bucket_start, tokens, buyer_id, seller_id`, since, restrict)
		if err != nil {
			return err
		}
		if err := res.bump(ctx, q, agg, 1); err != nil {
			return err
		}
		res.MarkedAdd += n
		res.NewSelfPairs = append(res.NewSelfPairs, pairs...)
	}
	agg, _, n, err := collect(ctx, q, `
		DELETE FROM account_group_trades t
		 WHERE ($1::bigint[] IS NULL OR t.entry_id = ANY($1))
		   AND (NOT EXISTS (SELECT 1 FROM account_group_members mb JOIN account_group_members ms ON ms.group_id = mb.group_id
		                     WHERE mb.node_kind = 1 AND mb.node_id = t.buyer_id AND ms.node_kind = 1 AND ms.node_id = t.seller_id)
		        OR EXISTS (SELECT 1 FROM settlement_entries o WHERE o.id = t.entry_id AND o.status = 4
		                     AND EXISTS (SELECT 1 FROM settlement_entries r WHERE r.reverses_entry_id = o.id AND r.type = 3 AND r.reversal_reason IN (1, 2))))
		RETURNING listing_id, bucket_start, tokens, buyer_id, seller_id`, entryIDs)
	if err != nil {
		return err
	}
	if err := res.bump(ctx, q, agg, -1); err != nil {
		return err
	}
	res.MarkedDrop += n
	return nil
}

// DropReversedMarkers 在关联交易全额冲正后撤掉这些明细的剔除标记（settlement 冲正已累加过，避免重复剔除）。q 必须是事务。
func DropReversedMarkers(ctx context.Context, q db.Querier, entryIDs []int64) error {
	if len(entryIDs) == 0 {
		return nil
	}
	return reconcileTrades(ctx, q, time.Time{}, nil, entryIDs, &Result{})
}

// Watermark 读增量水位与最近一次全量重建。
func Watermark(ctx context.Context, q db.Querier) (wm, lastFull *time.Time, err error) {
	err = q.QueryRow(ctx, `SELECT watermark, last_full_at FROM account_group_state WHERE id = 1`).Scan(&wm, &lastFull)
	if db.IsNoRows(err) {
		return nil, nil, nil
	}
	return
}

// TouchedSince 返回水位之后有变化的节点（新信号、实名审核、收付款账户、员工绑定、疑似关联处理、邀请关系、新并入组的成员）。
// 调用 IP（kind 5）每次调用都会刷新，不算变化，只在别的原因触发或每日全量时参与计分。
// 不截断（原来不排序 LIMIT 20000、水位却推到本轮开始，截掉的账号要等每日全量）；调用方分批处理，超过 TouchedFullMax 改走全量。
func TouchedSince(ctx context.Context, q db.Querier, since time.Time) ([]Node, error) {
	rows, err := q.Query(ctx, `
		SELECT 1, user_id FROM identity_signals WHERE last_seen_at > $1 AND kind IN (1, 2, 3, 6, 7, 8)
		UNION SELECT 1, user_id FROM recharge_orders WHERE updated_at > $1 AND payer_account_hash IS NOT NULL
		UNION SELECT 1, user_id FROM payout_accounts WHERE updated_at > $1
		UNION SELECT 1, user_id FROM identity_verifications WHERE updated_at > $1
		UNION SELECT 1, id FROM users WHERE created_at > $1 AND invited_by IS NOT NULL
		UNION SELECT 1, invited_by FROM users WHERE created_at > $1 AND invited_by IS NOT NULL
		UNION SELECT 1, user_a FROM account_suspects WHERE decided_at > $1
		UNION SELECT 1, user_b FROM account_suspects WHERE decided_at > $1
		UNION SELECT 2, staff_id FROM staff_identities WHERE updated_at > $1
		UNION SELECT node_kind, node_id FROM account_group_members WHERE joined_at > $1
		ORDER BY 1, 2
		LIMIT $2`, since, TouchedFullMax+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(&n.Kind, &n.ID); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// TouchedFullMax：一轮变化的节点超过这个数时，增量任务改走全量重建（全量本身就是全部节点一次算完）。
const TouchedFullMax = 200_000

// TouchedBatch：增量任务每个事务处理的起点节点数。
const TouchedBatch = 5_000

// SetWatermark 记增量水位；full 为真时同时记全量重建的时间与规模。
func SetWatermark(ctx context.Context, q db.Querier, wm time.Time, full bool, res *Result) error {
	if full {
		_, err := q.Exec(ctx, `UPDATE account_group_state SET watermark = $1, last_full_at = $1, last_full_nodes = $2, last_full_groups = $3 WHERE id = 1`,
			wm, res.Nodes, res.Groups)
		return err
	}
	_, err := q.Exec(ctx, `UPDATE account_group_state SET watermark = $1 WHERE id = 1`, wm)
	return err
}

// KeysOf 返回节点的强信号键（管理端组详情列信号、指认要忽略的信号用）。
func KeysOf(ctx context.Context, q db.Querier, nodes []Node) (map[Node]map[string]bool, error) {
	ks := keyset{}
	if err := keysOf(ctx, q, nodes, false, ks); err != nil {
		return nil, err
	}
	return ks, nil
}

// Exclusions 返回被判为公共信号、并组时忽略的键。
func Exclusions(ctx context.Context, q db.Querier) (map[string]bool, error) {
	return exclusions(ctx, q)
}
