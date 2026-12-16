package verification

import (
	"context"
	"encoding/json"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerRecheckRevision(t *testing.T) {
	pool := dbtest.New(t)
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	a := &API{S: s}
	path := "/l/" + ids.Format(ids.Listing, f.listingID) + "/verifications"
	get := func(busy bool) string {
		t.Helper()
		w := serve(t, "GET /l/{id}/verifications", a.listForSeller, "GET", path, nil, asUser(f.sellerID))
		var list struct {
			Recheck struct {
				Revision, Status string
				Busy             bool
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 || list.Recheck.Status != "paused" || list.Recheck.Revision == "" || list.Recheck.Busy != busy {
			t.Fatalf("bad revision: %d %s", w.Code, w.Body)
		}
		return list.Recheck.Revision
	}
	post := func(body any, want int) {
		t.Helper()
		r := serve(t, "POST /l/{id}/verifications", a.sellerRequest, "POST", path, body, asUser(f.sellerID))
		if r.Code != want {
			t.Fatalf("status %d want %d: %s", r.Code, want, r.Body)
		}
	}
	snapshot := func() map[string]string { return map[string]string{"expected_revision": get(false)} }
	stale := snapshot()
	mustExec(t, pool, `UPDATE listings SET status=$1 WHERE id=$2`, enum.ListingListed, f.listingID)
	post(stale, 409)
	mustExec(t, pool, `UPDATE listings SET status=$1,paused_at=clock_timestamp() WHERE id=$2`, enum.ListingPaused, f.listingID)
	post(stale, 409)
	stale = snapshot()
	mustExec(t, pool, `UPDATE listings SET pause_reason='address' WHERE id=$1`, f.listingID)
	post(stale, 409)
	stale = snapshot()
	ctx := context.Background()
	id, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeFull, Note: AutoRetestNote})
	if err != nil {
		t.Fatal(err)
	}
	post(stale, 409)
	post(map[string]string{"expected_revision": get(true)}, 409)
	post(nil, 409)
	rep, err := getReport(ctx, pool, id)
	if err != nil || rep.State != StateQueued {
		t.Fatalf("queued recovery displaced: %+v %v", rep, err)
	}
	mustExec(t, pool, `UPDATE verification_reports SET state=3,verdict=2,finished_at=now() WHERE id=$1`, id)
	post(stale, 409)
	current := snapshot()
	current["note"] = "重新检查"
	post(current, 201)
	mustExec(t, pool, `UPDATE verification_reports SET state=3,verdict=2,finished_at=now() WHERE listing_id=$1 AND state=1`, f.listingID)
	post(current, 409)
	qt, err := sellerQuota(ctx, pool, f.listingID, 3)
	if err != nil || qt.Used != 1 {
		t.Fatalf("quota %+v err %v", qt, err)
	}
}
