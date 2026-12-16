package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminDemandMatches(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	const path = "/api/admin/market-supply/demands"
	read := func(role int16) demandMatchReport {
		t.Helper()
		r := call(t, f.h.adminDemandMatches, testfx.StaffCtx(ctx, 7, role), path)
		var out demandMatchReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || !out.AsOf.Equal(f.now) || !out.From.Equal(f.now.Add(-30*24*time.Hour)) || out.Items == nil {
			t.Fatalf("report %d: %s", r.Code, r.Raw)
		}
		for _, hidden := range []string{"buyer_id", "user_id", "seller_id", "demand_id", "listing_id", "price_id", "price_in", "price_out", "max_in", "max_out", "request_id", "buyer_cost", "short_code", "seller_name", "seller_ref"} {
			if strings.Contains(r.Raw, hidden) {
				t.Fatal(hidden)
			}
		}
		return out
	}
	if call(t, f.h.adminDemandMatches, ctx, path).Code != 401 || call(t, f.h.adminDemandMatches, testfx.StaffCtx(ctx, 7, enum.RoleFinance), path).Code != 403 {
		t.Fatal("market permissions")
	}
	if len(read(enum.RoleSuper).Items) != 0 {
		t.Fatal("expected empty report")
	}

	const hour = time.Hour
	const day = 24 * hour
	at := func(delta time.Duration) time.Time { return f.now.Add(delta) }
	exec := func(sql string, args ...any) {
		t.Helper()
		if tag, err := p.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%v %v", tag, err)
		}
	}
	publish := func(uid int64, model string, start time.Duration) int64 {
		t.Helper()
		id := ids.New()
		exec(`INSERT INTO market_demands(id,buyer_id,model_code,kind,max_in,max_out,created_at,expires_at)
            VALUES ($1,$2,$3,1,20000000,80000000,$4,$5)`, id, uid, model, at(start), at(start+7*day))
		return id
	}
	offer := func(did, listing int64, start time.Duration) int64 {
		t.Helper()
		id := ids.New()
		exec(`INSERT INTO market_demand_offers(id,demand_id,seller_id,listing_id,price_id,price_in,price_out,created_at)
            SELECT $1,$2,l.seller_id,l.id,q.id,q.price_in,q.price_out,$4 FROM listings l JOIN listing_prices q ON q.id=l.current_price_id WHERE l.id=$3`, id, did, listing, at(start))
		return id
	}
	use := func(uid, listing int64, atOffset time.Duration) int64 {
		t.Helper()
		seller, model := f.seller, "gpt-4o"
		if listing == f.lB {
			seller, model = f.selfOp, "qwen-max"
		}
		id := testfx.UsageRecord(t, p, testfx.Usage{UserID: uid, ListingID: listing, SellerID: seller, Model: model, BuyerCost: 21, Income: 21, At: at(atOffset)})
		exec(`UPDATE usage_records SET price_id=(SELECT current_price_id FROM listings WHERE id=$2) WHERE id=$1`, id, listing)
		return id
	}
	check := func(want demandMatch) {
		t.Helper()
		out := read(enum.RoleOperator)
		for _, row := range out.Items {
			if row.Model == want.Model {
				if row != want {
					t.Fatalf("got %+v, want %+v", row, want)
				}
				return
			}
		}
		t.Fatalf("missing %s in %+v", want.Model, out)
	}
	// 只看本期发布。关闭和过期恰好在当前时刻时，均不再待回应。
	publish(f.buyer, "gpt-4o", -30*day)
	publish(testfx.User(t, p), "gpt-4o", hour)
	publish(f.buyer, "gpt-4o", -7*day)
	ended := publish(testfx.User(t, p), "gpt-4o", -day)
	exec(`UPDATE market_demands SET closed_at=$2 WHERE id=$1`, ended, f.now)
	offer(ended, f.lA, 0)
	open := publish(f.buyer, "gpt-4o", 0)
	offer(open, f.lA, hour)
	check(demandMatch{Model: "gpt-4o", Published: 3, Waiting: 1, Coverage: waitingCoverage{Ineligible: 1}})

	// 买家、卖家、模型、挂牌和价格版本均须一致，排除自供代售、未来、免费和平台承担。
	b := testfx.User(t, p)
	current := publish(b, "qwen-max", -day)
	offer(current, f.lB, -hour)
	use(f.buyer, f.lB, -time.Minute)
	use(b, f.lB, -hour-time.Microsecond)
	use(b, f.lB, time.Microsecond)
	for _, invalid := range []struct {
		column string
		value  any
	}{
		{"price_id", nil}, {"price_id", ids.New()}, {"model_code", "gpt-4o"}, {"seller_id", f.seller}, {"listing_id", f.lA},
		{"asset_id", testfx.Asset(t, p, b, "自供", "own.example", false)}, {"billing_state", enum.BillingPlatformPaid},
	} {
		exec(`UPDATE usage_records SET `+invalid.column+`=$2 WHERE id=$1`, use(b, f.lB, -time.Minute), invalid.value)
	}
	exec(`UPDATE usage_records SET buyer_cost=0,paid_by_cash_refundable=0 WHERE id=$1`, use(b, f.lB, -time.Minute))
	check(demandMatch{Model: "qwen-max", Published: 1, Responded: 1, Requote: 1, RequoteCoverage: waitingCoverage{Ineligible: 1}})
	exec(`UPDATE listings SET engine_state=$1 WHERE id=$2`, enum.EngineActive, f.lB)
	check(demandMatch{Model: "qwen-max", Published: 1, Responded: 1, Quoted: 1})
	// 正好在回应时扣费，赠金也算。重复调用只算一份需求。
	exec(`UPDATE usage_records SET paid_by_gift=buyer_cost,paid_by_cash_refundable=0 WHERE id=$1`, use(b, f.lB, -hour))
	check(demandMatch{Model: "qwen-max", Published: 1, Responded: 1, Charged: 1})
	use(b, f.lB, 0)
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lB)

	// 历史区间均为左闭右开。多次回应及旧价版本在其有效期产生的扣费分别核对。
	past := publish(f.buyer, "gpt-4o", -19*day)
	offer(past, f.lA, -18*day)
	use(f.buyer, f.lA, -12*day)
	closed := publish(f.buyer, "gpt-4o", -11*day)
	exec(`UPDATE market_demands SET closed_at=$2 WHERE id=$1`, closed, at(-8*day))
	prev := offer(closed, f.lA, -10*day)
	exec(`UPDATE market_demand_offers SET superseded_at=$2 WHERE id=$1`, prev, at(-9*day))
	use(f.buyer, f.lA, -9*day)
	other, _ := testfx.Listing(t, p, testfx.Asset(t, p, f.seller, "备用", "alt.example", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 1000000, PriceOut: 2000000})
	offer(closed, other, -9*day)
	use(f.buyer, other, -8*day)
	check(demandMatch{Model: "gpt-4o", Published: 5, Waiting: 1, Coverage: waitingCoverage{Ineligible: 1}, Responded: 2})
	use(f.buyer, f.lA, -9*day-time.Microsecond)
	check(demandMatch{Model: "gpt-4o", Published: 5, Waiting: 1, Coverage: waitingCoverage{Ineligible: 1}, Responded: 2, Charged: 1})
	use(f.buyer, other, -9*day)
	check(demandMatch{Model: "gpt-4o", Published: 5, Waiting: 1, Coverage: waitingCoverage{Ineligible: 1}, Responded: 2, Charged: 1})
	check(demandMatch{Model: "qwen-max", Published: 1, Responded: 1, Charged: 1})
}

func TestAdminDemandWaitingCoverage(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if tag, err := p.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() == 0 {
			t.Fatalf("%v %v", tag, err)
		}
	}
	publish := func(uid int64, model string, in, out int64) {
		t.Helper()
		exec(`INSERT INTO market_demands(id,buyer_id,model_code,kind,max_in,max_out,created_at,expires_at)
			SELECT $1,$2,model_code,kind,$4,$5,$6,$7 FROM models_catalog WHERE model_code=$3`,
			ids.New(), uid, model, in, out, f.now, f.now.Add(time.Hour))
	}
	check := func(model string, want waitingCoverage) {
		t.Helper()
		r := call(t, f.h.adminDemandMatches, testfx.StaffCtx(ctx, 7, enum.RoleOperator), "/api/admin/market-supply/demands")
		var report demandMatchReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &report) != nil {
			t.Fatalf("report %d: %s", r.Code, r.Raw)
		}
		for _, row := range report.Items {
			if row.Model == model {
				if row.Coverage != want || row.Waiting != want.NoPrice+want.Ineligible+want.OverBudget+want.Ready {
					t.Fatalf("got %+v, want %+v", row, want)
				}
				return
			}
		}
		t.Fatalf("missing %s", model)
	}

	const model = "gpt-4o"
	publish(f.buyer, model, 15_000_000, 75_000_000)
	publish(f.seller, model, 15_000_000, 75_000_000)
	publish(testfx.User(t, p), model, 15_000_000, 65_000_000)
	exec(`UPDATE listings SET engine_state=$1 WHERE id=$2`, enum.EngineActive, f.lA)
	check(model, waitingCoverage{Ineligible: 1, OverBudget: 1, Ready: 1})

	// 不能将两份不同报价的最低输入、最低输出拼成一份。多份符合条件也只计一次。
	other, _ := testfx.Listing(t, p, testfx.Asset(t, p, f.seller, "备用", "alt.example", false),
		testfx.ListingOpt{Model: model, PriceIn: 16_000_000, PriceOut: 60_000_000, PriceFrom: f.now})
	exec(`UPDATE listings SET engine_state=$1 WHERE id=$2`, enum.EngineActive, other)
	check(model, waitingCoverage{Ineligible: 1, OverBudget: 1, Ready: 1})
	exec(`UPDATE listing_prices SET price_in=15000000 WHERE listing_id=$1`, other)
	check(model, waitingCoverage{Ineligible: 1, Ready: 2})
	exec(`UPDATE listings SET verify_status=$1 WHERE model_code=$2`, enum.VerifyRechecking, model)
	check(model, waitingCoverage{Ineligible: 3})
	exec(`UPDATE listing_prices SET canceled_at=$1 WHERE listing_id=$2`, f.now, other)
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lA)
	check(model, waitingCoverage{NoPrice: 3})

	// 非对话模型仅检查输入价。已到期、已撤销的旧价格不参与其他模型的判断。
	exec(`UPDATE models_catalog SET kind=$1 WHERE model_code='qwen-max'`, enum.ModelEmbedding)
	publish(f.buyer, "qwen-max", 2_400_000, 0)
	exec(`UPDATE listings SET engine_state=$1 WHERE id=$2`, enum.EngineActive, f.lB)
	check("qwen-max", waitingCoverage{Ready: 1})
	check(model, waitingCoverage{NoPrice: 3})
}

func TestAdminDemandRequoteCoverage(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if tag, err := p.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() == 0 {
			t.Fatalf("%v %v", tag, err)
		}
	}
	publish := func(uid, maxOut int64) int64 {
		t.Helper()
		key := ids.New()
		exec(`INSERT INTO market_demands(id,buyer_id,model_code,kind,max_in,max_out,created_at,expires_at)
            VALUES ($1,$2,'gpt-4o',1,20000000,$3,$4,$5)`, key, uid, maxOut, f.now.Add(-time.Hour), f.now.Add(time.Hour))
		return key
	}
	offer := func(key, listing int64) {
		t.Helper()
		exec(`INSERT INTO market_demand_offers(id,demand_id,seller_id,listing_id,price_id,price_in,price_out,created_at)
			SELECT $1,$2,l.seller_id,l.id,p.id,p.price_in,p.price_out,greatest(p.effective_from,$4) FROM listings l
			JOIN listing_prices p ON p.listing_id=l.id WHERE l.id=$3 AND p.effective_to IS NULL`,
			ids.New(), key, listing, f.now.Add(-time.Minute))
	}
	check := func(quoted int64, coverage waitingCoverage) {
		t.Helper()
		r := call(t, f.h.adminDemandMatches, testfx.StaffCtx(ctx, 7, enum.RoleOperator), "/api/admin/market-supply/demands")
		var report demandMatchReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &report) != nil || len(report.Items) != 1 {
			t.Fatalf("report %d: %s", r.Code, r.Raw)
		}
		row := report.Items[0]
		if row.Published != 3 || row.Responded != 2 || row.Waiting != 1 || row.Charged != 0 ||
			row.Quoted != quoted || row.Requote != 2-quoted || row.RequoteCoverage != coverage {
			t.Fatalf("got %+v, want %d still quoted, remaining %+v", row, quoted, coverage)
		}
	}

	other, _ := testfx.Listing(t, p, testfx.Asset(t, p, f.selfOp, "备用", "alt.example", true),
		testfx.ListingOpt{Model: "gpt-4o", PriceIn: 12_000_000, PriceOut: 77_000_000})
	exec(`UPDATE listings SET engine_state=$1 WHERE model_code='gpt-4o'`, enum.EngineActive)
	a := publish(f.buyer, 80_000_000)
	b := publish(testfx.User(t, p), 75_000_000)
	publish(testfx.User(t, p), 75_000_000)
	offer(a, f.lA)
	offer(a, other)
	offer(b, f.lA)
	check(2, waitingCoverage{})

	// 首家变价。a 还有第二家回应，b 的旧价失效，且两家新报价都超出其预算。
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lA)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
          VALUES ($1,$2,15000000,78000000,15000000,15000000,$3)`, ids.New(), f.lA, f.now)
	check(1, waitingCoverage{OverBudget: 1})
	exec(`UPDATE listings SET verify_status=$1 WHERE id=$2`, enum.VerifyRechecking, other)
	check(0, waitingCoverage{OverBudget: 1, Ready: 1})

	// 重报后重新归为有效。验真、撤价分别影响当前供给，不抹去历史回应。
	exec(`UPDATE market_demand_offers SET superseded_at=$1 WHERE demand_id=$2 AND seller_id=$3`, f.now, a, f.seller)
	offer(a, f.lA)
	check(1, waitingCoverage{OverBudget: 1})
	exec(`UPDATE listings SET verify_status=$1 WHERE id=$2`, enum.VerifyRechecking, f.lA)
	check(0, waitingCoverage{Ineligible: 2})
	exec(`UPDATE listing_prices SET canceled_at=$1 WHERE listing_id IN ($2,$3) AND effective_to IS NULL`, f.now, f.lA, other)
	check(0, waitingCoverage{NoPrice: 2})
}
