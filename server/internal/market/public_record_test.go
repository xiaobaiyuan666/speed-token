package market

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPublicRecordThresholds(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		decided, upheld int64
		gated           bool
	}{{0, 0, true}, {2, 2, true}, {3, 0, false}, {7, 2, false}} {
		a := sellerAgg{decided: tc.decided, upheld: tc.upheld, ok: 200, den: 201, sampN: 2, sampPass: 2, cons: 199, judged: 199, pendingRisk: 1}
		g := evaluateGrade(&a, DefaultGradeRules(), now)
		g.Override = &OverrideBrief{Reason: "internal"}
		raw, _ := json.Marshal(g)
		got := publicRecord(raw, 20)
		if got == nil || got.Disputes == nil || got.Disputes.Decided != tc.decided || (got.Disputes.Upheld == nil) != tc.gated ||
			(!tc.gated && *got.Disputes.Upheld != tc.upheld) || got.Sampling.PPM != nil || got.Metering.PPM != nil || got.Success.PPM == nil || publicRecord(raw, 210).Success.PPM != nil {
			t.Fatalf("wrong record for %+v: %+v", tc, got)
		}
		data, _ := json.Marshal(got)
		for _, s := range []string{"internal", "override", "criteria", "report", "risk", "seller_id", "watch", "reason", "listing"} {
			if strings.Contains(string(data), s) {
				t.Fatalf("unexpected public fields %s", data)
			}
		}
	}
	if publicRecord([]byte("{"), 10) != nil || publicRecord(nil, 10) != nil {
		t.Fatal("no snapshot must stay unknown")
	}
	g := evaluateGrade(&sellerAgg{decided: 4, upheld: 2, excluded: map[string]bool{CritMeter: true, CritDisputeUpheld: true}}, DefaultGradeRules(), now)
	raw, _ := json.Marshal(g)
	if r := publicRecord(raw, 1); r.Metering != nil || r.Disputes.Upheld != nil {
		t.Fatalf("excluded data: %+v", r)
	}
}

func TestPublicRecordConsistentAcrossPages(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	params := map[string]string{"short_code": w.sh}
	if r := call(t, w.h.listing, ctx, "/", params, nil); r.Code != 200 || r.Body["seller_record"] != nil {
		t.Fatalf("unrated: %s", r.Raw)
	}
	rules := DefaultGradeRules()
	rules.WindowDays = 19
	g := evaluateGrade(&sellerAgg{decided: 8, upheld: 1, ok: 950, den: 1000, cons: 995, judged: 1000, sampN: 3, sampPass: 3}, rules, w.now)
	raw, _ := json.Marshal(g)
	mustExec(t, w, `INSERT INTO seller_grades(seller_id,grade,is_new,grade_day,metrics,computed_at,changed_at,formula_grade) VALUES ($1,2,false,$2,$3,$4,$4,2)`, w.seller, g.GradeDay, raw, w.now)
	a := call(t, w.h.listing, ctx, "/", params, nil)
	b := call(t, w.h.trustReport, ctx, "/", params, nil)
	c := call(t, w.h.sellers, ctx, "/", nil, nil)
	if a.Code != 200 || b.Code != 200 || c.Code != 200 {
		t.Fatalf("%d %d %d", a.Code, b.Code, c.Code)
	}
	s := c.Body["items"].([]any)[0].(map[string]any)
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"window_days":19,"success":{"n":1000,"ppm":950000},"metering":{"n":1000,"ppm":995000},"sampling":{"n":3,"ppm":1000000},"disputes":{"decided":8,"upheld":1}}`), &want); err != nil {
		t.Fatal(err)
	}
	for _, page := range []map[string]any{a.Body, b.Body, s} {
		if !reflect.DeepEqual(page["seller_record"], want) {
			t.Fatalf("wrong snapshot: %+v", page["seller_record"])
		}
	}
}
