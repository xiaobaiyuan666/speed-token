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
	// b：9 天前注册，只调用失败过 → 不算成功调用（满 7 天，进留存分母）
	b := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, b, at(9))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: b, Model: "gpt-4o", StatusCode: 500, At: at(8)})
	// c：1 天前注册，3 小时后首次调用 → 不满 7 天，不进留存分母
	c := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, c, at(1))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: c, Model: "gpt-4o", At: at(1).Add(3 * time.Hour)})
	// b 只有失败调用但充值，c 先充值、成功调用后又充值，d 首次到账与首次成功请求同一时刻。
	// 仅 a 能确认是在首次成功调用之后才首次充值。
	d := testfx.User(t, p)
	exec(`UPDATE users SET created_at = $2 WHERE id = $1`, d, at(1))
	testfx.UsageRecord(t, p, testfx.Usage{UserID: d, Model: "gpt-4o", At: at(1).Add(2 * time.Hour)})
	paid := func(no string, uid int64, when time.Time) {
		exec(`INSERT INTO recharge_orders (id,order_no,user_id,amount,channel,status,paid_at) VALUES ($1,$2,$3,10000000,1,2,$4)`, ids.New(), no, uid, when)
	}
	paid("RC-FUN-2", b, at(7))
	paid("RC-FUN-3", c, at(1).Add(time.Hour))
	paid("RC-FUN-4", c, at(1).Add(5*time.Hour))
	paid("RC-FUN-5", d, at(1).Add(2*time.Hour))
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
		if x["key"] == "first_recharge" && num(x["after_first_call_count"]) != 1 {
			t.Fatalf("首次调用后才首次到账的人数不正确: %s", r.Raw)
		}
		got[x["key"].(string)] = [2]int64{num(x["count"]), num(x["base"])}
	}
	want := map[string][2]int64{"registered": {4, 4}, "first_call": {3, 4}, "first_recharge": {4, 4}, "retained_7d": {1, 2}}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %v, want %v (%s)", k, got[k], v, r.Raw)
		}
	}
	// 中位：60、120、180 分钟 → 120
	if num(r.Body["median_first_call_minutes"]) != 120 {
		t.Fatalf("median %v", r.Body["median_first_call_minutes"])
	}
	// 短窗口只有 c、d，应显式给出 0，不能由前端误推断为 100%。
	brief := call(t, f.h.adminFunnel, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/funnel?days=7")
	if brief.Code != 200 {
		t.Fatalf("seven day window: %s", brief.Raw)
	}
	step := brief.Body["steps"].([]any)[2].(map[string]any)
	if step["after_first_call_count"] == nil || num(step["after_first_call_count"]) != 0 || num(step["count"]) != 2 {
		t.Fatalf("seven day conversion: %s", brief.Raw)
	}
	if r := call(t, f.h.adminFunnel, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/funnel?days=14"); r.Code != 400 {
		t.Fatalf("bad days %d", r.Code)
	}
}
