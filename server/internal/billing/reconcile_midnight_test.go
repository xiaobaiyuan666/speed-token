package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 同一 UTC 日里的两个上海自然日，避免把按 UTC 零点截断误判为正确。
func midnightFixture(t *testing.T) (*fixture, time.Time, *fakeSpend) {
	t.Helper()
	f := newFixture(t)
	// 固定历史账期需要与用量分区对应的行情统计分区。
	f.exec(`CREATE TABLE IF NOT EXISTS listing_stats_5m_20261111 PARTITION OF listing_stats_5m
		FOR VALUES FROM ('2026-11-11 00:00:00+00') TO ('2026-11-12 00:00:00+00')`)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	spend := &fakeSpend{}
	f.svc.Spend = spend
	return f, time.Date(2026, 11, 12, 0, 0, 0, 0, clock.Shanghai).UTC(), spend
}

func (f *fixture) crossingCall(midnight time.Time) (Meter, engine.SpendLog) {
	m := f.meter(f.listing)
	m.Stream = true
	m.StartedAt = midnight.Add(-6 * time.Minute)
	m.EndedAt = midnight.Add(4 * time.Minute)
	log := spendFor(m, f.listing, 0.032114)
	log.User, log.ModelGroup, log.CallType = ids.Format(ids.User, f.buyer), "deepseek-chat", "acompletion"
	return m, log
}

func (f *fixture) receiveCallback(log engine.SpendLog, usage bool) {
	f.t.Helper()
	ev := log.Event()
	ev.Source, ev.Stream = "callback", true
	if !usage {
		ev.HasUsage, ev.Usage = false, engine.Usage{}
	}
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) checkCrossingBill(m Meter, source, status int16) {
	f.t.Helper()
	n := f.scalar(`SELECT count(*) FROM usage_records u JOIN settlement_entries e ON e.usage_record_id = u.id
		WHERE u.litellm_call_id = $1 AND u.request_time = $2 AND u.ended_at = $3 AND u.duration_ms = $4
		  AND u.source = $5 AND e.status = $6 AND e.release_at = $7 AND u.user_id = $8 AND e.seller_id = $9
		  AND u.billing_state = $10 AND u.usage_source = $11 AND u.listing_id = $12
		  AND u.buyer_cost = 32114 AND u.engine_cost = 32114 AND u.paid_by_cash_refundable = 32114
		  AND u.platform_fee = 2569 AND u.seller_income = 29545
		  AND e.gross_amount = u.buyer_cost AND e.platform_fee = u.platform_fee AND e.seller_income = u.seller_income`,
		m.RequestID, m.StartedAt, m.EndedAt, m.EndedAt.Sub(m.StartedAt).Milliseconds(), source, status,
		m.EndedAt.Add(8*24*time.Hour), f.buyer, f.seller, enum.BillingCharged, enum.UsageUpstream, f.listing)
	if n != 1 {
		f.t.Fatalf("call %s: got %d matching bills, want 1 (source=%d status=%d)", m.RequestID, n, source, status)
	}
}

func (f *fixture) checkCrossingTotals(calls int64) {
	f.t.Helper()
	for _, table := range []string{"usage_ingest_keys", "usage_records", "settlement_entries"} {
		if n := f.scalar("SELECT count(*) FROM " + table); n != calls {
			f.t.Fatalf("%s rows = %d, want %d", table, n, calls)
		}
	}
	w := f.wallet(f.buyer)
	total := calls * 32_114
	sum := f.scalar(`SELECT sum(amount) FROM wallet_transactions WHERE user_id=$1 AND ledger=$2`, f.buyer, enum.LedgerCashRefundable)
	if w.TotalConsumed != total || w.CashRefundable != 1_000_000-total || w.CashRefundable != sum || w.EngineDrift != 0 {
		f.t.Fatalf("consumed=%d, balance=%d, ledger=%d, drift=%d", w.TotalConsumed, w.CashRefundable, sum, w.EngineDrift)
	}
}

func TestReconcileShanghaiMidnight(t *testing.T) {
	f, midnight, spend := midnightFixture(t)
	gateway, gl := f.crossingCall(midnight)
	late, cl := f.crossingCall(midnight)
	missing, ml := f.crossingCall(midnight)
	next, nl := f.crossingCall(midnight)
	next.StartedAt, nl.StartTime = midnight, midnight
	f.clk.Set(gateway.EndedAt)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{gateway, next}); err != nil {
		t.Fatal(err)
	}
	// 缺网关记录的回调在结束 1 分钟后到达，宽限期内不抢先计费。
	f.clk.Advance(time.Minute)
	f.receiveCallback(cl, true)
	f.checkCrossingTotals(2)
	f.clk.Set(late.EndedAt.Add(OrphanGrace))
	// 到达宽限期时若有效回调还在队列中，增量对账应让回调先处理。
	spend.logs = []engine.SpendLog{cl}
	if st, err := f.svc.ReconcileIncremental(f.ctx); err != nil || st.CallbackOnly != 1 || st.Backfilled != 0 {
		t.Fatalf("queued callback must have priority over SpendLogs: %+v err=%v", st, err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	f.receiveCallback(cl, true)
	f.checkCrossingBill(late, enum.RecordFromCallback, enum.EntryBooked)
	f.checkCrossingTotals(3)

	// 第三笔同时缺计量和回调，引擎行出现时已超出增量窗口，靠日对账补录。
	f.clk.Set(midnight.Add(20 * time.Minute))
	spend.logs = []engine.SpendLog{gl, cl, ml, nl}
	if st, err := f.svc.ReconcileIncremental(f.ctx); err != nil || st.Backfilled != 0 {
		t.Fatalf("incremental=%+v err=%v", st, err)
	}
	at := midnight.Add(3 * time.Hour)
	f.clk.Set(at.Add(-time.Second))
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	f.checkCrossingTotals(3)
	f.checkCrossingBill(gateway, enum.RecordFromGateway, enum.EntryBooked)
	f.clk.Set(at)
	if st, err := f.svc.ReconcileDaily(f.ctx, false); err != nil || st.Scanned != 4 || st.Backfilled != 1 || st.Mismatched != 0 {
		t.Fatalf("daily=%+v err=%v", st, err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = $1 AND window_start = $2 AND window_end = $3 AND finished_at IS NOT NULL`,
		enum.ReconcileDaily, midnight.AddDate(0, 0, -1), midnight.Add(15*time.Minute)); n != 1 {
		t.Fatalf("expected one daily run including the 15-minute overlap, got %d", n)
	}
	f.checkCrossingBill(gateway, enum.RecordFromGateway, enum.EntryReconciled)
	f.checkCrossingBill(late, enum.RecordFromCallback, enum.EntryReconciled)
	f.checkCrossingBill(missing, enum.RecordFromReconcile, enum.EntryReconciled)
	f.checkCrossingBill(next, enum.RecordFromGateway, enum.EntryBooked)
	f.checkCrossingTotals(4)

	// 对账后才到的回调、重投的网关计量、强制再对账都不产生第二笔扣款。
	f.receiveCallback(ml, true)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{gateway, missing}); err != nil {
		t.Fatal(err)
	}
	if st, err := f.svc.ReconcileDaily(f.ctx, true); err != nil || st.Backfilled != 0 {
		t.Fatalf("forced rerun=%+v err=%v", st, err)
	}
	f.checkCrossingBill(missing, enum.RecordFromReconcile, enum.EntryReconciled)
	f.checkCrossingBill(next, enum.RecordFromGateway, enum.EntryBooked)
	f.clk.Advance(24 * time.Hour)
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	f.checkCrossingBill(next, enum.RecordFromGateway, enum.EntryReconciled)
	f.checkCrossingTotals(4)
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs`); n != 0 {
		t.Fatalf("unexpected diffs: %d", n)
	}
}

func TestReconcileShanghaiMissingUsage(t *testing.T) {
	f, midnight, spend := midnightFixture(t)
	m, log := f.crossingCall(midnight)
	f.clk.Set(m.EndedAt.Add(time.Minute))
	f.receiveCallback(log, false)
	f.checkCrossingTotals(0)
	if n := f.scalar(`SELECT count(*) FROM usage_events_raw WHERE litellm_call_id = $1 AND source = $2
		AND processed_at IS NOT NULL AND error = 'no_usage'`, m.RequestID, enum.EventCallback); n != 1 {
		t.Fatalf("expected one processed callback without usage, got %d", n)
	}
	spend.logs = []engine.SpendLog{log}
	if st, err := f.svc.ReconcileIncremental(f.ctx); err != nil || st.Backfilled != 0 {
		t.Fatalf("within grace=%+v err=%v", st, err)
	}
	f.clk.Advance(OrphanGrace)
	if st, err := f.svc.ReconcileIncremental(f.ctx); err != nil || st.Backfilled != 1 {
		t.Fatalf("empty callback must not prevent SpendLogs recovery: %+v err=%v", st, err)
	}
	f.receiveCallback(log, true)
	f.checkCrossingBill(m, enum.RecordFromReconcile, enum.EntryBooked)
	f.checkCrossingTotals(1)
}

func TestReconcileShanghaiDelayedEngineStart(t *testing.T) {
	f, midnight, spend := midnightFixture(t)
	old, ol := f.crossingCall(midnight)
	next, nl := f.crossingCall(midnight)
	// 引擎在零点后才收到前日的请求，金额有差异。零点整的下一笔同挂牌请求正常。
	old.StartedAt, ol.StartTime, ol.Spend = midnight.Add(-time.Second), midnight.Add(time.Second), 0.05
	next.StartedAt, nl.StartTime = midnight, midnight
	f.clk.Set(old.EndedAt)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{old, next}); err != nil {
		t.Fatal(err)
	}
	spend.logs = []engine.SpendLog{ol, nl}
	f.clk.Set(midnight.Add(3 * time.Hour))
	for day := 0; day < 2; day++ {
		if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
			t.Fatal(err)
		}
		if st := f.entryStatus(old); st != int64(enum.EntryBooked) {
			t.Fatalf("day %d: previous day's mismatch incorrectly reconciled, status=%d", day, st)
		}
		if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind=4`); n != 1 {
			t.Fatalf("day %d: expected one listing discrepancy, got %d", day, n)
		}
		if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind=4 AND listing_id=$1
			AND detail->>'day' = '2026-11-11' AND detail->>'business_engine_cost_micros' = '32114'
			AND detail->>'spendlogs_spend_micros' = '50000'`, f.listing); n != 1 {
			t.Fatalf("day %d: listing discrepancy must contain only the previous day's costs", day)
		}
		f.clk.Advance(24 * time.Hour)
	}
	f.checkCrossingBill(next, enum.RecordFromGateway, enum.EntryReconciled)
	f.checkCrossingTotals(2)
}
