package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/contentsafety"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/settings"
)

// 内容安全：送检时限与流式结束前检查的在途账（不需要数据库与 Redis）。

// csTestMod 是可控的护栏：含「慢」的文本等 slow 再返回通过；含 ST-GUARD-HIT 的命中；其余等 each 后通过。
type csTestMod struct {
	slow, each time.Duration
	calls      atomic.Int64
}

func (m *csTestMod) Name() string { return "test" }
func (m *csTestMod) Check(ctx context.Context, req moderation.Req) (moderation.Verdict, error) {
	m.calls.Add(1)
	d := m.each
	if strings.Contains(req.Text, "慢") {
		d = m.slow
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return moderation.Verdict{}, moderation.ErrTimeout
		}
	}
	if strings.Contains(req.Text, moderation.MarkerGuardHit) {
		return moderation.Verdict{Hit: true, Suggestion: moderation.SuggestBlock}, nil
	}
	return moderation.Verdict{Suggestion: moderation.SuggestPass}, nil
}

func csTestExchange(mod moderation.Checker, cfg settings.ContentSafety) *exchange {
	g := &Gateway{mod: mod, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return &exchange{g: g, ctx: context.Background(), reqID: "req_unit", cs: &csReq{cfg: cfg, out: true, guard: true}}
}

func TestCSBudget(t *testing.T) {
	base := 2 * time.Second
	for n, want := range map[int]time.Duration{0: base, 1: base, 4: base, 5: 2 * base, 12: 3 * base, 30: 5 * base, 200: 5 * base} {
		if got := csBudget(base, n); got != want {
			t.Fatalf("csBudget(%d) = %v, want %v", n, got, want)
		}
	}
}

// 长的非流式输出：切片并发送检、时限按轮数放宽；逐片串行在单次时限里必然超时（默认放行等于没查）。
func TestCheckOutputBodyLongParallel(t *testing.T) {
	cfg := settings.DefaultContentSafety()
	cfg.InputTimeout = 400 * time.Millisecond
	mod := &csTestMod{each: 150 * time.Millisecond}
	x := csTestExchange(mod, cfg)
	long := strings.Repeat("长", moderation.MaxChunkRunes*11) + moderation.MarkerGuardHit // 12 片，最后一片命中
	m := &Meter{RequestID: "req_unit"}
	x.cs.recorded = true // 不写命中记录（没有库）
	if f := x.checkOutputBody([]csDelta{{idx: 0, text: long}}, nil, m); f == nil || f.err != errContentBlocked || m.SafetyBlocked != SafetyOutput {
		t.Fatalf("long output not blocked: %+v %+v", f, m)
	}
	mod.calls.Store(0)
	m = &Meter{RequestID: "req_unit"}
	if f := x.checkOutputBody([]csDelta{{idx: 0, text: strings.Repeat("长", moderation.MaxChunkRunes*11)}}, nil, m); f != nil {
		t.Fatalf("long pass: %+v", f)
	}
	if n := mod.calls.Load(); n != 11 {
		t.Fatalf("calls %d", n)
	}
}

// 结束前检查超时后（默认输出放行），迟到的旧分段结论不能顶掉新分段：下一次结束前检查仍要等新的最后一段。
func TestOutGuardFinishTimeoutAbandons(t *testing.T) {
	cfg := settings.DefaultContentSafety()
	cfg.StreamFirstChars, cfg.StreamSegmentChars, cfg.StreamOverlapChars = 100000, 100000, 0 // 只走结束前检查，不带重叠
	cfg.FinalTimeout = 80 * time.Millisecond
	mod := &csTestMod{slow: 120 * time.Millisecond}
	x := csTestExchange(mod, cfg)
	og := x.newOutGuard(&Meter{RequestID: "req_unit"}, nil)
	defer og.close()
	if o := og.Feed(0, "慢的第一段"); o != nil {
		t.Fatal(o)
	}
	if o := og.Finish(); o != nil { // 超时，默认放行
		t.Fatalf("first finish: %+v", o)
	}
	if o := og.Feed(0, "新的一段 "+moderation.MarkerGuardHit); o != nil {
		t.Fatal(o)
	}
	o := og.Finish()
	if o == nil || !o.hit || o.stage != contentsafety.StageStreamFinal {
		t.Fatalf("second finish missed the new final segment: %+v", o)
	}
}

// Responses 输入按请求原文收：直通时原样发给上游的自定义工具、MCP 结果、不认识的条目、prompt 变量都要查；
// 按 file_id / file_url 给的图片与文件也算带图片（image_policy = reject 时拒绝）。
func TestResponsesInputFromOriginalBody(t *testing.T) {
	body := map[string]json.RawMessage{
		"instructions": json.RawMessage(`"指令甲"`),
		"input": json.RawMessage(`[
			{"role":"user","content":[{"type":"input_text","text":"文字乙"},{"type":"input_image","file_id":"file_1"}]},
			{"type":"custom_tool_call","call_id":"c1","name":"grep","input":"参数丙"},
			{"type":"custom_tool_call_output","call_id":"c1","output":"结果丁"},
			{"type":"mcp_call","name":"x","output":"输出戊"},
			{"type":"item_reference","id":"msg_1"}]`),
		"tools":  json.RawMessage(`[{"type":"custom","name":"grep","description":"说明己"}]`),
		"prompt": json.RawMessage(`{"id":"pmpt_1","variables":{"v":"变量庚"}}`),
	}
	tx := &csText{}
	tx.responsesInput(body)
	all := tx.joined()
	for _, w := range []string{"指令甲", "文字乙", "参数丙", "结果丁", "输出戊", "说明己", "变量庚"} {
		if !strings.Contains(all, w) {
			t.Fatalf("missing %s in %q", w, all)
		}
	}
	if strings.Contains(all, "msg_1") {
		t.Fatal("item_reference 只有 ID，不用送检")
	}
	if !tx.media {
		t.Fatal("input_image by file_id not marked as media")
	}
	tx = &csText{}
	tx.responsesInput(map[string]json.RawMessage{"input": json.RawMessage(`"就一句"`)})
	if tx.joined() != "就一句" || tx.media {
		t.Fatalf("string input %q", tx.joined())
	}
}

// 引擎错误原文可能引用请求内容，日志只记分类、长度与 HMAC。
func TestEngineMessageAttrsNoText(t *testing.T) {
	g := &Gateway{}
	msg := "Invalid request: messages[0].content '" + moderation.MarkerHit + " 秘密文本' rejected by content policy"
	attrs := g.engineMessageAttrs(msg)
	for _, a := range attrs {
		if s, ok := a.(string); ok && (strings.Contains(s, moderation.MarkerHit) || strings.Contains(s, "秘密")) {
			t.Fatalf("plaintext in log attrs: %v", attrs)
		}
	}
	if len(attrs) < 4 || attrs[1] != "content_policy" {
		t.Fatalf("attrs %v", attrs)
	}
	if g.engineMessageAttrs("") != nil {
		t.Fatal("empty message")
	}
}
