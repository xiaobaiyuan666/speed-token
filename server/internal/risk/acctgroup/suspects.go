package acctgroup

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// Evidence 是疑似关联的一项弱信号。
type Evidence struct {
	Signal string `json:"signal"` // ip / ip_prefix / user_agent / invite / ip_window / reg_close
	Weight int    `json:"weight"`
	// Detail 是脱敏的补充说明（注册相隔多少分钟），不含哈希与原值。
	Detail string `json:"detail,omitempty"`
}

// Score 按各项弱信号的权重给两个账号评分（纯函数）：同 IP 与同网段只算高的那一项。返回得分与按分值从高到低的明细。
// ip_window 只在同 IP 或同网段成立时加分；reg_close 只在至少还有一项其他弱信号时加分（单独出现不计分）。
func Score(cats map[string]bool) (int, []Evidence) {
	var ev []Evidence
	network := false
	if cats[WeakIP] {
		ev = append(ev, Evidence{Signal: WeakIP, Weight: WeightIP})
		network = true
	} else if cats[WeakSubnet] {
		ev = append(ev, Evidence{Signal: WeakSubnet, Weight: WeightSubnet})
		network = true
	}
	if network && cats[WeakWindow] {
		ev = append(ev, Evidence{Signal: WeakWindow, Weight: WeightWindow})
	}
	if cats[WeakInvite] {
		ev = append(ev, Evidence{Signal: WeakInvite, Weight: WeightInvite})
	}
	if cats[WeakUA] {
		ev = append(ev, Evidence{Signal: WeakUA, Weight: WeightUA})
	}
	if len(ev) > 0 && cats[WeakRegClose] {
		ev = append(ev, Evidence{Signal: WeakRegClose, Weight: WeightRegClose})
	}
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].Weight > ev[j].Weight })
	n := 0
	for _, e := range ev {
		n += e.Weight
	}
	return n, ev
}

// WithinWindow 判断两个账号第一次出现在同一网络上的时间是否相隔不超过 gap（纯函数）。
func WithinWindow(fa, fb time.Time, gap time.Duration) bool {
	d := fa.Sub(fb)
	if d < 0 {
		d = -d
	}
	return d <= gap
}

// RegClose 判断两个注册时间是否相隔不超过 RegCloseGap，并返回相隔分钟数（纯函数）。
func RegClose(a, b time.Time) (bool, int) {
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return d <= RegCloseGap, int(d / time.Minute)
}

// regDetail 是 reg_close 的说明文字。
func regDetail(min int) string {
	if min < 1 {
		return "注册时间相隔不到 1 分钟"
	}
	return "注册时间相隔 " + strconv.Itoa(min) + " 分钟"
}

// attachDetails 把补充说明挂到明细上（只挂已计分的项）。
func attachDetails(ev []Evidence, det map[string]string) []Evidence {
	for i := range ev {
		if d := det[ev[i].Signal]; d != "" {
			ev[i].Detail = d
		}
	}
	return ev
}

func weakCat(kind int16) string {
	switch kind {
	case enum.SignalLoginIP, enum.SignalCallIP:
		return WeakIP
	case enum.SignalIPPrefix:
		return WeakSubnet
	case enum.SignalUA:
		return WeakUA
	}
	return ""
}

// scoreSuspects 计算弱信号得分：touched 为空且 full 为假时不做。只看被不超过 PublicSignalMax 个账号共用的值；
// 已在同一组的对子跳过。得分达到阈值的写 account_suspects（新对子待确认；已驳回的只有得分超过驳回时的得分才重新待确认）。
func scoreSuspects(ctx context.Context, q db.Querier, touched []int64, full bool, now time.Time, res *Result) error {
	if !full && len(touched) == 0 {
		return nil
	}
	if touched == nil {
		touched = []int64{}
	}
	type pair struct{ a, b int64 }
	cats := map[pair]map[string]bool{}
	dets := map[pair]map[string]string{}
	addPair := func(x, y int64, c string) {
		if x == y {
			return
		}
		if x > y {
			x, y = y, x
		}
		p := pair{x, y}
		if cats[p] == nil {
			cats[p] = map[string]bool{}
		}
		cats[p][c] = true
	}
	// 每个 (类别, 值) 下各账号第一次出现的时间：的 ip_window 看两个账号是否在 24 小时内先后出现在同一网络
	rows, err := q.Query(ctx, `
		WITH mine AS (
		  SELECT DISTINCT CASE WHEN kind IN (2, 5) THEN 2 ELSE kind END AS cat, value_hash
		    FROM identity_signals WHERE kind IN (2, 5, 6, 7) AND user_id = ANY($1)),
		s AS (
		  SELECT CASE WHEN kind IN (2, 5) THEN 2 ELSE kind END AS cat, value_hash, user_id,
		         min(first_seen_at) AS f
		    FROM identity_signals WHERE kind IN (2, 5, 6, 7) AND ($2 OR value_hash IN (SELECT value_hash FROM mine))
		   GROUP BY 1, 2, 3)
		SELECT s.cat, array_agg(s.user_id ORDER BY s.user_id), array_agg(s.f ORDER BY s.user_id) FROM s
		 WHERE $2 OR (s.cat, s.value_hash) IN (SELECT cat, value_hash FROM mine)
		 GROUP BY s.cat, s.value_hash HAVING count(*) BETWEEN 2 AND $3`, touched, full, PublicSignalMax)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cat int16
		var users []int64
		var fs []time.Time
		if err := rows.Scan(&cat, &users, &fs); err != nil {
			rows.Close()
			return err
		}
		c := weakCat(cat)
		for i := range users {
			for j := i + 1; j < len(users); j++ {
				addPair(users[i], users[j], c)
				if (c == WeakIP || c == WeakSubnet) && WithinWindow(fs[i], fs[j], WindowGap) {
					addPair(users[i], users[j], WeakWindow)
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	irows, err := q.Query(ctx, `SELECT id, invited_by FROM users WHERE invited_by IS NOT NULL AND ($2 OR id = ANY($1) OR invited_by = ANY($1))`, touched, full)
	if err != nil {
		return err
	}
	for irows.Next() {
		var a, b int64
		if err := irows.Scan(&a, &b); err != nil {
			irows.Close()
			return err
		}
		addPair(a, b, WeakInvite)
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		return err
	}
	ps := make([]pair, 0, len(cats))
	for p := range cats {
		ps = append(ps, p)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].a < ps[j].a || (ps[i].a == ps[j].a && ps[i].b < ps[j].b) })
	// reg_close：只给已有弱信号的对子查注册时间（不做全体两两比较）
	if len(ps) > 0 {
		us := make([]int64, 0, len(ps)*2)
		for _, p := range ps {
			us = append(us, p.a, p.b)
		}
		created, err := userCreated(ctx, q, us)
		if err != nil {
			return err
		}
		for _, p := range ps {
			ca, okA := created[p.a]
			cb, okB := created[p.b]
			if !okA || !okB {
				continue
			}
			if ok, m := RegClose(ca, cb); ok {
				cats[p][WeakRegClose] = true
				if dets[p] == nil {
					dets[p] = map[string]string{}
				}
				dets[p][WeakRegClose] = regDetail(m)
			}
		}
	}
	var keepA, keepB []int64 // 本轮仍满足条件（不同组、得分达到阈值）的对子
	for _, p := range ps {
		score, ev := Score(cats[p])
		ev = attachDetails(ev, dets[p])
		if score < SuspectThreshold {
			continue
		}
		same, err := SameGroup(ctx, q, Node{NodeUser, p.a}, Node{NodeUser, p.b})
		if err != nil {
			return err
		}
		if same != 0 {
			continue
		}
		keepA, keepB = append(keepA, p.a), append(keepB, p.b)
		b, _ := json.Marshal(ev)
		// 只有得分或证据变了才写，避免每轮都刷新 updated_at（增量任务按 updated_at 找变化）
		var created bool
		err = q.QueryRow(ctx, `INSERT INTO account_suspects (id, user_a, user_b, score, evidence, status, detected_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, 1, $6, $6)
			ON CONFLICT (user_a, user_b) DO UPDATE SET score = EXCLUDED.score, evidence = EXCLUDED.evidence, updated_at = EXCLUDED.updated_at,
			  status = CASE WHEN account_suspects.status = 4 OR (account_suspects.status = 3 AND EXCLUDED.score > COALESCE(account_suspects.dismissed_score, 0)) THEN 1 ELSE account_suspects.status END,
			  detected_at = CASE WHEN account_suspects.status = 4 OR (account_suspects.status = 3 AND EXCLUDED.score > COALESCE(account_suspects.dismissed_score, 0)) THEN EXCLUDED.updated_at ELSE account_suspects.detected_at END,
			  decided_by = CASE WHEN account_suspects.status = 4 THEN NULL ELSE account_suspects.decided_by END,
			  decided_at = CASE WHEN account_suspects.status = 4 THEN NULL ELSE account_suspects.decided_at END,
			  decision_note = CASE WHEN account_suspects.status = 4 THEN NULL ELSE account_suspects.decision_note END
			WHERE account_suspects.score <> EXCLUDED.score OR account_suspects.evidence <> EXCLUDED.evidence
			   OR (account_suspects.status = 4 AND account_suspects.decision_note IS DISTINCT FROM $7)
			RETURNING status = 1`, ids.New(), p.a, p.b, score, b, now, ExpiredStale).Scan(&created)
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return err
		}
		if created {
			res.Suspects++
		}
	}
	return expireSuspects(ctx, q, touched, full, keepA, keepB, now, res)
}

// 自动失效的说明（写 decision_note，管理端显示）。
const (
	ExpiredSameGroup = "系统自动失效：两个账号已因强信号在同一关联账户组，按同组处理"
	ExpiredLowScore  = "系统自动失效：弱信号得分已低于阈值（共用的值变成公共信号或不再共用）"
	// ExpiredStale 是 30 天没有新的关联信号（任务 risk.suspect_expire）。
	// 这类失效在得分与证据都没变时不再被每轮计分唤回（其余两种失效照旧可以唤回，见下面的 upsert）
	ExpiredStale = "系统自动失效：30 天没有新的关联信号"
)

// expireSuspects 让不再需要人工确认的待确认疑似关联自动失效：两个账号已同组的（全部扫）；
// 本轮计分范围内（全量，或一方在 touched 里）得分已不到阈值的。失效后再次满足条件时由 scoreSuspects 重新待确认。
func expireSuspects(ctx context.Context, q db.Querier, touched []int64, full bool, keepA, keepB []int64, now time.Time, res *Result) error {
	if keepA == nil {
		keepA, keepB = []int64{}, []int64{}
	}
	tag, err := q.Exec(ctx, `UPDATE account_suspects a SET status = 4, decided_by = NULL, decided_at = $1, decision_note = $2, updated_at = $1
		WHERE a.status = 1 AND EXISTS (SELECT 1 FROM account_group_members x JOIN account_group_members y ON y.group_id = x.group_id
		                              WHERE x.node_kind = 1 AND x.node_id = a.user_a AND y.node_kind = 1 AND y.node_id = a.user_b)`, now, ExpiredSameGroup)
	if err != nil {
		return err
	}
	res.Expired += int(tag.RowsAffected())
	tag, err = q.Exec(ctx, `UPDATE account_suspects a SET status = 4, decided_by = NULL, decided_at = $1, decision_note = $2, updated_at = $1
		WHERE a.status = 1 AND ($3 OR a.user_a = ANY($4) OR a.user_b = ANY($4))
		  AND (a.user_a, a.user_b) NOT IN (SELECT * FROM unnest($5::bigint[], $6::bigint[]))`, now, ExpiredLowScore, full, touched, keepA, keepB)
	if err != nil {
		return err
	}
	res.Expired += int(tag.RowsAffected())
	return nil
}

// userCreated 返回用户注册时间。
func userCreated(ctx context.Context, q db.Querier, users []int64) (map[int64]time.Time, error) {
	out := map[int64]time.Time{}
	rows, err := q.Query(ctx, `SELECT id, created_at FROM users WHERE id = ANY($1)`, users)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var t time.Time
		if err := rows.Scan(&id, &t); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}
