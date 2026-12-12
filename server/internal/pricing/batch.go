package pricing

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/settings"
)

// 批量读取：挂牌列表一页几十条，逐行调 GetVersion / Scheduled / ChangesLeft / PriceRank 是 N+1。
// 下面每个函数的结果与对应的单条函数逐条一致（asset 包有对比测试）。

// GetVersions 按 ID 批量读价格版本；不存在的 ID 不出现在结果里（单条函数返回 ErrNoPrice）。
func GetVersions(ctx context.Context, q db.Querier, idList []int64) (map[int64]*Version, error) {
	out := map[int64]*Version{}
	if len(idList) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT `+versionCols+` FROM listing_prices WHERE id = ANY ($1)`, idList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out[v.ID] = v
	}
	return out, rows.Err()
}

// ScheduledMany 是 Scheduled 的批量版：每个挂牌尚未生效、未作废的最早一个价格版本；没有的不出现在结果里。
func ScheduledMany(ctx context.Context, q db.Querier, listingIDs []int64, now time.Time) (map[int64]*Version, error) {
	out := map[int64]*Version{}
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (listing_id) `+versionCols+` FROM listing_prices
		WHERE listing_id = ANY ($1) AND canceled_at IS NULL AND effective_from > $2 ORDER BY listing_id, effective_from`, listingIDs, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out[v.ListingID] = v
	}
	return out, rows.Err()
}

// ChangesLeftMany 是 ChangesLeft 的批量版（同一个 price_change_daily_max）。
func ChangesLeftMany(ctx context.Context, q db.Querier, s *settings.Store, listingIDs []int64, now time.Time) (map[int64]int64, error) {
	max := settingInt(ctx, s, settings.PriceChangeDailyMax, 3)
	out := make(map[int64]int64, len(listingIDs))
	for _, id := range listingIDs {
		out[id] = max
	}
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT listing_id, count(*) FROM listing_prices WHERE listing_id = ANY ($1) AND change_kind > 0 AND created_at > $2
		GROUP BY listing_id`, listingIDs, now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		if n >= max {
			out[id] = 0
		} else {
			out[id] = max - n
		}
	}
	return out, rows.Err()
}

// RankPair 是 PriceRank 的结果。
type RankPair struct{ Rank, Total int }

// PriceRanks 是 PriceRank 的批量版：按模型一次读出报价表候选（在售、验真正常、有当前价），在内存里按同一排序
// （综合单价分子、输入价、挂牌 ID）给每个挂牌排名。报价表 = 纯净计费（seller）的挂牌，加上挂牌本身（若它在售且验真正常）。
func PriceRanks(ctx context.Context, q db.Querier, w Weights, listingIDs []int64) (map[int64]RankPair, error) {
	out := make(map[int64]RankPair, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	type cand struct {
		id, comp, in int64
		seller       bool
	}
	// 每个目标挂牌的模型
	modelOf := map[int64]string{}
	rows, err := q.Query(ctx, `SELECT id, model_code FROM listings WHERE id = ANY ($1)`, listingIDs)
	if err != nil {
		return nil, err
	}
	var models []string
	seen := map[string]bool{}
	for rows.Next() {
		var id int64
		var m string
		if err := rows.Scan(&id, &m); err != nil {
			rows.Close()
			return nil, err
		}
		modelOf[id] = m
		if !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	board := map[string][]cand{}
	rows, err = q.Query(ctx, `SELECT l.model_code, l.id, `+w.sql("p")+`, p.price_in, l.overhead_bearer = $4
		  FROM listings l JOIN listing_prices p ON p.id = l.current_price_id
		 WHERE l.model_code = ANY ($1) AND l.status = $2 AND l.verify_status = $3`,
		models, enum.ListingListed, enum.VerifyVerified, enum.OverheadSeller)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		var c cand
		if err := rows.Scan(&m, &c.id, &c.comp, &c.in, &c.seller); err != nil {
			rows.Close()
			return nil, err
		}
		board[m] = append(board[m], c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	less := func(a, b cand) bool {
		if a.comp != b.comp {
			return a.comp < b.comp
		}
		if a.in != b.in {
			return a.in < b.in
		}
		return a.id < b.id
	}
	for _, id := range listingIDs {
		m, ok := modelOf[id]
		if !ok {
			continue // 单条函数此时 rank、total 都是 0
		}
		var me *cand
		for i := range board[m] {
			if board[m][i].id == id {
				me = &board[m][i]
			}
		}
		total, before := 0, 0
		for _, c := range board[m] {
			if !c.seller && c.id != id {
				continue
			}
			total++
			if me != nil && c.id != id && less(c, *me) {
				before++
			}
		}
		rp := RankPair{Total: total}
		if me != nil {
			rp.Rank = before + 1
		}
		out[id] = rp
	}
	return out, nil
}
