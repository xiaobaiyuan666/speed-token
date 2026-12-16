package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 真实调用、预检和回执使用同一组挂牌，检测过程本身不能产生调用或计量。
func TestSupplyCooldownRecovery(t *testing.T) {
	w := newWorld(t)
	const model = "m-cool"
	events := map[string]float64{"open": 1, "trial": 2, "bypass": 3, "reopen": 2, "recovered": 1}
	for action, delta := range events {
		events[action] = delta + testutil.ToFloat64(lineCooldownEvents.WithLabelValues(action))
	}
	bad := w.simpleModel(model, "e500")
	good := w.listing(listingSpec{Model: model, Seller: w.user(), Tier: enum.TierFallback})
	w.fe.add(model, good, "ok")
	uid, key, kid := w.buyerKey(rich, keySpec{})
	cookies, _ := w.session(uid)
	advance := func(d time.Duration) {
		now := w.g.now().Add(d)
		w.g.setNow(func() time.Time { return now })
	}
	advance(time.Second)
	call := func(name string, want int, first string, attempts int) {
		t.Helper()
		n := len(w.fe.requests())
		r := w.do("POST", "/v1/chat/completions", chatBody(name, nil), bearer(key))
		got := w.fe.requests()[n:]
		if r.Status != want || len(got) != attempts || got[0].Model != first {
			t.Fatalf("status=%d attempts=%v wanted %d first=%s", r.Status, w.fe.models()[n:], attempts, first)
		}
		if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != attempts {
			t.Fatalf("meters %d", len(ms))
		}
	}
	preview := func(want int) {
		t.Helper()
		n := len(w.fe.requests())
		r := w.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/route-preview?model="+model+"&call_type=chat", nil, cookies, "")
		var out routeSummary
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &out) != nil || out.Listings != want || out.Sellers != want || out.Cooling != 2-want || n != len(w.fe.requests()) {
			t.Fatal(r.Status, r.Body)
		}
	}
	for range 3 {
		call(model, 502, model, 1)
	}
	call(model, 200, good.Ext, 1)
	preview(1)
	call(model+"@"+bad.Short, 502, bad.Ext, 1)
	w.setRoutes(kid, model, "none", rt{bad, 1, 1})
	call(model, 502, bad.Ext, 1)
	w.exec(`UPDATE api_keys SET custom_routes='[]' WHERE id=$1`, kid)
	advance(30 * time.Second)
	// 预检不占恢复名额。正常选路会挑选原优先层，首轮尚未产出时沿用原重试。
	preview(2)
	preview(2)
	call(model, 200, bad.Ext, 2)
	advance(59 * time.Second)
	call(model, 200, good.Ext, 1)
	w.fe.mu.Lock()
	w.fe.behavior[bad.Ext] = "ok"
	w.fe.mu.Unlock()
	advance(time.Second)
	call(model, 200, bad.Ext, 1)
	call(model, 200, model, 1)
	w.fe.mu.Lock()
	w.fe.behavior[bad.Ext] = "e500"
	w.fe.mu.Unlock()
	call(model, 502, model, 1)
	advance(119 * time.Second)
	call(model, 200, good.Ext, 1)
	for action, want := range events {
		if got := testutil.ToFloat64(lineCooldownEvents.WithLabelValues(action)); got != want {
			t.Errorf("metrics %s %v want %v", action, got, want)
		}
	}
	// 冷却不能把站内仅有的合规供给同时移除，也不能绕过实时停用。
	w.exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason) VALUES ($1,$2,$3,'test')`, ids.New(), enum.BlockListing, good.ID)
	call(model, 502, bad.Ext, 1)
}

func TestSupplyCooldownStreamIsolation(t *testing.T) {
	w := newWorld(t)
	const model = "m-cool-stream"
	bad := w.simpleModel(model, "early-eof")
	good := w.listing(listingSpec{Model: model, Seller: w.user(), Tier: enum.TierFallback})
	w.fe.add(model, good, "ok")
	uid, key, kid := w.buyerKey(rich, keySpec{})
	for i := 0; i < 4; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody(model, map[string]any{"stream": true}), bearer(key))
		if r.Status != 200 || len(w.fe.requests()) != i+1 || strings.Contains(r.Body, "upstream_error") != (i < 3) {
			t.Fatalf("attempt %d %d %.124s", i, r.Status, r.Body)
		}
	}
	if w.fe.last().Model != good.Ext {
		t.Fatal(w.fe.models())
	}
	cookies, _ := w.session(uid)
	base := "/api/console/buy/keys/" + ids.Format(ids.APIKey, kid) + "/route-preview?model=" + model
	for _, tc := range []struct {
		query             string
		want              int
		listings, cooling int
		pin               bool
	}{
		{"&call_type=chat&stream=1", 200, 1, 1, false},
		{"&call_type=chat", 200, 2, 0, false},
		{"@" + bad.Short + "&call_type=chat&stream=1", 200, 1, 0, true},
		{"@" + bad.Short + "&call_type=chat&stream=1&fallback=smart", 200, 1, 0, true},
		{"&call_type=chat&stream=0", 400, 0, 0, false},
		{"&call_type=chat&stream=1&stream=1", 400, 0, 0, false},
		{"&call_type=embeddings&stream=1", 400, 0, 0, false},
	} {
		r := w.console("GET", base+tc.query, nil, cookies, "")
		var v routeSummary
		if r.Status != tc.want || tc.want == 200 && (json.Unmarshal([]byte(r.Body), &v) != nil || v.Listings != tc.listings || v.Cooling != tc.cooling || v.PinnedCooling != tc.pin) {
			t.Fatal(tc.query, r.Status, r.Body)
		}
	}
	if len(w.fe.requests()) != 4 {
		t.Fatal(w.fe.models())
	}
	// 同挂牌的非流式未发生故障，保持原路由。
	r := w.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(key))
	if r.Status != 200 || w.listingOf(r) != bad.Short {
		t.Fatalf("non-stream %d %s", r.Status, w.listingOf(r))
	}
}

func TestSupplyCooldownConcurrentTrial(t *testing.T) {
	g := &Gateway{tMax: time.Minute}
	x := exchange{g: g, ct: enum.CallChat}
	a, b := &Listing{ID: 11}, &Listing{ID: 12}
	newPlan := func() *plan {
		return &plan{cands: []*Listing{a, b}, prices: []*Listing{a, b}, sorted: true, sticky: a, tried: map[int64]bool{}}
	}
	now := time.Unix(1_800_000_000, 0)
	g.setNow(func() time.Time { return now })
	// 多个同时在途的请求按开始时的代次回写。旧成功不能清除刚刚命中的限流。
	first := x.selectLine(newPlan(), nil)
	late := x.selectLine(newPlan(), nil)
	mark := func(tg target, code string, status int) {
		g.observeLine(tg, &Meter{ListingID: tg.listing.ID, CallType: x.ct, StatusCode: status, ErrorCode: code, EndedAt: now})
	}
	mark(first, "rate_limit_exceeded", 429)
	mark(late, "", 200)
	if got := x.selectLine(newPlan(), nil); got.listing != b {
		t.Fatal("sticky overrode cooldown")
	}
	now = now.Add(lineCooldown)
	const n = 64
	out := make(chan target, n)
	for range n {
		go func() { out <- x.selectLine(newPlan(), nil) }()
	}
	var trial target
	for range n {
		got := <-out
		if got.trial {
			if trial.trial || got.listing != a {
				t.Fatal("trial admitted twice")
			}
			trial = got
		} else if got.listing != b {
			t.Fatal("concurrent calls hit recovering route")
		}
	}
	if !trial.trial {
		t.Fatal("no trial")
	}
	// 客户端放弃不算恢复或故障。下一次合规请求立即重试，超时失联也有兜底。
	mark(trial, "client_disconnected", 499)
	orphan := x.selectLine(newPlan(), nil)
	if !orphan.trial {
		t.Fatal("cancelled trial held lease")
	}
	now = now.Add(g.tMax)
	next := x.selectLine(newPlan(), nil)
	if !next.trial {
		t.Fatal("expired lease held")
	}
	mark(next, "", 200)
	mark(orphan, "upstream_error", 502)
	if got := x.selectLine(newPlan(), nil); got.listing != a || got.trial {
		t.Fatal("stale failure overrode recovery")
	}
}

func TestSupplyCooldownBounds(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	g := &Gateway{}
	g.setNow(func() time.Time { return now })
	x := exchange{g: g, ct: enum.CallChat}
	a, b := &Listing{ID: 1}, &Listing{ID: 2}
	planFor := func(c ...*Listing) *plan { return &plan{cands: c, prices: c, sorted: true, tried: map[int64]bool{}} }
	mark := func(tg target, code string) {
		g.observeLine(tg, &Meter{ListingID: tg.listing.ID, CallType: x.ct, StatusCode: 200, ErrorCode: code, EndedAt: now})
	}
	for _, delay := range []int{30, 60, 120, 240, 300, 300} {
		hit := x.selectLine(planFor(a, b), nil)
		if hit.listing != a {
			t.Fatal("expected first line", delay)
		}
		mark(hit, "rate_limit_exceeded")
		// 自定义、唯一或全部冷却时走原方案。保留原价格上限、候选范围。
		for _, p := range []*plan{planFor(a), planFor(a, b)} {
			p.custom = len(p.cands) > 1
			var summary routeSummary
			x.selectLine(p, &summary)
			if summary.CoolingKept != 1 || summary.Cooling != 0 || x.selectLine(p, nil).listing != a {
				t.Fatal(summary)
			}
		}
		now = now.Add(time.Duration(delay)*time.Second - time.Millisecond)
		p := planFor(a, b)
		if got := x.selectLine(p, nil); got.listing != b || len(p.prices) != 2 || len(p.cands) != 1 {
			t.Fatal("incorrect cooldown", delay)
		}
		now = now.Add(time.Millisecond)
	}
	hit := x.selectLine(planFor(a, b), nil)
	mark(hit, "")
	now = now.Add(lineProbation)
	mark(x.selectLine(planFor(a, b), nil), "upstream_error")
	if x.selectLine(planFor(a, b), nil).listing != a {
		t.Fatal("retained old failure after probation")
	}
	for _, l := range []*Listing{a, b} {
		mark(x.selectLine(planFor(l), nil), "rate_limit_exceeded")
	}
	var summary routeSummary
	p := planFor(a, b)
	x.selectLine(p, &summary)
	if summary.CoolingKept != 2 || summary.Cooling != 0 || x.selectLine(p, nil).listing != a {
		t.Fatal(summary)
	}
	now = now.Add(lineIdleExpiry + lineMaxCooldown)
	if got := x.selectLine(planFor(a, b), nil); got.trial || len(g.lines.states) > 0 {
		t.Fatal("idle state not removed")
	}
}

func TestSupplyCooldownSignals(t *testing.T) {
	g := &Gateway{}
	h := &g.lines
	now := time.Unix(1_800_000_000, 0)
	for _, m := range []Meter{
		{ErrorCode: "client_disconnected", StatusCode: 499},
		{ErrorCode: "upstream_error", ClientDisconnect: true, StatusCode: 200},
		{ErrorCode: "upstream_error", SafetyBlocked: SafetyOutput, StatusCode: 200},
		{ErrorCode: "content_check_unavailable", StatusCode: 503},
		{ErrorCode: "content_blocked", StatusCode: 200},
		{ErrorCode: "upstream_error", GroupFailed: true, FallbackListingID: 1},
		{ErrorCode: "invalid_request", StatusCode: 400},
		{ErrorCode: "invalid_api_key", StatusCode: 401},
		{ErrorCode: "insufficient_balance", StatusCode: 402},
	} {
		m.ListingID = 1
		m.EndedAt = now
		for range 4 {
			g.observeLine(target{}, &m)
		}
		if len(h.states) != 0 {
			t.Fatal(m.ErrorCode)
		}
	}
	m := &Meter{ListingID: 1, CallType: enum.CallChat, ErrorCode: "upstream_error", StatusCode: 502, EndedAt: now}
	g.observeLine(target{}, m)
	g.observeLine(target{}, m)
	m.EndedAt = now.Add(lineFailureWindow)
	g.observeLine(target{}, m)
	if s := h.states[lineKey{id: 1, callType: m.CallType}]; s.failures != 1 || !s.until.IsZero() {
		t.Fatal(s)
	}
	m.ErrorCode = ""
	m.StatusCode = 200
	g.observeLine(target{}, m)
	if len(h.states) != 0 {
		t.Fatal("success didn't clear failures")
	}
	m.ErrorCode = "upstream_error"
	m.StatusCode = 502
	for i := 1; i <= lineStateLimit+2; i++ {
		m.ListingID = int64(i)
		g.observeLine(target{}, m)
	}
	if len(h.states) != lineStateLimit {
		t.Fatal(len(h.states))
	}
	m.EndedAt = m.EndedAt.Add(lineFailureWindow)
	g.observeLine(target{}, m)
	if len(h.states) != 1 {
		t.Fatal("expired entries still at cap", len(h.states))
	}
}

// 单个分片超出本地上限，不能把整条流式线路判成上游故障。
func TestSupplyCooldownLocalResponseLimit(t *testing.T) {
	w := newWorld(t)
	const model = "m-cool-local-limit"
	a := w.simpleModel(model, "ok")
	b := w.listing(listingSpec{Model: model, Seller: w.user()})
	w.fe.add(model, b, "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.fe.setAnswer(strings.Repeat("a", (1<<20)+64))
	call := func(name string) resp {
		return w.do("POST", "/v1/chat/completions", chatBody(name, map[string]any{"stream": true}), bearer(key))
	}
	for range lineFailureLimit {
		if r := call(model + "@" + a.Short); r.Status != 502 {
			t.Fatal(r.Status)
		}
	}
	w.fe.setAnswer()
	if r := call(model); r.Status != 200 || w.listingOf(r) != a.Short || w.fe.last().Model != model {
		t.Fatal(r.Status, w.fe.models())
	}
}

// 复发加倍只维持两分钟，恢复前启动的长流在此之后到达也不能重开冷却。
func TestSupplyCooldownLateStreamAfterProbation(t *testing.T) {
	g := &Gateway{tMax: 15 * time.Minute}
	x := exchange{g: g, ct: enum.CallChat, stream: true}
	now := time.Unix(1_800_000_000, 0)
	g.setNow(func() time.Time { return now })
	a, b := &Listing{ID: 11}, &Listing{ID: 12}
	pick := func() target {
		return x.selectLine(&plan{cands: []*Listing{a, b}, sorted: true, tried: map[int64]bool{}}, nil)
	}
	mark := func(tg target, code string) {
		g.observeLine(tg, &Meter{ListingID: tg.listing.ID, CallType: x.ct, IsStream: true, StatusCode: 200, ErrorCode: code, EndedAt: now})
	}
	slow1, slow2 := pick(), pick()
	mark(pick(), "rate_limit_exceeded")
	now = now.Add(lineCooldown)
	trial := pick()
	if !trial.trial {
		t.Fatal("expected recovery attempt")
	}
	mark(trial, "")
	now = now.Add(lineProbation + time.Second)
	mark(slow1, "rate_limit_exceeded")
	if got := pick(); got.listing != a || got.trial {
		t.Fatal("late limit invalidated recovery")
	}
	mark(pick(), "upstream_error")
	mark(pick(), "")
	now = now.Add(10 * time.Minute)
	mark(slow2, "rate_limit_exceeded")
	if got := pick(); got.listing != a || got.trial {
		t.Fatal("generation expired during a long stream")
	}
	mark(pick(), "rate_limit_exceeded")
	now = now.Add(lineCooldown)
	if got := pick(); !got.trial || got.listing != a {
		t.Fatal("fresh limit after probation must start at 30s")
	}
}
