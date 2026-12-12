package notify

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
)

// 在用挂牌的买家通知。
// 「在用」= 近 RecentBuyerDays 天在 usage_records 里调用过该挂牌（按 listing_id + request_time 索引），不含卖家本人；
// 每人一条站内信，去重键由调用方按事件给（messages 按 (user_id, dedupe_key) 唯一），同一件事（同一价格版本 / 同一次下架）重复调用不会重复发。
// 单次最多 MaxRecentBuyers 人（超出的按最近调用时间截断，写日志的由调用方决定）。

// RecentBuyerDays 是「在用」的回看天数。
const RecentBuyerDays = 7

// MaxRecentBuyers 是一次通知的人数上限（防止热门挂牌在一个事务里写太多行）。
const MaxRecentBuyers = 5000

// RecentBuyers 返回近 7 天调用过该挂牌的买家（不含 sellerID），按最近调用时间倒序。
func RecentBuyers(ctx context.Context, q db.Querier, listingID, sellerID int64, now time.Time) ([]int64, error) {
	rows, err := q.Query(ctx, `
		SELECT user_id FROM usage_records
		 WHERE listing_id = $1 AND request_time >= $2 AND request_time <= $3 AND user_id <> $4
		   AND user_id > 0 AND billing_state <> 4 -- 探针记录（平台承担、user_id 为 0）不算在用买家
		 GROUP BY user_id ORDER BY max(request_time) DESC LIMIT $5`,
		listingID, now.Add(-RecentBuyerDays*24*time.Hour), now, sellerID, MaxRecentBuyers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SendToRecentBuyers 给近 7 天调用过该挂牌的买家各发一条站内信（m.UserID 被忽略；m.DedupeKey 必填，按人去重）。
// 在调用方事务里执行；有邮件渠道的事件按各人的开关入队邮件。返回实际新发的人数。
func SendToRecentBuyers(ctx context.Context, q db.Querier, listingID, sellerID int64, now time.Time, m Message) (int, error) {
	if m.DedupeKey == "" {
		m.DedupeKey = "listing_buyers"
	}
	users, err := RecentBuyers(ctx, q, listingID, sellerID, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, u := range users {
		x := m
		x.UserID = u
		id, err := Send(ctx, q, x)
		if err != nil {
			return n, err
		}
		if id != 0 {
			n++
		}
	}
	return n, nil
}
