package apikey

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	_ "speedtoken/server/internal/webhook" // 设置 notify.EventHook，验证预警同时入队买家 Webhook
)

// 创建 / 修改 Key 的周期额度、RPM / TPM、预警阈值；校验；列表带本周期用量与重置时间。
func TestKeyBudgetAPI(t *testing.T) {
	f := newTfx(t)
	_, ck, csrf := f.user()
	bad := []map[string]any{
		{"quota_period": "year", "period_limit_micros": 1},
		{"quota_period": "day"},            // 选了周期没填额度
		{"period_limit_micros": 1_000_000}, // 没选周期
		{"quota_period": "day", "period_limit_micros": 0},
		{"rpm_limit": 0}, {"tpm_limit": 200_000_000},
		{"alert_thresholds_ppm": []int{850_500}},   // 不是整百分点
		{"alert_thresholds_ppm": []int{1_100_000}}, // 超过 100%
		{"alert_thresholds_ppm": []int{100000, 200000, 300000, 400000, 500000, 600000}},
	}
	for i, b := range bad {
		b["name"], b["disclosure_ack"] = "坏", true
		if r := f.call("POST", "/api/console/buy/keys", b, ck, csrf); r.Status != 400 {
			t.Fatalf("bad %d: %d %s", i, r.Status, r.Body)
		}
	}
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "预算", "disclosure_ack": true, "quota_period": "month",
		"period_limit_micros": 50_000_000, "rpm_limit": 60, "tpm_limit": 100000, "alert_thresholds_ppm": []int{1_000_000, 500_000, 500_000}}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create %d %s", r.Status, r.Body)
	}
	c := decode[CreatedDTO](t, r.Body)
	if c.QuotaPeriod != "month" || *c.PeriodLimitMicros != 50_000_000 || *c.RPMLimit != 60 || *c.TPMLimit != 100000 ||
		len(c.AlertThresholdsPPM) != 2 || c.AlertThresholdsPPM[0] != 500_000 || c.PeriodUsage == nil || c.PeriodUsage.UsedMicros != 0 {
		t.Fatalf("created %s", r.Body)
	}
	if c.PeriodUsage.ResetAt.Sub(c.PeriodUsage.PeriodStart) < 28*24*time.Hour {
		t.Fatalf("month bounds %v %v", c.PeriodUsage.PeriodStart, c.PeriodUsage.ResetAt)
	}
	// 默认 Key：不设周期、阈值默认 80%、100%
	r = f.call("POST", "/api/console/buy/keys", map[string]any{"name": "默认"}, ck, csrf)
	d := decode[CreatedDTO](t, r.Body)
	if d.QuotaPeriod != "none" || d.PeriodUsage != nil || len(d.AlertThresholdsPPM) != 2 || d.AlertThresholdsPPM[0] != 800_000 || d.RPMLimit != nil {
		t.Fatalf("default %s", r.Body)
	}
	// PATCH：改为每天；清掉 RPM；只改周期为 none 时一并清掉额度
	r = f.call("PATCH", "/api/console/buy/keys/"+c.ID, map[string]any{"quota_period": "day", "rpm_limit": nil}, ck, csrf)
	p := decode[KeyDTO](t, r.Body)
	if r.Status != 200 || p.QuotaPeriod != "day" || p.RPMLimit != nil || *p.PeriodLimitMicros != 50_000_000 {
		t.Fatalf("patch %d %s", r.Status, r.Body)
	}
	if r = f.call("PATCH", "/api/console/buy/keys/"+c.ID, map[string]any{"period_limit_micros": nil}, ck, csrf); r.Status != 400 {
		t.Fatalf("clear limit keeping period %d", r.Status)
	}
	r = f.call("PATCH", "/api/console/buy/keys/"+c.ID, map[string]any{"quota_period": "none"}, ck, csrf)
	p = decode[KeyDTO](t, r.Body)
	if p.QuotaPeriod != "none" || p.PeriodLimitMicros != nil || p.PeriodUsage != nil {
		t.Fatalf("to none %s", r.Body)
	}
	r = f.call("PATCH", "/api/console/buy/keys/"+c.ID, map[string]any{"quota_period": "week", "period_limit_micros": 2_000_000, "alert_thresholds_ppm": nil}, ck, csrf)
	p = decode[KeyDTO](t, r.Body)
	if p.QuotaPeriod != "week" || len(p.AlertThresholdsPPM) != 0 {
		t.Fatalf("week %s", r.Body)
	}
	// 列表：本周期已用
	kid, _ := ids.Parse(ids.APIKey, c.ID)
	var uid int64
	_ = f.pool.QueryRow(f.ctx, `SELECT user_id FROM api_keys WHERE id = $1`, kid).Scan(&uid)
	usage(t, f, uid, kid, 700_000, time.Now().Add(-time.Minute))
	usage(t, f, uid, kid, 900_000, time.Now().Add(-40*24*time.Hour)) // 上个周期，不算
	r = f.call("GET", "/api/console/buy/keys", nil, ck, csrf)
	if !strings.Contains(r.Body, `"used_micros":700000`) || !strings.Contains(r.Body, `"reset_at"`) {
		t.Fatalf("list %s", r.Body)
	}
	u, err := keyquota.PeriodUsage(f.ctx, f.pool, kid, time.Now())
	if err != nil || u.UsedMicros != 700_000 || u.Period != keyquota.PeriodWeek {
		t.Fatalf("PeriodUsage %+v %v", u, err)
	}
}

func usage(t *testing.T, f *tfx, uid, kid, cost int64, at time.Time) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO usage_records (id, litellm_call_id, user_id, api_key_id, model_code, usage_source, call_type,
		billing_state, request_time, source, buyer_cost, paid_by_cash_refundable)
		VALUES ($1, $2, $3, $4, 'gpt-4o', 1, 1, 1, $5, 1, $6, $6)`, ids.New(), "req_"+ids.Encode(ids.New()), uid, kid, at, cost); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_keys SET quota_used = quota_used + $2 WHERE id = $1`, kid, cost); err != nil {
		t.Fatal(err)
	}
}

// 预算预警任务——只发越过的最高一档；同一阈值同一周期只发一次；没有新用量不重算；总额度 100% 与入账提醒共用去重；
// 同时给订阅了的买家 Webhook 入队投递。
func TestBudgetAlertScan(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "预警", "disclosure_ack": true, "quota_period": "day",
		"period_limit_micros": 10_000_000, "quota_limit_micros": 100_000_000}, ck, csrf)
	kid, _ := ids.Parse(ids.APIKey, decode[CreatedDTO](t, r.Body).ID)
	// 买家配了一个 Webhook（只订阅额度类事件）
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO buyer_webhooks (id, user_id, url, events, secret_salt, secret_tail)
		VALUES ($1, $2, 'https://hooks.example.com/x', '{key.quota_threshold,key.quota_exhausted}', $3, 'abcd')`, ids.New(), uid, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	count := func(kind int) int {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, uid, kind).Scan(&n)
		return n
	}
	hooks := func(event string) int {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM webhook_deliveries WHERE user_id = $1 AND event = $2`, uid, event).Scan(&n)
		return n
	}
	now := time.Now()
	scan := func() int {
		t.Helper()
		n, err := ScanBudgetAlerts(f.ctx, f.pool, now)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	scan()
	usage(t, f, uid, kid, 5_000_000, now.Add(-time.Minute)) // 50%
	scan()
	if count(80) != 0 {
		t.Fatal("50% should not alert")
	}
	usage(t, f, uid, kid, 3_500_000, now.Add(-time.Minute)) // 85%
	scan()
	scan()
	if count(80) != 1 || hooks("key.quota_threshold") != 1 {
		t.Fatalf("80%%: %d msgs %d hooks", count(80), hooks("key.quota_threshold"))
	}
	var body string
	_ = f.pool.QueryRow(f.ctx, `SELECT body FROM messages WHERE user_id = $1 AND kind = 80`, uid).Scan(&body)
	if !strings.Contains(body, "¥8.50 / ¥10.00") || !strings.Contains(body, "80%") {
		t.Fatal(body)
	}
	// 没有新用量：不重算（扫描水位不变）
	if n := scan(); n != 0 {
		t.Fatal("rescan")
	}
	usage(t, f, uid, kid, 2_000_000, now.Add(-time.Minute)) // 105%：只发 100% 一条
	scan()
	if count(81) != 1 || count(80) != 1 || hooks("key.quota_exhausted") != 1 {
		t.Fatalf("100%%: %d %d %d", count(81), count(80), hooks("key.quota_exhausted"))
	}
	var payload string
	_ = f.pool.QueryRow(f.ctx, `SELECT payload::text FROM webhook_deliveries WHERE user_id = $1 AND event = 'key.quota_exhausted'`, uid).Scan(&payload)
	if !strings.Contains(payload, `"scope": "period"`) || !strings.Contains(payload, `"limit_micros": 10000000`) || strings.Contains(payload, "sk-st-") && !strings.Contains(payload, "****") {
		t.Fatal(payload)
	}
	// 总额度：10.5 / 100，不到 80%；调低总额度到 12 元 → 87.5%，发「Key 额度将用尽」(67)
	if r := f.call("PATCH", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid), map[string]any{"quota_limit_micros": 12_000_000}, ck, csrf); r.Status != 200 {
		t.Fatal(r.Body)
	}
	scan()
	if count(67) != 1 {
		t.Fatalf("lifetime low %d", count(67))
	}
	// 入账推过总额度：入账提醒（78）与预警任务共用去重键，只一条
	if err := AddQuotaUsed(f.ctx, f.pool, kid, 2_000_000); err != nil {
		t.Fatal(err)
	}
	scan()
	if count(78) != 1 {
		t.Fatalf("lifetime out %d", count(78))
	}
	// 下一个周期（明天）：同一阈值会重新提醒
	now = now.Add(24 * time.Hour)
	usage(t, f, uid, kid, 9_000_000, now.Add(-time.Minute))
	scan()
	if count(80) != 2 {
		t.Fatalf("next period %d", count(80))
	}
}

func TestCrossed(t *testing.T) {
	th := []int32{500_000, 800_000, 1_000_000}
	for _, c := range []struct {
		used, limit int64
		want        int32
	}{{0, 10, 0}, {4, 10, 0}, {5, 10, 500_000}, {8, 10, 800_000}, {10, 10, 1_000_000}, {50, 10, 1_000_000}, {5, 0, 0},
		{900_000_000_000_000, 1_000_000_000_000_000, 800_000}} {
		if got := crossed(c.used, c.limit, th); got != c.want {
			t.Errorf("%d/%d = %d want %d", c.used, c.limit, got, c.want)
		}
	}
}

// 自定义 RPM 不能高于平台默认（gateway_key_rpm，迁移默认 600）；列表带 platform_rpm 供表单提示。
func TestKeyRPMCap(t *testing.T) {
	f := newTfx(t)
	_, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "限速", "disclosure_ack": true, "rpm_limit": 5000}, ck, csrf)
	if r.Status != 400 || !strings.Contains(r.Body, "600") {
		t.Fatalf("create over platform rpm: %d %s", r.Status, r.Body)
	}
	r = f.call("POST", "/api/console/buy/keys", map[string]any{"name": "限速", "disclosure_ack": true, "rpm_limit": 600}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create at platform rpm: %d %s", r.Status, r.Body)
	}
	id := decode[CreatedDTO](t, r.Body).ID
	if r = f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"rpm_limit": 601}, ck, csrf); r.Status != 400 {
		t.Fatalf("patch over platform rpm: %d %s", r.Status, r.Body)
	}
	// 不改 RPM 的 PATCH 不受影响（即使存量值高于平台默认）
	kid, _ := ids.Parse(ids.APIKey, id)
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_keys SET rpm_limit = 5000 WHERE id = $1`, kid); err != nil {
		t.Fatal(err)
	}
	if r = f.call("PATCH", "/api/console/buy/keys/"+id, map[string]any{"name": "改名"}, ck, csrf); r.Status != 200 {
		t.Fatalf("unrelated patch: %d %s", r.Status, r.Body)
	}
	if r = f.call("GET", "/api/console/buy/keys", nil, ck, csrf); !strings.Contains(r.Body, `"platform_rpm":600`) {
		t.Fatalf("list platform_rpm: %s", r.Body)
	}
}

// 周期「已用」不计自买兜底已全额退回的记录（与总额度 AddQuotaUsed(-x) 一致）。
func TestPeriodUsageExcludesSelfBuyRefund(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "自买", "disclosure_ack": true, "quota_period": "day",
		"period_limit_micros": 10_000_000}, ck, csrf)
	kid, _ := ids.Parse(ids.APIKey, decode[CreatedDTO](t, r.Body).ID)
	now := time.Now()
	usage(t, f, uid, kid, 1_000_000, now.Add(-time.Minute)) // 普通调用
	// 自买兜底：买家即卖家，成交明细已被 self_purchase 全额冲正
	urID, deal := ids.New(), ids.New()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO usage_records (id, litellm_call_id, user_id, api_key_id, seller_id, model_code, usage_source, call_type,
		billing_state, request_time, source, buyer_cost, paid_by_cash_refundable) VALUES ($1, $2, $3, $4, $3, 'gpt-4o', 1, 1, 1, $5, 1, 3000000, 3000000)`,
		urID, "req_"+ids.Encode(urID), uid, kid, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status)
		VALUES ($1, $2, 1, $3, $2, 3000000, 300000, 2700000, 4)`, deal, uid, urID); err != nil {
		t.Fatal(err)
	}
	// 另一条自买但还没冲正（理论上不会长期存在）：照算
	urID2 := ids.New()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO usage_records (id, litellm_call_id, user_id, api_key_id, seller_id, model_code, usage_source, call_type,
		billing_state, request_time, source, buyer_cost, paid_by_cash_refundable) VALUES ($1, $2, $3, $4, $3, 'gpt-4o', 1, 1, 1, $5, 1, 500000, 500000)`,
		urID2, "req_"+ids.Encode(urID2), uid, kid, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	u, err := keyquota.PeriodUsage(f.ctx, f.pool, kid, now)
	if err != nil || u.UsedMicros != 4_500_000 {
		t.Fatalf("before reversal %+v %v", u, err)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income,
		reverses_entry_id, reversal_seq, reversal_reason) VALUES ($1, $2, 3, $3, $2, -3000000, -300000, -2700000, $4, 1, 2)`, ids.New(), uid, urID, deal); err != nil {
		t.Fatal(err)
	}
	u, err = keyquota.PeriodUsage(f.ctx, f.pool, kid, now)
	if err != nil || u.UsedMicros != 1_500_000 {
		t.Fatalf("after reversal %+v %v", u, err)
	}
	m, err := keyquota.PeriodUsageMany(f.ctx, f.pool, []int64{kid}, now)
	if err != nil || m[kid].UsedMicros != 1_500_000 {
		t.Fatalf("many %+v %v", m, err)
	}
}

// 预算预警按上次扫描时间轮转（超过一批的 Key 不会被饿死）；单把 Key 出错不挡后面的 Key。
func TestBudgetAlertScanRotationAndErrors(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	var keys []int64
	for i := 0; i < 2; i++ {
		r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "轮转" + strconv.Itoa(i), "disclosure_ack": true, "quota_period": "day",
			"period_limit_micros": 10_000_000}, ck, csrf)
		kid, _ := ids.Parse(ids.APIKey, decode[CreatedDTO](t, r.Body).ID)
		keys = append(keys, kid)
	}
	now := time.Now()
	scanned := func(kid int64) bool {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM key_budget_scans WHERE api_key_id = $1 AND key_version >= 0`, kid).Scan(&n)
		return n == 1
	}
	// 本测试库里可能还有别的测试留下的 Key：把它们先标记为已扫，只看这两把
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO key_budget_scans (api_key_id, scanned_used, key_version, scanned_at)
		SELECT id, quota_used, version, now() FROM api_keys WHERE user_id <> $1 ON CONFLICT (api_key_id) DO UPDATE
		SET scanned_used = EXCLUDED.scanned_used, key_version = EXCLUDED.key_version`, uid); err != nil {
		t.Fatal(err)
	}
	old := budgetScanBatch
	budgetScanBatch = 1
	t.Cleanup(func() { budgetScanBatch = old })
	if _, err := ScanBudgetAlerts(f.ctx, f.pool, now); err != nil {
		t.Fatal(err)
	}
	// 第一把扫过后又有新用量：下一轮仍轮到第二把（从没扫过的优先）
	usage(t, f, uid, keys[0], 100, now.Add(-time.Minute))
	if _, err := ScanBudgetAlerts(f.ctx, f.pool, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !scanned(keys[0]) || !scanned(keys[1]) {
		t.Fatal("second key starved")
	}
	// 出错隔离：第一把出错，第二把照样发预警；返回汇总错误
	budgetScanBatch = 500
	usage(t, f, uid, keys[0], 9_000_000, now.Add(-time.Minute))
	usage(t, f, uid, keys[1], 9_000_000, now.Add(-time.Minute))
	orig := budgetCheckFn
	budgetCheckFn = func(ctx context.Context, q db.Querier, c budgetCand, at time.Time) (int, error) {
		if c.ID == keys[0] {
			return 0, errors.New("boom")
		}
		return orig(ctx, q, c, at)
	}
	t.Cleanup(func() { budgetCheckFn = orig })
	n, err := ScanBudgetAlerts(f.ctx, f.pool, now.Add(2*time.Minute))
	if err == nil || !strings.Contains(err.Error(), "boom") || n != 1 {
		t.Fatalf("isolation: n=%d err=%v", n, err)
	}
	// 出错的 Key 水位不动，恢复后下一轮补发
	budgetCheckFn = orig
	if n, err := ScanBudgetAlerts(f.ctx, f.pool, now.Add(3*time.Minute)); err != nil || n != 1 {
		t.Fatalf("retry failed key: n=%d err=%v", n, err)
	}
}
