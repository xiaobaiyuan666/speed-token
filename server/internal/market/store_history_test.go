package market

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
)

// 同时检查读取次数，避免按挂牌循环加载单份历史。
type historyReads struct {
	db.Querier
	n int
}

func (r *historyReads) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.n++
	return r.Querier.Query(ctx, sql, args...)
}

func (r *historyReads) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	r.n++
	return r.Querier.QueryRow(ctx, sql, args...)
}

func TestStoreHistoryRequests(t *testing.T) {
	w := build(t)
	ctx, p := context.Background(), w.d.DB
	local := w.now.In(clock.Shanghai)
	now := time.Date(local.Year(), local.Month(), local.Day(), 1, 0, 0, 13579, clock.Shanghai).UTC()
	first := time.Date(local.Year(), local.Month(), local.Day()-29, 0, 0, 0, 0, clock.Shanghai)
	a := w.lC
	b, _ := testfx.Listing(t, p, testfx.Asset(t, p, w.s3, "备用", "second.example.com", false), testfx.ListingOpt{Model: "qwen-max", PriceIn: 1000, PriceOut: 2000})
	get := func(keys ...int64) storeHistory {
		t.Helper()
		q := &historyReads{Querier: p}
		h, prices, err := loadStoreHistory(ctx, q, keys, 50, now)
		if err != nil || prices == nil || h.From != bjDay(first) || h.MinSamples != 50 || !h.AsOf.Equal(now.Truncate(time.Microsecond)) {
			t.Fatalf("history %+v, prices %+v, err %v", h, prices, err)
		}
		if (len(keys) == 0 && q.n != 0) || q.n > 2 {
			t.Fatalf("%d reads, %d listings", q.n, len(keys))
		}
		return h
	}
	for _, h := range []storeHistory{get(), get(a, b)} {
		if h.Requests != 0 || h.Limited != 0 || h.Success != nil {
			t.Fatalf("unexpected traffic %+v", h)
		}
	}
	testfx.Stats(t, p, a, testfx.Stat{Bucket: first.Add(-time.Minute), Req: 60, Success: 60})
	testfx.Stats(t, p, a, testfx.Stat{Bucket: first.Add(time.Hour), Req: 50, Success: 50, ReversedN: 50})
	testfx.Stats(t, p, a, testfx.Stat{Bucket: now.Add(5 * time.Minute), Req: 60})
	testfx.Stats(t, p, b, testfx.Stat{Bucket: now, Req: 70, E429: 70})
	if h := get(a, b); h.Requests != 70 || h.Limited != 70 || h.Success != nil {
		t.Fatalf("only limited %+v", h)
	}
	testfx.Stats(t, p, a, testfx.Stat{Bucket: first, Req: 31, Success: 26, E429: 3, ReversedN: 2})
	if h := get(a, b); h.Requests != 99 || h.Limited != 73 || h.Success != nil {
		t.Fatalf("insufficient %+v", h)
	}
	// 每份挂牌样本都不足，合并后恰好达到 50。成功率取 47 / 50，不平均各挂牌的百分比。
	testfx.Stats(t, p, b, testfx.Stat{Bucket: now, Req: 26, Success: 23, E429: 2})
	if h := get(a, b, b); h.Requests != 55 || h.Limited != 5 || h.Success == nil || *h.Success != 940_000 {
		t.Fatalf("combined %+v", h)
	}
	testfx.Stats(t, p, b, testfx.Stat{Bucket: now, Req: 50})
	if h := get(b); h.Success == nil || *h.Success != 0 {
		t.Fatalf("zero success %+v", h)
	}
}

func TestStoreHistoryPrices(t *testing.T) {
	w := build(t)
	ctx, p := context.Background(), w.d.DB
	from, now := offerHistoryRange(w.now)
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	a, b := w.lB, w.lD
	c, _ := testfx.Listing(t, p, testfx.Asset(t, p, w.s2, "备用", "new.example.com", false), testfx.ListingOpt{Model: "qwen-max", PriceIn: 1000, PriceOut: 2000})
	// A 期初涨价，之后降价、混合调价。B 刚上架且仅改变缓存支持。C 缺少上架时间。
	run(`UPDATE listings SET listed_at=$2 WHERE id=$1`, a, from.Add(-time.Hour))
	run(`UPDATE listing_prices SET effective_from=$2,effective_to=$3,price_in=1000,price_out=1000
		WHERE listing_id=$1 AND effective_from<$3`, a, from.Add(-time.Hour), from)
	run(`UPDATE listings SET listed_at=$2 WHERE id=$1`, b, now.Add(-time.Hour))
	run(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, b, now.Add(-30*time.Minute))
	run(`UPDATE listings SET listed_at=NULL WHERE id=$1`, c)
	add := func(id, in, out int64, start time.Time, end any) {
		t.Helper()
		run(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from,effective_to,change_kind)
			VALUES ($1,$2,$3,$4,100,100,false,$5,$6,2)`, ids.New(), id, in, out, start, end)
	}
	add(a, 1200, 1000, from, from.Add(time.Hour))
	add(a, 1000, 1000, from.Add(time.Hour), from.Add(2*time.Hour))
	add(a, 1100, 900, from.Add(2*time.Hour), now.Add(time.Hour))
	add(b, 700, 900, now.Add(-30*time.Minute), nil)
	q := &historyReads{Querier: p}
	h, byID, err := loadStoreHistory(ctx, q, []int64{b, c, a, a}, 50, now)
	if err != nil || q.n != 2 || len(byID) != 3 || h.CoveredListings != 1 || h.ChangedListings != 2 ||
		h.Up != 1 || h.Down != 1 || h.Mixed != 1 || h.CacheChanges != 1 || h.Requests != 100 {
		t.Fatalf("store %+v, prices %+v, reads %d, err %v", h, byID, q.n, err)
	}
	if byID[a] != (priceActivity{Up: 1, Down: 1, Mixed: 1, Complete: true, CoveredSeconds: int64(now.Sub(from) / time.Second)}) ||
		byID[b] != (priceActivity{CacheChanges: 1, CoveredSeconds: 3600}) || byID[c] != (priceActivity{}) {
		t.Fatalf("activity %+v", byID)
	}
	for id, activity := range byID {
		if got, err := loadOfferHistory(ctx, p, id, 50, now); err != nil || got.Prices != activity {
			t.Fatalf("offer %+v, store %+v, err %v", got, activity, err)
		}
	}
}
