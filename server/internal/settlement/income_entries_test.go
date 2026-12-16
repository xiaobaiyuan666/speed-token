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

func TestIncomeEntriesMatchDaily(t *testing.T) {
	k := newKit(t)
	f := setupA389(t, k, true)
	other := k.user(enum.KYCEnterprise, "entries-other", true)
	uid := k.int64("SELECT usage_record_id FROM settlement_entries WHERE id = $1", f.e3)
	k.exec("UPDATE usage_records SET request_time = $1 WHERE id = $2", bj(2026, 10, 6, 0).Add(-time.Minute), uid)
	lid := ids.Format(ids.Listing, 42)
	get := func(seller int64, q string) httpx.List[EntryDTO] {
		t.Helper()
		rec := k.call(httpx.Handle(k.s.handleIncomeEntries), "GET", "/?"+q, "", seller, nil, nil)
		var out httpx.List[EntryDTO]
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("entries %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "buyer_id") || strings.Contains(rec.Body.String(), "paid_by_cash") {
			t.Fatal("buyer information in seller entries")
		}
		return out
	}
	q := "day=2026-10-06&listing_id=" + lid + "&model_code=gpt-4o"
	entries := get(f.seller, q)
	if entries.Total != 2 || len(entries.Items) != 2 {
		t.Fatalf("expected original and reversal, got %+v", entries)
	}
	var income int64
	for _, e := range entries.Items {
		if e.RequestID != nil || e.UsageRecordID == nil || *e.UsageRecordID != ids.Format(ids.UsageRecord, uid) || e.StatementID == nil {
			t.Fatalf("unexpected seller entry %+v", e)
		}
		income += e.SellerIncomeMicros
	}
	if income != k.income(f.e3)-f.rev.Income {
		t.Fatalf("income including reversal %d", income)
	}
	if out := get(f.seller, q+"&page=2&page_size=1"); out.Total != 2 || len(out.Items) != 1 || out.Items[0].ID != entries.Items[1].ID {
		t.Fatalf("pagination %+v", out)
	}
	if get(other, q).Total != 0 || get(f.seller, "day=2026-10-06").Total != 0 || get(f.seller, q+"-other").Total != 0 {
		t.Fatal("other seller, adjustment or model matched unrelated entries")
	}
	statement := "statement_id=" + *entries.Items[0].StatementID
	if all := get(f.seller, statement+"&page=2&page_size=2"); all.Total != 4 || len(all.Items) != 2 || get(other, statement).Total != 0 {
		t.Fatalf("statement entries %+v", all)
	}
	// 10 月已出账后的退款计入 11 月。当天还有一笔无挂牌的调整，不能混在一起。
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: f.e3, Amount: 1_000_000, Reason: enum.ReverseDispute, RefundBuyer: true})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	k.post()
	if _, err := k.adjust(f.seller, enum.SAPayable, 4_500_000); err != nil {
		t.Fatal(err)
	}
	nov := get(f.seller, "day=2026-11-10&listing_id="+lid+"&model_code=gpt-4o")
	if len(nov.Items) != 1 || nov.Items[0].GrossMicros != -1_000_000 || nov.Items[0].UsageRecordID == nil ||
		*nov.Items[0].UsageRecordID != ids.Format(ids.UsageRecord, uid) || get(f.seller, q).Total != 2 {
		t.Fatalf("cross-period reversal %+v", nov)
	}
	if adj := get(f.seller, "day=2026-11-10"); len(adj.Items) != 1 || adj.Items[0].SellerIncomeMicros != 4_500_000 || adj.Items[0].ListingID != nil {
		t.Fatalf("adjustment %+v", adj)
	}
	for _, bad := range []string{"statement_id=", "statement_id=bad", statement + "&day=2026-10-06", statement + "&listing_id=" + lid, "day=invalid", "day=2026-10-06&listing_id=bad", ""} {
		if rec := k.call(httpx.Handle(k.s.handleIncomeEntries), "GET", "/?"+bad, "", f.seller, nil, nil); rec.Code != 400 {
			t.Fatalf("bad filter %q: %d", bad, rec.Code)
		}
	}
}
