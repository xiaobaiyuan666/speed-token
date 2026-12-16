package market

import (
	"context"
	"slices"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

func TestRecentQualityWindows(t *testing.T) {
	end := time.Now().UTC().Truncate(5 * time.Minute)
	now := end.Add(4 * time.Minute)
	d, _ := testfx.Deps(t, now)
	testfx.Partitions(t, d.DB, 2)
	testfx.Model(t, d.DB, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	seller := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	listing := func(name string) int64 {
		a := testfx.Asset(t, d.DB, seller, name, name+".example.com", false)
		id, _ := testfx.Listing(t, d.DB, a, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
		return id
	}
	a, b, c, other := listing("active"), listing("thin"), listing("idle"), listing("outside")
	for _, s := range []testfx.Stat{
		{Bucket: end.Add(-26*time.Hour - time.Second), Req: 500, Success: 500, TTFT: 9000},
		{Bucket: end.Add(-26 * time.Hour), Req: 30, Success: 30, TTFT: 1000},
		{Bucket: end.Add(-2*time.Hour - time.Second), Req: 70, Success: 70, TTFT: 500},
		{Bucket: end.Add(-2 * time.Hour), Req: 100, Success: 95, TTFT: 1149},
		{Bucket: end.Add(-time.Hour), Req: 102, Success: 92, E429: 5, ReversedN: 2, TTFT: 1150},
		{Bucket: end, Req: 600, E429: 600},
	} {
		testfx.Stats(t, d.DB, a, s)
	}
	testfx.Stats(t, d.DB, b, testfx.Stat{Bucket: end.Add(-time.Hour), Req: 49, Success: 45, E429: 3, TTFT: 700})
	testfx.Stats(t, d.DB, other, testfx.Stat{Bucket: end.Add(-time.Hour), Req: 100, E429: 100})
	// 只记录已计费、写出 200 后的服务异常。断开、内容拦截和未计费失败不重复计入。
	buyer := testfx.User(t, d.DB)
	for _, tc := range []struct {
		code         string
		disconnected bool
		state        int16
	}{
		{"upstream_error", false, enum.BillingCharged},
		{"upstream_error", true, enum.BillingCharged},
		{"content_blocked", false, enum.BillingCharged},
		{"upstream_error", false, enum.BillingFailed},
	} {
		id := testfx.UsageRecord(t, d.DB, testfx.Usage{UserID: buyer, SellerID: seller, ListingID: a, Model: "gpt-4o", At: end.Add(-time.Minute), BillingState: tc.state})
		if _, err := d.DB.Exec(context.Background(), `UPDATE usage_records SET is_stream=true, error_code=$2, client_disconnected=$3 WHERE id=$1`, id, tc.code, tc.disconnected); err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadRecentQuality(context.Background(), d.DB, []int64{a, b, c}, now, 50)
	if err != nil {
		t.Fatal(err)
	}
	r := got[a]
	if len(got) != 3 || got[other] != nil || r == nil || !r.Until.Equal(end) || r.Baseline.Requests != 100 || r.Baseline.TTFTMS == nil || *r.Baseline.TTFTMS != 650 || r.Previous.Requests != 100 || r.Previous.Failed != 5 || len(r.PreviousIssues) != 0 {
		t.Fatalf("wrong periods or scope: %+v", r)
	}
	if r.Current.Requests != 100 || r.Current.Limited != 5 || r.Current.Failed != 5 || r.Current.SuccessRatePPM == nil || *r.Current.SuccessRatePPM != 947368 || r.Current.Interrupted != 1 || r.Status != "attention" || !slices.Equal(r.Issues, []string{"interrupted", "failure", "throttle", "latency"}) {
		t.Fatalf("wrong diagnosis: %+v", r)
	}
	if thin := got[b]; thin == nil || thin.Current.Requests != 49 || thin.Current.Limited != 3 || thin.Current.Failed != 1 || thin.Current.SuccessRatePPM != nil || thin.Current.TTFTMS != nil || thin.Status != "quiet" || thin.Issues == nil {
		t.Fatalf("thin: %+v", thin)
	}
	if idle := got[c]; idle == nil || idle.Current.Requests != 0 || idle.Current.SuccessRatePPM != nil || idle.Status != "quiet" || idle.Issues == nil || idle.PreviousIssues == nil {
		t.Fatalf("idle: %+v", idle)
	}
}

func TestRecentQualityRecovery(t *testing.T) {
	base, slow, ok, bad := int64(1200), int64(1800), int64(1_000_000), int64(940_000)
	before := QualityPeriod{Requests: 60, TTFTMS: &slow, SuccessRatePPM: &bad, Limited: 3}
	for _, tc := range []struct {
		name, status string
		current      QualityPeriod
		issues       []string
	}{
		{"idle", "watch", QualityPeriod{}, nil},
		{"thin", "watch", QualityPeriod{Requests: 49}, nil},
		{"no latency data", "watch", QualityPeriod{Requests: 50, SuccessRatePPM: &ok}, nil},
		{"all throttled", "attention", QualityPeriod{Requests: 50, Limited: 50}, []string{"throttle"}},
		{"perfect success with 429s", "attention", QualityPeriod{Requests: 60, Limited: 3, SuccessRatePPM: &ok}, []string{"throttle"}},
		{"latency alone", "attention", QualityPeriod{Requests: 50, SuccessRatePPM: &ok, TTFTMS: &slow}, []string{"latency"}},
		{"enough new samples", "improved", QualityPeriod{Requests: 50, Limited: 2, SuccessRatePPM: &ok, TTFTMS: &base}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := RecentQuality{Baseline: QualityPeriod{Requests: 1000, TTFTMS: &base}, Previous: before, Current: tc.current}
			r.classify(50)
			if r.Status != tc.status || !slices.Equal(r.Issues, tc.issues) || len(r.PreviousIssues) != 3 {
				t.Fatalf("diagnosis: %+v", r)
			}
		})
	}
	if got := (QualityPeriod{Requests: 10, Limited: 1, TTFTMS: &slow}).issues(QualityPeriod{}, 1); len(got) > 0 {
		t.Fatalf("one 429 or missing baseline triggered: %v", got)
	}
}

func TestRecentQualityGuardrails(t *testing.T) {
	// 即使平台允许一个样本，单次 429 也不能作为之前限流已改善的证据。
	r := RecentQuality{Previous: QualityPeriod{Requests: 3, Limited: 3}, Current: QualityPeriod{Requests: 1, Limited: 1}}
	r.classify(1)
	if r.Status != "watch" {
		t.Fatalf("all limited: %+v", r)
	}
	// 较慢的线路必须同时越过相对和绝对阈值。
	base, slow := int64(2000), int64(2999)
	if issues := (QualityPeriod{Requests: 100, TTFTMS: &slow}).issues(QualityPeriod{Requests: 500, TTFTMS: &base}, 50); len(issues) != 0 {
		t.Fatalf("increase <50%%: %v", issues)
	}
}

func TestRecentQualityBatch(t *testing.T) {
	now := time.Now().UTC()
	d, _ := testfx.Deps(t, now)
	testfx.Model(t, d.DB, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	seller := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	listing := func(name string) int64 {
		id, _ := testfx.Listing(t, d.DB, testfx.Asset(t, d.DB, seller, name, name+".example.com", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
		return id
	}
	a, b, c := listing("first"), listing("second"), listing("empty")
	ctx := context.Background()
	if _, err := d.DB.Exec(ctx, `INSERT INTO listing_metrics(listing_id,time_window,sample_n,success_rate_ppm)
    VALUES ($1,3,55,900000),($1,2,49,800000),($2,2,50,995000)`, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DB.Exec(ctx, `INSERT INTO verification_reports(id,listing_id,trigger,verdict,finished_at)
    VALUES (81101,$1,1,2,$3),(81102,$1,1,1,$3),(81103,$2,1,2,$3)`, a, b, now); err != nil {
		t.Fatal(err)
	}
	ids := []int64{b, c, a}
	metrics, err := LoadWindowMetricsBatch(ctx, d.DB, ids, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 3 || len(metrics[a]) != 2 || len(metrics[b]) != 1 || metrics[c] == nil || len(metrics[c]) != 0 ||
		metrics[a][0].SuccessRatePPM != nil || metrics[a][1].SuccessRatePPM == nil || *metrics[a][1].SuccessRatePPM != 900000 ||
		metrics[b][0].SuccessRatePPM == nil || *metrics[b][0].SuccessRatePPM != 995000 {
		t.Fatalf("metrics: %v", metrics)
	}
	v, err := LoadVerifySummaries(ctx, d.DB, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 2 || v[c] != nil || v[a] == nil || v[b] == nil || v[a].Verdict != 1 || v[b].Verdict != 2 {
		t.Fatalf("verification: %v", v)
	}
}

func TestRecentQualityOngoing(t *testing.T) {
	ok, low, veryLow := int64(1_000_000), int64(900_000), int64(800_000)
	base, slow := int64(700), int64(1400)
	recent := RecentQuality{
		Previous: QualityPeriod{Requests: 100, Limited: 10, SuccessRatePPM: &low, TTFTMS: &slow, Streams: 70, Interrupted: 2},
		Current:  QualityPeriod{Requests: 200, Limited: 15, SuccessRatePPM: &veryLow, TTFTMS: &slow, Streams: 150, Interrupted: 3},
		Baseline: QualityPeriod{Requests: 400, TTFTMS: &base},
	}
	recent.classify(50)
	want := []OngoingIssue{
		{"interrupted", "easing"}, // 次数增加但比例下降
		{"failure", "worse"},
		{"throttle", "easing"},
		{"latency", "steady"},
	}
	if recent.Status != "attention" || !slices.Equal(recent.Ongoing, want) {
		t.Fatalf("ongoing: %+v", recent)
	}
	recent.Current = QualityPeriod{Requests: 200, SuccessRatePPM: &ok, TTFTMS: &base, Streams: 49, Interrupted: 1}
	recent.classify(50)
	if recent.Status != "attention" || len(recent.Ongoing) != 0 {
		t.Fatalf("low stream sample: %+v", recent)
	}
	recent.Current.Interrupted = 0
	recent.classify(50)
	if recent.Status != "watch" {
		t.Fatalf("unproven stream recovery: %+v", recent)
	}
	recent.Current.Streams = 50
	recent.classify(50)
	if recent.Status != "improved" {
		t.Fatalf("recovered: %+v", recent)
	}
	recent.Current = QualityPeriod{Requests: 80, TTFTMS: &base, SuccessRatePPM: &ok, Limited: 12}
	recent.Previous = QualityPeriod{Requests: 100, SuccessRatePPM: &low}
	recent.classify(50)
	if recent.Status != "attention" || len(recent.Ongoing) != 0 {
		t.Fatalf("different issue: %+v", recent)
	}
}

func TestRecentQualityEvidence(t *testing.T) {
	ctx := context.Background()
	end := time.Now().UTC().Truncate(5 * time.Minute)
	d, _ := testfx.Deps(t, end)
	testfx.Partitions(t, d.DB, 3)
	const model = "gpt-4o"
	testfx.Model(t, d.DB, model, "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	seller := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	buyer := testfx.User(t, d.DB)
	listing := func(name string) int64 {
		a := testfx.Asset(t, d.DB, seller, name, name+".example.com", false)
		id, _ := testfx.Listing(t, d.DB, a, testfx.ListingOpt{Model: model, PriceIn: 15_000_000, PriceOut: 75_000_000})
		return id
	}
	limited, client, gap, slow := listing("limited"), listing("client"), listing("gap"), listing("slow")
	bucket := end.Add(-15 * time.Minute)
	testfx.Stats(t, d.DB, limited, testfx.Stat{Bucket: bucket, Req: 100, Success: 0, E429: 99, TTFT: 3900})
	testfx.Stats(t, d.DB, client, testfx.Stat{Bucket: bucket, Req: 53, Success: 50, TTFT: 1100})
	testfx.Stats(t, d.DB, slow, testfx.Stat{Bucket: bucket, Req: 60, Success: 60})
	testfx.Stats(t, d.DB, slow, testfx.Stat{Bucket: bucket.Add(-5 * time.Minute), Req: 1, Success: 1, TTFT: 8000})
	testfx.Stats(t, d.DB, slow, testfx.Stat{Bucket: end.Add(-4 * time.Hour), Req: 200, Success: 200, TTFT: 600})
	for _, x := range []struct {
		status       int16
		code         string
		disconnected bool
	}{
		{499, "", false}, {502, "client_disconnected", false}, {502, "", true}, {400, "", true},
	} {
		id := testfx.UsageRecord(t, d.DB, testfx.Usage{UserID: buyer, SellerID: seller, ListingID: client, Model: model, At: bucket, BillingState: enum.BillingFailed, StatusCode: x.status})
		if _, err := d.DB.Exec(ctx, `UPDATE usage_records SET client_disconnected=$2,error_code=NULLIF($3,'') WHERE id=$1`, id, x.disconnected, x.code); err != nil {
			t.Fatal(err)
		}
	}
	id := testfx.UsageRecord(t, d.DB, testfx.Usage{UserID: buyer, SellerID: seller, ListingID: gap, Model: model, At: bucket})
	if _, err := d.DB.Exec(ctx, `UPDATE usage_records SET is_stream=true,error_code='upstream_error' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRecentQuality(ctx, d.DB, []int64{limited, client, gap, slow}, end, 50)
	if err != nil {
		t.Fatal(err)
	}
	if r := got[limited]; r.Current.SuccessRatePPM != nil || r.Current.TTFTMS != nil || r.Current.Failed != 1 || !slices.Equal(r.Issues, []string{"throttle"}) {
		t.Fatalf("unrepresentative success: %+v", r)
	}
	if r := got[client]; r.Status != "quiet" || r.Current.Failed != 0 || r.Current.Requests != 50 || r.Current.Disconnected != 3 || r.Current.SuccessRatePPM == nil || *r.Current.SuccessRatePPM != 1_000_000 {
		t.Fatalf("client side: %+v", r)
	}
	if r := got[gap]; r.Status != "attention" || r.Current.Requests != 0 || r.Current.Streams != 1 || r.Current.Interrupted != 1 || !slices.Equal(r.Issues, []string{"interrupted"}) {
		t.Fatalf("missing aggregate: %+v", r)
	}
	if r := got[slow]; r.Status != "quiet" || r.Current.TTFTMS != nil {
		t.Fatalf("one slow sample: %+v", r)
	}
}
