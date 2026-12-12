package procurement

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 预付抵扣（方案 5.2、7.1）：平台采购挂牌的每笔调用入账时，按平台计费 token × 采购价算采购成本，
// 与买家扣费在同一个入账事务里记进预付台账。billing 在 ingestGroup 里调 ItemCostOf（算价）与 Consume（写台账）。
//
//	预付（A、B）：先从预付余额扣（consume），余额不够的部分：允许超额记应付（payable），不允许超额记穿透（overshoot，也是应付，
//	              下一批预付到账时先抵扣）；扣到 0 且不允许超额时采购单进入「已用完暂停」，平台采购挂牌在同一事务里暂停（网关拦截名单立即生效）。
//	后付（C）：全部记应付（payable），走后付月结。
//
// 锁顺序：入账事务先锁买家钱包，再按采购单 ID 升序锁 purchase_orders，最后锁要暂停的 listings；采购单的管理操作先锁采购单再锁挂牌。

// ItemCost 是采购行的采购价（入账算价用）。
type ItemCost struct {
	POID   int64
	ItemID int64
	Prices money.Prices
}

// ItemCostOf 读采购行的采购价。
func ItemCostOf(ctx context.Context, q db.Querier, itemID int64) (ItemCost, error) {
	var c ItemCost
	var in, out, cr, cw int64
	err := q.QueryRow(ctx, `SELECT po_id, cost_in, cost_out, cost_cache_read, cost_cache_write FROM purchase_order_items WHERE id = $1`, itemID).
		Scan(&c.POID, &in, &out, &cr, &cw)
	if err != nil {
		return c, fmt.Errorf("procurement: 采购行 %s: %w", ids.Format(ids.POItem, itemID), err)
	}
	c.ItemID = itemID
	c.Prices = money.Prices{In: money.UnitPrice(in), Out: money.UnitPrice(out), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}
	return c, nil
}

// Usage 是一批入账里某张采购单的合计。
type Usage struct {
	POID    int64
	Cost    int64 // 采购成本合计（各条 usage_records.po_cost 之和）
	Sale    int64 // 平台采购挂牌的成交额合计（买家扣费 + 探针成交额），毛利统计用
	Records int
}

// Consume 在入账事务里把本批的采购成本记进预付台账（batchID 是 billing 的入账批次，作 ref_id）。
func Consume(ctx context.Context, tx pgx.Tx, batchID int64, uses []Usage, now time.Time) error {
	if len(uses) == 0 {
		return nil
	}
	agg := map[int64]*Usage{}
	var keys []int64
	for _, u := range uses {
		a := agg[u.POID]
		if a == nil {
			a = &Usage{POID: u.POID}
			agg[u.POID] = a
			keys = append(keys, u.POID)
		}
		a.Cost += u.Cost
		a.Sale += u.Sale
		a.Records += u.Records
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, id := range keys {
		if err := consumeOne(ctx, tx, batchID, agg[id], now); err != nil {
			return err
		}
	}
	return nil
}

func consumeOne(ctx context.Context, tx pgx.Tx, batchID int64, u *Usage, now time.Time) error {
	p, err := GetPO(ctx, tx, u.POID, true)
	if err != nil {
		return err
	}
	var take, payable, overshoot int64
	switch {
	case !p.Prepay():
		payable = u.Cost
	default:
		take = min(u.Cost, p.PrepayBalance)
		if rest := u.Cost - take; rest > 0 {
			if p.OverageAllowed {
				payable = rest
			} else {
				overshoot = rest
			}
		}
	}
	bal, pay := p.PrepayBalance-take, p.PayableBalance+payable+overshoot
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET consumed = consumed + $2, prepay_balance = $3, payable_total = payable_total + $4,
		payable_balance = $5, overshoot_total = overshoot_total + $6, sale_gross = sale_gross + $7 WHERE id = $1`,
		p.ID, take, bal, payable+overshoot, pay, overshoot, u.Sale); err != nil {
		return err
	}
	b := p.PrepayBalance
	pb := p.PayableBalance
	if take > 0 {
		b -= take
		if err := ledger(ctx, tx, p.ID, enum.POLedConsume, -take, 0, b, pb, "billing_batch", batchID, u.Records, ""); err != nil {
			return err
		}
	}
	if payable > 0 {
		pb += payable
		if err := ledger(ctx, tx, p.ID, enum.POLedPayable, 0, payable, b, pb, "billing_batch", batchID, u.Records, ""); err != nil {
			return err
		}
	}
	if overshoot > 0 {
		pb += overshoot
		if err := ledger(ctx, tx, p.ID, enum.POLedOvershoot, 0, overshoot, b, pb, "billing_batch", batchID, u.Records, "预付已用完后的在途请求（穿透）"); err != nil {
			return err
		}
	}
	p.PrepayBalance, p.PayableBalance = bal, pay
	// 用完自动暂停：预付、不允许超额、余额到 0（方案 5.4）
	if p.Prepay() && !p.OverageAllowed && bal == 0 {
		switch p.Status {
		case enum.POActive:
			if err := exhaust(ctx, tx, p, now); err != nil {
				return err
			}
		case enum.POExhausted:
			// 已用完的单子还有调用进来：把仍在售的平台采购挂牌再暂停一次（兜底；挂牌回到在售的路径已在 asset 拦下）
			if err := pauseExhausted(ctx, tx, p, now); err != nil {
				return err
			}
		}
	}
	// 关单后才入账的在途调用（流式请求、对账补录）：应付记在已关闭的单上没人结，重新打开到结清 / 终止，由任务和财务跟进
	if p.Status == enum.POClosed && payable+overshoot > 0 {
		if err := reopen(ctx, tx, p, payable+overshoot, now); err != nil {
			return err
		}
	}
	return nil
}

// pauseExhausted 暂停该单仍在售的平台采购挂牌（pause_reason = po_exhausted）。
func pauseExhausted(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	return forListings(ctx, q, p.ID, func(lid int64) error {
		_, err := asset.POPause(ctx, q, lid, enum.PausePOExhausted, "采购单 "+p.No+" 预付已用完", now)
		return err
	})
}

// reopen：CLOSED → 原来的收尾状态（终止过的回 TERMINATED，否则 SETTLING），等应付结清后再由 tryClose 关闭。
func reopen(ctx context.Context, q db.Querier, p *PO, amount int64, now time.Time) error {
	to := enum.POSettling
	if p.TerminatedAt != nil {
		to = enum.POTerminated
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET status = $2, closed_at = NULL, version = version + 1 WHERE id = $1`, p.ID, to); err != nil {
		return err
	}
	if err := event(ctx, q, p.ID, p.Status, to, "reopened", enum.ActorSystem, 0,
		fmt.Sprintf("关闭后入账的在途调用记应付 ¥%s，重新打开待结清", money.FormatYuan(money.Micros(amount), 2))); err != nil {
		return err
	}
	p.Status, p.ClosedAt = to, nil
	p.Version++
	return nil
}

// ledger 追加一条预付台账。
func ledger(ctx context.Context, q db.Querier, poID int64, kind int16, amount, payableDelta, balAfter, payAfter int64, refType string, refID int64, n int, note string) error {
	var rt, ri, nt any
	if refType != "" {
		rt, ri = refType, refID
	}
	if note != "" {
		nt = note
	}
	_, err := q.Exec(ctx, `INSERT INTO po_ledger (id, po_id, kind, amount, payable_delta, balance_after, payable_after, ref_type, ref_id, record_n, note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, ids.New(), poID, kind, amount, payableDelta, balAfter, payAfter, rt, ri, n, nt)
	return err
}

// exhaust：ACTIVE → EXHAUSTED，暂停该单的平台采购挂牌（pause_reason = po_exhausted）。
// 已因别的原因暂停的挂牌保留原因；那个原因解除、要恢复在售时由 asset.Transition 拦下改挂 po_exhausted。
func exhaust(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	if err := moveStatus(ctx, q, p, enum.POExhausted, "exhausted", enum.ActorSystem, 0, "预付余额已用完", now); err != nil {
		return err
	}
	if err := pauseExhausted(ctx, q, p, now); err != nil {
		return err
	}
	return notifySupplier(ctx, q, p, "平台采购单预付已用完", fmt.Sprintf("采购单 %s 的预付已全部履约，平台采购挂牌已暂停；平台续付后自动恢复。", p.No))
}

// forListings 对采购单的每个平台采购挂牌执行 fn（按挂牌 ID 升序）。
func forListings(ctx context.Context, q db.Querier, poID int64, fn func(lid int64) error) error {
	rows, err := q.Query(ctx, `SELECT platform_listing_id FROM purchase_order_items WHERE po_id = $1 AND platform_listing_id IS NOT NULL ORDER BY platform_listing_id`, poID)
	if err != nil {
		return err
	}
	lids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range lids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}
