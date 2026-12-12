package verification

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

func TestValidateAddress(t *testing.T) {
	ctx := context.Background()
	pub := AddrPolicy{AllowedPorts: []int{443, 8443}, Resolver: publicResolver}
	cases := []struct {
		url    string
		pol    AddrPolicy
		reason string
	}{
		{"https://relay.example.com/v1", pub, ""},
		{"https://relay.example.com:8443", pub, ""},
		{"http://relay.example.com", pub, ReasonInvalidAddress},
		{"https://relay.example.com:8080", pub, ReasonInvalidAddress},
		{"https://user:pw@relay.example.com", pub, ReasonInvalidAddress},
		{"https://1.2.3.4", pub, ReasonInvalidAddress},
		{"https://[2001:4860::1]", pub, ReasonInvalidAddress},
		{"https://localhost", pub, ReasonInvalidAddress},
		{"https://relay.example.com/?x=1", pub, ReasonInvalidAddress},
		{"https://relay.example.com", AddrPolicy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("10.1.2.3")}}}, ReasonForbiddenIP},
		{"https://relay.example.com", AddrPolicy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("169.254.169.254")}}}, ReasonForbiddenIP},
		{"https://relay.example.com", AddrPolicy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("::ffff:93.184.216.34")}}}, ReasonForbiddenIP},
		{"https://relay.example.com", AddrPolicy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("100.64.1.1")}}}, ReasonForbiddenIP},
		{"https://relay.example.com", AddrPolicy{Resolver: publicResolver, PlatformIPs: ParsePlatformIPs("93.184.216.34, 1.1.1.1")}, ReasonForbiddenIP},
		{"https://relay.example.com", AddrPolicy{Resolver: stubResolver{}}, ReasonUnreachable},
		// 平台自己的域名（含子域名）按名字拒绝，不管解析到哪
		{"https://api.speedtoken.test/v1", AddrPolicy{Resolver: publicResolver, PlatformHosts: []string{"api.speedtoken.test"}}, ReasonForbiddenIP},
		{"https://x.api.speedtoken.test/v1", AddrPolicy{Resolver: publicResolver, PlatformHosts: []string{"api.speedtoken.test"}}, ReasonForbiddenIP},
		{"https://notapi.speedtoken.test/v1", AddrPolicy{Resolver: publicResolver, PlatformHosts: []string{"api.speedtoken.test"}}, ""},
	}
	for _, c := range cases {
		got := ValidateAddress(ctx, c.url, c.pol)
		if got.Reason != c.reason || got.OK != (c.reason == "") {
			t.Errorf("%s: got %+v, want reason %q", c.url, got, c.reason)
		}
	}
}

func TestQuestionPayload(t *testing.T) {
	ok := []struct {
		kind int16
		p    QuestionPayload
	}{
		{enum.QuestionTokenizer, QuestionPayload{Ref: "a", Prompt: "x"}},
		{enum.QuestionSet, QuestionPayload{Ref: "b", Prompt: "1+1?", Answer: "2"}},
		{enum.QuestionSet, QuestionPayload{Ref: "c", Prompt: "?", Answer: `^\d+$`, Match: "regex"}},
		{enum.QuestionCapability, QuestionPayload{Ref: "d", Prompt: "?", Feature: "tools"}},
	}
	for _, c := range ok {
		if err := c.p.validate(c.kind); err != nil {
			t.Errorf("%+v: %v", c.p, err)
		}
	}
	bad := []struct {
		kind int16
		p    QuestionPayload
	}{
		{enum.QuestionTokenizer, QuestionPayload{Prompt: "x"}},
		{enum.QuestionTokenizer, QuestionPayload{Ref: "a"}},
		{enum.QuestionSet, QuestionPayload{Ref: "b", Prompt: "?"}},
		{enum.QuestionSet, QuestionPayload{Ref: "c", Prompt: "?", Answer: "(", Match: "regex"}},
		{enum.QuestionSet, QuestionPayload{Ref: "c", Prompt: "?", Answer: "x", Match: "fuzzy"}},
		{enum.QuestionCapability, QuestionPayload{Ref: "d", Prompt: "?", Feature: "audio"}},
		{enum.QuestionMeter, QuestionPayload{Ref: "e", Prompt: "?", MaxTokens: 99999}},
	}
	for _, c := range bad {
		if err := c.p.validate(c.kind); err == nil {
			t.Errorf("%+v: expected error", c.p)
		}
	}
	q := QuestionPayload{Answer: "391"}
	if !q.correct("The answer is 391.") || q.correct("390") {
		t.Fatal("contains")
	}
	q = QuestionPayload{Answer: "yes", Match: "exact"}
	if !q.correct(" Yes ") || q.correct("yes, indeed") {
		t.Fatal("exact")
	}
}

func TestEstimateTokens(t *testing.T) {
	if EstimateTokens("") != 0 || EstimateTokens("a") != 1 {
		t.Fatal("small")
	}
	if n := EstimateTokens(strings.Repeat("abcd", 100)); n != 100 {
		t.Fatalf("ascii %d", n)
	}
	if n := EstimateTokens("你好世界你好世界你好"); n < 6 || n > 8 {
		t.Fatalf("cjk %d", n)
	}
}

func TestBankPickPrefersFresh(t *testing.T) {
	b := &Bank{ByKind: map[int16][]Question{}}
	for _, p := range builtin[enum.QuestionSet] {
		b.ByKind[enum.QuestionSet] = append(b.ByKind[enum.QuestionSet], Question{QuestionPayload: p})
	}
	ex := map[string]bool{"qs-arith-1": true, "qs-logic-1": true}
	got := b.pick(enum.QuestionSet, 1, ex)
	if len(got) != 1 || got[0].Ref != "qs-str-1" {
		t.Fatalf("got %+v", got)
	}
	if len(b.pick(enum.QuestionSet, 10, ex)) != 3 {
		t.Fatal("all")
	}
}

func TestScopeChecks(t *testing.T) {
	full := scopeChecks(ScopeFull, false, false)
	if len(groupsOf(full)) != 7 {
		t.Fatalf("full groups %v", groupsOf(full))
	}
	off := scopeChecks(ScopeFull, true, false)
	for _, c := range off {
		if identityChecks[c] && c != CheckTokenizer {
			t.Fatalf("official keeps %s", c)
		}
	}
	quick := scopeChecks(ScopeQuick, false, false)
	for _, c := range quick {
		if identityChecks[c] || c == CheckMeter {
			t.Fatalf("quick has %s", c)
		}
	}
	if ot := scopeChecks(ScopeOfficialToken, true, false); len(ot) != 1 || ot[0] != CheckTokenizer {
		t.Fatalf("official tokenizer %v", ot)
	}
	if !containsStr(scopeChecks(ScopeIdentity, false, true), CheckLongCtx) || containsStr(scopeChecks(ScopeIdentity, false, false), CheckLongCtx) {
		t.Fatal("weekly long context")
	}
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestOverReported(t *testing.T) {
	cases := []struct {
		up, ref, tol, floor int64
		over                bool
	}{
		{105, 100, 50_000, 50, false},  // 5%，不超
		{300, 100, 50_000, 50, true},   // 3 倍
		{60, 20, 50_000, 50, false},    // 短请求：差 40 < 50
		{1100, 1000, 50_000, 50, true}, // 10% 且差 100
		{90, 100, 50_000, 50, false},   // 少报不纠正
	}
	for _, c := range cases {
		if got, _ := overReported(c.up, c.ref, c.tol, c.floor); got != c.over {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

func TestDecideEffect(t *testing.T) {
	sys, seller := int16(enum.ActorSystem), int16(enum.ActorUser)
	listing := &reportRow{Trigger: enum.TriggerListing, Scope: ScopeFull, RequestedByType: seller}
	sample := &reportRow{Trigger: enum.TriggerSample, Scope: ScopeIdentity, RequestedByType: sys}
	meter := &reportRow{Trigger: enum.TriggerSample, Scope: ScopeMeter, RequestedByType: sys}
	manual := &reportRow{Trigger: enum.TriggerManual, Scope: ScopeFull, RequestedByType: seller}
	change := &reportRow{Trigger: enum.TriggerChange, Scope: ScopeQuick, RequestedByType: seller}

	e := decideEffect(listing, enum.ListingVerifying, "", 0, enum.VerdictFail, false, nil, false)
	if e.NewStatus != enum.ListingRejected {
		t.Fatalf("verifying fail: %+v", e)
	}
	e = decideEffect(listing, enum.ListingVerifying, "", 0, enum.VerdictPass, false, nil, false)
	if e.NewStatus != enum.ListingPendingReview || e.VerifyStatus != enum.VerifyVerified || !e.LastVerified {
		t.Fatalf("verifying pass: %+v", e)
	}
	e = decideEffect(listing, enum.ListingVerifying, "", 0, enum.VerdictGray, true, nil, false)
	if e.NewStatus != enum.ListingPendingReview || e.VerifyStatus != enum.VerifyRechecking || e.LastVerified {
		t.Fatalf("verifying gray: %+v", e)
	}
	// 抽检首轮灰区 → 加测；加测仍灰区 → 暂停 fingerprint
	e = decideEffect(sample, enum.ListingListed, "", 0, enum.VerdictGray, true, nil, false)
	if !e.Retest || e.Pause != "" || e.VerifyStatus != enum.VerifyRechecking {
		t.Fatalf("sample gray: %+v", e)
	}
	e = decideEffect(sample, enum.ListingListed, "", 0, enum.VerdictGray, true, nil, true)
	if e.Pause != enum.PauseFingerprint || e.Retest {
		t.Fatalf("sample gray twice: %+v", e)
	}
	// 计量抽检 V4 超限 → reconcile；V12 → reconcile
	e = decideEffect(meter, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckMeter, ReasonUsageInflated}}, false)
	if e.Pause != enum.PauseReconcile {
		t.Fatalf("meter: %+v", e)
	}
	e = decideEffect(meter, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckRespID, ReasonDuplicateID}}, false)
	if e.Pause != enum.PauseReconcile {
		t.Fatalf("id: %+v", e)
	}
	// 抽检里一次性的上游 500 不暂停；卖家申请的全量复验 500 → unavailable；401 → upstream_auth
	e = decideEffect(meter, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckNonStream, ReasonUpstream}}, false)
	if e.Pause != "" {
		t.Fatalf("sample 500: %+v", e)
	}
	e = decideEffect(manual, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckNonStream, ReasonUpstream}}, false)
	if e.Pause != enum.PauseUnavailable {
		t.Fatalf("manual 500: %+v", e)
	}
	e = decideEffect(meter, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckNonStream, ReasonAuth}}, false)
	if e.Pause != enum.PauseUpstreamAuth {
		t.Fatalf("401: %+v", e)
	}
	e = decideEffect(manual, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckAddress, ReasonForbiddenIP}}, false)
	if e.Pause != enum.PauseAddress {
		t.Fatalf("address: %+v", e)
	}
	// 功能声明失败：不暂停，只告警
	e = decideEffect(manual, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckFeatures, ReasonFeature}}, false)
	if e.Pause != "" || e.Risk == "" {
		t.Fatalf("feature: %+v", e)
	}
	// 系统暂停（连通类）重新验真通过 → 自动恢复；指纹暂停 → 仍需运营解除；系统自己的抽检不自动恢复
	e = decideEffect(manual, enum.ListingPaused, enum.PauseUnavailable, enum.PausedBySystem, enum.VerdictPass, false, nil, false)
	if !e.Resume {
		t.Fatalf("resume: %+v", e)
	}
	e = decideEffect(manual, enum.ListingPaused, enum.PauseFingerprint, enum.PausedBySystem, enum.VerdictPass, false, nil, false)
	if e.Resume {
		t.Fatalf("fingerprint resume: %+v", e)
	}
	e = decideEffect(manual, enum.ListingPaused, enum.PauseOperator, enum.PausedByOperator, enum.VerdictPass, false, nil, false)
	if e.Resume {
		t.Fatalf("operator resume: %+v", e)
	}
	// 变更验真不改挂牌
	e = decideEffect(change, enum.ListingListed, "", 0, enum.VerdictFail, false, []failure{{CheckNonStream, ReasonAuth}}, false)
	if e.Pause != "" || e.NewStatus != 0 || e.VerifyStatus != -1 {
		t.Fatalf("change: %+v", e)
	}
}

func TestSuspicionAndGroupStatus(t *testing.T) {
	cs := []CheckResult{{Code: CheckTokenizer, Status: StGray}, {Code: CheckSpeed, Status: StGray}, {Code: CheckQuestions, Status: StPass}}
	if s := suspicion(cs, defaultParams().FingerprintWeights); s != 50 {
		t.Fatalf("score %d", s)
	}
	if st, _ := groupStatus(cs); st != StGray {
		t.Fatal("gray")
	}
	if st, r := groupStatus([]CheckResult{{Status: StPass}, {Status: StFail, Reason: ReasonTTFT}}); st != StFail || r != ReasonTTFT {
		t.Fatal("fail")
	}
	if st, _ := groupStatus([]CheckResult{{Status: StSkipped, Reason: ReasonNotDeclared}}); st != StSkipped {
		t.Fatal("skipped")
	}
	if st, _ := groupStatus([]CheckResult{{Status: StInfo}}); st != StPass {
		t.Fatal("info")
	}
}

func TestDueScope(t *testing.T) {
	p := defaultParams()
	now := time.Now()
	recent := now.Add(-time.Minute)
	old := now.Add(-40 * 24 * time.Hour)
	c := sampleCand{listedAt: old, lastFull: &recent, lastIdentity: &recent, lastMeter: &recent}
	if s, _ := dueScope(c, p, now); s != 0 {
		t.Fatalf("nothing due: %v", s)
	}
	c.lastFull = &old
	if s, _ := dueScope(c, p, now); s != ScopeFull {
		t.Fatal("full")
	}
	c.lastFull = &recent
	h13 := now.Add(-13 * time.Hour)
	c.lastIdentity = &h13
	if s, nb := dueScope(c, p, now); s != ScopeIdentity || nb.Before(now) {
		t.Fatal("identity")
	}
	// 低价观察期：每 2 小时
	h3 := now.Add(-3 * time.Hour)
	c = sampleCand{listedAt: now.Add(-24 * time.Hour), lastFull: &recent, lastIdentity: &h3, lastMeter: &recent, lowPrice: true}
	if s, _ := dueScope(c, p, now); s != ScopeIdentity {
		t.Fatal("low price watch")
	}
	c.lowPrice = false
	if s, _ := dueScope(c, p, now); s != 0 {
		t.Fatal("not low price")
	}
	d25 := now.Add(-25 * time.Hour)
	c.lastMeter = &d25
	if s, _ := dueScope(c, p, now); s != ScopeMeter {
		t.Fatal("meter")
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]string{
		fmt.Sprint(400, "Invalid model name passed in model=__verify__/lst_x"): ReasonChannel,
		fmt.Sprint(401, ""):                       ReasonAuth,
		fmt.Sprint(402, ""):                       ReasonPayment,
		fmt.Sprint(404, ""):                       ReasonModelNotFound,
		fmt.Sprint(429, ""):                       ReasonRateLimited,
		fmt.Sprint(500, "Connection error"):       ReasonUnreachable,
		fmt.Sprint(500, "Request timed out"):      ReasonTimeout,
		fmt.Sprint(500, "SSL certificate verify"): ReasonTLS,
		fmt.Sprint(500, "boom"):                   ReasonUpstream,
		fmt.Sprint(400, "bad param"):              ReasonBadResponse,
		// 经卖家出站代理（egress 反代 502，LiteLLM 原样带出正文）
		fmt.Sprint(502, "litellm.BadGatewayError: BadGatewayError: OpenAIException - egress: proxy_auth_failed"): ReasonProxyAuth,
		fmt.Sprint(502, "litellm.BadGatewayError: BadGatewayError: OpenAIException - egress: proxy_unreachable"): ReasonProxyUnreachable,
		fmt.Sprint(502, "OpenAIException - egress: proxy_unavailable"):                                           ReasonProxyUnreachable,
		fmt.Sprint(502, "OpenAIException - egress: proxy_refused"):                                               ReasonProxyRefused,
		fmt.Sprint(502, "OpenAIException - egress: upstream_tls_failed"):                                         ReasonTLS,
	}
	for in, want := range cases {
		var st int
		var msg string
		fmt.Sscanf(in[:3], "%d", &st)
		msg = in[3:]
		if got := classify(st, "", msg); got != want {
			t.Errorf("%d %q: got %s want %s", st, msg, got, want)
		}
	}
	if classify(422, "budget_exceeded", "") != ReasonChannel {
		t.Fatal("budget")
	}
}

// TestEngineProber 用假引擎验证请求形态（验真 Key、call id、include_usage）与响应解析（非流式、chat 流、messages 流、错误）。
func TestEngineProber(t *testing.T) {
	var lastAuth, lastCallID string
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth, lastCallID = r.Header.Get("Authorization"), r.Header.Get(engine.HeaderCallID)
		b, _ := io.ReadAll(r.Body)
		lastBody = map[string]any{}
		_ = json.Unmarshal(b, &lastBody)
		model, _ := lastBody["model"].(string)
		stream, _ := lastBody["stream"].(bool)
		switch {
		case strings.HasSuffix(model, "+e500"):
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream SECRET detail","type":"server_error"}}`))
		case r.URL.Path == "/v1/messages" && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case stream:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"O\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"K\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":2,\"total_tokens\":14}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.Header().Set(engine.HeaderResponseCost, "0.000034")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2}}`))
		}
	}))
	defer srv.Close()
	p := NewEngineProber(srv.URL, "sk-st-verify")
	ctx := context.Background()

	res := p.Call(ctx, ProbeRequest{Model: "__verify__/lst_x", Messages: []Message{{Role: "user", Content: "hi"}}, MaxTokens: 4})
	if !res.OK || res.Text != "OK" || res.RespID != "chatcmpl-1" || !res.HasUsage || res.Usage.InputTokens != 12 || !res.HasCost || res.EngineCost != 34 {
		t.Fatalf("non-stream: %+v", res)
	}
	if lastAuth != "Bearer sk-st-verify" || lastCallID != res.CallID || !strings.HasPrefix(lastCallID, "req_") {
		t.Fatalf("headers %q %q", lastAuth, lastCallID)
	}
	res = p.Call(ctx, ProbeRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}, Stream: true})
	if !res.OK || !res.Done || res.Text != "OK" || res.Chunks != 3 || !res.HasUsage || res.Usage.OutputTokens != 2 || res.FinishReason != "stop" {
		t.Fatalf("stream: %+v", res)
	}
	if so, ok := lastBody["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
		t.Fatalf("include_usage missing: %v", lastBody)
	}
	res = p.Call(ctx, ProbeRequest{Model: "m", Protocol: enum.ProtocolAnthropic, Messages: []Message{{Role: "user", Content: "hi"}}, Stream: true})
	if !res.OK || !res.Done || res.Text != "Hi" || res.RespID != "msg_1" || res.Usage.OutputTokens != 5 || res.Usage.InputTokens != 10 || res.FinishReason != "end_turn" {
		t.Fatalf("messages stream: %+v", res)
	}
	res = p.Call(ctx, ProbeRequest{Model: "m+e500", Messages: []Message{{Role: "user", Content: "hi"}}})
	if res.OK || res.Reason != ReasonUpstream || res.Status != 500 {
		t.Fatalf("error: %+v", res)
	}
	if strings.Contains(ReasonText(res.Reason), "SECRET") {
		t.Fatal("upstream text leaked")
	}
	// 没有内部验真 Key：平台侧原因
	if r := NewEngineProber(srv.URL, "").Call(ctx, ProbeRequest{Model: "m"}); r.Reason != ReasonChannel {
		t.Fatalf("no key: %+v", r)
	}
}

func TestSellerViewHidesRawData(t *testing.T) {
	it := newItems(groupsOf(scopeChecks(ScopeFull, false, false)), false)
	it.Groups[GroupIdentity].Status = StGray
	it.Groups[GroupIdentity].Checks = []CheckResult{{Code: CheckQuestions, Status: StGray, Metrics: map[string]any{"score_ppm": 1},
		Detail: []map[string]any{{"ref": "qs-secret", "actual_excerpt": "x"}}}}
	it.Groups[GroupMetering].Checks = []CheckResult{{Code: CheckMeter, Status: StPass, Metrics: map[string]any{"in_deviation_ppm": 4000, "baselined_samples": 5}}}
	v := enum.VerdictGray
	r := &reportRow{ID: 1, ListingID: 2, Trigger: enum.TriggerListing, Scope: ScopeFull, State: StateFinished, Verdict: &v, Items: *it}
	b, err := json.Marshal(sellerView(r))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, leak := range []string{"qs-secret", "score_ppm", "actual_excerpt", "baselined_samples", "\"checks\"", "\"detail\""} {
		if strings.Contains(s, leak) {
			t.Errorf("seller view leaks %s: %s", leak, s)
		}
	}
	if !strings.Contains(s, "in_deviation_ppm") || !strings.Contains(s, `"verdict":"gray"`) || !strings.Contains(s, `"state":"finished"`) {
		t.Fatalf("seller view missing fields: %s", s)
	}
	ab, _ := json.Marshal(adminView(r, nil))
	if !strings.Contains(string(ab), "qs-secret") {
		t.Fatal("admin view should include raw data")
	}
}
