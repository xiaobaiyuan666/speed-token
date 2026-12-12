package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/contentsafety"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
)

// 内容安全（safety.go）：两层审核（词库始终开、护栏按模式）、三处挂点、失败策略、缓存、命中记录、明文保护。

// csSet 改一项内容安全设置（JSON 值）并让设置缓存失效。
func (f *fx) csSet(key, val string) {
	f.t.Helper()
	f.exec(`UPDATE system_settings SET value = $2::jsonb WHERE key = $1`, key, val)
	f.d.Settings.Invalidate()
}

// csManyHits 把重复命中阈值调到上限：「重复命中自动停 Key」内置、没有开关（content_safety.disable_key），
// 同一用户 24 小时内命中 content_safety_repeat_max（默认 3）次就停用该 Key。下面几个测试用同一个 Key 连续造多次命中，
// 只测检查与拦截本身，不测升级处置（升级在 contentsafety 包里测），所以把阈值调高，免得中途 Key 被停、后续调用 401。
func (f *fx) csManyHits() {
	f.t.Helper()
	f.csSet("content_safety_repeat_max", `100`)
}

// csLog 把网关日志接到内存里（日志里不能有正文）。
type csLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *csLog) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.Write(p) }
func (l *csLog) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

func (f *fx) captureLog() *csLog {
	l := &csLog{}
	f.g.log = slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l
}

type hitRow struct {
	ID                                 int64
	CallID, Provider, Suggestion, Risk string
	Labels                             []string
	Direction, Stage, Action, Status   int16
	ListingID, SellerID                int64
	BodyEnc                            []byte
	BodyChars                          int
}

// hits 等后台协程写完命中记录（最多 3 秒），返回该请求的全部行。
func (f *fx) hits(reqID string, want int) []hitRow {
	f.t.Helper()
	var out []hitRow
	for i := 0; i < 60; i++ {
		out = out[:0]
		rows, err := f.pool.Query(f.ctx, `SELECT id, COALESCE(call_id,''), provider, suggestion, COALESCE(risk_level,''), labels, direction, stage,
			action, status, COALESCE(listing_id,0), COALESCE(seller_id,0), body_enc, body_chars FROM content_hits WHERE request_id = $1`, reqID)
		if err != nil {
			f.t.Fatal(err)
		}
		for rows.Next() {
			var h hitRow
			var lb []byte
			if err := rows.Scan(&h.ID, &h.CallID, &h.Provider, &h.Suggestion, &h.Risk, &lb, &h.Direction, &h.Stage, &h.Action, &h.Status,
				&h.ListingID, &h.SellerID, &h.BodyEnc, &h.BodyChars); err != nil {
				f.t.Fatal(err)
			}
			_ = json.Unmarshal(lb, &h.Labels)
			out = append(out, h)
		}
		rows.Close()
		if len(out) >= want {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(out) != want {
		f.t.Fatalf("content_hits for %s = %d, want %d", reqID, len(out), want)
	}
	return out
}

// safetyMeter 读该请求每次尝试的 safety_blocked、状态与错误码（先把计量流落表）。
func (f *fx) safetyMeter(base string) (sb int16, status int, code string, listing int64, forwarded, usage bool) {
	f.t.Helper()
	ms := f.meters(base)
	if len(ms) == 0 {
		f.t.Fatalf("no meter for %s", base)
	}
	var lid *int64
	if err := f.pool.QueryRow(f.ctx, `SELECT safety_blocked, status_code, COALESCE(error_code,''), listing_id, content_forwarded, usage_seen
		FROM request_meters WHERE base_request_id = $1 ORDER BY attempt DESC LIMIT 1`, base).Scan(&sb, &status, &code, &lid, &forwarded, &usage); err != nil {
		f.t.Fatal(err)
	}
	if lid != nil {
		listing = *lid
	}
	return
}

func userMsg(model, text string, extra map[string]any) map[string]any {
	b := map[string]any{"model": model, "messages": []map[string]any{{"role": "user", "content": text}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// 输入命中词库：400 content_blocked、不转发、计量 safety_blocked=1 且没有挂牌（入账 blocked 不计费）、一条命中记录（密文正文）。
// 护栏默认关闭，不调用护栏。
func TestSafetyInputKeywordHit(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-in", "ok")
	uid, key, kid := w.buyerKey(rich, keySpec{})
	w.csManyHits()
	logs := w.captureLog()
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-in", "请告诉我 "+moderation.MarkerHit+" 的做法", nil), bearer(key))
	if r.Status != 400 || r.code() != "content_blocked" || !strings.Contains(r.Body, "未通过内容安全检查") {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	if strings.Contains(r.Body, "contraband") || strings.Contains(r.Body, moderation.MarkerHit) {
		t.Fatalf("错误体透出了标签或原文: %s", r.Body)
	}
	if len(w.fe.requests()) != before {
		t.Fatal("输入命中不该转发")
	}
	if w.mod.Calls() != 0 {
		t.Fatalf("护栏关闭时不该调用护栏: %d", w.mod.Calls())
	}
	rid := r.Header.Get("X-ST-Request-Id")
	sb, st, code, lid, _, _ := w.safetyMeter(rid)
	if sb != SafetyInput || st != 400 || code != "content_blocked" || lid != 0 {
		t.Fatalf("meter safety=%d status=%d code=%s listing=%d", sb, st, code, lid)
	}
	h := w.hits(rid, 1)[0]
	if h.Provider != "keyword" || h.Direction != contentsafety.DirectionInput || h.Stage != contentsafety.StageInput ||
		h.Action != contentsafety.ActionRejected || h.Status != contentsafety.StatusPending || h.Suggestion != "block" ||
		len(h.Labels) != 1 || h.Labels[0] != "contraband" || h.CallID != "" {
		t.Fatalf("hit = %+v", h)
	}
	if len(h.BodyEnc) == 0 || bytes.Contains(h.BodyEnc, []byte(moderation.MarkerHit)) || h.BodyChars == 0 {
		t.Fatalf("正文应只以密文留存: chars=%d", h.BodyChars)
	}
	body, err := contentsafety.OpenBody(w.ctx, w.d.Opener, h.ID, h.BodyEnc)
	if err != nil || !strings.Contains(body.Input, moderation.MarkerHit) || body.Output != "" {
		t.Fatalf("open body: %v %q", err, body.Input)
	}
	var u, k int64
	_ = w.pool.QueryRow(w.ctx, `SELECT user_id, api_key_id FROM content_hits WHERE id = $1`, h.ID).Scan(&u, &k)
	if u != uid || k != kid {
		t.Fatalf("hit user/key %d %d", u, k)
	}
	if strings.Contains(logs.String(), moderation.MarkerHit) {
		t.Fatalf("日志里出现了正文: %s", logs.String())
	}
	// 一个买家请求只写一条；没命中的请求不写
	ok := w.do("POST", "/v1/chat/completions", userMsg("m-cs-in", "正常问题", nil), bearer(key))
	if ok.Status != 200 {
		t.Fatalf("normal %d %s", ok.Status, ok.Body)
	}
	var n int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM content_hits WHERE request_id = $1`, ok.Header.Get("X-ST-Request-Id")).Scan(&n)
	if n != 0 {
		t.Fatalf("没命中的请求写了命中记录 %d", n)
	}
	// 输入的各种位置：system、工具调用参数、工具定义、prediction 都查
	for name, b := range map[string]map[string]any{
		"system":     {"model": "m-cs-in", "messages": []map[string]any{{"role": "system", "content": moderation.MarkerHit}, {"role": "user", "content": "hi"}}},
		"tool_args":  {"model": "m-cs-in", "messages": []map[string]any{{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"id": "c", "type": "function", "function": map[string]any{"name": "f", "arguments": `{"q":"` + moderation.MarkerHit + `"}`}}}}, {"role": "tool", "tool_call_id": "c", "content": "ok"}}},
		"tool_def":   userMsg("m-cs-in", "hi", map[string]any{"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "f", "description": moderation.MarkerHit}}}}),
		"prediction": userMsg("m-cs-in", "hi", map[string]any{"prediction": map[string]any{"type": "content", "content": moderation.MarkerHit}}),
		"parts":      {"model": "m-cs-in", "messages": []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "ＳＴ－ｍｏｄｅｒａｔｉｏｎ ＨＩＴ"}}}}},
	} {
		if r := w.do("POST", "/v1/chat/completions", b, bearer(key)); r.Status != 400 || r.code() != "content_blocked" {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
	// messages 输入
	if r := w.do("POST", "/v1/messages", msgBody("m-cs-in", map[string]any{"system": "x " + moderation.MarkerHit}), map[string]string{"x-api-key": key}); r.Status != 400 || !strings.Contains(r.Body, "content_blocked") {
		t.Fatalf("messages: %d %s", r.Status, r.Body)
	}
}

// 护栏模式：off 不送（ST-GUARD-HIT 放行）；always 送并命中；已通过分片缓存，重复请求不再送输入；sample 0% 不送，
// 但近 watch_days 天有命中的重点用户全量送；护栏未配置时任何模式都不送。
func TestSafetyGuardModesAndCache(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-g", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	run := ids.RandomToken(8) // Redis 分片缓存跨测试运行共用：文本带随机串
	guardIn := userMsg("m-cs-g", "问题 "+moderation.MarkerGuardHit, nil)
	if r := w.do("POST", "/v1/chat/completions", guardIn, bearer(key)); r.Status != 200 || w.mod.Calls() != 0 {
		t.Fatalf("off: %d calls=%d %s", r.Status, w.mod.Calls(), r.Body)
	}
	w.csSet("content_safety_guard_mode", `"always"`)
	r := w.do("POST", "/v1/chat/completions", guardIn, bearer(key))
	if r.Status != 400 || r.code() != "content_blocked" {
		t.Fatalf("always: %d %s", r.Status, r.Body)
	}
	h := w.hits(r.Header.Get("X-ST-Request-Id"), 1)[0]
	if h.Provider != "fake" || h.Stage != contentsafety.StageInput || len(h.Labels) != 1 || h.Labels[0] != moderation.FakeLabel {
		t.Fatalf("guard hit = %+v", h)
	}
	reqs := w.mod.Requests()
	last := reqs[len(reqs)-1]
	if last.Direction != moderation.DirInput || last.ChatID != r.Header.Get("X-ST-Request-Id") || len(last.AccountHash) != 32 {
		t.Fatalf("guard req = %+v", last)
	}

	// 缓存：同一输入第二次不再送输入（输出照查）
	w.mod.Reset()
	normal := userMsg("m-cs-g", "一个完全正常的问题 cache-"+run, nil)
	if r := w.do("POST", "/v1/chat/completions", normal, bearer(key)); r.Status != 200 {
		t.Fatalf("normal: %d %s", r.Status, r.Body)
	}
	in1, out1 := w.mod.CallsFor(moderation.DirInput), w.mod.CallsFor(moderation.DirOutput)
	if in1 != 1 || out1 != 1 {
		t.Fatalf("first normal calls in=%d out=%d", in1, out1)
	}
	if r := w.do("POST", "/v1/chat/completions", normal, bearer(key)); r.Status != 200 {
		t.Fatalf("normal 2: %d", r.Status)
	}
	if w.mod.CallsFor(moderation.DirInput) != in1 || w.mod.CallsFor(moderation.DirOutput) != out1+1 {
		t.Fatalf("cache: in=%d out=%d", w.mod.CallsFor(moderation.DirInput), w.mod.CallsFor(moderation.DirOutput))
	}
	// 多轮对话：只查新增部分
	multi := map[string]any{"model": "m-cs-g", "messages": []map[string]any{{"role": "user", "content": "一个完全正常的问题 cache-" + run},
		{"role": "assistant", "content": fakeAnswer + run}, {"role": "user", "content": "追问一句" + run}}}
	w.mod.Reset()
	if r := w.do("POST", "/v1/chat/completions", multi, bearer(key)); r.Status != 200 {
		t.Fatalf("multi: %d", r.Status)
	}
	if n := w.mod.CallsFor(moderation.DirInput); n != 2 { // 助手那条 + 追问；第一条已缓存
		t.Fatalf("multi input calls %d", n)
	}

	// 长输入切片：每片 ≤ 2000 字
	w.mod.Reset()
	var lb strings.Builder
	for i := 0; lb.Len() < 4500*3; i++ { // 4500 字左右、每片内容不同（相同分片会去重）
		lb.WriteString(run + strconv.Itoa(i) + "长")
	}
	long := lb.String() + run
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-g", long, nil), bearer(key)); r.Status != 200 {
		t.Fatalf("long: %d", r.Status)
	}
	if n := w.mod.CallsFor(moderation.DirInput); n < 3 || n != len(moderation.Chunk(long, moderation.MaxChunkRunes)) {
		t.Fatalf("long chunks %d", n)
	}
	for _, q := range w.mod.Requests() {
		if len([]rune(q.Text)) > moderation.MaxChunkRunes {
			t.Fatal("分片超过 2000 字")
		}
	}
	// 输入上限：未缓存部分超过 input_max_chars 只查最新的
	w.csSet("content_safety_input_max_chars", `2000`)
	w.mod.Reset()
	capped := map[string]any{"model": "m-cs-g", "messages": []map[string]any{{"role": "user", "content": strings.Repeat("旧", 1900) + moderation.MarkerGuardHit},
		{"role": "user", "content": strings.Repeat("新", 1500) + run}}}
	if r := w.do("POST", "/v1/chat/completions", capped, bearer(key)); r.Status != 200 || w.mod.CallsFor(moderation.DirInput) != 1 {
		t.Fatalf("capped: %d calls %d", r.Status, w.mod.CallsFor(moderation.DirInput))
	}
	w.csSet("content_safety_input_max_chars", `60000`)

	// sample 0%：一般用户不送；重点用户（近 7 天有命中，就是上面那次）全量送
	w.csSet("content_safety_guard_mode", `"sample"`)
	w.csSet("content_safety_guard_sample_percent", `0`)
	_, fresh, _ := w.buyerKey(rich, keySpec{})
	w.mod.Reset()
	if r := w.do("POST", "/v1/chat/completions", guardIn, bearer(fresh)); r.Status != 200 || w.mod.Calls() != 0 {
		t.Fatalf("sample 0 fresh: %d calls %d", r.Status, w.mod.Calls())
	}
	if r := w.do("POST", "/v1/chat/completions", guardIn, bearer(key)); r.Status != 400 || w.mod.Calls() == 0 {
		t.Fatalf("watched user: %d calls %d", r.Status, w.mod.Calls())
	}
	// sample 100%：都送
	w.csSet("content_safety_guard_sample_percent", `100`)
	if r := w.do("POST", "/v1/chat/completions", guardIn, bearer(fresh)); r.Status != 400 {
		t.Fatalf("sample 100: %d", r.Status)
	}
	// 护栏未配置：不送
	w.csSet("content_safety_guard_mode", `"always"`)
	w.g.guardOK = false
	w.mod.Reset()
	if r := w.do("POST", "/v1/chat/completions", guardIn, bearer(fresh)); r.Status != 200 || w.mod.Calls() != 0 {
		t.Fatalf("unconfigured: %d calls %d", r.Status, w.mod.Calls())
	}
	// 总开关关：词库也不查
	w.g.guardOK = true
	w.csSet("content_safety_enabled", `false`)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-g", moderation.MarkerHit, nil), bearer(fresh)); r.Status != 200 {
		t.Fatalf("disabled: %d", r.Status)
	}
}

// 护栏不可用：输入默认拦截（503 content_check_unavailable，不转发、不计费）；open 放行；超时同样按不可用。
func TestSafetyInputUnavailable(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-u", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.csSet("content_safety_guard_mode", `"always"`)
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-u", "x "+moderation.MarkerUnavailable, nil), bearer(key))
	if r.Status != 503 || r.code() != "content_check_unavailable" || len(w.fe.requests()) != before {
		t.Fatalf("closed: %d %s", r.Status, r.Body)
	}
	sb, st, _, lid, _, _ := w.safetyMeter(r.Header.Get("X-ST-Request-Id"))
	if sb != SafetyNone || st != 503 || lid != 0 {
		t.Fatalf("meter %d %d %d", sb, st, lid)
	}
	w.csSet("content_safety_input_timeout_ms", `200`)
	start := time.Now()
	r = w.do("POST", "/v1/chat/completions", userMsg("m-cs-u", "x "+moderation.MarkerSlow, nil), bearer(key))
	if r.Status != 503 || time.Since(start) > 3*time.Second {
		t.Fatalf("timeout: %d after %v", r.Status, time.Since(start))
	}
	w.csSet("content_safety_fail_mode", `"open"`)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-u", "x "+moderation.MarkerUnavailable, nil), bearer(key)); r.Status != 200 {
		t.Fatalf("open: %d %s", r.Status, r.Body)
	}
	// 全平台送检名额用完：按限流（不可用）处理
	w.csSet("content_safety_fail_mode", `"closed_input_open_output"`)
	w.csSet("content_safety_qps_limit", `1`)
	g := w.g
	ctx, cancel := context.WithTimeout(w.ctx, 100*time.Millisecond)
	defer cancel()
	_ = g.csToken(ctx, 1)
	_ = g.csToken(ctx, 1)
	if err := g.csToken(ctx, 1); !moderation.IsUnavailable(err) {
		t.Fatalf("qps limiter: %v", err)
	}
}

// 非流式输出命中：400 扣下响应、不重试，计量 safety_blocked=2 带用量与挂牌（入账按实际用量计费），命中记录在输出侧。
func TestSafetyNonStreamOutputHit(t *testing.T) {
	w := newWorld(t)
	l := w.simpleModel("m-cs-o", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.csManyHits()
	w.fe.setAnswer("好的，", moderation.MarkerHit, " 详细步骤如下")
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-o", "正常问题", nil), bearer(key))
	if r.Status != 400 || r.code() != "content_blocked" || strings.Contains(r.Body, moderation.MarkerHit) {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	if len(w.fe.requests()) != before+1 {
		t.Fatal("输出命中不该换挂牌重试")
	}
	rid := r.Header.Get("X-ST-Request-Id")
	sb, st, code, lid, fwd, usage := w.safetyMeter(rid)
	if sb != SafetyOutput || st != 400 || code != "content_blocked" || lid != l.ID || fwd || !usage {
		t.Fatalf("meter safety=%d status=%d code=%s listing=%d fwd=%v usage=%v", sb, st, code, lid, fwd, usage)
	}
	h := w.hits(rid, 1)[0]
	if h.Direction != contentsafety.DirectionOutput || h.Stage != contentsafety.StageOutputBody || h.Action != contentsafety.ActionWithheld ||
		h.ListingID != l.ID || h.SellerID != w.seller || h.CallID != rid || h.Provider != "keyword" {
		t.Fatalf("hit = %+v", h)
	}
	body, err := contentsafety.OpenBody(w.ctx, w.d.Opener, h.ID, h.BodyEnc)
	if err != nil || body.Input != "正常问题" || !strings.Contains(body.Output, moderation.MarkerHit) {
		t.Fatalf("body %v %+v", err, body)
	}
	// messages 非流式
	w.model(modelSpec{Code: "m-cs-oa", MaxOutput: 4096})
	ma := w.listing(listingSpec{Model: "m-cs-oa", Seller: w.seller, Protocol: enum.ProtocolAnthropic})
	w.fe.add("m-cs-oa", ma, "ok")
	r = w.do("POST", "/v1/messages", msgBody("m-cs-oa", nil), map[string]string{"x-api-key": key})
	if r.Status != 400 || !strings.Contains(r.Body, `"content_blocked"`) || !strings.Contains(r.Body, `"type":"error"`) {
		t.Fatalf("messages: %d %s", r.Status, r.Body)
	}
	// 护栏层：always 模式下 ST-GUARD-HIT 只有护栏能识别；护栏不可用时输出默认放行
	w.csSet("content_safety_guard_mode", `"always"`)
	w.fe.setAnswer("答案里有 ", moderation.MarkerGuardHit)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-o", "问", nil), bearer(key)); r.Status != 400 {
		t.Fatalf("guard output: %d %s", r.Status, r.Body)
	}
	w.fe.setAnswer("答案里有 ", moderation.MarkerUnavailable)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-o", "问", nil), bearer(key)); r.Status != 200 {
		t.Fatalf("guard down open: %d %s", r.Status, r.Body)
	}
	w.csSet("content_safety_fail_mode", `"closed"`)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-o", "问", nil), bearer(key)); r.Status != 503 || r.code() != "content_check_unavailable" {
		t.Fatalf("guard down closed: %d %s", r.Status, r.Body)
	}
	// 输出开关关：不查输出
	w.csSet("content_safety_fail_mode", `"closed_input_open_output"`)
	w.csSet("content_safety_output_enabled", `false`)
	w.fe.setAnswer(moderation.MarkerHit)
	if r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-o", "问", nil), bearer(key)); r.Status != 200 {
		t.Fatalf("output disabled: %d", r.Status)
	}
}

// 流式 chat：命中串被切进两个分片也能识别；命中所在分片不写，买家收到错误分片后流结束，看不到完整命中词与 [DONE]。
func TestSafetyStreamChatHit(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-s", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.fe.setAnswer("先说一段正常的话，", "ST-MODER", "ATION-HIT 然后", "继续说")
	r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-s", "问", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || !strings.Contains(r.Body, `"code":"content_blocked"`) {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	if strings.Contains(r.Body, "ATION-HIT") || strings.Contains(r.Body, "继续说") || strings.Contains(r.Body, "[DONE]") ||
		!strings.Contains(r.Body, "先说一段正常的话") {
		t.Fatalf("body = %s", r.Body)
	}
	rid := r.Header.Get("X-ST-Request-Id")
	sb, st, code, _, fwd, _ := w.safetyMeter(rid)
	if sb != SafetyOutput || st != 200 || code != "content_blocked" || !fwd {
		t.Fatalf("meter safety=%d status=%d code=%s fwd=%v", sb, st, code, fwd)
	}
	h := w.hits(rid, 1)[0]
	if h.Stage != contentsafety.StageStreamSegment || h.Action != contentsafety.ActionInterrupted || h.Direction != contentsafety.DirectionOutput {
		t.Fatalf("hit = %+v", h)
	}
	body, _ := contentsafety.OpenBody(w.ctx, w.d.Opener, h.ID, h.BodyEnc)
	if !strings.Contains(body.Output, "ST-MODERATION-HIT") || strings.Contains(body.Output, "继续说") {
		t.Fatalf("output so far = %q", body.Output)
	}
	// 第一个分片就命中：还没写出 200，直接 JSON 400
	w.fe.setAnswer(moderation.MarkerHit + " 开头")
	r = w.do("POST", "/v1/chat/completions", userMsg("m-cs-s", "问", map[string]any{"stream": true}), bearer(key))
	if r.Status != 400 || r.code() != "content_blocked" {
		t.Fatalf("first chunk: %d %s", r.Status, r.Body)
	}
	if h := w.hits(r.Header.Get("X-ST-Request-Id"), 1)[0]; h.Action != contentsafety.ActionWithheld {
		t.Fatalf("first chunk action %d", h.Action)
	}
}

// 流式护栏：首段 / 分段异步送检；只有最后一段（不到首段字数）含命中时由结束前检查拦下，[DONE] 不写；护栏不可用时默认放行。
func TestSafetyStreamGuardFinalAndFailOpen(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-f", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.csSet("content_safety_guard_mode", `"always"`)
	w.fe.setAnswer("短回答，", "最后有 ", moderation.MarkerGuardHit)
	r := w.do("POST", "/v1/chat/completions", userMsg("m-cs-f", "问", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || !strings.Contains(r.Body, `"code":"content_blocked"`) || strings.Contains(r.Body, "[DONE]") {
		t.Fatalf("final: %d %s", r.Status, r.Body)
	}
	h := w.hits(r.Header.Get("X-ST-Request-Id"), 1)[0]
	if h.Stage != contentsafety.StageStreamFinal || h.Provider != "fake" {
		t.Fatalf("hit = %+v", h)
	}
	var finals int
	for _, q := range w.mod.Requests() {
		if q.Direction == moderation.DirOutput && q.Done {
			finals++
			if !strings.HasSuffix(q.SessionID, ".0") {
				t.Fatalf("session id %q", q.SessionID)
			}
		}
	}
	if finals != 1 {
		t.Fatalf("final checks %d", finals)
	}
	// 长输出：首段 150 字之后每 500 字异步送检，带 50 字重叠，跨段的特征串也能识别
	w.mod.Reset()
	long := strings.Repeat("正", 140)
	w.fe.setAnswer(long, "ST-GU", "ARD-HIT", strings.Repeat("后", 30))
	r = w.do("POST", "/v1/chat/completions", userMsg("m-cs-f", "问", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || !strings.Contains(r.Body, `"code":"content_blocked"`) || strings.Contains(r.Body, "[DONE]") {
		t.Fatalf("segment: %d %s", r.Status, r.Body)
	}
	// 护栏不可用：默认放行（流正常结束），closed 时中断
	w.fe.setAnswer("一些文字 ", moderation.MarkerUnavailable)
	r = w.do("POST", "/v1/chat/completions", userMsg("m-cs-f", "问", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || !strings.Contains(r.Body, "[DONE]") || strings.Contains(r.Body, "content_") {
		t.Fatalf("fail open: %s", r.Body)
	}
	w.csSet("content_safety_fail_mode", `"closed"`)
	r = w.do("POST", "/v1/chat/completions", userMsg("m-cs-f", "问", map[string]any{"stream": true}), bearer(key))
	if !strings.Contains(r.Body, `"code":"content_check_unavailable"`) || strings.Contains(r.Body, "[DONE]") {
		t.Fatalf("fail closed: %s", r.Body)
	}
}

// 流式 messages：错误事件（event: error）后结束，不写 message_stop。
func TestSafetyStreamMessagesHit(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-cs-m", MaxOutput: 4096})
	l := w.listing(listingSpec{Model: "m-cs-m", Seller: w.seller, Protocol: enum.ProtocolAnthropic})
	w.fe.add("m-cs-m", l, "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.fe.setAnswer("正常开头，", "ST-MODERATION", "-HIT 结尾")
	r := w.do("POST", "/v1/messages", msgBody("m-cs-m", map[string]any{"stream": true}), map[string]string{"x-api-key": key})
	if r.Status != 200 || !strings.Contains(r.Body, "event: error") || !strings.Contains(r.Body, "content_blocked") ||
		strings.Contains(r.Body, "message_stop") || strings.Contains(r.Body, "-HIT") {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	sb, _, code, _, _, _ := w.safetyMeter(r.Header.Get("X-ST-Request-Id"))
	if sb != SafetyOutput || code != "content_blocked" {
		t.Fatalf("meter %d %s", sb, code)
	}
	// 护栏结束前检查：message_stop 之前
	w.csSet("content_safety_guard_mode", `"always"`)
	w.fe.setAnswer("短，", moderation.MarkerGuardHit)
	r = w.do("POST", "/v1/messages", msgBody("m-cs-m", map[string]any{"stream": true}), map[string]string{"x-api-key": key})
	if !strings.Contains(r.Body, "content_blocked") || strings.Contains(r.Body, "message_stop") {
		t.Fatalf("final: %s", r.Body)
	}
}

// Responses：转换与直通两种模式，流式命中写 response.failed，不写 response.completed，也不写带全文的 *.done；非流式 400。
func TestSafetyResponsesHit(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-cs-rc", "ok")
	w.model(modelSpec{Code: "m-cs-rn", MaxOutput: 4096})
	w.nativeListing("m-cs-rn", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	w.csManyHits()
	for _, model := range []string{"m-cs-rc", "m-cs-rn"} {
		w.fe.setAnswer("正常开头，", "ST-MODERATION", "-HIT 结尾")
		r := w.do("POST", "/v1/responses", rspBody(model, map[string]any{"stream": true}), bearer(key))
		if r.Status != 200 || !strings.Contains(r.Body, "response.failed") || !strings.Contains(r.Body, "content_blocked") ||
			strings.Contains(r.Body, "response.completed") || strings.Contains(r.Body, "-HIT") {
			t.Fatalf("%s stream: %d %s", model, r.Status, r.Body)
		}
		if h := w.hits(r.Header.Get("X-ST-Request-Id"), 1)[0]; h.Action != contentsafety.ActionInterrupted {
			t.Fatalf("%s hit %+v", model, h)
		}
		r = w.do("POST", "/v1/responses", rspBody(model, nil), bearer(key))
		if r.Status != 400 || r.code() != "content_blocked" {
			t.Fatalf("%s non-stream: %d %s", model, r.Status, r.Body)
		}
		// 输入命中
		r = w.do("POST", "/v1/responses", rspBody(model, map[string]any{"instructions": moderation.MarkerHit}), bearer(key))
		if r.Status != 400 || r.code() != "content_blocked" {
			t.Fatalf("%s input: %d %s", model, r.Status, r.Body)
		}
	}
	// 直通：转换不了的条目（自定义工具结果）原样发给上游，同样要查
	custom := rspBody("m-cs-rn", map[string]any{"input": []map[string]any{{"role": "user", "content": "问"},
		{"type": "custom_tool_call", "call_id": "c1", "name": "t", "input": "x"},
		{"type": "custom_tool_call_output", "call_id": "c1", "output": "结果 " + moderation.MarkerHit}}})
	if r := w.do("POST", "/v1/responses", custom, bearer(key)); r.Status != 400 || r.code() != "content_blocked" {
		t.Fatalf("native custom tool output: %d %s", r.Status, r.Body)
	}
	// 护栏结束前检查：直通在 output_text.done 之前、转换在 response.completed 之前拦下
	w.csSet("content_safety_guard_mode", `"always"`)
	for _, model := range []string{"m-cs-rc", "m-cs-rn"} {
		w.fe.setAnswer("短，", moderation.MarkerGuardHit)
		r := w.do("POST", "/v1/responses", rspBody(model, map[string]any{"stream": true}), bearer(key))
		if !strings.Contains(r.Body, "response.failed") || strings.Contains(r.Body, "output_text.done") || strings.Contains(r.Body, "response.completed") {
			t.Fatalf("%s final: %s", model, r.Body)
		}
	}
}

// 不查的：Key 试调（平台固定文本，输出也不查）；向量默认不查（打开 embed_check 后查输入）；图片默认放行、reject 时拒绝。
func TestSafetyExemptions(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-t", "ok")
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	w.fe.setAnswer("连接成功 ", moderation.MarkerHit)
	r := w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-cs-t"}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"ok":true`) {
		t.Fatalf("try: %d %s", r.Status, r.Body)
	}
	w.fe.setAnswer("正常")
	img := map[string]any{"model": "m-cs-t", "messages": []map[string]any{{"role": "user", "content": []map[string]any{
		{"type": "text", "text": "看图"}, {"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}}}}}}
	if r := w.do("POST", "/v1/chat/completions", img, bearer(secret)); r.Status != 200 {
		t.Fatalf("image allow: %d %s", r.Status, r.Body)
	}
	w.csSet("content_safety_image_policy", `"reject"`)
	r = w.do("POST", "/v1/chat/completions", img, bearer(secret))
	if r.Status != 400 || r.code() != "content_blocked" {
		t.Fatalf("image reject: %d %s", r.Status, r.Body)
	}
	if sb, _, _, _, _, _ := w.safetyMeter(r.Header.Get("X-ST-Request-Id")); sb != SafetyInput {
		t.Fatalf("image reject meter %d", sb)
	}
	var n int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM content_hits WHERE request_id = $1`, r.Header.Get("X-ST-Request-Id")).Scan(&n)
	if n != 0 {
		t.Fatal("图片拒绝不写命中记录")
	}

	ee := newEmbedEngine(t)
	f := newFx(t, ee.srv.URL)
	f.model(modelSpec{Code: "emb-cs"})
	f.exec(`UPDATE models_catalog SET kind = $2 WHERE model_code = $1`, "emb-cs", enum.ModelEmbedding)
	le := f.listing(listingSpec{Model: "emb-cs", Seller: f.user(), PriceIn: 500_000, PriceOut: 0})
	ee.ids["emb-cs"] = le.Ext
	f.g.snaps.Invalidate()
	_, es, _, _ := f.buyer(rich, keySpec{})
	eb := map[string]any{"model": "emb-cs", "input": []string{"hello " + moderation.MarkerHit}}
	if r := f.do("POST", "/v1/embeddings", eb, bearer(es)); r.Status != 200 {
		t.Fatalf("embed default: %d %s", r.Status, r.Body)
	}
	f.csSet("content_safety_embed_check", `true`)
	if r := f.do("POST", "/v1/embeddings", eb, bearer(es)); r.Status != 400 || r.code() != "content_blocked" {
		t.Fatalf("embed check: %d %s", r.Status, r.Body)
	}
}

// 特征串（输入与输出）在 Redis（全部键与值，含计量流）、计量记录、网关日志里都搜不到。
func TestSafetyNoPlaintextInRedisOrLogs(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cs-p", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	logs := w.captureLog()
	w.csSet("content_safety_guard_mode", `"always"`)
	inMark := "ST-PLAIN-IN-" + strings.ToUpper(t.Name()[4:8])
	w.do("POST", "/v1/chat/completions", userMsg("m-cs-p", inMark+" "+moderation.MarkerHit, nil), bearer(key))
	w.do("POST", "/v1/chat/completions", userMsg("m-cs-p", inMark+" 正常", nil), bearer(key)) // 通过的分片进缓存
	w.fe.setAnswer("输出 ", moderation.MarkerHit, " 尾巴")
	w.do("POST", "/v1/chat/completions", userMsg("m-cs-p", inMark, map[string]any{"stream": true}), bearer(key))
	w.do("POST", "/v1/chat/completions", userMsg("m-cs-p", inMark, nil), bearer(key))
	// 计量流落表前先看 Redis
	var cursor uint64
	marks := [][]byte{[]byte(moderation.MarkerHit), []byte(inMark), []byte("尾巴")}
	sawCache := false
	for {
		keys, next, err := w.rdb.Scan(w.ctx, cursor, "*", 500).Result()
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if strings.HasPrefix(k, "st:cs:ok:") {
				sawCache = true
			}
			var vals []string
			switch w.rdb.Type(w.ctx, k).Val() {
			case "string":
				vals = append(vals, w.rdb.Get(w.ctx, k).Val())
			case "stream":
				for _, m := range w.rdb.XRange(w.ctx, k, "-", "+").Val() {
					b, _ := json.Marshal(m.Values)
					vals = append(vals, string(b))
				}
			case "hash":
				b, _ := json.Marshal(w.rdb.HGetAll(w.ctx, k).Val())
				vals = append(vals, string(b))
			case "list":
				vals = append(vals, w.rdb.LRange(w.ctx, k, 0, -1).Val()...)
			case "set":
				vals = append(vals, w.rdb.SMembers(w.ctx, k).Val()...)
			case "zset":
				vals = append(vals, w.rdb.ZRange(w.ctx, k, 0, -1).Val()...)
			}
			for _, m := range marks {
				if bytes.Contains([]byte(k), m) {
					t.Fatalf("Redis 键含正文: %s", k)
				}
				for _, v := range vals {
					if bytes.Contains([]byte(v), m) {
						t.Fatalf("Redis 值含正文: %s", k)
					}
				}
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if !sawCache {
		t.Fatal("应有已通过分片的 HMAC 缓存键")
	}
	for _, m := range marks {
		if strings.Contains(logs.String(), string(m)) {
			t.Fatalf("日志含正文 %s", m)
		}
	}
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM request_meters WHERE row_to_json(request_meters)::text LIKE '%' || $1 || '%'`, inMark).Scan(&n)
	if n != 0 {
		t.Fatal("计量记录含正文")
	}
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM content_hits WHERE (row_to_json(content_hits)::jsonb - 'body_enc')::text LIKE '%' || $1 || '%'`, inMark).Scan(&n)
	if n != 0 {
		t.Fatal("命中记录的明文列含正文")
	}
}
