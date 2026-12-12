package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// 留给人工的旧差异不再每轮占满名额——续扫到后面能关的新差异，扫到尽头再从头开始。
func TestReconcileDiffAutoCloseCursor(t *testing.T) {
	f := newFixture(t)
	old := diffAutoBatch
	diffAutoBatch = 2
	t.Cleanup(func() { diffAutoBatch = old })
	now := f.clk.Now()
	base := now.Add(-time.Hour)
	diff := func(kind int16, call, detail string, at time.Time) int64 {
		id := ids.New()
		f.exec(`INSERT INTO reconcile_diffs (id, kind, litellm_call_id, listing_id, detail, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, kind, call, f.listing, detail, at)
		return id
	}
	// 3 条一直找不到价格、也没补录的 unpriced（留给人工），排在前面
	for i := 0; i < 3; i++ {
		diff(3, "stuck-"+itoa(int64(i)), `{}`, base.Add(time.Duration(i)*time.Second))
	}
	good := diff(2, "late", `{"buyer_cost_micros":100000,"engine_cost_micros":100001}`, base.Add(time.Minute))
	st := func() int64 {
		var v int64
		if err := f.pool.QueryRow(f.ctx, `SELECT status FROM reconcile_diffs WHERE id = $1`, good).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	res, err := f.svc.AutoCloseDiffs(f.ctx) // 第一轮：只看到最早的 2 条
	if err != nil || res.Tolerance != 0 || st() != 1 {
		t.Fatalf("round1: %+v %v status=%d", res, err, st())
	}
	res, err = f.svc.AutoCloseDiffs(f.ctx) // 第二轮：从停下的地方往后，轮到后面能关的这条
	if err != nil || res.Tolerance != 1 || st() == 1 {
		t.Fatalf("round2: %+v %v status=%d", res, err, st())
	}
	// 第三轮扫到尽头：续扫位置回到开头
	if _, err := f.svc.AutoCloseDiffs(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !f.svc.diffScan.at.IsZero() {
		t.Fatalf("cursor should wrap to start: %v", f.svc.diffScan.at)
	}
}
