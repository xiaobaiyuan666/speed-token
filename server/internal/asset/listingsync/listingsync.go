// Package listingsync 是 listing 引擎同步的最小公共部分：把 listings.version 加一并在同一事务里入队 deployment.* 任务。
//
// asset（状态机、换 Key、换地址）和 pricing（改价生效、改权重）都要用；放在独立的小包里避免 asset ↔ pricing 互相 import。
// 处理函数（asset.SyncHandlers）按 listing 的当前状态做全量对齐，所以 kind 只表达意图，版本号保证旧任务被取代。
package listingsync

import (
	"context"
	"encoding/json"
	"fmt"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// Payload 是 deployment.* 任务的 payload（不含任何凭证）。
type Payload struct {
	Reason string `json:"reason,omitempty"` // 触发原因，排障用：submit、approve、pause、price_apply、weights …
}

// Enqueue 把 listing 的 version 加一并入队 kind（q 必须是事务）。返回新的 version。
func Enqueue(ctx context.Context, q db.Querier, listingID int64, kind, reason string) (int64, error) {
	var v int64
	if err := q.QueryRow(ctx, `UPDATE listings SET version = version + 1 WHERE id = $1 RETURNING version`, listingID).Scan(&v); err != nil {
		return 0, fmt.Errorf("listingsync: bump version: %w", err)
	}
	p, _ := json.Marshal(Payload{Reason: reason})
	if _, err := outbox.Enqueue(ctx, q, outbox.Task{Kind: kind, ObjectID: ids.Format(ids.Listing, listingID), ObjectVersion: v, Payload: p}); err != nil {
		return 0, fmt.Errorf("listingsync: enqueue: %w", err)
	}
	return v, nil
}

// RefreshMarket 在业务事务提交之后让行情即时重算（改价、上下架、暂停、恢复后立即重算对应模型行）。失败只记日志。
func RefreshMarket(ctx context.Context, d *app.Deps, codes ...string) {
	seen := map[string]bool{}
	for _, c := range codes {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if err := market.New(d).RefreshModel(ctx, c); err != nil && d.Log != nil {
			d.Log.Warn("listing: 行情即时重算失败（下一轮聚合会补上）", "model", c, "err", err)
		}
	}
}
