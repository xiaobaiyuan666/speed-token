package apikey

import (
	"testing"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 入账把 Key 推过额度线时发一次「Key 额度已用尽」；没设额度、冲正、已超过后再入账都不发；调高额度后再用尽再发。
func TestQuotaExhaustedNotice(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "预算", "disclosure_ack": true}, ck, csrf)
	kid, _ := ids.Parse(ids.APIKey, decode[CreatedDTO](t, r.Body).ID)
	count := func() int {
		var n int
		_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 78`, uid).Scan(&n)
		return n
	}
	add := func(d int64) {
		t.Helper()
		if err := AddQuotaUsed(f.ctx, f.pool, kid, money.Micros(d)); err != nil {
			t.Fatal(err)
		}
	}
	add(5_000_000) // 不限额度
	if count() != 0 {
		t.Fatal("no limit")
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_keys SET quota_limit = 10000000 WHERE id = $1`, kid); err != nil {
		t.Fatal(err)
	}
	add(4_000_000) // 9 元 < 10 元
	if count() != 0 {
		t.Fatal("below limit")
	}
	add(1_500_000) // 10.5 元：越线
	add(100)       // 已超过：不再发
	add(-100)      // 冲正：不发
	if count() != 1 {
		t.Fatalf("crossed %d", count())
	}
	var body, target string
	_ = f.pool.QueryRow(f.ctx, `SELECT body, target FROM messages WHERE user_id = $1 AND kind = 78`, uid).Scan(&body, &target)
	if target != "/buy/keys" || body == "" {
		t.Fatalf("msg %s %s", body, target)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_keys SET quota_limit = 20000000 WHERE id = $1`, kid); err != nil {
		t.Fatal(err)
	}
	add(10_000_000)
	if count() != 2 {
		t.Fatalf("after raise %d", count())
	}
}
