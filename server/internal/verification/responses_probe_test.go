package verification

import (
	"context"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// ---- 实测上游是否原生支持 Responses API ----

func TestJudgeResponses(t *testing.T) {
	cases := []struct {
		name string
		res  ProbeResult
		sent bool
		want *bool
	}{
		{"native", ProbeResult{OK: true, Status: 200, Object: "response"}, true, ptrBool(true)},
		{"2xx but chat shape", ProbeResult{OK: true, Status: 200, Object: "chat.completion"}, true, ptrBool(false)},
		{"404 not found", ProbeResult{Status: 404, Reason: ReasonBadResponse}, true, ptrBool(false)},
		{"400 rejected", ProbeResult{Status: 400, Reason: ReasonBadResponse}, true, ptrBool(false)},
		{"5xx unknown", ProbeResult{Status: 502, Reason: ReasonUpstream}, true, nil},
		{"429 unknown", ProbeResult{Status: 429, Reason: ReasonUpstream}, true, nil},
		{"timeout unknown", ProbeResult{Reason: ReasonTimeout}, true, nil},
		{"budget unknown", ProbeResult{Reason: ReasonBudget}, false, nil},
	}
	for _, c := range cases {
		v, _ := judgeResponses(c.res, c.sent)
		if (v == nil) != (c.want == nil) || (v != nil && *v != *c.want) {
			t.Errorf("%s: got %v want %v", c.name, v, c.want)
		}
	}
}

func ptrBool(b bool) *bool { return &b }

func TestParseResponsesBody(t *testing.T) {
	var res ProbeResult
	parseResponsesBody([]byte(`{"id":"resp_1","object":"response","model":"gpt-x","status":"completed",
		"output":[{"type":"reasoning"},{"type":"message","content":[{"type":"output_text","text":"ok"}]}],
		"usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":4}}}`), &res)
	if !res.OK || res.Object != "response" || res.Text != "ok" || res.FinishReason != "completed" {
		t.Fatalf("%+v", res)
	}
	// input_tokens 含缓存：换成 chat 外形后规范化为 未缓存 8 + 缓存读 4
	if !res.HasUsage || res.Usage.InputTokens != 8 || res.Usage.CacheReadTokens != 4 || res.Usage.OutputTokens != 3 {
		t.Fatalf("usage %+v", res.Usage)
	}
	var bad ProbeResult
	parseResponsesBody([]byte(`not json`), &bad)
	if bad.OK || bad.Reason != ReasonBadResponse {
		t.Fatalf("%+v", bad)
	}
	b := responsesBody(ProbeRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}, MaxTokens: 1})
	if b["input"] != "hi" || b["max_output_tokens"] != 16 || b["store"] != false {
		t.Fatalf("%+v", b)
	}
}

func capResponsesOf(t *testing.T, f *fixture) int16 {
	t.Helper()
	var v int16
	if err := f.pool.QueryRow(context.Background(), `SELECT cap_responses FROM listings WHERE id = $1`, f.listingID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// V8 实测：支持记 2、不支持记 3，都只记录、不影响验真结论；摘要写明
func TestResponsesMeasuredInVerification(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, no := range []bool{false, true} {
		f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
		baselineForFake(t, pool, f.model, 0, 100000)
		p := &capProber{noResponses: no}
		p.fakeProber.prices = f.prices
		p.fakeProber.answer = capsAnswer(false)
		s, _ := newTestService(t, pool, p)
		id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
		if err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		r, err := getReport(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		g := r.Items.Groups[GroupCapability]
		want, word := caps.Supported, "原生 Responses API 支持"
		if no {
			want, word = caps.Unsupported, "原生 Responses API 不支持"
		}
		if g.Status != StPass || !strings.Contains(g.Summary, word) {
			t.Fatalf("noResponses=%v capability %+v", no, g)
		}
		if v := capResponsesOf(t, f); v != want {
			t.Fatalf("noResponses=%v cap_responses %d", no, v)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingPendingReview {
			t.Fatalf("noResponses=%v status %d", no, st)
		}
	}
}

// 存量补测：在售没测过的测一次；6 小时内不重复；没测出（5xx）不改值；Anthropic 协议不测
func TestResponsesBackfill(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	fp := &fakeProber{prices: f.prices, status: 502}
	s, _ := newTestService(t, pool, fp)
	if n, err := s.ResponsesBackfill(ctx); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if v := capResponsesOf(t, f); v != caps.None {
		t.Fatalf("5xx must not conclude: %d", v)
	}
	if n, _ := s.ResponsesBackfill(ctx); n != 0 {
		t.Fatalf("retested within 6h: %d", n)
	}
	mustExec(t, pool, `UPDATE verification_probe_calls SET created_at = now() - interval '7 hours' WHERE listing_id = $1`, f.listingID)
	fp.status = 0
	if n, err := s.ResponsesBackfill(ctx); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if v := capResponsesOf(t, f); v != caps.Supported {
		t.Fatalf("cap_responses %d", v)
	}
	last := fp.calls[len(fp.calls)-1]
	if !last.Responses || last.Model != ids.Format(ids.Listing, f.listingID) {
		t.Fatalf("probe %+v", last)
	}
	if n, _ := s.ResponsesBackfill(ctx); n != 0 {
		t.Fatalf("already measured: %d", n)
	}
	f2 := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET protocol = $2 WHERE id = $1`, f2.listingID, enum.ProtocolAnthropic)
	if n, _ := s.ResponsesBackfill(ctx); n != 0 {
		t.Fatalf("anthropic listing probed: %d", n)
	}
}
