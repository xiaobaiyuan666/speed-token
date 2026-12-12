package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mockupstream 的 /v1/embeddings、/v1/rerank。

func postJSON(t *testing.T, h http.HandlerFunc, path, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestEmbeddingsDeterministic(t *testing.T) {
	code, a := postJSON(t, embeddings, "/v1/embeddings", `{"model":"mock-embedding-3","input":["hello world","短文本"]}`)
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	_, b := postJSON(t, embeddings, "/v1/embeddings", `{"model":"mock-embedding-3","input":["hello world","短文本"]}`)
	da, db := a["data"].([]any), b["data"].([]any)
	if len(da) != 2 {
		t.Fatalf("data = %v", a)
	}
	ea := da[0].(map[string]any)["embedding"].([]any)
	eb := db[0].(map[string]any)["embedding"].([]any)
	if len(ea) != 16 || len(da[1].(map[string]any)["embedding"].([]any)) != 16 {
		t.Fatalf("default dim want 16, got %d", len(ea))
	}
	for i := range ea {
		if ea[i] != eb[i] {
			t.Fatal("same text must give same vector")
		}
	}
	e2 := da[1].(map[string]any)["embedding"].([]any)
	if ea[0] == e2[0] && ea[1] == e2[1] {
		t.Fatal("different texts should differ")
	}
	u := a["usage"].(map[string]any)
	want := float64(tokens("hello world") + tokens("短文本"))
	if u["prompt_tokens"] != want || u["total_tokens"] != want {
		t.Fatalf("usage %v want %v", u, want)
	}
}

func TestEmbeddingsOptions(t *testing.T) {
	_, a := postJSON(t, embeddings, "/v1/embeddings", `{"model":"m","input":"abc","dimensions":8,"encoding_format":"base64"}`)
	s := a["data"].([]any)[0].(map[string]any)["embedding"].(string)
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != 8*4 {
		t.Fatalf("base64 vector bytes=%d err=%v", len(raw), err)
	}
	_, b := postJSON(t, embeddings, "/v1/embeddings", `{"model":"m+baddim+inflate","input":["a","b"]}`)
	d := b["data"].([]any)
	if len(d[0].(map[string]any)["embedding"].([]any)) == len(d[1].(map[string]any)["embedding"].([]any)) {
		t.Fatal("baddim should change dimension of second vector")
	}
	if b["usage"].(map[string]any)["prompt_tokens"] != float64(6) {
		t.Fatalf("inflate usage %v", b["usage"])
	}
	_, c := postJSON(t, embeddings, "/v1/embeddings", `{"model":"m+nousage","input":[[1,2,3],[4,5]]}`)
	if _, ok := c["usage"]; ok || len(c["data"].([]any)) != 2 {
		t.Fatalf("nousage / token arrays: %v", c)
	}
	if code, _ := postJSON(t, embeddings, "/v1/embeddings", `{"model":"m"}`); code != 400 {
		t.Fatalf("missing input status %d", code)
	}
	if code, _ := postJSON(t, embeddings, "/v1/embeddings", `{"model":"m+e429","input":"x"}`); code != 429 {
		t.Fatalf("e429 status %d", code)
	}
}

func TestRerank(t *testing.T) {
	code, a := postJSON(t, rerank, "/v1/rerank", `{"model":"mock-rerank-1","query":"capital of France","top_n":2,
		"documents":["The Great Wall is long","Paris is the capital of France",{"text":"capital of France"}]}`)
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	rs := a["results"].([]any)
	if len(rs) != 2 {
		t.Fatalf("top_n: %v", rs)
	}
	first := rs[0].(map[string]any)
	if first["index"] != float64(2) || first["relevance_score"] != float64(1) {
		t.Fatalf("exact match should rank first: %v", first)
	}
	if rs[1].(map[string]any)["index"] != float64(1) {
		t.Fatalf("second: %v", rs[1])
	}
	if first["document"].(map[string]any)["text"] != "capital of France" {
		t.Fatalf("document text: %v", first)
	}
	u := a["usage"].(map[string]any)["total_tokens"].(float64)
	want := tokens("capital of France")*2 + tokens("The Great Wall is long") + tokens("Paris is the capital of France")
	if int(u) != want {
		t.Fatalf("usage %v want %d", u, want)
	}
	_, b := postJSON(t, rerank, "/v1/rerank", `{"model":"m","query":"q","documents":["a"],"return_documents":false}`)
	if _, ok := b["results"].([]any)[0].(map[string]any)["document"]; ok {
		t.Fatal("return_documents=false should drop document")
	}
	if code, _ := postJSON(t, rerank, "/v1/rerank", `{"model":"m","query":"q","documents":[]}`); code != 400 {
		t.Fatalf("empty documents status %d", code)
	}
}
