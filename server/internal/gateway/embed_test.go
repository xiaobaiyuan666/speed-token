package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

// /v1/embeddings、/v1/rerank。

func TestEmbedPathAndKindCheck(t *testing.T) {
	if embedPath(enum.CallEmbeddings) != "/v1/embeddings" || embedPath(enum.CallRerank) != "/v1/rerank" || embedPath(enum.CallChat) != "" {
		t.Fatal("embedPath")
	}
	body := func(s string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(s), &m)
		return m
	}
	cases := []struct {
		ct   int16
		kind int16
		b    string
		st   bool
		want *apiErr
	}{
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":"hi"}`, false, nil},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":["a","b"]}`, false, nil},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":[1,2,3]}`, false, nil},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":[[1,2],[3]]}`, false, nil},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":[]}`, false, errEmbedInput},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":[{"x":1}]}`, false, errEmbedInput},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{}`, false, errEmbedInput},
		{enum.CallEmbeddings, enum.ModelEmbedding, `{"input":"hi"}`, true, errEmbedStream},
		{enum.CallRerank, enum.ModelRerank, `{"query":"q","documents":["a"]}`, false, nil},
		{enum.CallRerank, enum.ModelRerank, `{"query":"","documents":["a"]}`, false, errRerankQuery},
		{enum.CallRerank, enum.ModelRerank, `{"query":"q","documents":[]}`, false, errRerankDocuments},
		{enum.CallEmbeddings, enum.ModelChat, `{"input":"hi"}`, false, errKindChatOnly},
		{enum.CallEmbeddings, 0, `{"input":"hi"}`, false, errKindChatOnly},
		{enum.CallRerank, enum.ModelEmbedding, `{"query":"q","documents":["a"]}`, false, errKindEmbedding},
		{enum.CallChat, enum.ModelEmbedding, `{}`, false, errKindEmbedding},
		{enum.CallMessages, enum.ModelRerank, `{}`, false, errKindRerank},
		{enum.CallChat, enum.ModelChat, `{}`, true, nil},
		{enum.CallResponses, 0, `{}`, false, nil},
	}
	for i, c := range cases {
		x := &exchange{ct: c.ct, model: &Model{Kind: c.kind}, body: body(c.b), stream: c.st}
		if got := x.checkKind(); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

func TestCountEmbedInput(t *testing.T) {
	count := func(ct int16, s string) int64 {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(s), &m)
		c := newInputCounter(Coef{})
		countEmbedInput(c, ct, m)
		return c.Tokens()
	}
	one := count(enum.CallEmbeddings, `{"input":"hello world, this is a test"}`)
	two := count(enum.CallEmbeddings, `{"input":["hello world, this is a test","hello world, this is a test"]}`)
	if one <= 0 || two < 2*one-2 {
		t.Fatalf("string counts: one=%d two=%d", one, two)
	}
	if n := count(enum.CallEmbeddings, `{"input":[101,102,103,104]}`); n != 4 {
		t.Fatalf("token array: %d", n)
	}
	if n := count(enum.CallEmbeddings, `{"input":[[1,2,3],[4,5]]}`); n != 5 {
		t.Fatalf("token arrays: %d", n)
	}
	q := count(enum.CallRerank, `{"query":"capital of france","documents":[]}`)
	qd := count(enum.CallRerank, `{"query":"capital of france","documents":["Paris is the capital",{"text":"Berlin is in Germany"}]}`)
	if q <= 0 || qd <= q {
		t.Fatalf("rerank counts q=%d qd=%d", q, qd)
	}
	// 对话开销不加：同样的文本，向量计数不高于 chat 计数
	var chat map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"hello world, this is a test"}]}`), &chat)
	cc := newInputCounter(Coef{})
	countChatInput(cc, chat)
	if one >= cc.Tokens() {
		t.Fatalf("embedding count %d should be below chat count %d", one, cc.Tokens())
	}
}

func TestReadEmbedUsage(t *testing.T) {
	cases := []struct {
		b    string
		in   int64
		seen bool
	}{
		{`{"usage":{"prompt_tokens":7,"total_tokens":7}}`, 7, true},
		{`{"usage":{"total_tokens":9}}`, 9, true},
		{`{"usage":{"prompt_tokens":5,"completion_tokens":99,"total_tokens":104}}`, 5, true},
		{`{"meta":{"billed_units":{"total_tokens":11},"tokens":{"input_tokens":11}}}`, 11, true},
		{`{"meta":{"billed_units":{"total_tokens":12},"tokens":{"input_tokens":0}}}`, 12, true},
		{`{"meta":{"billed_units":{"search_units":1}}}`, 0, false},
		{`{"data":[]}`, 0, false},
		{`not json`, 0, false},
	}
	for _, c := range cases {
		u, ok := engine.ReadEmbedUsage([]byte(c.b))
		if ok != c.seen || u.InputTokens != c.in || u.OutputTokens != 0 || u.CacheReadTokens != 0 {
			t.Errorf("%s: got %+v %v", c.b, u, ok)
		}
	}
}

func TestCleanEmbedBody(t *testing.T) {
	c := newRespCleaner("emb-1")
	out := string(c.cleanEmbedBody([]byte(`{"object":"list","model":"lst_abc","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],
		"usage":{"prompt_tokens":3,"total_tokens":3,"cost":0.01},"_hidden_params":{"x":1},"litellm_meta":1}`), enum.CallEmbeddings))
	if !strings.Contains(out, `"model":"emb-1"`) || strings.Contains(out, "cost") || strings.Contains(out, "hidden") ||
		strings.Contains(out, "litellm") || !strings.Contains(out, `"embedding":[0.1,0.2]`) {
		t.Fatalf("clean embeddings: %s", out)
	}
	out = string(c.cleanEmbedBody([]byte(`{"id":"r1","results":[{"index":0,"relevance_score":0.9}],"meta":{"tokens":{"input_tokens":4}},"provider_specific_fields":{}}`), enum.CallRerank))
	if strings.Contains(out, "provider_specific") || !strings.Contains(out, `"relevance_score":0.9`) || !strings.Contains(out, `"meta"`) {
		t.Fatalf("clean rerank: %s", out)
	}
}

// ---- 数据库 + 假引擎 ----

// embedEngine 是只认 /v1/embeddings、/v1/rerank 的假引擎（LiteLLM 外形：rerank 返回 hosted_vllm 转换后的 meta）。
type embedEngine struct {
	mu    sync.Mutex
	srv   *httptest.Server
	paths []string
	model []string
	beh   string
	ids   map[string]string // 统一模型名 → 挂牌 ID（组内选路时回 x-litellm-model-id）
}

func newEmbedEngine(t *testing.T) *embedEngine {
	e := &embedEngine{ids: map[string]string{}}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		e.mu.Lock()
		e.paths, e.model = append(e.paths, r.URL.Path), append(e.model, body.Model)
		beh := e.beh
		id := body.Model
		if v, ok := e.ids[body.Model]; ok {
			id = v
		}
		e.mu.Unlock()
		w.Header().Set("x-litellm-model-id", id)
		w.Header().Set("Content-Type", "application/json")
		if beh == "e500" {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":{"message":"upstream SECRET","type":"internal_server_error","code":"500"}}`)
			return
		}
		switch r.URL.Path {
		case "/v1/embeddings":
			fmt.Fprintf(w, `{"object":"list","model":%q,"data":[{"object":"embedding","index":0,"embedding":[0.1,-0.2,0.3]}],
				"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12,"cost":0.1}}`, body.Model)
		case "/v1/rerank":
			fmt.Fprint(w, `{"id":"rr-1","results":[{"index":1,"relevance_score":0.92},{"index":0,"relevance_score":0.1}],
				"meta":{"billed_units":{"total_tokens":15},"tokens":{"input_tokens":15}}}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"message":"nope","type":"not_found","code":"404"}}`)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func TestEmbeddingsAndRerankEndToEnd(t *testing.T) {
	ee := newEmbedEngine(t)
	f := newFx(t, ee.srv.URL)
	seller := f.user()
	f.model(modelSpec{Code: "emb-1"})
	f.model(modelSpec{Code: "rr-1"})
	f.model(modelSpec{Code: "chat-1", MaxOutput: 1024})
	f.exec(`UPDATE models_catalog SET kind = $2 WHERE model_code = $1`, "emb-1", enum.ModelEmbedding)
	f.exec(`UPDATE models_catalog SET kind = $2 WHERE model_code = $1`, "rr-1", enum.ModelRerank)
	le := f.listing(listingSpec{Model: "emb-1", Seller: seller, PriceIn: 500_000, PriceOut: 0})
	lr := f.listing(listingSpec{Model: "rr-1", Seller: seller, PriceIn: 1_000_000, PriceOut: 0})
	f.listing(listingSpec{Model: "chat-1", Seller: seller})
	ee.ids["emb-1"], ee.ids["rr-1"] = le.Ext, lr.Ext
	f.g.snaps.Invalidate()
	_, secret, _, _ := f.buyer(rich, keySpec{})
	hdr := bearer(secret)

	r := f.do("POST", "/v1/embeddings", map[string]any{"model": "emb-1", "input": []string{"hello world", "你好"}, "user": "u1"}, hdr)
	if r.Status != 200 {
		t.Fatalf("embeddings status %d %s", r.Status, r.Body)
	}
	if !strings.Contains(r.Body, `"model":"emb-1"`) || strings.Contains(r.Body, "cost") || r.Header.Get("X-ST-Listing") != le.Short {
		t.Fatalf("embeddings body/headers: %s %v", r.Body, r.Header)
	}
	ms := f.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 {
		t.Fatalf("meters %d", len(ms))
	}
	m := ms[0]
	if num(m["call_type"]) != int64(enum.CallEmbeddings) || num(m["upstream_in"]) != 7 || num(m["upstream_out"]) != 0 ||
		num(m["out_count"]) != 0 || num(m["in_count"]) <= 0 || num(m["listing_id"]) != le.ID || m["is_stream"] != false {
		t.Fatalf("embeddings meter: %+v", m)
	}

	r = f.do("POST", "/v1/rerank", map[string]any{"model": "rr-1", "query": "capital of France", "documents": []string{"Berlin", "Paris"}, "top_n": 2}, hdr)
	if r.Status != 200 || !strings.Contains(r.Body, `"relevance_score":0.92`) || r.Header.Get("X-ST-Listing") != lr.Short {
		t.Fatalf("rerank: %d %s", r.Status, r.Body)
	}
	m = f.meters(r.Header.Get("X-ST-Request-Id"))[0]
	if num(m["call_type"]) != int64(enum.CallRerank) || num(m["upstream_in"]) != 15 || num(m["upstream_out"]) != 0 || num(m["out_count"]) != 0 {
		t.Fatalf("rerank meter: %+v", m)
	}

	ee.mu.Lock()
	paths := append([]string(nil), ee.paths...)
	ee.mu.Unlock()
	if len(paths) != 2 || paths[0] != "/v1/embeddings" || paths[1] != "/v1/rerank" {
		t.Fatalf("engine paths %v", paths)
	}

	// 类型不对、流式、缺字段：400，不转发
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"/v1/embeddings", map[string]any{"model": "chat-1", "input": "x"}},
		{"/v1/chat/completions", chatBody("emb-1", nil)},
		{"/v1/rerank", map[string]any{"model": "emb-1", "query": "q", "documents": []string{"a"}}},
		{"/v1/embeddings", map[string]any{"model": "emb-1", "input": "x", "stream": true}},
		{"/v1/embeddings", map[string]any{"model": "emb-1"}},
		{"/v1/rerank", map[string]any{"model": "rr-1", "query": "q"}},
	} {
		r := f.do("POST", c.path, c.body, hdr)
		if r.Status != 400 || r.code() != "invalid_request" {
			t.Fatalf("%s %v: %d %s", c.path, c.body, r.Status, r.Body)
		}
	}
	ee.mu.Lock()
	n := len(ee.paths)
	ee.mu.Unlock()
	if n != 2 {
		t.Fatalf("rejected requests were forwarded: %d", n)
	}

	// 上游失败：OpenAI 风格错误体，不回显上游原文
	ee.mu.Lock()
	ee.beh = "e500"
	ee.mu.Unlock()
	r = f.do("POST", "/v1/embeddings", map[string]any{"model": "emb-1", "input": "x"}, hdr)
	if r.Status < 500 || strings.Contains(r.Body, "SECRET") {
		t.Fatalf("upstream error: %d %s", r.Status, r.Body)
	}
}
