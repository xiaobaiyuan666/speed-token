package settlement

import (
	"encoding/json"
	"errors"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 卖家视图明细不带买家请求 ID、改给用量记录 ID；
// 管理端视图带卖家是否自营；锁定被拦时检查结论落库；对账单按挂牌子表带短码与资产名。
func TestFrontendGapFields(t *testing.T) {
	k := newKit(t)
	k.exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	_, usageID := k.deal(seller, big, 90_000_000, bj(2026, 10, 3, 1))
	k.deal(seller, small, 10_000_000, bj(2026, 10, 3, 2))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})

	scan := func(admin bool) []EntryDTO {
		rows, err := k.db.Query(k.ctx, `SELECT `+entryListCols+entryListFrom+` WHERE e.statement_id = $1 ORDER BY e.id`, st.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []EntryDTO
		for rows.Next() {
			d, err := scanEntryDTO(rows, admin)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, d)
		}
		return out
	}
	sellerView := scan(false)
	if len(sellerView) != 2 {
		t.Fatalf("entries %d", len(sellerView))
	}
	for _, e := range sellerView {
		if e.RequestID != nil || e.UsageRecordID == nil || e.SellerSelfOperated != nil || e.ListingShortCode != nil {
			t.Fatalf("seller view: %+v", e)
		}
	}
	if want := ids.Format(ids.UsageRecord, usageID); *sellerView[0].UsageRecordID != want && *sellerView[1].UsageRecordID != want {
		t.Fatalf("usage id %v / %v, want %s", *sellerView[0].UsageRecordID, *sellerView[1].UsageRecordID, want)
	}
	for _, e := range scan(true) {
		if e.RequestID == nil || e.SellerSelfOperated == nil || *e.SellerSelfOperated {
			t.Fatalf("admin view: %+v", e)
		}
	}

	rows, err := statementListings(k.ctx, k.db, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no listing rows")
	}

	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		t.Fatal(err)
	}
	var lb *LockBlocked
	if _, err := k.s.Lock(k.ctx, 7, st.ID); !errors.As(err, &lb) {
		t.Fatalf("want concentration block, got %v", err)
	}
	var raw []byte
	if err := k.db.QueryRow(k.ctx, `SELECT lock_check FROM statements WHERE id = $1`, st.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var lc map[string]any
	if err := json.Unmarshal(raw, &lc); err != nil {
		t.Fatalf("lock_check %s: %v", raw, err)
	}
	if lc["blocked"] != true || lc["blocked_reason"] != lb.Reason || lc["concentration"] == nil {
		t.Fatalf("lock_check not persisted: %s", raw)
	}
	if k.int64(`SELECT status FROM statements WHERE id = $1`, st.ID) != int64(enum.StatementConfirmed) {
		t.Fatal("blocked lock must not change status")
	}
}
