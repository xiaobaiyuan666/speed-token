package settlement

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func (k *kit) trace(seller int64, usage string, code int) incomeTrace {
	k.t.Helper()
	rec := k.call(httpx.Handle(k.s.handleIncomeTrace), "GET", "/", "", seller, nil, map[string]string{"id": usage})
	var out incomeTrace
	if rec.Code != code {
		k.t.Fatalf("trace %d: %s", rec.Code, rec.Body)
	}
	if code != 200 {
		return out
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		k.t.Fatalf("trace: %v: %s", err, rec.Body)
	}
	for _, key := range []string{"buyer_id", "user_id", "paid_by_", "request_id", "litellm_call_id", "buyer_statement", "api_key"} {
		if strings.Contains(rec.Body.String(), key) {
			k.t.Fatalf("unexpected field %q in seller trace", key)
		}
	}
	if out.UsageID != usage || out.Entries == nil || out.Disputes == nil {
		k.t.Fatalf("bad trace %+v", out)
	}
	return out
}

func TestIncomeTraceCrossPeriod(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	st := k.statementOf(f.seller, Period{2026, 10})
	usage := k.int64("SELECT usage_record_id FROM settlement_entries WHERE id = $1", f.e3)
	uid := ids.Format(ids.UsageRecord, usage)
	other := k.user(enum.KYCEnterprise, "trace-other", true)
	k.trace(other, uid, 404)
	k.trace(f.seller, ids.Format(ids.UsageRecord, ids.New()), 404)
	k.trace(f.seller, ids.Format(ids.SettlementEntry, f.e3), 404)
	k.trace(0, uid, 401)

	start := bj(2026, 10, 6, 0).Add(-time.Minute)
	k.exec("UPDATE usage_records SET request_time = $1 WHERE id = $2", start, usage)
	k.exec("UPDATE statements SET status = $2, paid_via = $3 WHERE id = $1", st.ID, enum.StatementPaid, enum.PaidViaTransfer)
	// 同秒同价的另一笔不应混入。原交易十月出单后，十一月又发生一次不退回买家钱包的冲正。
	_, otherUsage := k.deal(f.seller, f.buyer, 30_000_000, bj(2026, 10, 6, 9))
	k.exec("UPDATE usage_records SET request_time = $1 WHERE id = $2", start, otherUsage)
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: f.e3, Amount: 1_000_000, Reason: enum.ReverseFinanceVoid})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// 旧冲正只关联原分录，仍须追得到。
	k.exec("UPDATE settlement_entries SET usage_record_id = NULL WHERE id = $1", f.rev.EntryID)
	out := k.trace(f.seller, uid, 200)
	if !out.RequestTime.Equal(start) || len(out.Entries) != 3 {
		t.Fatalf("trace: %+v", out)
	}
	o, first, last := out.Entries[0], out.Entries[1], out.Entries[2]
	if o.Statement == nil || o.Statement.Period != "2026-10" || o.Statement.No != st.No || o.Statement.PaidVia == nil ||
		int16(*o.Statement.PaidVia) != enum.PaidViaTransfer || o.Statement.Payable != st.Totals.Payable || o.ID != ids.Format(ids.SettlementEntry, f.e3) {
		t.Fatalf("original: %+v", o)
	}
	if first.Refunded != 3_000_000 || first.Income != -2_760_000 || first.Fee != -240_000 || first.Split == nil ||
		first.Split.FromPending != 2_760_000 || first.Statement == nil || first.Statement.ID != o.Statement.ID {
		t.Fatalf("pre-statement reversal: %+v", first)
	}
	if last.Statement != nil || last.SettleAt == nil || last.SettleAt.Month() != time.November || last.Refunded != 0 ||
		last.Income != -920_000 || last.Split == nil || last.Split.FromPending != 920_000 {
		t.Fatalf("post-statement reversal: %+v", last)
	}
	if hit := k.trace(f.seller, ids.Format(ids.UsageRecord, otherUsage), 200); len(hit.Entries) != 1 || hit.Entries[0].Posted {
		t.Fatalf("same time: %+v", hit)
	}
}

func TestIncomeTraceHoldsAndDispute(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	usage := k.int64("SELECT usage_record_id FROM settlement_entries WHERE id = $1", f.eHeld)
	uid := ids.Format(ids.UsageRecord, usage)
	dispute := ids.New()
	k.exec("INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1,'D-trace',$2,$3,1,2)", dispute, f.buyer, f.seller)
	k.exec("INSERT INTO dispute_items (id,dispute_id,usage_record_id,entry_id,amount) VALUES ($1,$2,$3,$4,5000000)", ids.New(), dispute, usage, f.eHeld)
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.AddHold(k.ctx, tx, f.eHeld, enum.HoldMismatch)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	out := k.trace(f.seller, uid, 200)
	if len(out.Disputes) != 1 || out.Disputes[0].ID != ids.Format(ids.Dispute, dispute) || len(out.Entries) != 1 ||
		int16(out.Entries[0].Holds) != enum.HoldDispute|enum.HoldMismatch || out.Entries[0].Statement != nil {
		t.Fatalf("held %+v", out)
	}
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.ReleaseHold(k.ctx, tx, f.eHeld, enum.HoldDispute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if e := k.trace(f.seller, uid, 200).Entries[0]; int16(e.Holds) != enum.HoldMismatch || e.ReleasedAt != nil {
		t.Fatalf("remaining hold %+v", e)
	}
}
