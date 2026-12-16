package report

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestRetryOriginScopes(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	ops := testfx.StaffCtx(ctx, 1, enum.RoleOperator)
	seller := testfx.UserCtx(ctx, f.seller)
	id := ids.Format(ids.Listing, f.lA)
	admin, sell := f.h.adminRetryOrigins, f.h.sellerRetryOrigins
	const path = "/?model=gpt-4o"
	for _, q := range []string{"/", "/?model=missing&model=gpt-4o", path + "&window=30d", path + "&as_of=abc", path + "&as_of=" + url.QueryEscape(f.now.Add(time.Hour).Format(time.RFC3339)), path + "&window=1h&window=1h"} {
		deliveryGET(t, ops, admin, q, "", "", 400, nil)
	}
	deliveryGET(t, ctx, admin, path, "", "", 401, nil)
	deliveryGET(t, testfx.StaffCtx(ctx, 2, enum.RoleFinance), admin, path, "", "", 403, nil)
	deliveryGET(t, ops, admin, "/?model=unknown", "", "", 404, nil)
	deliveryGET(t, ctx, sell, "/", "", id, 401, nil)
	deliveryGET(t, testfx.UserCtx(ctx, f.selfOp), sell, "/", "", id, 404, nil)
	for _, q := range []string{path, "/?as_of=" + url.QueryEscape(f.now.Add(-25*time.Hour).Format(time.RFC3339)), "/?window=1d", "/?as_of=", "/?seller_id=1"} {
		deliveryGET(t, seller, sell, q, "", id, 400, nil)
	}
	var report retryReport[adminOrigin]
	deliveryGET(t, ops, admin, path, "", "", 200, &report)
	if report.Items == nil || len(report.Items) != 0 {
		t.Fatal(report)
	}
	var own retryReport[sellerOrigin]
	deliveryGET(t, seller, sell, "/", "", id, 200, &own)
	if len(own.Items) != 1 || own.Items[0].Listing != id || own.Items[0].Retried != 0 {
		t.Fatal(own)
	}
}

func TestRetryOrigins(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	ops := testfx.StaffCtx(ctx, 1, enum.RoleSuper)
	var a, b string
	if err := p.QueryRow(ctx, `SELECT (SELECT short_code FROM listings WHERE id=$1),(SELECT short_code FROM listings WHERE id=$2)`, f.lA, f.lB).Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	end := f.now.Add(-time.Minute)
	begin := end.Add(-time.Hour)
	update := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(at time.Time, state, code int16, first string) int64 {
		t.Helper()
		id := testfx.UsageRecord(t, p, testfx.Usage{Model: "gpt-4o", ListingID: f.lA, SellerID: f.seller, UserID: f.buyer, At: at, BillingState: state, StatusCode: code})
		if first != "" {
			update(`UPDATE usage_records SET attempts=$1 WHERE id=$2`, first, id)
		}
		return id
	}
	const ok, bad = enum.BillingCharged, enum.BillingFailed
	same := `[{"model_code":"gpt-4o","listing_short_code":"` + a + `","status_code":429},{"status_code":200}]`
	cross := `[{"model_code":"qwen-max","listing_short_code":"` + b + `","error_code":"connect_timeout"},{"status_code":429},{"status_code":200}]`
	add(begin, ok, 200, same)
	add(begin, ok, 200, cross)
	add(begin, bad, 503, strings.Replace(cross, "connect_timeout", "bad_request", 1))
	add(begin, bad, 400, strings.Replace(cross, "connect_timeout", "rate_limit_exceeded", 1))
	stream := add(begin, ok, 200, cross)
	update(`UPDATE usage_records SET error_code='upstream_error',is_stream=true WHERE id=$1`, stream)
	// 首轮短码和模型不匹配或缺失时，不把失败归给任一卖家。
	add(begin, ok, 200, strings.Replace(cross, "qwen-max", "gpt-4o", 1))
	add(begin, bad, 429, `[{"status_code":502},{"status_code":429}]`)
	unknown := add(begin, ok, 200, same)
	update(`UPDATE usage_records SET seller_id=$1 WHERE id=$2`, f.selfOp, unknown)
	// 首轮失败早到，第二条最终记录不含重试证据，不从两条用量记录臆测链条。
	early := add(begin, bad, 503, cross)
	later := add(begin.Add(time.Second), ok, 200, "")
	update(`UPDATE usage_records SET base_request_id='early-failure' WHERE id IN ($1,$2)`, early, later)
	add(end, ok, 200, same)
	add(begin.Add(-time.Second), ok, 200, cross)
	add(begin, enum.BillingBlocked, 429, cross)
	blocked := add(begin, ok, 200, same)
	update(`UPDATE usage_records SET error_code='content_blocked' WHERE id=$1`, blocked)
	for _, v := range []string{`[{"status_code":429},null]`, `[{"status_code":429}]`, `{"1":[],"0":{"status_code":429}}`, `[{"status_code":200},{"status_code":200}]`, `[]`} {
		add(begin, ok, 200, v)
	}
	update(`UPDATE listings SET status=$1,pause_reason=$2,paused_by=$3 WHERE id=$4`, enum.ListingPaused, enum.PauseSeller, enum.PausedBySeller, f.lB)
	q := "/?window=1h&as_of=" + url.QueryEscape(end.Format(time.RFC3339Nano))
	var report retryReport[adminOrigin]
	raw := deliveryGET(t, ops, f.h.adminRetryOrigins, q+"&model=gpt-4o", "", "", 200, &report)
	if !report.AsOf.Equal(end) || !report.From.Equal(begin) || len(report.Items) != 3 || strings.Contains(raw, "connect_timeout") {
		t.Fatal(raw)
	}
	for _, v := range report.Items {
		switch {
		case v.Listing == nil:
			if v.Short != nil || v.Status != nil || v.Model != nil || v.Unknown != 1 || v.Retried != 2 || v.Service != 2 {
				t.Fatal(raw)
			}
		case *v.Short == a:
			if v.Retried != 2 || v.Recovered != 2 || v.Same != 1 || v.Limited != 2 || v.Unknown != 1 {
				t.Fatal(raw)
			}
		case *v.Short == b:
			if *v.Model != "qwen-max" || *v.Status != enum.ListingStatus(enum.ListingPaused) || v.Switched != 1 || v.Unknown != 0 || v.Retried != 4 || v.Recovered != 1 || v.Service != 2 || v.Limited != 1 || v.Other != 1 {
				t.Fatal(raw)
			}
		default:
			t.Fatal(raw)
		}
	}
	var own retryReport[sellerOrigin]
	raw = deliveryGET(t, testfx.UserCtx(ctx, f.selfOp), f.h.sellerRetryOrigins, q, "", ids.Format(ids.Listing, f.lB), 200, &own)
	if len(own.Items) != 1 || own.Items[0].Retried != 4 || own.Items[0].Recovered != 1 || own.Items[0].Service != 2 || own.Model != "qwen-max" || !own.From.Equal(begin) {
		t.Fatal(raw)
	}
	for _, secret := range []string{"seller_id", "user_id", "attempts", "gpt-4o", "status_code", "switched_listing", "same_listing", "unknown_destination", a} {
		if strings.Contains(raw, secret) {
			t.Fatal(raw)
		}
	}
}
