package market

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminGradeDisputeEvidence(t *testing.T) {
	w := buildGradeWorld(t)
	db, now, sid := w.h.d.DB, w.now, w.seller
	buyer := testfx.User(t, db)
	other := testfx.User(t, db)
	from := now.Add(-30 * 24 * time.Hour)
	path := map[string]string{"seller_id": ids.Format(ids.User, sid)}
	get := func(query string) AdminGradeDetail {
		t.Helper()
		r := call(t, w.h.adminGradeDetail, w.ops1, "/"+query, path, nil)
		if r.Code != 200 {
			t.Fatalf("grade: %d %s", r.Code, r.Raw)
		}
		var d AdminGradeDetail
		if err := json.Unmarshal([]byte(r.Raw), &d); err != nil {
			t.Fatal(err)
		}
		if d.LiveDisputes == nil || d.Live == nil {
			t.Fatal("missing live grade or evidence")
		}
		return d
	}
	if p := get("").LiveDisputes; p.Total != 0 || p.Items == nil {
		t.Fatalf("empty page: %+v", p)
	}
	add := func(no string, seller int64, status int16, decided time.Time) int64 {
		t.Helper()
		id := ids.New()
		mustExec(t, w.trustWorld, `INSERT INTO disputes(id, dispute_no, buyer_id, seller_id, reason, status, decision_basis, decided_at)
			VALUES ($1,$2,$3,$4,1,$5,'测试',$6)`, id, no, buyer, seller, status, decided)
		return id
	}
	item := func(id, listing int64, at time.Time) {
		t.Helper()
		usage := testfx.UsageRecord(t, db, testfx.Usage{UserID: buyer, SellerID: sid, ListingID: listing, Model: "gpt-4o", At: at})
		mustExec(t, w.trustWorld, `INSERT INTO dispute_items (id,dispute_id,usage_record_id,amount) VALUES ($1,$2,$3,1)`, ids.New(), id, usage)
	}
	add("other", other, enum.DisputeFullRefund, now)
	add("future", sid, enum.DisputeFullRefund, now.Add(time.Second))
	add("old", sid, enum.DisputeFullRefund, from.Add(-time.Second))
	add("open", sid, enum.DisputeOpen, now)
	add("withdrawn", sid, enum.DisputeWithdrawn, now)
	add("from", sid, enum.DisputeRejected, from)
	last := add("now", sid, enum.DisputePartialRefund, now)
	if _, _, err := w.h.agg.RecomputeGrades(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if c := crit(get("").Live, CritDisputeRate); !c.Insufficient || c.Value != nil || c.SampleN != 2 {
		t.Fatalf("small sample: %+v", c)
	}
	at := now.Add(-12 * time.Hour)
	a := add("period", sid, enum.DisputeFullRefund, now.Add(-time.Hour))
	item(a, w.l, at)
	item(a, w.l, at.Add(time.Hour))
	b := add("listing", sid, enum.DisputePartialRefund, now.Add(-2*time.Hour))
	item(b, w.lNew, at.Add(time.Hour))
	c := add("counted", sid, enum.DisputeFullRefund, now.Add(-3*time.Hour))
	item(c, w.l, at.Add(time.Hour))
	mustExec(t, w.trustWorld, `INSERT INTO trust_appeals (id,appeal_no,seller_id,listing_id,target,statement,status,reply_deadline,exclude_until,exclude_from,exclude_to,decision_basis,decided_at)
		VALUES (100,'A',$1,$2,'dispute','挂牌',2,$4,$4,NULL,NULL,'结论',$7),
		       (101,'B',$1,$3,'dispute','时段',2,$4,NULL,$5,$6,'结论',$7)`,
		sid, w.lNew, w.l, now.Add(time.Hour), at, at.Add(time.Hour), now)
	d := get("?page=1&page_size=2")
	p := d.LiveDisputes
	if !p.From.Equal(from) || !p.To.Equal(now) || p.Total != 5 || len(p.Items) != 2 ||
		p.Items[0].ID != ids.Format(ids.Dispute, last) || p.Items[0].Status.Code() != "partial_refund" ||
		p.Items[1].No != "period" || p.Items[1].Excluded != "period" {
		t.Fatalf("first page: %+v", p)
	}
	if c := crit(d.Official, CritDisputeUpheld); c.SampleN != 2 || *c.Value != 1 {
		t.Fatalf("official snapshot changed: %+v", c)
	}
	if c := crit(d.Live, CritDisputeRate); c.SampleN != 3 || !c.WatchHit || c.Insufficient || c.ExcludedPeriods != 1 || c.ExcludedListings != 1 {
		t.Fatalf("rate: %+v", c)
	}
	if c := crit(d.Live, CritDisputeUpheld); *c.Value != 2 || c.SampleN != 3 || c.WatchHit {
		t.Fatalf("count: %+v", c)
	}
	if p := get("?page=2&page_size=2").LiveDisputes; p.Total != 5 || len(p.Items) != 2 || p.Items[0].Excluded != "listing" || p.Items[1].Excluded != "" || p.Items[1].No != "counted" {
		t.Fatalf("second page: %+v", p)
	}
	if p := get("?page=9&page_size=2").LiveDisputes; p.Total != 5 || len(p.Items) != 0 {
		t.Fatalf("past end: %+v", p)
	}
	g, err := ComputeGrades(context.Background(), db, now, DefaultGradeRules(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := crit(g[sid], CritDisputeUpheld); c.SampleN != 3 || *c.Value != 2 || g[sid].Grade != d.Live.Grade {
		t.Fatalf("computed grade diverged: %+v", c)
	}
	raw, _ := json.Marshal(g[sid])
	if strings.Contains(string(raw), "dsp_") || strings.Contains(string(raw), "dispute_no") {
		t.Fatal("admin cases in seller grade")
	}
}
