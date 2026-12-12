package verification

import (
	"context"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// ---- V8 能力实测与写回 ----

func TestJudgeCaps(t *testing.T) {
	ok := ProbeResult{OK: true, Status: 200}
	if v, _ := judgeTools(ProbeResult{OK: true, ToolArgs: []string{`{"city":"Paris"}`}}, true); v == nil || !*v {
		t.Fatal("tools pass")
	}
	if v, r := judgeTools(ProbeResult{OK: true, ToolArgs: []string{`not json`}}, true); v == nil || *v || r != ReasonFeature {
		t.Fatal("tools bad args")
	}
	if v, r := judgeTools(ok, false); v != nil || r != ReasonBudget {
		t.Fatal("budget → unknown")
	}
	if v, _ := judgeJSON(ProbeResult{OK: true, Text: "```json\n{\"ok\": true}\n```"}, true); v == nil || !*v {
		t.Fatal("json fenced")
	}
	if v, _ := judgeJSON(ProbeResult{OK: true, Text: "OK"}, true); v == nil || *v {
		t.Fatal("json plain text")
	}
	if v, _ := judgeVision(ProbeResult{OK: true, Text: "Red"}, true); v == nil || !*v {
		t.Fatal("vision pass")
	}
	if v, _ := judgeVision(ProbeResult{OK: true, Text: "Sorry, I cannot see images."}, true); v == nil || *v {
		t.Fatal("vision refusal")
	}
	// 400 参数不支持 → 不支持；5xx、通道不可用 → 不下结论
	if v, r := capFail(ProbeResult{Status: 400, Reason: ReasonBadResponse}); v == nil || *v || r != ReasonFeature {
		t.Fatal("400 unsupported")
	}
	if v, _ := capFail(ProbeResult{Status: 500, Reason: ReasonUpstream}); v != nil {
		t.Fatal("5xx unknown")
	}
	if v, r := capFail(ProbeResult{Status: 422, Reason: ReasonChannel}); v != nil || r != ReasonChannel {
		t.Fatal("channel unknown")
	}
	s := capsSummary([]CheckResult{{Code: CheckFeatures, Metrics: map[string]any{"tools": "pass", "vision": "fail", "json": "unknown"}}})
	if s != "实测：工具调用支持、图片输入不支持" {
		t.Fatal(s)
	}
}

// capProber 模拟上游缺某项能力：noTools 忽略 tools（不返回工具调用）、noVision 带图片时回 400、noJSON 不按 JSON 回答。
type capProber struct {
	fakeProber
	noTools, noVision, noJSON bool
	noForced                  bool // 不支持强制 tool_choice（Claude 5 系列：400，auto 照常调用工具）
	noResponses               bool // 上游不认 /v1/responses（404）
}

func hasImage(req ProbeRequest) bool {
	for _, m := range req.Messages {
		if _, ok := m.Content.([]any); ok {
			return true
		}
	}
	return false
}

func (p *capProber) Call(ctx context.Context, req ProbeRequest) ProbeResult {
	if p.noTools {
		req.Tools = nil
	}
	if p.noForced && len(req.Tools) > 0 {
		if m, ok := req.ToolChoice.(map[string]any); ok && (m["type"] == "tool" || m["type"] == "function") {
			return ProbeResult{Status: 400, Reason: ReasonBadResponse}
		}
	}
	if p.noResponses && req.Responses {
		return ProbeResult{Status: 404, Reason: ReasonBadResponse}
	}
	if p.noVision && hasImage(req) {
		return ProbeResult{Status: 400, Reason: ReasonBadResponse}
	}
	return p.fakeProber.Call(ctx, req)
}

func capsAnswer(noJSON bool) func(ProbeRequest) string {
	return func(req ProbeRequest) string {
		if !noJSON && req.ResponseFormat != nil {
			return `{"ok": true}`
		}
		if hasImage(req) {
			return "red"
		}
		return "OK"
	}
}

func capsOf(t *testing.T, f *fixture) (int16, int16, int16, bool) {
	t.Helper()
	var a, b, c int16
	var at bool
	if err := f.pool.QueryRow(context.Background(), `SELECT cap_tools, cap_vision, cap_json, caps_verified_at IS NOT NULL FROM listings WHERE id = $1`,
		f.listingID).Scan(&a, &b, &c, &at); err != nil {
		t.Fatal(err)
	}
	return a, b, c, at
}

func TestCapabilityDeclaredAndMeasured(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	run := func(t *testing.T, declTools, declVision, declJSON bool, p *capProber) (*fixture, *reportRow) {
		t.Helper()
		f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
		mustExec(t, pool, `UPDATE listings SET declared_tools = $2, declared_vision = $3, declared_json = $4,
			cap_tools = CASE WHEN $2 THEN 1 ELSE 0 END, cap_vision = CASE WHEN $3 THEN 1 ELSE 0 END, cap_json = CASE WHEN $4 THEN 1 ELSE 0 END
			WHERE id = $1`, f.listingID, declTools, declVision, declJSON)
		baselineForFake(t, pool, f.model, 0, 100000)
		p.fakeProber.prices = f.prices
		p.fakeProber.answer = capsAnswer(p.noJSON)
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
		return f, r
	}

	t.Run("declared all supported", func(t *testing.T) {
		f, r := run(t, true, true, true, &capProber{})
		if g := r.Items.Groups[GroupCapability]; g.Status != StPass || !strings.Contains(g.Summary, "工具调用支持") {
			t.Fatalf("capability %+v", g)
		}
		if a, b, c, at := capsOf(t, f); a != caps.Supported || b != caps.Supported || c != caps.Supported || !at {
			t.Fatalf("caps %d %d %d %v", a, b, c, at)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingPendingReview {
			t.Fatalf("status %d", st)
		}
	})

	t.Run("forced tool_choice rejected, auto works", func(t *testing.T) {
		f, r := run(t, true, true, true, &capProber{noForced: true})
		if g := r.Items.Groups[GroupCapability]; g.Status != StPass {
			t.Fatalf("强制 tool_choice 被拒时应改用 auto 再测: %+v", g)
		}
		if a, _, _, _ := capsOf(t, f); a != caps.Supported {
			t.Fatalf("tools %d", a)
		}
	})

	t.Run("undeclared unsupported only recorded", func(t *testing.T) {
		f, r := run(t, false, false, false, &capProber{noTools: true, noVision: true, noJSON: true})
		g := r.Items.Groups[GroupCapability]
		if g.Status != StPass || g.Checks[0].Status != StInfo {
			t.Fatalf("capability %+v", g)
		}
		if a, b, c, _ := capsOf(t, f); a != caps.Unsupported || b != caps.Unsupported || c != caps.Unsupported {
			t.Fatalf("caps %d %d %d", a, b, c)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingPendingReview {
			t.Fatalf("undeclared failures must not fail verification: status %d", st)
		}
	})

	t.Run("declared unsupported fails capability only", func(t *testing.T) {
		f, r := run(t, true, false, true, &capProber{noVision: true, noJSON: true})
		g := r.Items.Groups[GroupCapability]
		if g.Status != StFail || g.Reason != ReasonFeature || !strings.Contains(g.Summary, "JSON 模式") {
			t.Fatalf("capability %+v", g)
		}
		fd, _ := g.Checks[0].Metrics["failed_declared"].([]any)
		if len(fd) != 1 || fd[0] != caps.JSON {
			t.Fatalf("failed_declared %+v", g.Checks[0].Metrics)
		}
		// 其他组照常跑完
		for _, og := range []Group{GroupIdentity, GroupMetering} {
			if r.Items.Groups[og].Status != StPass {
				t.Fatalf("group %s = %s", og, r.Items.Groups[og].Status)
			}
		}
		if a, b, c, _ := capsOf(t, f); a != caps.Supported || b != caps.Unsupported || c != caps.Unsupported {
			t.Fatalf("caps %d %d %d", a, b, c)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingRejected {
			t.Fatalf("status %d", st)
		}
	})
}
