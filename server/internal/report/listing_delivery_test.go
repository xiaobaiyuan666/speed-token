package report

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func deliveryGET(t *testing.T, ctx context.Context, fn httpx.HandlerFunc, path, model, id string, status int, dest any) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r.SetPathValue("code", model)
	r.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	httpx.Handle(fn).ServeHTTP(rec, r)
	raw := rec.Body.String()
	if rec.Code != status || dest != nil && json.Unmarshal(rec.Body.Bytes(), dest) != nil {
		t.Fatalf("%s status=%d body=%s", path, rec.Code, raw)
	}
	if status == 200 && !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatal("missing cache control")
	}
	return raw
}

func TestListingDeliveryScopes(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	ops := testfx.StaffCtx(ctx, 5, enum.RoleOperator)
	seller := testfx.UserCtx(ctx, f.seller)
	id := ids.Format(ids.Listing, f.lA)
	const model = "gpt-4o"
	const path = "/?model=gpt-4o&window=1h"
	var report listingReport
	for _, q := range []string{"/", "/?model=gpt-4o&window=30d", path + "&window=7d", path + "&model=other", path + "&as_of=abc", path + "&as_of=" + url.QueryEscape(f.now.Add(time.Hour).Format(time.RFC3339)), path + "&as_of=" + url.QueryEscape(f.now.Add(-25*time.Hour).Format(time.RFC3339))} {
		deliveryGET(t, ops, f.h.adminListingDelivery, q, "", "", 400, nil)
	}
	deliveryGET(t, ctx, f.h.adminListingDelivery, path, "", "", 401, nil)
	deliveryGET(t, testfx.StaffCtx(ctx, 6, enum.RoleFinance), f.h.adminListingDelivery, path, "", "", 403, nil)
	deliveryGET(t, ctx, f.h.sellerListingDelivery, "/", "", id, 401, nil)
	deliveryGET(t, testfx.UserCtx(ctx, f.selfOp), f.h.sellerListingDelivery, "/", "", id, 404, nil)
	deliveryGET(t, seller, f.h.sellerListingDelivery, path, "", id, 400, nil)
	deliveryGET(t, seller, f.h.sellerListingDelivery, "/", "", id, 200, &report)
	if len(report.Items) != 1 || report.Items[0].Requests != 0 || report.Items[0].Rate != nil || report.Model != model {
		t.Fatal(report)
	}
	deliveryGET(t, ops, f.h.adminListingDelivery, path, "", "", 200, &report)
	if report.Items == nil || len(report.Items) != 0 {
		t.Fatal(report)
	}
	if _, err := f.d.DB.Exec(ctx, `UPDATE models_catalog SET status=$1 WHERE model_code=$2`, enum.CatalogDisabled, model); err != nil {
		t.Fatal(err)
	}
	deliveryGET(t, ctx, f.h.quoteDelivery, "/", model, "", 404, nil)
	deliveryGET(t, ops, f.h.adminListingDelivery, path, "", "", 404, nil)
}

func TestListingDeliveryFinalResults(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	model := "gpt-4o"
	at := f.now.Add(-time.Hour)
	update := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(state, code int16, when time.Time) int64 {
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: f.lA, Model: model, At: when, BillingState: state, StatusCode: code})
	}
	for i := 0; i < 45; i++ {
		add(enum.BillingCharged, 200, at)
	}
	add(enum.BillingFailed, 429, at)
	add(enum.BillingFailed, 503, at)
	add(enum.BillingFailed, 400, at)
	update(`UPDATE usage_records SET client_disconnected=true WHERE id=$1`, add(enum.BillingCharged, 200, at))
	update(`UPDATE usage_records SET error_code='upstream_error',is_stream=true WHERE id=$1`, add(enum.BillingCharged, 200, at))
	// 拦截、平台探针、未结束观察的时刻不计入分母。
	add(enum.BillingBlocked, 429, at)
	add(enum.BillingPlatformPaid, 200, at)
	add(enum.BillingCharged, 200, f.now)
	update(`UPDATE usage_records SET error_code='content_blocked' WHERE id=$1`, add(enum.BillingCharged, 200, at))
	// 早到的失败记录在另一模型、另一家店完成，不得留在原挂牌。
	failed := add(enum.BillingFailed, 502, at)
	final := testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max", At: at.Add(time.Second)})
	update(`UPDATE usage_records SET base_request_id=$1 WHERE id=$2`, ids.Format(ids.Request, failed), final)
	update(`UPDATE usage_records SET client_request_id='not-a-dedup-key' WHERE user_id=$1`, f.buyer)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, Model: model, At: at, BillingState: enum.BillingFailed, StatusCode: 502})
	add(enum.BillingCharged, 200, at.Add(-time.Microsecond))
	var store, admin listingReport
	var marketReport publicDeliveryReport
	var total deliveryReport
	id := ids.Format(ids.Listing, f.lA)
	ops := testfx.StaffCtx(ctx, 7, enum.RoleSuper)
	deliveryGET(t, testfx.UserCtx(ctx, f.seller), f.h.sellerListingDelivery, "/?window=1h", "", id, 200, &store)
	deliveryGET(t, ops, f.h.adminMarketDelivery, "/?window=1h", "", "", 200, &total)
	f.d.Clock.(*clock.Fake).Advance(time.Minute)
	deliveryGET(t, ops, f.h.adminListingDelivery, "/?model="+model+"&window=1h&as_of="+url.QueryEscape(total.AsOf.Format(time.RFC3339Nano)), "", "", 200, &admin)
	if len(store.Items) != 1 || len(admin.Items) != 2 || !admin.From.Equal(at) || !admin.AsOf.Equal(total.AsOf) {
		t.Fatal(store, admin)
	}
	for _, it := range []listingDelivery{store.Items[0], admin.Items[0]} {
		if it.Listing == nil || *it.Listing != id || it.Requests != 50 || it.Delivered != 45 || it.Limited != 1 || it.Stream != 1 || it.Service != 1 || it.Other != 1 || it.Disconnected != 1 || it.Rate == nil || *it.Rate != 900000 {
			t.Fatalf("%+v", it)
		}
	}
	if it := admin.Items[1]; it.Listing != nil || it.Short != nil || it.Service != 1 || it.Requests != 1 || it.Status != nil {
		t.Fatal(it)
	}
	for _, row := range total.Items {
		if row.Code == model && (row.Delivered != 45 || row.ServiceErrors != 2 || row.Blocked != 2 || row.Limited != 1) {
			t.Fatal(row)
		}
	}
	raw := deliveryGET(t, ctx, f.h.quoteDelivery, "/", model, "", 200, &marketReport)
	for _, s := range []string{"client_request", "seller_id", "user_id", "service_errors", "disconnected", "not-a-dedup-key"} {
		if strings.Contains(raw, s) {
			t.Fatal(raw)
		}
	}
	if len(marketReport.Items) != 1 || marketReport.AsOf.Sub(marketReport.From) != 7*24*time.Hour {
		t.Fatal(raw)
	}
	if it := marketReport.Items[0]; it.Requests != 52 || it.Delivered == nil || *it.Delivered != 47 || *it.Limited != 1 || *it.Stream != 1 || *it.Rate != 47*1000000/52 {
		t.Fatal(raw)
	}
}

func TestListingDeliveryPublicVisibility(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	f.d.Redis = testfx.Redis(t)
	const model = "gpt-4o"
	at := f.now.Add(-7 * 24 * time.Hour)
	add := func(when time.Time) {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: f.lA, Model: model, At: when})
	}
	get := func() []publicDelivery {
		t.Helper()
		var report publicDeliveryReport
		deliveryGET(t, ctx, f.h.quoteDelivery, "/", model, "", 200, &report)
		if report.Items == nil || report.MinSamples != 50 {
			t.Fatal(report)
		}
		return report.Items
	}
	for i := 0; i < 49; i++ {
		add(at)
	}
	add(at.Add(-time.Microsecond))
	check := func() {
		t.Helper()
		rows := get()
		if len(rows) != 1 || rows[0].Requests != 49 || rows[0].Rate != nil || rows[0].Stream != nil || rows[0].Limited != nil || rows[0].Delivered != nil {
			t.Fatal(rows)
		}
	}
	check()
	add(at)
	if f.d.Redis != nil {
		check()
	}
	f.d.Redis = nil
	if it := get()[0]; it.Rate == nil || *it.Rate != 1000000 || it.Requests != 50 {
		t.Fatal(it)
	}
	f.d.Redis = testfx.Redis(t)
	get()
	if _, err := p.Exec(ctx, `UPDATE listings SET status=$1,pause_reason=$3,paused_by=$4 WHERE id=$2`, enum.ListingPaused, f.lA, enum.PauseSeller, enum.PausedBySeller); err != nil {
		t.Fatal(err)
	}
	if rows := get(); len(rows) != 0 {
		t.Fatal(rows)
	}
	if _, err := p.Exec(ctx, `UPDATE listings SET status=$1,pause_reason=NULL,paused_by=NULL WHERE id=$2`, enum.ListingListed, f.lA); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, f.lA, f.now); err != nil {
		t.Fatal(err)
	}
	if rows := get(); len(rows) != 0 {
		t.Fatal(rows)
	}
}
