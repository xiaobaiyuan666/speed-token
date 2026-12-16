package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

func TestAdminMarketDelivery(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := context.Background()
	ops := testfx.StaffCtx(ctx, 7, enum.RoleOperator)
	super := testfx.StaffCtx(ctx, 2, enum.RoleSuper)
	const path = "/api/admin/market-supply/delivery"
	if call(t, f.h.adminMarketDelivery, ctx, path).Code != 401 ||
		call(t, f.h.adminMarketDelivery, testfx.StaffCtx(ctx, 8, enum.RoleFinance), path).Code != 403 ||
		call(t, f.h.adminMarketDelivery, ops, path+"?window=30d").Code != 400 {
		t.Fatal("access or window")
	}
	get := func(actor context.Context, query string, duration time.Duration) map[string]modelDelivery {
		t.Helper()
		r := call(t, f.h.adminMarketDelivery, actor, path+query)
		var report deliveryReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &report) != nil || report.Items == nil ||
			!report.AsOf.Equal(f.now) || !report.From.Equal(f.now.Add(-duration)) {
			t.Fatal(r.Raw)
		}
		for _, key := range []string{"user_id", "seller_id", "listing_id", "private-value", "attempts", "client_request_id", "base_request_id"} {
			if strings.Contains(r.Raw, key) {
				t.Fatalf("unexpected field %s: %s", key, r.Raw)
			}
		}
		out := map[string]modelDelivery{}
		for _, item := range report.Items {
			out[item.Code] = item
		}
		return out
	}
	if len(get(ops, "", 24*time.Hour)) != 0 {
		t.Fatal("expected empty result")
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	buyer2 := testfx.User(t, p)
	add := func(user, seller int64, model string, age time.Duration, state, status int16) int64 {
		t.Helper()
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: user, SellerID: seller, Model: model,
			At: f.now.Add(-age), BillingState: state, StatusCode: status})
	}
	const model = "gpt-4o"
	const charged, failed, blocked = enum.BillingCharged, enum.BillingFailed, enum.BillingBlocked
	recovered := add(f.buyer, f.seller, model, time.Hour, charged, 200)
	exec(`UPDATE usage_records SET attempts='[{"model_code":"qwen-max","status_code":503,"listing_short_code":"private-value"},{"status_code":429},{"status_code":200}]' WHERE id=$1`, recovered)
	// 首次失败和跨模型重试成功分批入账，失败补录在后。另一买家的同号记录不能混入。
	prior := add(f.buyer, 0, "qwen-max", time.Hour, failed, 503)
	separate := add(buyer2, 0, "qwen-max", time.Hour, blocked, 402)
	exec(`UPDATE usage_records SET base_request_id='shared-request', ended_at=request_time +
         CASE WHEN id=$1 THEN interval '1 second' ELSE interval '2 seconds' END
         WHERE id IN ($1,$2,$3)`, recovered, prior, separate)
	limited := add(f.buyer, 0, model, time.Minute, failed, 429)
	exec(`UPDATE usage_records SET attempts='[{"error_code":"upstream_error"},{"status_code":429}]' WHERE id=$1`, limited)
	// 都未计费时，以结束时间判断最终结果。
	beforeLimited := add(f.buyer, 0, "qwen-max", time.Minute, failed, 503)
	exec(`UPDATE usage_records SET base_request_id='limited-request', ended_at=request_time +
         CASE WHEN id=$1 THEN interval '2 seconds' ELSE interval '1 second' END
         WHERE id IN ($1,$2)`, limited, beforeLimited)
	add(f.buyer, 0, model, time.Minute, failed, 502)
	add(buyer2, 0, model, time.Minute, failed, 408)
	add(f.buyer, 0, model, time.Minute, failed, 400)
	add(f.buyer, 0, model, time.Minute, failed, 499)
	add(f.buyer, 0, model, time.Minute, blocked, 429)
	channel := add(f.buyer, 0, model, time.Minute, blocked, 503)
	exec(`UPDATE usage_records SET error_code='no_available_channel' WHERE id=$1`, channel)
	mismatch := add(f.buyer, 0, model, time.Minute, blocked, 503)
	exec(`UPDATE usage_records SET error_code='no_native_listing' WHERE id=$1`, mismatch)
	// 已经转发的整组失败也可能是 no_available_channel，不能当作准入拦截。
	group := add(f.buyer, 0, model, time.Minute, failed, 503)
	exec(`UPDATE usage_records SET error_code='no_available_channel' WHERE id=$1`, group)
	add(f.buyer, f.seller, model, time.Minute, charged, 302)
	// 计费并不等同于正常交付。客户端断开、流中错误和输出拦截各归其类。
	disconnect := add(f.buyer, f.selfOp, model, time.Minute, charged, 200)
	exec(`UPDATE usage_records SET client_disconnected=true,is_stream=true,error_code='upstream_error' WHERE id=$1`, disconnect)
	stream := add(f.buyer, f.selfOp, model, time.Minute, charged, 200)
	exec(`UPDATE usage_records SET is_stream=true,error_code='upstream_error' WHERE id=$1`, stream)
	safety := add(f.buyer, f.selfOp, model, time.Minute, charged, 200)
	exec(`UPDATE usage_records SET is_stream=true,error_code='content_blocked' WHERE id=$1`, safety)
	plain := add(f.buyer, f.seller, model, time.Minute, charged, 200)
	exec(`UPDATE usage_records SET attempts='[{"status_code":200,"route_receipt":{}}]' WHERE id=$1`, plain)
	exec(`UPDATE usage_records SET client_request_id='private-value' WHERE user_id=$1`, f.buyer)
	add(f.buyer, 0, "qwen-max", time.Minute, blocked, 402)
	add(f.buyer, f.selfOp, model, 24*time.Hour, charged, 200)
	malformed := add(f.buyer, 0, model, 7*24*time.Hour, charged, 200)
	exec(`UPDATE usage_records SET attempts='{}' WHERE id=$1`, malformed)
	testfx.Model(t, p, "disabled-model", "Examples", enum.OriginDomestic, 100, 400)
	exec(`UPDATE models_catalog SET status=$1 WHERE model_code='disabled-model'`, enum.CatalogDisabled)
	add(f.buyer, f.seller, "disabled-model", time.Minute, charged, 200)
	add(f.buyer, f.seller, model, 0, charged, 200)
	add(f.buyer, f.seller, model, 7*24*time.Hour+time.Second, charged, 200)
	add(f.buyer, f.seller, model, time.Minute, enum.BillingPlatformPaid, 200)
	add(0, 0, model, time.Minute, failed, 500)
	rows := get(ops, "?window=1h", time.Hour)
	if len(rows) != 2 || rows["qwen-max"].Blocked != 2 || rows["qwen-max"].ServiceErrors != 0 {
		t.Fatalf("scope %+v", rows)
	}
	expected := modelDelivery{Code: model, Name: rows[model].Name, Delivered: 2, Limited: 1,
		ServiceErrors: 3, StreamErrors: 1, Disconnected: 2, Other: 2, Blocked: 4,
		NoChannel: 1, RouteMismatch: 1, AdmissionLimit: 1,
		AffectedBuyers: 2, Retried: 2, Recovered: 1, Sellers: 1}
	if rows[model] != expected {
		t.Fatalf("one hour: %+v", rows[model])
	}
	expected.Delivered++
	expected.Sellers++
	if row := get(super, "?window=24h", 24*time.Hour)[model]; row != expected {
		t.Fatalf("day: %+v", row)
	}
	expected.Delivered++
	expected.UnknownSeller++
	if row := get(ops, "?window=7d", 7*24*time.Hour)[model]; row != expected {
		t.Fatalf("week: %+v", row)
	}
}
