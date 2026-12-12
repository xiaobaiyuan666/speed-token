package acctgroup

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 赠金类活动的关联拦截：新用户体验额度、兑换码、邀请奖励发放前，用这里的判断挡掉「同一个人的多个账号」。
// 只决定「不发」，不处罚、不并组、不改 account_suspects；被挡的记录原因与证据，管理端可查。
//
// 判为相关的依据（按优先级，命中一项即可）：
//
//	same_group  两个账号在同一关联账户组（强信号）
//	suspect     两个账号之间有待确认或已确认的疑似关联（account_suspects 状态 1、2）
//	device      两个账号上报过同一个设备 ID（强信号，并组任务每分钟才跑，这里现查；被超管判为公共信号的设备不算）
//	score       现算弱信号得分达到 SuspectThreshold（计分口径与 Score 相同，含 ip_window、reg_close；并组任务还没跑到时也能挡住）

// 赠金拦截原因。
const (
	GiftSameGroup = "same_group"
	GiftSuspect   = "suspect"
	GiftDevice    = "device"
	GiftScore     = "score"
)

// GiftHit 是一条相关命中。
type GiftHit struct {
	User     int64      `json:"-"`
	Reason   string     `json:"reason"`
	Score    int        `json:"score,omitempty"`
	Evidence []Evidence `json:"evidence,omitempty"`
}

// JSON 返回存库用的证据（不含哈希与原值）。
func (h *GiftHit) JSON() []byte {
	if h == nil {
		return []byte("null")
	}
	b, _ := json.Marshal(h)
	return b
}

// PairGiftHit 判断 a、b 两个用户是否相关；不相关返回 nil。
func PairGiftHit(ctx context.Context, q db.Querier, a, b int64) (*GiftHit, error) {
	if a == 0 || b == 0 || a == b {
		return nil, nil
	}
	hits, err := relatedAmong(ctx, q, a, []int64{b})
	if err != nil {
		return nil, err
	}
	if h, ok := hits[b]; ok {
		return &h, nil
	}
	return nil, nil
}

// RelatedHit 判断 uid 与 others 里的任一用户是否相关，返回第一条命中（按 others 里的用户 ID 升序）；都不相关返回 nil。
// 兑换码用：others 是同一批次已兑换的用户。others 很大时只现算与 uid 共享弱信号值或强关系的那部分，不逐个比较。
func RelatedHit(ctx context.Context, q db.Querier, uid int64, others []int64) (*GiftHit, error) {
	if len(others) == 0 {
		return nil, nil
	}
	cand, err := relatedCandidates(ctx, q, uid)
	if err != nil {
		return nil, err
	}
	set := map[int64]bool{}
	for _, o := range others {
		set[o] = true
	}
	var pick []int64
	for _, c := range cand {
		if set[c] {
			pick = append(pick, c)
		}
	}
	if len(pick) == 0 {
		return nil, nil
	}
	hits, err := relatedAmong(ctx, q, uid, pick)
	if err != nil {
		return nil, err
	}
	sort.Slice(pick, func(i, j int) bool { return pick[i] < pick[j] })
	for _, p := range pick {
		if h, ok := hits[p]; ok {
			return &h, nil
		}
	}
	return nil, nil
}

// relatedCandidates 返回可能与 uid 相关的用户：同组成员、疑似关联对方、同设备、共享非公共弱信号值、邀请关系两端。
func relatedCandidates(ctx context.Context, q db.Querier, uid int64) ([]int64, error) {
	rows, err := q.Query(ctx, `
		SELECT y.node_id FROM account_group_members x JOIN account_group_members y ON y.group_id = x.group_id AND y.node_kind = 1
		 WHERE x.node_kind = 1 AND x.node_id = $1 AND y.node_id <> $1
		UNION SELECT CASE WHEN user_a = $1 THEN user_b ELSE user_a END FROM account_suspects WHERE status IN (1, 2) AND (user_a = $1 OR user_b = $1)
		UNION SELECT o.user_id FROM identity_signals m JOIN identity_signals o ON o.kind = m.kind AND o.value_hash = m.value_hash AND o.user_id <> m.user_id
		 WHERE m.user_id = $1 AND m.kind IN (1, 2, 5, 6, 7)
		UNION SELECT invited_by FROM users WHERE id = $1 AND invited_by IS NOT NULL
		UNION SELECT id FROM users WHERE invited_by = $1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// relatedAmong 逐项判断 uid 与 others 的关系，返回相关的那些。
func relatedAmong(ctx context.Context, q db.Querier, uid int64, others []int64) (map[int64]GiftHit, error) {
	out := map[int64]GiftHit{}
	if len(others) == 0 {
		return out, nil
	}
	// 1. 同组
	rows, err := q.Query(ctx, `SELECT y.node_id FROM account_group_members x JOIN account_group_members y ON y.group_id = x.group_id AND y.node_kind = 1
		WHERE x.node_kind = 1 AND x.node_id = $1 AND y.node_id = ANY($2)`, uid, others)
	if err != nil {
		return nil, err
	}
	if err := collectHits(rows, out, GiftSameGroup); err != nil {
		return nil, err
	}
	// 2. 疑似关联（待确认、已确认）
	rows, err = q.Query(ctx, `SELECT CASE WHEN user_a = $1 THEN user_b ELSE user_a END FROM account_suspects
		WHERE status IN (1, 2) AND ((user_a = $1 AND user_b = ANY($2)) OR (user_b = $1 AND user_a = ANY($2)))`, uid, others)
	if err != nil {
		return nil, err
	}
	if err := collectHits(rows, out, GiftSuspect); err != nil {
		return nil, err
	}
	// 3. 同设备（被判为公共信号的设备不算）
	rows, err = q.Query(ctx, `SELECT DISTINCT o.user_id FROM identity_signals m JOIN identity_signals o ON o.kind = m.kind AND o.value_hash = m.value_hash
		WHERE m.user_id = $1 AND m.kind = $3 AND o.user_id = ANY($2)
		  AND NOT EXISTS (SELECT 1 FROM account_signal_exclusions e WHERE e.signal_key = $4 || m.value_hash)`, uid, others, enum.SignalDevice, CatDevice+":")
	if err != nil {
		return nil, err
	}
	if err := collectHits(rows, out, GiftDevice); err != nil {
		return nil, err
	}
	// 4. 现算弱信号得分
	var rest []int64
	for _, o := range others {
		if _, ok := out[o]; !ok && o != uid {
			rest = append(rest, o)
		}
	}
	if len(rest) == 0 {
		return out, nil
	}
	scores, err := LiveScores(ctx, q, uid, rest)
	if err != nil {
		return nil, err
	}
	for o, h := range scores {
		if h.Score >= SuspectThreshold {
			h.Reason = GiftScore
			out[o] = h
		}
	}
	return out, nil
}

func collectHits(rows interface {
	Next() bool
	Scan(...any) error
	Close()
	Err() error
}, out map[int64]GiftHit, reason string) error {
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if _, ok := out[id]; !ok {
			out[id] = GiftHit{User: id, Reason: reason}
		}
	}
	return rows.Err()
}

// LiveScores 现算 uid 与 others 各自的弱信号得分（口径同 scoreSuspects：只看被不超过 PublicSignalMax 个账号共用的值）。
// 返回每个 other 的得分与证据（得分 0 的不返回）。
func LiveScores(ctx context.Context, q db.Querier, uid int64, others []int64) (map[int64]GiftHit, error) {
	out := map[int64]GiftHit{}
	if len(others) == 0 {
		return out, nil
	}
	cats := map[int64]map[string]bool{}
	dets := map[int64]map[string]string{}
	add := func(o int64, c string) {
		if cats[o] == nil {
			cats[o] = map[string]bool{}
		}
		cats[o][c] = true
	}
	rows, err := q.Query(ctx, `
		WITH m AS (
		  SELECT CASE WHEN kind IN (2, 5) THEN 2 ELSE kind END AS cat, value_hash, min(first_seen_at) AS f
		    FROM identity_signals WHERE user_id = $1 AND kind IN (2, 5, 6, 7) GROUP BY 1, 2),
		o AS (
		  SELECT CASE WHEN s.kind IN (2, 5) THEN 2 ELSE s.kind END AS cat, s.value_hash, s.user_id, min(s.first_seen_at) AS f
		    FROM identity_signals s WHERE s.kind IN (2, 5, 6, 7) AND s.user_id = ANY($2) AND s.value_hash IN (SELECT value_hash FROM m)
		   GROUP BY 1, 2, 3),
		holders AS (
		  SELECT CASE WHEN kind IN (2, 5) THEN 2 ELSE kind END AS cat, value_hash, count(DISTINCT user_id) AS n
		    FROM identity_signals WHERE kind IN (2, 5, 6, 7) AND value_hash IN (SELECT value_hash FROM m) GROUP BY 1, 2)
		SELECT o.cat, o.user_id, m.f, o.f FROM o
		  JOIN m ON m.cat = o.cat AND m.value_hash = o.value_hash
		  JOIN holders h ON h.cat = o.cat AND h.value_hash = o.value_hash
		 WHERE h.n <= $3`, uid, others, PublicSignalMax)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cat int16
		var o int64
		var mf, of time.Time
		if err := rows.Scan(&cat, &o, &mf, &of); err != nil {
			rows.Close()
			return nil, err
		}
		c := weakCat(cat)
		add(o, c)
		if (c == WeakIP || c == WeakSubnet) && WithinWindow(mf, of, WindowGap) {
			add(o, WeakWindow)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	irows, err := q.Query(ctx, `SELECT id FROM users WHERE id = ANY($2) AND invited_by = $1
		UNION SELECT invited_by FROM users WHERE id = $1 AND invited_by = ANY($2)`, uid, others)
	if err != nil {
		return nil, err
	}
	for irows.Next() {
		var o int64
		if err := irows.Scan(&o); err != nil {
			irows.Close()
			return nil, err
		}
		add(o, WeakInvite)
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		return nil, err
	}
	if len(cats) == 0 {
		return out, nil
	}
	us := []int64{uid}
	for o := range cats {
		us = append(us, o)
	}
	created, err := userCreated(ctx, q, us)
	if err != nil {
		return nil, err
	}
	for o := range cats {
		if ok, m := RegClose(created[uid], created[o]); ok && !created[uid].IsZero() && !created[o].IsZero() {
			cats[o][WeakRegClose] = true
			dets[o] = map[string]string{WeakRegClose: regDetail(m)}
		}
		score, ev := Score(cats[o])
		if score > 0 {
			out[o] = GiftHit{User: o, Score: score, Evidence: attachDetails(ev, dets[o])}
		}
	}
	return out, nil
}

// Fresh 是一个刚注册、信号还没落库的账号（注册事务里发体验额度时用）：各项都是与 identity_signals 同算法的 HMAC，可空。
type Fresh struct {
	IPHash     string // 登录 IP（kind 2 的值）
	PrefixHash string // 网段（kind 6）
	UAHash     string // UA 摘要（kind 7）
	InvitedBy  int64
	At         time.Time // 注册时间
	// ExcludeKind / ExcludeHash：持有这个信号值的账号不参与比较（体验额度用：同一 IPv4 地址或同一 IPv6 /64 已由
	// 「单 IP 每天上限」管，不再按关联挡，保持允许同一网络每天发几次的口径）。kind 取登录 IP 时同时看调用 IP。
	ExcludeKind int16
	ExcludeHash string
}

// FreshMatches 现算新账号与已有账号的弱信号得分，返回得分达到 SuspectThreshold 的账号（按得分从高到低，最多 50 个）。
// 已有账号第一次出现在这个 IP、网段上的时间与 At 相隔不超过 WindowGap 时加 ip_window；注册时间与 At 相隔不超过 RegCloseGap 时加 reg_close。
func FreshMatches(ctx context.Context, q db.Querier, f Fresh) ([]GiftHit, error) {
	type val struct {
		kind int16
		hash string
	}
	var vals []val
	for _, v := range []val{{enum.SignalLoginIP, f.IPHash}, {enum.SignalIPPrefix, f.PrefixHash}, {enum.SignalUA, f.UAHash}} {
		if v.hash != "" {
			vals = append(vals, v)
		}
	}
	cats := map[int64]map[string]bool{}
	add := func(o int64, c string) {
		if cats[o] == nil {
			cats[o] = map[string]bool{}
		}
		cats[o][c] = true
	}
	for _, v := range vals {
		kinds := []int16{v.kind}
		if v.kind == enum.SignalLoginIP {
			kinds = []int16{enum.SignalLoginIP, enum.SignalCallIP}
		}
		rows, err := q.Query(ctx, `WITH h AS (SELECT user_id, min(first_seen_at) AS f FROM identity_signals
			WHERE kind = ANY($1) AND value_hash = $2 GROUP BY user_id)
			SELECT user_id, f FROM h WHERE (SELECT count(*) FROM h) < $3`, kinds, v.hash, PublicSignalMax)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o int64
			var of time.Time
			if err := rows.Scan(&o, &of); err != nil {
				rows.Close()
				return nil, err
			}
			c := weakCat(v.kind)
			add(o, c)
			if (c == WeakIP || c == WeakSubnet) && WithinWindow(f.At, of, WindowGap) {
				add(o, WeakWindow)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if f.InvitedBy != 0 {
		add(f.InvitedBy, WeakInvite)
	}
	if f.ExcludeHash != "" && len(cats) > 0 {
		kinds := []int16{f.ExcludeKind}
		if f.ExcludeKind == enum.SignalLoginIP {
			kinds = []int16{enum.SignalLoginIP, enum.SignalCallIP}
		}
		cand := make([]int64, 0, len(cats))
		for o := range cats {
			cand = append(cand, o)
		}
		rows, err := q.Query(ctx, `SELECT DISTINCT user_id FROM identity_signals WHERE kind = ANY($1) AND value_hash = $2 AND user_id = ANY($3)`,
			kinds, f.ExcludeHash, cand)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o int64
			if err := rows.Scan(&o); err != nil {
				rows.Close()
				return nil, err
			}
			delete(cats, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if len(cats) == 0 {
		return nil, nil
	}
	us := make([]int64, 0, len(cats))
	for o := range cats {
		us = append(us, o)
	}
	created, err := userCreated(ctx, q, us)
	if err != nil {
		return nil, err
	}
	var out []GiftHit
	for o, c := range cats {
		var det map[string]string
		if t, ok := created[o]; ok {
			if close, m := RegClose(f.At, t); close {
				c[WeakRegClose] = true
				det = map[string]string{WeakRegClose: regDetail(m)}
			}
		}
		score, ev := Score(c)
		if score >= SuspectThreshold {
			out = append(out, GiftHit{User: o, Reason: GiftScore, Score: score, Evidence: attachDetails(ev, det)})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].User < out[j].User
	})
	if len(out) > 50 {
		out = out[:50]
	}
	return out, nil
}

// HitUsers 返回命中里的用户 ID。
func HitUsers(hs []GiftHit) []int64 {
	out := make([]int64, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.User)
	}
	return out
}

// GiftReasonLabel 是拦截原因的中文名（管理端展示）。
var GiftReasonLabel = map[string]string{
	GiftSameGroup: "同一关联账户组", GiftSuspect: "疑似关联（待确认或已确认）", GiftDevice: "同一设备", GiftScore: "弱信号得分达到 " + strconv.Itoa(SuspectThreshold),
}
