package gateway

import (
	"testing"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/enum"
)

// 入账前的请求可能在新版本之后才填缓存。即使出现乱序写，也不能把旧的余额当成新版本。
func TestProjectUsedVersion(t *testing.T) {
	w := newWorld(t)
	now := w.fixNow()
	uid, _, kid := w.buyerKey(rich, keySpec{})
	pid := w.newProject(uid, kid, "缓存版本")
	t.Cleanup(func() { w.clearProjectCache(pid) })
	start, _ := keyquota.PeriodBounds(keyquota.PeriodDay, now)
	cache := projectUsedKey(pid, keyquota.PeriodDay, start)
	w.usage(usageRow{Call: "req_project_version", User: uid, Key: kid, Model: "m-pj", State: enum.BillingCharged, Cost: 391, At: start})
	w.exec("UPDATE usage_records SET project_id=$1 WHERE litellm_call_id='req_project_version'", pid)
	for _, stale := range []string{"0:0", "1:150", "100:0", "0", "10:bad", "10:-1"} {
		if err := w.rdb.Set(w.ctx, cache, stale, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		if n, _, err := w.g.projectUsed(w.ctx, pid, keyquota.PeriodDay, 10); err != nil || n != 391 {
			t.Fatalf("cache %q returned %d: %v", stale, n, err)
		}
		if got := w.rdb.Get(w.ctx, cache).Val(); got != "10:391" {
			t.Fatalf("cache did not refresh: %q", got)
		}
	}
}
