package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/enum"
)

// 路由偏好补齐、缓存亲和、按能力路由、跨模型回退链、路由份额埋点。

// ---- 纯函数 ----

func TestDetectCaps(t *testing.T) {
	body := func(s string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	cases := []struct {
		ct   int16
		in   string
		want needCaps
	}{
		{enum.CallChat, `{"messages":[{"role":"user","content":"画一张 image 的描述"}]}`, needCaps{}},
		{enum.CallChat, `{"tools":[],"messages":[]}`, needCaps{}},
		{enum.CallChat, `{"tools":[{"type":"function","function":{"name":"f"}}],"messages":[]}`, needCaps{tools: true}},
		{enum.CallChat, `{"functions":[{"name":"f"}],"messages":[]}`, needCaps{tools: true}},
		{enum.CallChat, `{"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"data:,"}}]}]}`, needCaps{vision: true}},
		{enum.CallChat, `{"response_format":{"type":"json_object"},"messages":[]}`, needCaps{json: true}},
		{enum.CallChat, `{"response_format":{"type":"text"},"messages":[]}`, needCaps{}},
		{enum.CallMessages, `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":""}}]}]}`, needCaps{vision: true}},
		{enum.CallResponses, `{"input":[{"role":"user","content":[{"type":"input_image","image_url":"x"}]}],"text":{"format":{"type":"json_schema"}}}`, needCaps{vision: true, json: true}},
		{enum.CallEmbeddings, `{"tools":[{"x":1}],"input":"image"}`, needCaps{}},
	}
	for i, c := range cases {
		if got := detectCaps(c.ct, body(c.in)); got != c.want {
			t.Errorf("case %d: got %+v want %+v", i, got, c.want)
		}
	}
}

func TestCapKeepRule(t *testing.T) {
	mk := func(id int64, v int16) *Listing { return &Listing{ID: id, CapTools: v} }
	get := func(l *Listing) int16 { return l.CapTools }
	ids := func(ls []*Listing) []int64 {
		var out []int64
		for _, l := range ls {
			out = append(out, l.ID)
		}
		return out
	}
	// 有 2 时只在 2 里选
	if got := ids(capKeep([]*Listing{mk(1, 0), mk(2, 2), mk(3, 1), mk(4, 3)}, get)); len(got) != 1 || got[0] != 2 {
		t.Fatalf("verified only: %v", got)
	}
	// 没有 2 时退回 0、1；3 一律不选
	if got := ids(capKeep([]*Listing{mk(1, 0), mk(3, 1), mk(4, 3)}, get)); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("fallback 0/1: %v", got)
	}
	if got := capKeep([]*Listing{mk(4, 3)}, get); len(got) != 0 {
		t.Fatalf("all unsupported: %v", got)
	}
	if _, e := capFilter([]*Listing{mk(4, 3)}, needCaps{tools: true}); e != errCapTools {
		t.Fatalf("want errCapTools, got %v", e)
	}
}

func TestSortCands(t *testing.T) {
	ls := []*Listing{
		{ID: 1, Tier: enum.TierNormal, PriceIn: 3, PriceOut: 3, TTFTp50: 0, TPSMilli: 50_000},
		{ID: 2, Tier: enum.TierNormal, PriceIn: 1, PriceOut: 9, TTFTp50: 300, TPSMilli: 0},
		{ID: 3, Tier: enum.TierFallback, PriceIn: 0, PriceOut: 0, TTFTp50: 100, TPSMilli: 90_000},
		{ID: 4, Tier: enum.TierNormal, PriceIn: 2, PriceOut: 2, TTFTp50: 200, TPSMilli: 70_000},
	}
	order := func(mode string) []int64 {
		c := append([]*Listing(nil), ls...)
		sortCands(c, mode, 3, 1)
		var out []int64
		for _, l := range c {
			out = append(out, l.ID)
		}
		return out
	}
	eq := func(a []int64, b ...int64) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	// price：综合 3:1 → #4=8 #2=12 #1=12（同值按 ID）；兜底层 #3 最后
	if o := order(apikey.SortPrice); !eq(o, 4, 1, 2, 3) {
		t.Fatalf("price: %v", o)
	}
	// ttft：没样本的 #1 排在有样本的后面
	if o := order(apikey.SortTTFT); !eq(o, 4, 2, 1, 3) {
		t.Fatalf("ttft: %v", o)
	}
	if o := order(apikey.SortThroughput); !eq(o, 4, 1, 2, 3) {
		t.Fatalf("throughput: %v", o)
	}
	if sortCands(ls, apikey.SortBalanced, 3, 1) || sortCands(ls, "", 3, 1) {
		t.Fatal("balanced must not sort")
	}
}

func TestPlanPickStickyAndSorted(t *testing.T) {
	a, b, c := &Listing{ID: 1, Weight: 10, Tier: 1}, &Listing{ID: 2, Weight: 10, Tier: 1}, &Listing{ID: 3, Weight: 10, Tier: 2}
	p := &plan{cands: []*Listing{a, b, c}, tried: map[int64]bool{}, sorted: true}
	if p.pick() != a {
		t.Fatal("sorted: first")
	}
	p.tried[a.ID] = true
	if p.pick() != b {
		t.Fatal("sorted: second")
	}
	// 亲和：只认最优先一层里的
	q := &plan{cands: []*Listing{a, b, c}, tried: map[int64]bool{}}
	if q.stickyOK(c.ID) != nil {
		t.Fatal("sticky in fallback tier must be refused")
	}
	if q.stickyOK(b.ID) != b {
		t.Fatal("sticky b")
	}
	q.sticky = b
	if q.pick() != b {
		t.Fatal("sticky first")
	}
	q.tried[b.ID] = true
	if q.pick() != a {
		t.Fatal("after sticky failed, normal pick in tier 1")
	}
}

func TestAffinityKeyStable(t *testing.T) {
	mk := func(body string, hdr map[string]string, keyID int64) string {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(body), &m)
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		x := &exchange{r: r, ct: enum.CallChat, body: m, c: &caller{KeyID: keyID}, model: &Model{Code: "m"}}
		return x.affinityKey()
	}
	sys := strings.Repeat("你是助手。", 100) // 约 1.5KB：够长才按前缀做亲和
	b1 := `{"messages":[{"role":"system","content":"` + sys + `"},{"role":"user","content":"第一轮"}]}`
	b2 := `{"messages":[{"role":"system","content":"` + sys + `"},{"role":"user","content":"第一轮"},{"role":"assistant","content":"好"},{"role":"user","content":"第二轮"}]}`
	if mk(`{"messages":[{"role":"user","content":"短"}]}`, nil, 1) != "" {
		t.Fatal("short prefix without session: no affinity")
	}
	if k1, k2 := mk(b1, nil, 1), mk(b2, nil, 1); k1 == "" || k1 != k2 {
		t.Fatalf("same prefix must share key: %q %q", k1, k2)
	}
	if mk(b1, nil, 1) == mk(b1, nil, 2) {
		t.Fatal("different keys must not share")
	}
	s := map[string]string{"X-ST-Session": "conv-42"}
	if mk(b1, s, 1) == mk(b1, nil, 1) || mk(b1, s, 1) != mk(b2, s, 1) {
		t.Fatal("session header overrides prefix")
	}
	if mk(`{"messages":[]}`, nil, 1) != "" {
		t.Fatal("no prefix, no session: no affinity")
	}
}

// ---- 数据库 + 假引擎 ----

func (w *world) setKeyPrefs(keyID int64, p apikey.RoutePrefs) {
	w.t.Helper()
	b, _ := json.Marshal(p)
	w.exec(`UPDATE api_keys SET route_prefs = $2::jsonb WHERE id = $1`, keyID, string(b))
}

func (w *world) listingOf(r resp) string { return r.Header.Get("X-ST-Listing") }

func TestRoutePrefsExcludePriceSortPolicy(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-pref", MaxOutput: 4096})
	sa, sb := w.user(), w.user()
	a := w.listing(listingSpec{Model: "m-pref", Seller: sa, PriceIn: 1_000_000, PriceOut: 2_000_000})
	b := w.listing(listingSpec{Model: "m-pref", Seller: sb, PriceIn: 3_000_000, PriceOut: 6_000_000})
	w.fe.add("m-pref", a, "ok")
	w.fe.add("m-pref", b, "ok")
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	h := bearer(secret)
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-pref", nil), h) }

	// 账号级排除卖家 A（按 A 的挂牌短码挑）→ 只走 B
	r := w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{a.Short}}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, a.Short) {
		t.Fatalf("put exclude: %d %s", r.Status, r.Body)
	}
	for i := 0; i < 6; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != b.Short {
			t.Fatalf("exclude A: %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
	}
	// 再排除 B：503 写明是「排除卖家」
	w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{a.Short, b.Short}}, ck, csrf)
	if r := call(); r.Status != 503 || !strings.Contains(r.Body, "排除卖家") {
		t.Fatalf("exclude all: %d %s", r.Status, r.Body)
	}
	// Key 级空数组覆盖账号级（Key 级不排除任何卖家）
	empty := []apikey.RouteSeller{}
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty})
	if r := call(); r.Status != 200 {
		t.Fatalf("key override exclude: %d %s", r.Status, r.Body)
	}
	// 单价上限：输入 ≤ 2 元 → 只剩 A
	capIn := int64(2_000_000)
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty, MaxPriceIn: &capIn})
	for i := 0; i < 4; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != a.Short {
			t.Fatalf("price cap: %d %s", r.Status, w.listingOf(r))
		}
	}
	// 按模型的上限覆盖全局：该模型输出 ≤ 1 元 → 没有挂牌，503 写明「单价上限」
	caps := map[string]apikey.PriceCap{"m-pref": {Out: 1_000_000}}
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty, MaxPriceIn: &capIn, ModelCaps: &caps})
	if r := call(); r.Status != 503 || !strings.Contains(r.Body, "单价上限") {
		t.Fatalf("model cap: %d %s", r.Status, r.Body)
	}
	// 价格优先排序：总是 A（更便宜），即使 B 权重高
	w.exec(`UPDATE listings SET weight = 1000 WHERE id = $1`, b.ID)
	w.g.snaps.Invalidate()
	price := apikey.SortPrice
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty, Sort: &price})
	for i := 0; i < 6; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != a.Short {
			t.Fatalf("sort price: %d %s", r.Status, w.listingOf(r))
		}
	}
	// 只用声明不留存：只有 B 声明了 → 只走 B；不训练没人声明 → 503
	w.exec(`UPDATE listings SET data_policy = '{"retention":"none","training":true}' WHERE id = $1`, b.ID)
	w.g.snaps.Invalidate()
	yes := true
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty, NoRetention: &yes})
	if r := call(); r.Status != 200 || w.listingOf(r) != b.Short {
		t.Fatalf("no retention: %d %s %s", r.Status, w.listingOf(r), r.Body)
	}
	w.setKeyPrefs(kid, apikey.RoutePrefs{ExcludeSellers: &empty, NoTraining: &yes})
	if r := call(); r.Status != 503 || !strings.Contains(r.Body, "不用于训练") {
		t.Fatalf("no training: %d %s", r.Status, r.Body)
	}
	// 指定挂牌不受偏好限制
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-pref@"+a.Short, nil), h); r.Status != 200 {
		t.Fatalf("pinned ignores prefs: %d %s", r.Status, r.Body)
	}

	// GET 能读回账号级偏好；sort 非法 400；null 清除
	r = w.console("GET", "/api/console/buy/routing", nil, ck, csrf)
	var v struct{ Data RoutingDTO }
	_ = json.Unmarshal([]byte(r.Body), &v.Data)
	if len(v.Data.Prefs.ExcludeSellers) != 2 {
		t.Fatalf("get prefs: %s", r.Body)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"sort": "fastest"}, ck, csrf); r.Status != 400 {
		t.Fatalf("bad sort: %d", r.Status)
	}
	r = w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": nil, "sort": "ttft"}, ck, csrf)
	v.Data = RoutingDTO{}
	_ = json.Unmarshal([]byte(r.Body), &v.Data)
	if r.Status != 200 || v.Data.Prefs.ExcludeSellers != nil || v.Data.Prefs.Sort == nil || *v.Data.Prefs.Sort != "ttft" {
		t.Fatalf("clear exclude: %d %s", r.Status, r.Body)
	}
	// 用过的卖家：接口可用（没有用量时为空）
	if r := w.console("GET", "/api/console/buy/routing/sellers", nil, ck, csrf); r.Status != 200 || !strings.Contains(r.Body, `"items"`) {
		t.Fatalf("sellers: %d %s", r.Status, r.Body)
	}
}

func TestCapabilityRouting(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-cap", MaxOutput: 4096})
	a := w.listing(listingSpec{Model: "m-cap", Seller: w.user()})
	b := w.listing(listingSpec{Model: "m-cap", Seller: w.user()})
	c := w.listing(listingSpec{Model: "m-cap", Seller: w.user()})
	for _, l := range []testListing{a, b, c} {
		w.fe.add("m-cap", l, "ok")
	}
	w.exec(`UPDATE listings SET cap_tools = 3 WHERE id = $1`, a.ID)
	w.g.snaps.Invalidate()
	_, secret, _ := w.buyerKey(rich, keySpec{})
	tools := map[string]any{"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{}}}}}
	seen := map[string]bool{}
	for i := 0; i < 12; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-cap", tools), bearer(secret))
		if r.Status != 200 {
			t.Fatalf("tools: %d %s", r.Status, r.Body)
		}
		seen[w.listingOf(r)] = true
	}
	if seen[a.Short] {
		t.Fatal("cap_tools=3 listing must never be chosen")
	}
	// 有核实支持的 → 只在它里选
	w.exec(`UPDATE listings SET cap_tools = 2 WHERE id = $1`, c.ID)
	w.g.snaps.Invalidate()
	for i := 0; i < 6; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-cap", tools), bearer(secret)); w.listingOf(r) != c.Short {
			t.Fatalf("verified only: %s", w.listingOf(r))
		}
	}
	// 不用工具的请求不受限
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-cap", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("plain: %d", r.Status)
	}
	// 全部核实不支持 → 503 写明工具调用
	w.exec(`UPDATE listings SET cap_tools = 3 WHERE model_code = 'm-cap'`)
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-cap", tools), bearer(secret)); r.Status != 503 || !strings.Contains(r.Body, "工具调用") {
		t.Fatalf("no tools listing: %d %s", r.Status, r.Body)
	}
}

func TestCacheAffinity(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-aff", MaxOutput: 4096})
	var ls []testListing
	for i := 0; i < 4; i++ {
		l := w.listing(listingSpec{Model: "m-aff", Seller: w.user()})
		w.fe.add("m-aff", l, "ok")
		ls = append(ls, l)
	}
	_, secret, _ := w.buyerKey(rich, keySpec{})
	h := withHdr(bearer(secret), "X-ST-Session", "sess-"+time.Now().Format("150405.000000"))
	first := w.do("POST", "/v1/chat/completions", chatBody("m-aff", nil), h)
	if first.Status != 200 || first.Header.Get("X-ST-Affinity") != "miss" {
		t.Fatalf("first: %d %q", first.Status, first.Header.Get("X-ST-Affinity"))
	}
	stuck := w.listingOf(first)
	if stuck == "" {
		t.Fatal("no listing header")
	}
	// 异步写 Redis：等一下
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-aff", nil), h)
		if r.Header.Get("X-ST-Affinity") == "hit" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 8; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-aff", nil), h)
		if r.Status != 200 || r.Header.Get("X-ST-Affinity") != "hit" || w.listingOf(r) != stuck {
			t.Fatalf("hit %d: %d %q %s want %s", i, r.Status, r.Header.Get("X-ST-Affinity"), w.listingOf(r), stuck)
		}
	}
	// 粘住的挂牌暂停（不再是候选）→ miss，改用别的
	w.exec(`UPDATE listings SET status = $2, pause_reason = 'seller' WHERE short_code = $1`, stuck, enum.ListingPaused)
	w.g.snaps.Invalidate()
	// 假引擎的组内选路也去掉它（真实引擎里暂停的挂牌已从 deployment 移除）
	var stuckExt string
	for _, l := range ls {
		if l.Short == stuck {
			stuckExt = l.Ext
		}
	}
	w.fe.mu.Lock()
	var rest []string
	for _, e := range w.fe.groups["m-aff"] {
		if e != stuckExt {
			rest = append(rest, e)
		}
	}
	w.fe.groups["m-aff"] = rest
	w.fe.mu.Unlock()
	r := w.do("POST", "/v1/chat/completions", chatBody("m-aff", nil), h)
	if r.Status != 200 || r.Header.Get("X-ST-Affinity") != "miss" || w.listingOf(r) == stuck {
		t.Fatalf("after pause: %d %q %s", r.Status, r.Header.Get("X-ST-Affinity"), w.listingOf(r))
	}
	// 指定挂牌不做亲和
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-aff@"+ls[3].Short, nil), h); r.Header.Get("X-ST-Affinity") != "" {
		t.Fatalf("pinned affinity header: %q", r.Header.Get("X-ST-Affinity"))
	}
}

func (f *fx) setRoutesFB(keyID int64, model string, fbs []string, targets ...rt) {
	f.t.Helper()
	m := apikey.RouteModel{Model: model, Fallback: apikey.RouteFallbackSmart, FallbackModels: fbs}
	for _, t := range targets {
		m.Targets = append(m.Targets, apikey.RouteTarget{ListingID: t.l.ID, Priority: t.prio, Weight: t.wt})
	}
	b, _ := json.Marshal([]apikey.RouteModel{m})
	f.exec(`UPDATE api_keys SET custom_routes = $2::jsonb WHERE id = $1`, keyID, string(b))
}

func TestModelFallbackChain(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-main", MaxOutput: 4096})
	w.model(modelSpec{Code: "m-bak1", MaxOutput: 4096})
	w.model(modelSpec{Code: "m-bak2", MaxOutput: 4096})
	bad := w.listing(listingSpec{Model: "m-main", Seller: w.user()})
	w.fe.add("m-main", bad, "e500")
	b1 := w.listing(listingSpec{Model: "m-bak1", Seller: w.user()})
	w.fe.add("m-bak1", b1, "e500")
	b2 := w.listing(listingSpec{Model: "m-bak2", Seller: w.user(), PriceIn: 5_000_000})
	w.fe.add("m-bak2", b2, "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})

	// 没配回退链：500 失败
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-main", nil), bearer(secret)); r.Status == 200 {
		t.Fatalf("no chain should fail: %d", r.Status)
	}
	// 主模型与第一个备用都失败 → 第二个备用；响应头写实际模型，计量 model_code 是实际模型
	w.setRoutesFB(kid, "m-main", []string{"m-bak1", "m-bak2"}, rt{bad, 1, 100})
	r := w.do("POST", "/v1/chat/completions", chatBody("m-main", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Model-Fallback") != "m-bak2" || w.listingOf(r) != b2.Short {
		t.Fatalf("chain: %d %q %s %s", r.Status, r.Header.Get("X-ST-Model-Fallback"), w.listingOf(r), r.Body)
	}
	if !strings.Contains(r.Body, `"model":"m-bak2"`) {
		t.Fatalf("body model: %s", r.Body)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) == 0 || ms[len(ms)-1]["model_code"] != "m-bak2" || num(ms[len(ms)-1]["listing_id"]) != b2.ID {
		t.Fatalf("meters: %+v", ms)
	}
	// 主模型一个可用挂牌都没有（下架）→ 直接换备用
	w.exec(`UPDATE listings SET status = $2, pause_reason = 'seller' WHERE id = $1`, bad.ID, enum.ListingPaused)
	w.g.snaps.Invalidate()
	w.setRoutesFB(kid, "m-main", []string{"m-bak2"})
	r = w.do("POST", "/v1/chat/completions", chatBody("m-main", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Model-Fallback") != "m-bak2" {
		t.Fatalf("no listing → fallback: %d %s", r.Status, r.Body)
	}
	// 备用模型不在 Key 的可用范围内：不换
	_, s2, k2 := w.buyerKey(rich, keySpec{Scope: []string{"m-main"}})
	w.setRoutesFB(k2, "m-main", []string{"m-bak2"})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-main", nil), bearer(s2)); r.Status != 503 {
		t.Fatalf("scope: %d %s", r.Status, r.Body)
	}
}

func TestRouteShareStats(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-share", MaxOutput: 4096})
	a := w.listing(listingSpec{Model: "m-share", Seller: w.user()})
	b := w.listing(listingSpec{Model: "m-share", Seller: w.user()})
	w.fe.add("m-share", a, "ok")
	w.fe.add("m-share", b, "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	// 先把别的测试留下的计数落掉，避免混进来
	if _, err := FlushRouteStats(w.ctx, w.pool, w.rdb, time.Now()); err != nil {
		t.Fatal(err)
	}
	w.exec(`DELETE FROM listing_route_daily`)
	for i := 0; i < 5; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-share", nil), bearer(secret)); r.Status != 200 {
			t.Fatalf("call: %d", r.Status)
		}
	}
	// 指定挂牌不记
	w.do("POST", "/v1/chat/completions", chatBody("m-share@"+a.Short, nil), bearer(secret))
	// 埋点是异步写 Redis：反复落表直到计数到齐（落表是累加且不重复，多落几次没关系）
	var cand, sel int64
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := FlushRouteStats(w.ctx, w.pool, w.rdb, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := w.pool.QueryRow(w.ctx, `SELECT COALESCE(sum(candidate_n), 0), COALESCE(sum(selected_n), 0) FROM listing_route_daily
			WHERE listing_id = ANY($1) AND day = (now() AT TIME ZONE 'Asia/Shanghai')::date`, []int64{a.ID, b.ID}).Scan(&cand, &sel); err != nil {
			t.Fatal(err)
		}
		if cand >= 10 && sel >= 5 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if cand != 10 || sel != 5 {
		t.Fatalf("candidate %d selected %d, want 10 / 5", cand, sel)
	}
	// 再落一次不重复加
	if _, err := FlushRouteStats(w.ctx, w.pool, w.rdb, time.Now()); err != nil {
		t.Fatal(err)
	}
	var cand2 int64
	_ = w.pool.QueryRow(w.ctx, `SELECT COALESCE(sum(candidate_n), 0) FROM listing_route_daily WHERE listing_id = ANY($1)`, []int64{a.ID, b.ID}).Scan(&cand2)
	if cand2 != 10 {
		t.Fatalf("double flush: %d", cand2)
	}
}

// 同一卖家的其他挂牌也可入选，排除名单优先。手动指定不受这两份名单限制。
func TestAllowSellersRouting(t *testing.T) {
	w := newWorld(t)
	const model = "m-allow"
	w.model(modelSpec{Code: model, MaxOutput: 4096})
	sa, sb := w.user(), w.user()
	a := w.listing(listingSpec{Model: model, Seller: sa, PriceIn: 3_000_000, PriceOut: 6_000_000})
	a2 := w.listing(listingSpec{Model: model, Seller: sa, PriceIn: 2_000_000, PriceOut: 4_000_000})
	b := w.listing(listingSpec{Model: model, Seller: sb, PriceIn: 1_000_000, PriceOut: 2_000_000})
	for _, l := range []testListing{a, a2, b} {
		w.fe.add(model, l, "ok")
	}
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	const path = "/api/console/buy/routing"
	put := func(in map[string]any) {
		t.Helper()
		if r := w.console("PUT", path, in, ck, csrf); r.Status != 200 {
			t.Fatalf("put %v: %d %s", in, r.Status, r.Body)
		}
	}
	check := func(m string, want testListing) {
		t.Helper()
		r := w.do("POST", "/v1/chat/completions", chatBody(m, nil), bearer(secret))
		if r.Status != 200 || w.listingOf(r) != want.Short {
			t.Fatalf("%s want %s: %d %s %s", m, want.Short, r.Status, w.listingOf(r), r.Body)
		}
	}
	blocked := func(reason string) {
		t.Helper()
		n := len(w.fe.requests())
		r := w.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(secret))
		if r.Status != 503 || !strings.Contains(r.Body, reason) || len(w.fe.requests()) != n {
			t.Fatalf("want %s before dispatch: %d %s", reason, r.Status, r.Body)
		}
	}

	put(map[string]any{"sort": "price"})
	check(model, b)
	// 名单内的卖家只提供其他模型时，不回落到名单外的卖家。
	w.model(modelSpec{Code: "m-other", MaxOutput: 4096})
	other := w.listing(listingSpec{Model: "m-other", Seller: w.user()})
	put(map[string]any{"allow_sellers": []string{other.Short}})
	blocked("放行名单")
	put(map[string]any{"allow_sellers": []string{a.Short}})
	check(model, a2)
	put(map[string]any{"exclude_sellers": []string{a2.Short}})
	blocked("排除卖家")
	put(map[string]any{"exclude_sellers": nil})
	w.setKeyPrefs(kid, apikey.RoutePrefs{AllowSellers: &[]apikey.RouteSeller{{SellerID: sb, Via: b.Short}}})
	check(model, b)
	w.setKeyPrefs(kid, apikey.RoutePrefs{AllowSellers: &[]apikey.RouteSeller{}})
	blocked("放行名单为空")
	check(model+"@"+a.Short, a)
	w.setKeyPrefs(kid, apikey.RoutePrefs{})
	check(model, a2)
	put(map[string]any{"allow_sellers": []string{}})
	blocked("放行名单为空")
	check(model+"@"+b.Short, b)
	put(map[string]any{"allow_sellers": nil})
	check(model, b)

	// 无效的名单使同一次请求中的基础配置一同回滚。
	if r := w.console("PUT", path, map[string]any{"self_only": true, "allow_sellers": []string{"missing"}}, ck, csrf); r.Status != 400 {
		t.Fatalf("invalid list: %d %s", r.Status, r.Body)
	}
	check(model, b)

	// 自定义路由及其智能回退也须尊重名单。
	put(map[string]any{"allow_sellers": []string{a.Short}})
	w.setRoutes(kid, model, "none", rt{b, 1, 100}, rt{a, 2, 100})
	check(model, a)
	w.setRoutes(kid, model, "none", rt{b, 1, 100})
	blocked("放行名单")
	w.setRoutes(kid, model, "smart", rt{b, 1, 100})
	check(model, a2)
}
