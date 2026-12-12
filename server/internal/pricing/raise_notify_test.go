package pricing_test

import (
	"strconv"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// 涨价公示 72 小时、通知近 7 天调用过的买家（站内信 + 按开关入队邮件）、涨价预告列表。
func TestRaiseNoticeBuyersAndUpcoming(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	k.Model("raise-model", "Vendor", 2_000_000, 8_000_000)
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "r.example.com", "raise-model", enum.ListingListed, 1_000_000, 4_000_000, now.Add(-30*24*time.Hour))
	recent, old, mailer := k.User(), k.User(), k.User()
	call := func(uid int64, at time.Time) {
		k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, request_time, source)
			VALUES ($1, $2, $3, $4, $5, 'raise-model', 1, 1, 1, $6, 1)`, ids.New(), "req_"+ids.Encode(ids.New()), uid, seller.ID, f.ListingID, at)
	}
	call(recent.ID, now.Add(-2*24*time.Hour))
	call(recent.ID, now.Add(-time.Hour))
	call(old.ID, now.Add(-10*24*time.Hour)) // 超过 7 天：不通知
	call(seller.ID, now.Add(-time.Hour))    // 卖家自己调用：不通知
	call(mailer.ID, now.Add(-3*24*time.Hour))
	k.Exec(`UPDATE users SET email = 'mailer@example.com' WHERE id = $1`, mailer.ID)
	k.Exec(`INSERT INTO notify_settings (user_id, settings) VALUES ($1, '{"listing_price_raise": {"email": true}}')`, mailer.ID)

	path := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/price-changes"
	r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_200_000, "price_out_micros_per_m": 4_000_000})
	if r.Status != 200 {
		t.Fatalf("raise %d %s", r.Status, r.Body)
	}
	var resp struct {
		Version pricing.VersionDTO `json:"version"`
	}
	r.Decode(t, &resp)
	if !resp.Version.EffectiveFrom.Equal(now.Add(72 * time.Hour)) {
		t.Fatalf("notice hours: %v", resp.Version.EffectiveFrom)
	}
	q := `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 76`
	if k.Count(q, recent.ID) != 1 || k.Count(q, mailer.ID) != 1 || k.Count(q, old.ID) != 0 || k.Count(q, seller.ID) != 0 {
		t.Fatalf("recipients recent=%d mailer=%d old=%d seller=%d", k.Count(q, recent.ID), k.Count(q, mailer.ID), k.Count(q, old.ID), k.Count(q, seller.ID))
	}
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 76 AND body LIKE '%输入 ¥1.0000 → ¥1.2000%' AND target = '/hall/raise-model'`, recent.ID); n != 1 {
		t.Fatalf("body/target %d", n)
	}
	// 只有打开了邮件开关的人入队 notify.email
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'notify.email'`); n != 1 {
		t.Fatalf("email tasks %d", n)
	}
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks t JOIN messages m ON m.id = (t.payload->>'message_id')::bigint WHERE t.kind = 'notify.email' AND m.user_id = $1 AND m.kind = 76`, mailer.ID); n != 1 {
		t.Fatalf("email task owner %d", n)
	}

	// 涨价预告：游客可看，带新旧价与生效时间
	var list struct {
		Items []pricing.UpcomingRaise `json:"items"`
		Total int64                   `json:"total"`
	}
	r = k.Anon().Do("GET", "/api/market/price-changes?model=raise-model", nil)
	if r.Status != 200 {
		t.Fatalf("upcoming %d %s", r.Status, r.Body)
	}
	r.Decode(t, &list)
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].Current.In != 1_000_000 || list.Items[0].Next.In != 1_200_000 ||
		!list.Items[0].EffectiveFrom.Equal(now.Add(72*time.Hour)) || list.Items[0].ModelCode != "raise-model" {
		t.Fatalf("upcoming %+v", list)
	}
	if r := k.Anon().Do("GET", "/api/market/price-changes?model=nope", nil); r.Status != 200 {
		t.Fatalf("other model %d", r.Status)
	} else if r.Decode(t, &list); list.Total != 0 {
		t.Fatalf("other model total %d", list.Total)
	}

	// （实施细则 3.8）：路由偏好改称路由配置；去重键按挂牌 7 天分桶
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 76 AND body LIKE '%路由配置%' AND body NOT LIKE '%路由偏好%' AND dedupe_key = $2`,
		recent.ID, "raise:"+ids.Format(ids.Listing, f.ListingID)+":"+itoa64(now.Unix()/604800)); n != 1 {
		t.Fatalf("raise wording / dedupe key %d", n)
	}
	// 再涨一次：同一挂牌 7 天内站内信合并（不再发）；降价作废未生效的涨价后预告列表为空
	k.Clock.Advance(time.Minute)
	if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_300_000, "price_out_micros_per_m": 4_000_000}); r.Status != 200 {
		t.Fatalf("raise2 %d %s", r.Status, r.Body)
	}
	if n := k.Count(q, recent.ID); n != 1 {
		t.Fatalf("second raise within 7 days must merge: %d", n)
	}
	k.Clock.Advance(time.Minute)
	if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 900_000, "price_out_micros_per_m": 4_000_000}); r.Status != 200 {
		t.Fatalf("decrease %d %s", r.Status, r.Body)
	}
	if n := k.Count(q, recent.ID); n != 1 {
		t.Fatalf("decrease must not notify %d", n)
	}
	r = k.Anon().Do("GET", "/api/market/price-changes", nil)
	r.Decode(t, &list)
	for _, it := range list.Items {
		if it.ModelCode == "raise-model" {
			t.Fatalf("canceled raise still listed %+v", it)
		}
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
