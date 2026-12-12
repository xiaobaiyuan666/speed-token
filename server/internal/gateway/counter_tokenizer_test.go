package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/tokencount"
	"speedtoken/server/internal/platform/tokenizer"
)

// 基线选中真实分词器时，网关输入计数 = 文本 token + 每条消息开销 × 条数 + 每请求开销，与官方计数逐个相等。
// 数字取自 2026-11-13 真实中转站 Retest（DeepSeek：中转站不注入，上报即官方；内容同 verify/real_retest.py）。
func TestGatewayCountsWithTokenizer(t *testing.T) {
	ds := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}
	for _, x := range []struct {
		content string
		want    int64
	}{
		{"请用一句话介绍你自己。", 10},
		{"Please introduce yourself in one sentence.", 11},
		{"请帮我把下面这段 SQL 改成支持分页的版本：SELECT id, name, created_at FROM users WHERE status = 'active' ORDER BY created_at DESC; 每页 20 条，用 keyset 分页而不是 OFFSET。", 58},
	} {
		b, _ := json.Marshal(map[string]any{"model": "deepseek-chat", "messages": []map[string]any{{"role": "user", "content": x.content}}})
		c := NewCounter(ds)
		countChatInput(c, toolsBody(t, string(b)))
		if c.Tokens() != x.want || !c.Calibrated(0) || c.Skipped() {
			t.Errorf("%q: got %d want %d (calibrated %v)", x.content, c.Tokens(), x.want, c.Calibrated(0))
		}
	}
	// 多模态分片里的文本照数，图片仍记数不了
	c := NewCounter(ds)
	countChatInput(c, toolsBody(t, `{"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:,"}}]}]}`))
	if !c.Skipped() {
		t.Fatal("image part must mark skipped")
	}
}

// 流式输出：逐片喂入（含跨分片的长段落）与整段一次数相同；输出侧不加格式开销。
func TestGatewayStreamOutputWithTokenizer(t *testing.T) {
	coef := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.O200kBase, PerMessage: 4, Base: 3}}
	text := strings.Repeat("流式输出 streaming output, 第 12345 段；emoji 🎉 ", 900)
	stream := newOutCounter(coef)
	rs := []rune(text)
	for i := 0; i < len(rs); i += 5 {
		chunk, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": string(rs[i:min(len(rs), i+5)])}}}})
		countChatChunk(stream, chunk)
	}
	tk, _ := tokenizer.Get(tokenizer.O200kBase)
	want, _ := tk.Count(text)
	if stream.Tokens() != int64(want) || !stream.Calibrated() {
		t.Fatalf("stream %d want %d", stream.Tokens(), want)
	}
	// Claude 格式流式
	ms := newOutCounter(coef)
	for i := 0; i < len(rs); i += 7 {
		ev, _ := json.Marshal(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": string(rs[i:min(len(rs), i+7)])}})
		countMessagesEvent(ms, ev)
	}
	if ms.Tokens() != int64(want) {
		t.Fatalf("messages stream %d want %d", ms.Tokens(), want)
	}
}

// BenchmarkGatewayInput10k：约 1 万 token 的 chat 请求体，网关输入侧计数（含 JSON 解析）的耗时。
func BenchmarkGatewayInput10k(b *testing.B) {
	content := strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 500)
	raw, _ := json.Marshal(map[string]any{"model": "x", "messages": []map[string]any{{"role": "user", "content": content}}})
	for _, c := range []struct {
		name string
		coef Coef
	}{{"estimate", Coef{}}, {"o200k_base", Coef{Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.O200kBase, PerMessage: 4, Base: 3}}},
		{"deepseek_v3", Coef{Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}}} {
		b.Run(c.name, func(b *testing.B) {
			var body map[string]json.RawMessage
			_ = json.Unmarshal(raw, &body)
			b.SetBytes(int64(len(raw)))
			for i := 0; i < b.N; i++ {
				cnt := NewCounter(c.coef)
				countChatInput(cnt, body)
				_ = cnt.Tokens()
			}
		})
	}
}

// 多轮对话（审查发现）：DeepSeek 历史 assistant 消息按官方模板上界 3 个格式 token 计（user 1 个），
// 60 轮 user "1" / assistant "1" 不再比官方（V3 约 303、V3.1 约 363）少算；OpenAI 的 name 字段另加 1。
func TestGatewayRoleOverhead(t *testing.T) {
	ds := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}
	var msgs []map[string]any
	for i := 0; i < 60; i++ {
		msgs = append(msgs, map[string]any{"role": "user", "content": "1"}, map[string]any{"role": "assistant", "content": "1"})
	}
	b, _ := json.Marshal(map[string]any{"messages": msgs})
	c := newInputCounter(ds)
	countChatInput(c, toolsBody(t, string(b)))
	// 文本 120 + user 60×1 + assistant 60×3 + base 3 = 363（≥ 官方上界，诚实卖家不会被判虚报）
	if c.Tokens() != 363 || !c.Calibrated(0) {
		t.Fatalf("deepseek multi-turn %d (calibrated %v)", c.Tokens(), c.Calibrated(0))
	}
	// system 角色：DeepSeek 模板里 0 个，不低于拟合的每条消息开销 1，按 1 计
	b, _ = json.Marshal(map[string]any{"messages": []map[string]any{{"role": "system", "content": "1"}, {"role": "user", "content": "1"}}})
	c = newInputCounter(ds)
	countChatInput(c, toolsBody(t, string(b)))
	if c.Tokens() != 2+2+3 {
		t.Fatalf("deepseek system %d", c.Tokens())
	}
	gpt := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.O200kBase, PerMessage: 4, Base: 3}}
	b, _ = json.Marshal(map[string]any{"messages": []map[string]any{{"role": "user", "name": "bob", "content": "hi"}, {"role": "assistant", "content": "hi"}}})
	c = newInputCounter(gpt)
	countChatInput(c, toolsBody(t, string(b)))
	tk, _ := tokenizer.Get(tokenizer.O200kBase)
	nb, _ := tk.Count("bob")
	nh, _ := tk.Count("hi")
	if want := int64(nb + 2*nh + 2*4 + 1 + 3); c.Tokens() != want || !c.Calibrated(0) {
		t.Fatalf("gpt name %d want %d", c.Tokens(), want)
	}
	// 工具消息与历史工具调用：格式开销各家不公开，输入侧只记录
	b, _ = json.Marshal(map[string]any{"messages": []map[string]any{{"role": "user", "content": "hi"},
		{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"function": map[string]any{"name": "f", "arguments": "{}"}}}},
		{"role": "tool", "content": "42"}}})
	c = newInputCounter(gpt)
	countChatInput(c, toolsBody(t, string(b)))
	if c.Calibrated(0) {
		t.Fatal("tool history must be uncalibrated")
	}
}

// 大输入（审查发现）：真实分词器最多数 MaxTokenizerBytes，超过的改用字符估算并标没校准；耗时有上限。
func TestGatewayInputByteCap(t *testing.T) {
	ds := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}
	small := strings.Repeat("计量交叉校验 cross check 12345; ", 1000)
	b, _ := json.Marshal(map[string]any{"messages": []map[string]any{{"role": "user", "content": small}}})
	c := newInputCounter(ds)
	countChatInput(c, toolsBody(t, string(b)))
	if !c.Calibrated(0) || c.Mode() != "tokenizer:deepseek_v3" {
		t.Fatalf("small input mode %s", c.Mode())
	}
	for _, big := range []string{strings.Repeat("<", 4<<20-100), strings.Repeat("9", 4<<20-100), strings.Repeat("计量 cross check; ", 4<<20/20)} {
		b, _ = json.Marshal(map[string]any{"messages": []map[string]any{{"role": "user", "content": "前缀"}, {"role": "user", "content": big}}})
		body := toolsBody(t, string(b))
		start := time.Now()
		c = newInputCounter(ds)
		countChatInput(c, body)
		n := c.Tokens()
		d := time.Since(start)
		if c.Calibrated(0) || n <= 0 || c.Mode() != "estimate" {
			t.Fatalf("big input: calibrated %v tokens %d mode %s", c.Calibrated(0), n, c.Mode())
		}
		if d > time.Second*raceSlowdown {
			t.Fatalf("big input took %v", d)
		}
		t.Logf("4MB input (%q…): %v, %d tokens", big[:3], d.Round(time.Millisecond), n)
	}
}

// 可见推理单独数（审查发现）：Tokens 是正文 + 推理，Reasoning 是推理部分；两段分开切分。
func TestGatewayReasoningCountedSeparately(t *testing.T) {
	ds := Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}
	tk, _ := tokenizer.Get(tokenizer.DeepSeekV3)
	reason, answer := "先想一想：用户问的是 2+2。", "答案是 4。"
	nr, _ := tk.Count(reason)
	na, _ := tk.Count(answer)
	o := newOutCounter(ds)
	countChatOutput(o, []byte(`{"choices":[{"message":{"content":"`+answer+`","reasoning_content":"`+reason+`"}}]}`))
	if o.Tokens() != int64(nr+na) || o.Reasoning() != int64(nr) || !o.Calibrated() {
		t.Fatalf("non-stream: total %d reasoning %d want %d/%d", o.Tokens(), o.Reasoning(), nr+na, nr)
	}
	o = newOutCounter(ds)
	for _, r := range []rune(reason) {
		chunk, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"reasoning_content": string(r)}}}})
		countChatChunk(o, chunk)
	}
	for _, r := range []rune(answer) {
		chunk, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": string(r)}}}})
		countChatChunk(o, chunk)
	}
	if o.Tokens() != int64(nr+na) || o.Reasoning() != int64(nr) {
		t.Fatalf("stream: total %d reasoning %d want %d/%d", o.Tokens(), o.Reasoning(), nr+na, nr)
	}
	m := &Meter{}
	setOutCount(m, o)
	if m.OutCount == nil || *m.OutCount != int64(nr+na) || m.OutReasoning == nil || *m.OutReasoning != int64(nr) || m.OutUncalibrated {
		t.Fatalf("meter %+v", m)
	}
	// 没有推理时 OutReasoning 为 nil
	o = newOutCounter(ds)
	countChatOutput(o, []byte(`{"choices":[{"message":{"content":"hi"}}]}`))
	m = &Meter{}
	setOutCount(m, o)
	if m.OutReasoning != nil {
		t.Fatal("no reasoning must leave OutReasoning nil")
	}
	// Claude 格式：thinking 进推理计数
	o = newOutCounter(ds)
	countMessagesEvent(o, []byte(`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"`+reason+`"}}`))
	countMessagesEvent(o, []byte(`{"type":"content_block_start","content_block":{"type":"text","text":""}}`))
	countMessagesEvent(o, []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"`+answer+`"}}`))
	if o.Reasoning() != int64(nr) || o.Tokens() != int64(nr+na) {
		t.Fatalf("messages stream: total %d reasoning %d", o.Tokens(), o.Reasoning())
	}
}
