package asset_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/verification"
)

func TestSellerRecoveryTask(t *testing.T) {
	k := newKit(t)
	s, other := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "a.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-5*time.Hour))
	b := k.Listing(s.ID, "b.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-2*time.Hour))
	_ = k.Listing(other.ID, "c.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-10*time.Hour))
	k.Exec(`UPDATE listings SET paused_by=$1,pause_reason=$2 WHERE id=$3`, enum.PausedBySystem, enum.PauseUnavailable, b.ListingID)
	const list = "/api/console/sell/listings?status=paused"
	const detail = "/api/console/sell/assets/"
	first := func(path, key string) map[string]any {
		t.Helper()
		r := s.Do("GET", path, nil)
		if r.Status != 200 {
			t.Fatalf("%d %.150s", r.Status, r.Body)
		}
		page := r.M(t)
		rows, ok := page[key].([]any)
		if !ok || len(rows) != 1 {
			t.Fatalf("page %s: %.300s", path, r.Body)
		}
		return rows[0].(map[string]any)
	}
	one := func() map[string]any { return first(list+"&page_size=1", "items") }
	two := func() map[string]any { return first(list+"&pause_reason=unavailable", "items") }
	rec := func(row map[string]any, kind, status, id string) {
		t.Helper()
		if row["auto_retest"] == nil {
			t.Fatal("missing tracking row")
		}
		if kind == "" {
			if row["recovery_task"] != nil {
				t.Fatal(row["recovery_task"])
			}
			return
		}
		got, ok := row["recovery_task"].(map[string]any)
		if !ok || got["kind"] != kind || got["status"] != status || got["id"] != id || len(got) != 3 {
			t.Fatalf("task: %v", got)
		}
	}
	aID := ids.Format(ids.Asset, a.AssetID)
	lID := ids.Format(ids.Listing, a.ListingID)
	if one()["id"] != lID || first(list+"&page=2&page_size=1", "items")["id"] != ids.Format(ids.Listing, b.ListingID) {
		t.Fatal("oldest first")
	}
	if r := other.Do("GET", detail+aID, nil); r.Status != 404 {
		t.Fatal(r.Status)
	}
	// 跨卖家、同资产未包含此挂牌、上轮暂停任务都不可挂到这一行。
	for _, bad := range []struct {
		owner, id int64
		at        time.Time
	}{{other.ID, a.ListingID, now}, {s.ID, b.ListingID, now}, {s.ID, a.ListingID, now.Add(-6 * time.Hour)}} {
		k.Exec(`INSERT INTO asset_probe_tasks(id,asset_id,seller_id,status,purpose,listing_ids,created_at) VALUES($1,$2,$3,$4,$5,ARRAY[$6::bigint],$7)`, ids.New(), a.AssetID, bad.owner, asset.ProbeRunning, asset.ProbePurposeResume, bad.id, bad.at)
	}
	rec(one(), "", "", "")
	r := s.Do("POST", "/api/console/sell/listings/"+lID+"/resume", nil)
	if r.Status != 200 {
		t.Fatal(r.Status, r.Body)
	}
	tid := r.M(t)["probe_task_id"].(string)
	rec(one(), "resume", "queued", tid)
	rec(first(detail+aID, "listings"), "resume", "queued", tid)
	taskID, err := ids.Parse(ids.ProbeTask, tid)
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE asset_probe_tasks SET status=$2 WHERE id=$1`, taskID, asset.ProbeRunning)
	rec(one(), "resume", "running", tid)
	// 即使资产、挂牌、时间都对应，暂停原因换过也不能继续展示旧检测。
	k.Exec(`UPDATE listings SET pause_reason='seller_frozen' WHERE id=$1`, a.ListingID)
	rec(one(), "", "", "")
	k.Exec(`UPDATE listings SET pause_reason='seller' WHERE id=$1`, a.ListingID)
	rec(one(), "resume", "running", tid)
	k.Exec(`UPDATE asset_probe_tasks SET status=$2 WHERE id=$1`, taskID, asset.ProbeFailed)
	rec(one(), "", "", "")
	start := func(scope verification.Scope, trigger, actor int16, by int64, note string) int64 {
		t.Helper()
		id, err := verification.Start(context.Background(), k.D.DB, verification.StartInput{ListingID: b.ListingID, Scope: scope, Trigger: trigger, RequestedByType: actor, RequestedBy: by, Note: note})
		if err != nil {
			t.Fatal(err)
		}
		k.Exec(`UPDATE verification_reports SET created_at=$2 WHERE id=$1`, id, now)
		return id
	}
	finish := func(id int64) {
		k.Exec(`UPDATE verification_reports SET state=$2,finished_at=now() WHERE id=$1`, id, verification.StateCancelled)
	}
	for _, idFn := range []func() int64{
		func() int64 { return start(verification.ScopeQuick, enum.TriggerChange, enum.ActorUser, s.ID, "") },
		func() int64 { return start(verification.ScopeFull, enum.TriggerSample, enum.ActorSystem, 0, "") },
		func() int64 { return start(verification.ScopeFull, enum.TriggerManual, enum.ActorUser, other.ID, "") },
	} {
		id := idFn()
		rec(two(), "", "", "")
		finish(id)
	}
	id := start(verification.ScopeFull, enum.TriggerManual, enum.ActorUser, s.ID, "private")
	rec(two(), "reverify", "queued", ids.Format(ids.VerifyReport, id))
	k.Exec(`UPDATE verification_reports SET recovery_reason='idle' WHERE id=$1`, id)
	rec(two(), "", "", "")
	k.Exec(`UPDATE verification_reports SET state=$2,recovery_reason='unavailable' WHERE id=$1`, id, verification.StateRunning)
	rec(first(detail+ids.Format(ids.Asset, b.AssetID), "listings"), "reverify", "running", ids.Format(ids.VerifyReport, id))
	if r := s.Do("GET", list, nil); strings.Contains(string(r.Body), "private") {
		t.Fatal("report contents leaked")
	}
	k.Exec(`UPDATE verification_reports SET created_at=$2 WHERE id=$1`, id, now.Add(-3*time.Hour))
	rec(two(), "", "", "")
	finish(id)
	id = start(verification.ScopeFull, enum.TriggerSample, enum.ActorSystem, 0, verification.AutoRetestNote)
	rec(two(), "reverify", "queued", ids.Format(ids.VerifyReport, id))
	finish(id)
	rec(two(), "", "", "")
	check := func(expected string) {
		t.Helper()
		m := two()
		if expected == "" {
			if m["recovery_result"] != nil {
				t.Fatal("stale report", m["recovery_result"])
			}
			return
		}
		r, ok := m["recovery_result"].(map[string]any)
		if !ok || len(r) != 4 || r["result"] != expected || r["id"] != ids.Format(ids.VerifyReport, id) || r["kind"] != "reverify" || r["finished_at"] == nil {
			t.Fatalf("want %s got %v", expected, r)
		}
	}
	k.Exec(`UPDATE verification_reports SET finished_at=$1, error_code='probe_budget' WHERE id=$2`, now, id)
	check("budget")
	k.Exec(`UPDATE verification_reports SET state=$1,verdict=$2,error_code='private-code' WHERE id=$3`, verification.StateFinished, enum.VerdictFail, id)
	check("fail")
	if r := s.Do("GET", list, nil); strings.Contains(string(r.Body), "private") {
		t.Fatal("raw report leaked")
	}
	k.Exec(`UPDATE verification_reports SET recovery_reason='idle' WHERE id=$1`, id)
	check("")
	k.Exec(`UPDATE verification_reports SET recovery_reason='unavailable',created_at=$1 WHERE id=$2`, now.Add(-3*time.Hour), id)
	check("")
}
