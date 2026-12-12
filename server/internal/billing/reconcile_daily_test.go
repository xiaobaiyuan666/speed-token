package billing

import (
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

var cst = time.FixedZone("CST", 8*3600)

func spendFor(m Meter, listing int64, spend float64) engine.SpendLog {
	return engine.SpendLog{RequestID: "r-" + m.RequestID, CallID: m.RequestID, Status: "success", ModelID: ids.Format(ids.Listing, listing),
		Spend: spend, PromptTokens: 16_345, CompletionTokens: 678, StartTime: m.StartedAt, EndTime: m.EndedAt,
		UsageObject: json.RawMessage(`{"prompt_tokens":16345,"completion_tokens":678,"prompt_tokens_details":{"cached_tokens":4000}}`)}
}

func (f *fixture) entryStatus(m Meter) int64 {
	f.t.Helper()
	return f.scalar(`SELECT e.status::bigint FROM settlement_entries e JOIN usage_records u ON u.id = e.usage_record_id
		WHERE u.litellm_call_id = $1 AND e.type IN (1, 2)`, m.RequestID)
}

// 汇总差异超容差的 listing：日对账写完 finished_at 后，其明细仍留在 booked（「当日不置为已对平」）。
func TestDailyReconcileBadListingStaysBooked(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	l := time.Date(2026, 11, 12, 4, 0, 0, 0, cst)
	f.clk.Set(l.Add(-20 * time.Hour))
	m := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	f.clk.Set(l)
	f.svc.Spend = &fakeSpend{logs: []engine.SpendLog{spendFor(m, f.listing, 0.05)}} // 引擎 spend 与业务 engine_cost 差得远
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind = 4`); n != 1 {
		t.Fatalf("listing diffs %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2 AND finished_at IS NOT NULL`); n != 1 {
		t.Fatalf("finished runs %d", n)
	}
	if st := f.entryStatus(m); st != int64(enum.EntryBooked) {
		t.Fatalf("bad listing entry status %d, want booked", st)
	}
}

// 没有 SpendLogs 的部署：日对账仍登记一轮，并把当日明细显式置为 reconciled。
func TestDailyReconcileWithoutSpendLogsMarksReconciled(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	l := time.Date(2026, 11, 12, 4, 0, 0, 0, cst)
	f.clk.Set(l.Add(-20 * time.Hour))
	m := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	f.svc.Spend = nil
	f.clk.Set(l.Add(-2 * time.Hour)) // 02:00 之前不执行
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if st := f.entryStatus(m); st != int64(enum.EntryBooked) {
		t.Fatalf("before 03:00 status %d", st)
	}
	f.clk.Set(l)
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if st := f.entryStatus(m); st != int64(enum.EntryReconciled) {
		t.Fatalf("status %d, want reconciled", st)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2 AND finished_at IS NOT NULL`); n != 1 {
		t.Fatalf("runs %d", n)
	}
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2`); n != 1 {
		t.Fatalf("rerun created runs %d", n)
	}
}

// 日对账漏跑（worker 停机）：恢复后逐日补跑，漏掉那天的明细经对账才置 reconciled，有差异的 listing 仍留 booked。
func TestDailyReconcileCatchesUpMissedDays(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	spend := &fakeSpend{}
	f.svc.Spend = spend
	// 11-09 的日对账正常跑过
	f.clk.Set(time.Date(2026, 11, 10, 4, 0, 0, 0, cst))
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	// 11-10 一笔对得上，另一 listing 的 11-10 一笔对不上；11-11 一笔对得上；11-11、11-12 凌晨 worker 停机
	other, _ := f.newListing(f.seller, "deepseek-chat", 2_000_000, 8_000_000, 500_000, 2_000_000)
	f.clk.Set(time.Date(2026, 11, 10, 12, 0, 0, 0, cst))
	m1 := f.meter(f.listing)
	m2 := f.meter(other)
	f.clk.Set(time.Date(2026, 11, 11, 12, 0, 0, 0, cst))
	m3 := f.meter(f.listing)
	for _, m := range []Meter{m1, m2, m3} {
		f.clk.Set(m.EndedAt)
		if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
			t.Fatal(err)
		}
	}
	spend.logs = []engine.SpendLog{spendFor(m1, f.listing, 0.032114), spendFor(m2, other, 0.09), spendFor(m3, f.listing, 0.032114)}
	f.clk.Set(time.Date(2026, 11, 12, 4, 0, 0, 0, cst))
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2 AND finished_at IS NOT NULL`); n != 3 {
		t.Fatalf("finished daily runs %d, want 3 (11-09, 11-10, 11-11)", n)
	}
	if st := f.entryStatus(m1); st != int64(enum.EntryReconciled) {
		t.Fatalf("m1 status %d", st)
	}
	if st := f.entryStatus(m3); st != int64(enum.EntryReconciled) {
		t.Fatalf("m3 status %d", st)
	}
	if st := f.entryStatus(m2); st != int64(enum.EntryBooked) {
		t.Fatalf("m2 (bad listing) status %d, want booked", st)
	}
}
