package report

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

func TestBuyerQuoteBudgetMath(t *testing.T) {
	plain := repeatLimits{kind: enum.ModelChat, bearer: enum.OverheadSeller}
	l := plain
	p := money.Prices{In: 500_000, CacheRead: 100_000, CacheWrite: 700_000}
	groups := []compareGroup{{compareWorkload: compareWorkload{Input: 1}, Calls: 3}}
	check := func(budget int64, over, ok bool) {
		t.Helper()
		got, valid := l.budgetExceeded(groups, p, budget)
		if got != over || valid != ok {
			t.Fatalf("budget %d got %v %v want %v %v", budget, got, valid, over, ok)
		}
	}
	check(2, true, true) // 三笔各半微元应逐笔取整。
	check(3, false, true)
	groups[0] = compareGroup{compareWorkload: compareWorkload{Input: 10, Read: 10}, Calls: 1}
	check(1, false, true)
	maxExtra, median := int64(20), int64(4)
	l.bearer = enum.OverheadBuyer
	check(1, false, false)
	l.extra, l.median = &maxExtra, &median
	check(2, true, true)
	check(3, false, false) // 中位数仍在预算内，按上限可能超预算。
	check(11, false, true)
	l = plain
	l.declaredContext = &median
	check(1, false, false)
	l.kind = enum.ModelEmbedding
	check(1, false, true)
	l = plain
	groups[0] = compareGroup{compareWorkload: compareWorkload{Input: 1<<53 - 1}, Calls: 100_000}
	p.In = 1_000_000
	check(math.MaxInt64, true, true)
}

func TestBuyerQuoteBudgetAlerts(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE listings SET engine_state=$1,status_changed_at=$2`, enum.EngineActive, f.yday)
	testfx.UsageRecord(t, db, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: f.lA, KeyID: f.key, Model: "gpt-4o", In: 10000, BuyerCost: 150000, At: f.yday})
	exec(`UPDATE usage_records SET ended_at=request_time+interval '1 second',overhead_bearer=1`)
	// 刚好等于原价，调价 100 微元/百万 Token 后，整批仅超出一微元。
	exec(`INSERT INTO buyer_quote_pins(user_id,listing_id,seller_id,model_code,repeat_days,repeat_budget_micros,repeat_saved_at,repeat_budget_alerts_enabled,repeat_budget_price_id)
 SELECT $1,id,seller_id,model_code,7,150000,$2,true,current_price_id FROM listings WHERE id=$3`, f.buyer, f.yday, f.lA)
	when := f.now.Add(-time.Hour)
	change := func(price int64) {
		when = when.Add(time.Minute)
		pid := ids.New()
		exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1 AND effective_to IS NULL`, f.lA, when)
		exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from)
    VALUES($1,$2,$3,75000000,$3,$3,true,$4)`, pid, f.lA, price, when)
		exec(`UPDATE listings SET current_price_id=$1 WHERE id=$2`, pid, f.lA)
	}
	check := func(want int, contains string) {
		t.Helper()
		for range 2 {
			if err := RunRepeatAlerts(ctx, f.d); err != nil {
				t.Fatal(err)
			}
		}
		var count, visible int
		if err := db.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE user_id=$1 AND body NOT LIKE '%150000%' AND target=$2 AND title LIKE $3) FROM messages WHERE kind=$4`, f.buyer, "/me?repeat="+ids.Format(ids.Listing, f.lA), "%"+contains+"%", notify.KindRepeatQuote).Scan(&count, &visible); err != nil {
			t.Fatal(err)
		}
		if count != want || contains != "" && visible != 1 {
			t.Fatalf("want %d with %q got %d, visible=%d", want, contains, count, visible)
		}
	}
	read := call(t, f.h.buyerQuotes, testfx.UserCtx(ctx, f.buyer), "/x?pinned=1")
	if !strings.Contains(read.Raw, `"budget_alerts_enabled":true`) || !strings.Contains(read.Raw, `"alerts_enabled":false`) {
		t.Fatal(read.Raw)
	}
	check(0, "")
	change(14999900)
	check(0, "")
	exec(`UPDATE listings SET route_tier=$1 WHERE id=$2`, enum.TierFallback, f.lA)
	change(15000100)
	check(0, "")
	exec(`UPDATE listings SET route_tier=$1 WHERE id=$2`, enum.TierNormal, f.lA)
	exec(`UPDATE usage_records SET usage_source=$1`, enum.UsageEstimated)
	change(15000000)
	check(0, "")
	exec(`UPDATE usage_records SET usage_source=$1`, enum.UsageUpstream)
	change(15000100)
	check(1, "超出预算")
	exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	change(15000000)
	check(1, "")
	exec(`UPDATE listings SET status=$1,pause_reason=NULL WHERE id=$2`, enum.ListingListed, f.lA)
	check(2, "回到预算内")
	change(15000100)
	check(2, "")
	// 同时订阅两种提醒时，同一轮变价只发一封。
	exec(`DELETE FROM messages WHERE user_id=$1`, f.buyer)
	exec(`UPDATE buyer_quote_pins SET repeat_alerts_enabled=true,repeat_alert_price_id=repeat_budget_price_id,repeat_alert_at=$1`, f.now)
	change(15000000)
	check(1, "回到预算内")
	change(14000000)
	check(1, "") // 上一封合并信已覆盖普通调价。
	change(16000000)
	check(2, "超出预算") // 普通调价已去重，不能吞掉新的预算方向。
	exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	check(3, "暂时缺货")
	change(15000000)
	exec(`UPDATE listings SET status=$1,pause_reason=NULL WHERE id=$2`, enum.ListingListed, f.lA)
	check(4, "恢复供应") // 回到预算内已发过，但第一次恢复仍需通知。
	exec(`DELETE FROM messages WHERE user_id=$1`, f.buyer)
	exec(`UPDATE buyer_quote_pins SET repeat_budget_alerts_enabled=false,repeat_budget_price_id=NULL`)
	change(16000000)
	check(1, "价格版本更新")
}

// 一次调价跨越多个批次。并发任务不得重复发信，也不能给只置顶的买家发送预算提醒。
func TestBuyerQuoteBudgetBatches(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE listings SET engine_state=$1,status_changed_at=$2 WHERE id=$3`, enum.EngineActive, f.yday, f.lA)
	exec(`INSERT INTO users(id,phone) SELECT i,'13999'||i::text FROM generate_series(850001,850054)i`)
	exec(`INSERT INTO buyer_quote_pins(user_id,listing_id,seller_id,model_code,repeat_days,repeat_budget_micros,repeat_saved_at,repeat_budget_alerts_enabled,repeat_budget_price_id)
 SELECT i,id,seller_id,model_code,7,150000,$1,i<=850051,CASE WHEN i<=850051 THEN current_price_id END
 FROM listings CROSS JOIN generate_series(850001,850054)i WHERE id=$2`, f.yday, f.lA)
	for i := int64(850001); i <= 850054; i++ {
		testfx.UsageRecord(t, db, testfx.Usage{UserID: i, SellerID: f.seller, ListingID: f.lA, KeyID: f.key, Model: "gpt-4o", In: 10000, BuyerCost: 150000, At: f.yday})
	}
	exec(`UPDATE usage_records SET ended_at=request_time+interval '1 second',overhead_bearer=1`)
	change := func(price int64, when time.Time) {
		pid := ids.New()
		exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1 AND effective_to IS NULL`, f.lA, when)
		exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from)
    VALUES($1,$2,$3,75000000,$3,$3,true,$4)`, pid, f.lA, price, when)
		exec(`UPDATE listings SET current_price_id=$1 WHERE id=$2`, pid, f.lA)
	}
	check := func(workers, want int) {
		t.Helper()
		done := make(chan error, workers)
		for range workers {
			go func() { done <- RunRepeatAlerts(ctx, f.d) }()
		}
		for range workers {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		var total, distinct, unexpected int
		if err := db.QueryRow(ctx, `SELECT count(*),count(DISTINCT user_id),count(*) FILTER (WHERE user_id NOT BETWEEN 850001 AND 850051)
 FROM messages WHERE kind=$1`, notify.KindRepeatQuote).Scan(&total, &distinct, &unexpected); err != nil {
			t.Fatal(err)
		}
		if total != want || distinct != 51 || unexpected != 0 {
			t.Fatalf("total=%d distinct=%d unexpected=%d", total, distinct, unexpected)
		}
	}
	change(15000100, f.now.Add(-time.Hour))
	check(1, 51)
	change(15000000, f.now.Add(-time.Minute))
	check(4, 102)
	check(2, 102)
}
