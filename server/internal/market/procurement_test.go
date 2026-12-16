package market

import (
	"context"
	"strings"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
)

// 集中采购来的自营挂牌：报价表与挂牌详情的卖家栏是平台自营（不显示供应商的资产名）；供货方同意展示时带 supplier {name, type}，
// 不同意时为 null；开放挂牌 supplier 为 null。
func TestQuotesPOSupplierLine(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET nickname = '平台自营' WHERE id = $1`, w.s3)
	var assetID int64
	if err := p.QueryRow(ctx, `SELECT asset_id FROM listings WHERE id = $1`, w.lA).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	poID, itemID := ids.New(), ids.New()
	exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, supplier_type, status, payment_terms, valid_from, valid_to, created_by, display_consent, display_name)
		VALUES ($1, 'PO1', $2, 2, 6, 3, now() - interval '1 day', now() + interval '1 day', 1, true, '云栈科技')`, poID, w.s1)
	exec(`INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm) VALUES ($1, $2, $3, 'gpt-4o', $4, 100, 100, 100, 100, 100, 100, 100, 100, 1, 1)`,
		itemID, poID, assetID, w.lA)
	lid, short := ids.New(), ids.ShortCode()
	exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, po_item_id)
		SELECT $1, asset_id, $2, model_code, upstream_model, protocol, source_tag, $3, 4, 1, $4 FROM listings WHERE id = $5`, lid, w.s3, short, itemID, w.lA)
	pid := ids.New()
	exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 16000000, 80000000, 16000000, 16000000, '2026-01-01')`, pid, lid)
	exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	find := func() (po, open map[string]any) {
		r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
		for _, it := range r.Body["items"].([]any) {
			q := it.(map[string]any)
			switch q["short_code"] {
			case short:
				po = q
			case w.shA:
				open = q
			}
		}
		if po == nil || open == nil {
			t.Fatalf("quotes %s", r.Raw)
		}
		return
	}
	po, open := find()
	sup, _ := po["supplier"].(map[string]any)
	if po["self_operated"] != true || po["asset_name"] != "平台自营" || sup == nil || sup["name"] != "云栈科技" || sup["type"] != "cloud" || open["supplier"] != nil {
		t.Fatalf("po quote %v / open %v", po, open["supplier"])
	}
	r := call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": short}, nil)
	if r.Code != 200 || r.Body["asset_name"] != "平台自营" || r.Body["supplier"] == nil {
		t.Fatalf("listing detail %s", r.Raw)
	}
	// 不同意展示：supplier 为 null（报价表有缓存，清掉后重算）
	exec(`UPDATE purchase_orders SET display_consent = false WHERE id = $1`, poID)
	if err := w.agg.RefreshModel(ctx, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": short}, nil)
	if r.Body["supplier"] != nil {
		t.Fatalf("supplier shown without consent: %v", r.Body["supplier"])
	}
	t.Run("eligibility", func(t *testing.T) { checkProcuredEligibility(t, w, short) })
	// 公开的质量曲线与验真记录也不能带出供应商的资产名（否则按资产名就能对上供应商的开放挂牌）
	var assetName string
	if err := p.QueryRow(ctx, `SELECT name FROM assets WHERE id = $1`, assetID).Scan(&assetName); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict, finished_at) VALUES ($1, $2, 3, 3, 1, 1, now())`, ids.New(), lid)
	r = call(t, w.h.metrics, ctx, "/x?range=24h&listings="+short, map[string]string{"code": "gpt-4o"}, nil)
	series, _ := r.Body["series"].([]any)
	recs, _ := r.Body["verifications"].([]any)
	if r.Code != 200 || len(series) != 1 || len(recs) != 1 {
		t.Fatalf("metrics %d %s", r.Code, r.Raw)
	}
	if n := series[0].(map[string]any)["asset_name"]; n != "平台自营" {
		t.Fatalf("metrics series asset_name %v (supplier asset %q)", n, assetName)
	}
	if n := recs[0].(map[string]any)["asset_name"]; n != "平台自营" {
		t.Fatalf("verification asset_name %v (supplier asset %q)", n, assetName)
	}
}

// 同一份报价缓存先由游客加载，再切换供货人、平台卖家和普通买家。供货人仍能买平台的其他挂牌。
func checkProcuredEligibility(t *testing.T, w *world, short string) {
	ctx := context.Background()
	cache := w.h.cache
	cache.set(ctx, cache.key("quotes", "v6", "gpt-4o"), []byte(`{"rows":[]}`), QuotesTTL)
	checkPrivate := func(r resp) {
		t.Helper()
		for _, key := range []string{"seller_id_internal", "owner_id_internal", "owner_id", "supplier_id"} {
			if strings.Contains(r.Raw, `"`+key+`"`) {
				t.Fatalf("response exposes %s", key)
			}
		}
	}
	for _, tc := range []struct {
		name string
		uid  int64
		mine bool
		n    int64
	}{
		{"guest", 0, false, 5},
		{"supplier", w.s1, true, 3}, // 供货人另有开放挂牌 A
		{"platform", w.s3, true, 3}, // 平台另有自营挂牌 C
		{"buyer", w.buyer, false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := ctx
			if tc.uid != 0 {
				view = testfx.UserCtx(ctx, tc.uid)
			}
			quotes := call(t, w.h.quotes, view, "/x", map[string]string{"code": "gpt-4o"}, nil)
			checkPrivate(quotes)
			items := map[string]map[string]any{}
			for _, row := range quotes.Body["items"].([]any) {
				q := row.(map[string]any)
				items[q["short_code"].(string)] = q
			}
			po := items[short]
			if po["mine"] != tc.mine || po["can_buy"] != !tc.mine || po["supplier"] != nil ||
				po["seller_fold_key"] != items[w.shC]["seller_fold_key"] || items[w.shC]["can_buy"] != (tc.uid != w.s3) {
				t.Fatalf("procured quote: %v, platform quote: %v", po, items[w.shC])
			}
			if n := num(quotes.Body["smart_range"].(map[string]any)["listings"]); n != tc.n {
				t.Fatalf("smart range: got %d, want %d", n, tc.n)
			}
			detail := call(t, w.h.listing, view, "/x", map[string]string{"short_code": short}, nil)
			checkPrivate(detail)
			if detail.Body["mine"] != tc.mine || detail.Body["can_buy"] != !tc.mine || detail.Body["supplier"] != nil {
				t.Fatalf("procured detail: %s", detail.Raw)
			}
			if tc.uid == 0 {
				if _, hit := cache.get(ctx, cache.quotesKey("gpt-4o")); cache.ok() && !hit {
					t.Fatal("guest failed to warm quote cache")
				}
				return
			}
			panel := call(t, w.h.quickBuy, view, "/x?model=gpt-4o", nil, nil)
			checkPrivate(panel)
			if n := num(panel.Body["smart_range"].(map[string]any)["listings"]); n != tc.n {
				t.Fatalf("quick buy range: got %d, want %d", n, tc.n)
			}
			pin := call(t, w.h.quickBuy, view, "/x?model=gpt-4o&listing="+short+"&fallback=smart", nil, nil)
			checkPrivate(pin)
			if tc.mine {
				if pin.Code != 403 || pin.errCode() != "self_listing_not_allowed" {
					t.Fatalf("self pin: %d %s", pin.Code, pin.Raw)
				}
			} else if pin.Code != 200 || pin.Body["model_param"] != "gpt-4o@"+short {
				t.Fatalf("buyer pin: %d %s", pin.Code, pin.Raw)
			}
		})
	}
}
