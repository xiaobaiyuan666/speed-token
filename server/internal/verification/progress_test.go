package verification

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 限速测试排在最后跑：在它跑完之前连通性组保持「检测中」，进度不提前到 7/7（界面走查：显示 7/7 后还要等约 30 秒）。
func TestRateLimitKeepsConnectRunning(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	var mu sync.Mutex
	type snap struct {
		status  Status
		summary string
		prog    Progress
	}
	var atStream, atRate *snap
	var reportID int64
	look := func() *snap {
		r, err := getReport(ctx, pool, reportID)
		if err != nil {
			t.Error(err)
			return nil
		}
		gs, prog := groupViews(r, false)
		for _, g := range gs {
			if g.Code == GroupConnect {
				return &snap{g.Status, g.Summary, prog}
			}
		}
		return nil
	}
	p := &fakeProber{prices: f.prices}
	p.answer = func(req ProbeRequest) string {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Stream && atStream == nil:
			atStream = look()
		case !req.Stream && req.MaxTokens == 1 && strings.Contains(promptText(req), "hi") && atStream != nil && atRate == nil:
			atRate = look()
		}
		return "OK"
	}
	s, _ := newTestService(t, pool, p)
	id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if err != nil {
		t.Fatal(err)
	}
	reportID = id
	runAll(t, s)
	if atStream == nil || atRate == nil {
		t.Fatalf("snapshots not taken: stream=%v rate=%v", atStream, atRate)
	}
	if atStream.status != StRunning || !strings.Contains(atStream.summary, "限速测试排在最后") || atStream.prog.Done >= atStream.prog.Total {
		t.Fatalf("during stream group: %+v", *atStream)
	}
	if atRate.status != StRunning || !strings.Contains(atRate.summary, "限速测试进行中") || atRate.prog.Done != atRate.prog.Total-1 {
		t.Fatalf("during rate limit: %+v", *atRate)
	}
	final := look()
	if final.status != StPass || final.prog.Done != final.prog.Total || strings.Contains(final.summary, "限速") && strings.Contains(final.summary, "进行中") {
		t.Fatalf("final: %+v", *final)
	}
}

// 卖家级验真与抽检时间线 GET /api/console/sell/verifications。
func TestSellerVerificationTimeline(t *testing.T) {
	pool := dbtest.New(t)
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	g := newFixture(t, pool, enum.ListingListed, nil, nil) // 另一个卖家
	mustExec(t, pool, `INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict, finished_at, created_at)
		VALUES ($1, $2, 1, 3, 1, 1, now(), now() - interval '2 hours'), ($3, $2, 2, 3, 3, 2, now(), now() - interval '1 hour'), ($4, $5, 2, 3, 3, 1, now(), now())`,
		ids.New(), f.listingID, ids.New(), ids.New(), g.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	a := &API{S: s}
	get := func(q string) (int, map[string]any) {
		w := serve(t, "GET /api/console/sell/verifications", a.listAllForSeller, "GET", "/api/console/sell/verifications"+q, nil, asUser(f.sellerID))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, out := get("")
	if code != 200 || out["total"].(float64) != 2 {
		t.Fatalf("all %d %v", code, out)
	}
	first := out["items"].([]any)[0].(map[string]any)
	if first["trigger"] != "sample" || first["model_code"] != f.model || first["asset_id"] != ids.Format(ids.Asset, f.assetID) || first["short_code"] == nil {
		t.Fatalf("row %v", first)
	}
	if _, ok := first["question_set_version"]; ok {
		t.Fatalf("seller view only: %v", first)
	}
	if _, out := get("?trigger=listing"); out["total"].(float64) != 1 {
		t.Fatalf("trigger %v", out)
	}
	if _, out := get("?verdict=fail&listing_id=" + ids.Format(ids.Listing, f.listingID)); out["total"].(float64) != 1 {
		t.Fatalf("verdict %v", out)
	}
	if _, out := get("?listing_id=" + ids.Format(ids.Listing, g.listingID)); out["total"].(float64) != 0 {
		t.Fatalf("others' listing must be filtered out %v", out)
	}
	if code, _ := get("?trigger=bogus"); code != 400 {
		t.Fatalf("bad trigger %d", code)
	}
}
