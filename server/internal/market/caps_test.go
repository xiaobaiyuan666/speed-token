package market

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/enum"
)

// 能力标记与「承诺 vs 实测」。
func TestBuildQuoteCaps(t *testing.T) {
	d := 800
	raw := caps.Raw{Tools: caps.Supported, Vision: caps.Unsupported, JSON: caps.Declared, DeclTools: true, TTFTP50MS: &d}
	m := int32(700)
	c := buildQuoteCaps(raw, &m, nil)
	if c.Capabilities.Tools != "supported" || c.Capabilities.Vision != "unsupported" || c.Capabilities.JSON != "declared" ||
		c.Promise.TTFTP50.Status != "met" || c.Promise.TTFTSource != "traffic" {
		t.Fatalf("%+v", c)
	}
	probe := int64(900)
	c = buildQuoteCaps(raw, nil, &probe)
	if c.Promise.TTFTP50.Status != "missed" || c.Promise.TTFTSource != "probe" {
		t.Fatalf("%+v", c)
	}
	c = buildQuoteCaps(caps.Raw{}, nil, nil)
	if c.Promise.TTFTP50.Status != "unknown" || c.Capabilities.Tools != "none" {
		t.Fatalf("%+v", c)
	}
}

func TestQuotesAndTrustCaps(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if _, err := w.d.DB.Exec(ctx, `UPDATE listings SET cap_tools = 2, cap_vision = 3, declared_tools = true, declared_ttft_p50_ms = 500,
		declared_context_len = 64000, caps_verified_at = now() WHERE id = $1`, w.lA); err != nil {
		t.Fatal(err)
	}
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.quotes, ctx, "/api/market/models/gpt-4o/quotes", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	found := false
	for _, it := range r.Body["items"].([]any) {
		q := it.(map[string]any)
		c := q["capabilities"].(map[string]any)
		if q["short_code"] == w.shA {
			found = true
			p := q["promise"].(map[string]any)
			if c["tools"] != "supported" || c["vision"] != "unsupported" || num(p["context_length"]) != 64000 ||
				num(p["ttft_p50_ms"].(map[string]any)["declared"]) != 500 {
				t.Fatalf("A caps %v promise %v", c, p)
			}
		} else if c["tools"] != "none" {
			t.Fatalf("other caps %v", c)
		}
	}
	if !found {
		t.Fatal("A missing")
	}
	// 可信报告：近 7 天首字 P50 900ms（样本充足）高于承诺 500ms → 偏差项
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, sample_n)
		VALUES ($1, $2, 990000, 900, 100000) ON CONFLICT (listing_id, time_window) DO UPDATE SET ttft_p50_ms = 900, sample_n = 100000`, w.lA, enum.Window7d); err != nil {
		t.Fatal(err)
	}
	rep, err := BuildTrustReport(ctx, w.d.DB, w.d.Settings, w.now, w.shA)
	if err != nil || rep == nil || rep.Caps == nil {
		t.Fatalf("report %v %v", rep, err)
	}
	if rep.Caps.Capabilities.Tools != "supported" || rep.Caps.Promise.TTFTP50.Status != "missed" || rep.Caps.Promise.TTFTSource != "traffic" {
		t.Fatalf("caps %+v", rep.Caps)
	}
	hit := false
	for _, dv := range rep.Deviations {
		if dv.Rule == RuleTTFTPromiseMissed {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("deviations %+v", rep.Deviations)
	}
}
