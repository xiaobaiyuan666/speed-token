package verification

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 卖家协议 SellerBorneAgreementVersion 生效后，探针不再结给卖家（settle = false）；生效前（或没有这一版）照旧结算。
func TestProbeSettleStopsAfterSellerBorneAgreement(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	run := func(t *testing.T) (settled, unsettled int) {
		f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
		baselineForFake(t, pool, f.model, 0, 100000)
		s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
		id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
		if err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE settle), count(*) FILTER (WHERE NOT settle) FROM verification_probe_calls WHERE report_id = $1`, id).
			Scan(&settled, &unsettled); err != nil {
			t.Fatal(err)
		}
		return
	}
	if s, u := run(t); s == 0 || u != 0 {
		t.Fatalf("no agreement yet: settled %d unsettled %d", s, u)
	}
	aid := ids.New()
	mustExec(t, pool, `INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES ($1, $2, $3, 'k', now() + interval '7 days')`,
		aid, enum.AgreementSeller, SellerBorneAgreementVersion)
	if s, u := run(t); s == 0 || u != 0 {
		t.Fatalf("agreement not effective yet: settled %d unsettled %d", s, u)
	}
	mustExec(t, pool, `UPDATE agreements SET effective_from = now() - interval '1 minute' WHERE id = $1`, aid)
	if s, u := run(t); s != 0 || u == 0 {
		t.Fatalf("agreement effective: settled %d unsettled %d", s, u)
	}
}
