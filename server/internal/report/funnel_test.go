package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 转化漏斗——窗口内注册的新用户（不含托管账号）；首次成功调用、首次充值、7 日留存（分母只算注册满 7 天的）。
func TestAdminFunnel(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(bg, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// 夹具里的用户都挪到窗口外，只看下面新建的
	exec(`UPDATE users SET created_at = $1`, f.now.Add(-400*24*time.Hour))
	at := func(days float64) time.Time { return f.now.Add(-time.Duration(days * 24 * float64(time.Hour))) }
	// a：10 天前注册，注册后 1 小时首次调用成功，充值过，第 8 天仍在调用 → 留存
	a := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, a, at(10))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: a, Model: "gpt-4o", At: at(10).Add(time.Hour)})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: a, Model: "gpt-4o", At: at(2)})
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at) VALUES ($1, 'RC-FUN-1', $2, 10000000, 1, 2, $3)`, ids.New(), a, at(9))
	// b：9 天前注册，只调用失败过、没充值 → 只算注册（满 7 天，进留存分母）
	b := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, b, at(9))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: b, Model: "gpt-4o", StatusCode: 500, At: at(8)})
	// c：1 天前注册，3 小时后首次调用 → 不满 7 天，不进留存分母
	c := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, c, at(1))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: c, Model: "gpt-4o", At: at(1).Add(3 * time.Hour)})
	// 托管账号不算
	m := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2, managed_by_platform = true WHERE id = $1`, m, at(2))

	r := call(t, f.h.adminFunnel, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/funnel?days=30")
	if r.Code != 200 {
		t.Fatalf("funnel %d %s", r.Code, r.Raw)
	}
	steps, _ := r.Body["steps"].([]any)
	got := map[string][2]int64{}
	for _, s := range steps {
		x := s.(map[string]any)
		got[x["key"].(string)] = [2]int64{num(x["count"]), num(x["base"])}
	}
	want := map[string][2]int64{"registered": {3, 3}, "first_call": {2, 3}, "first_recharge": {1, 3}, "retained_7d": {1, 2}}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %v, want %v (%s)", k, got[k], v, r.Raw)
		}
	}
	// 中位：60 分钟与 180 分钟 → 120
	if num(r.Body["median_first_call_minutes"]) != 120 {
		t.Fatalf("median %v", r.Body["median_first_call_minutes"])
	}
	if r := call(t, f.h.adminFunnel, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/funnel?days=14"); r.Code != 400 {
		t.Fatalf("bad days %d", r.Code)
	}
}
