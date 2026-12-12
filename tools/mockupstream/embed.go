package main

// 向量与重排：POST /v1/embeddings、POST /v1/rerank（另挂不带 /v1 的同名路径）。
//
// embeddings（OpenAI 格式）：input 为字符串、字符串数组、token 数组或其数组；按文本内容生成确定性的单位向量
// （同一文本永远得到同一向量，不同文本不同），维度默认 16，可用请求的 dimensions 指定（1～4096）；
// encoding_format = base64 时返回 float32 小端字节的 base64（openai SDK 默认就是 base64）。
// usage = {prompt_tokens, total_tokens}，token 数按 tokens()（每 4 个字符 1 个）逐条累加，token 数组按个数。
//
// rerank（vLLM / Jina 格式，LiteLLM 的 hosted_vllm/ 转发到这里）：query + documents（字符串或 {"text": …}），
// relevance_score = query 与文档的词重合度（完全相同为 1），按分数降序，top_n 截断；usage = {total_tokens}
// （query 与每篇文档的 tokens() 之和）。return_documents 不为 false 时带 document.text。
//
// 模型名后缀同样生效：e429 / e500 / e401 / redirect、inflate（usage × 3）、overheadN（usage 加 N）、nousage（不返回 usage）、
// baddim（embeddings：批量里第二条起维度减 1，测验真的维度一致检查）、fixedid。

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"unicode"
)

// embedVector 按文本生成确定性的单位向量。
func embedVector(text string, dim int) []float64 {
	v := make([]float64, dim)
	var norm float64
	for i := range v {
		h := fnv.New64a()
		_, _ = h.Write([]byte(text))
		_, _ = h.Write([]byte{byte(i), byte(i >> 8)})
		x := float64(h.Sum64()%2_000_001)/1_000_000 - 1 // [-1, 1]
		v[i] = x
		norm += x * x
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		v[0], norm = 1, 1
	}
	for i := range v {
		v[i] = math.Round(v[i]/norm*1e6) / 1e6
	}
	return v
}

func base64Vector(v []float64) string {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(float32(x)))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// embedInputs 把 input 展开成逐条的（文本, token 数）；token 数组的文本用数字拼起来（只用于生成向量）。
func embedInputs(raw json.RawMessage) ([]string, []int) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}, []int{tokens(s)}
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
		return nil, nil
	}
	var nums []float64
	if json.Unmarshal(raw, &nums) == nil {
		b, _ := json.Marshal(nums)
		return []string{string(b)}, []int{len(nums)}
	}
	var texts []string
	var toks []int
	for _, e := range arr {
		if json.Unmarshal(e, &s) == nil {
			texts, toks = append(texts, s), append(toks, tokens(s))
			continue
		}
		var ns []float64
		if json.Unmarshal(e, &ns) == nil {
			texts, toks = append(texts, string(e)), append(toks, len(ns))
			continue
		}
		return nil, nil
	}
	return texts, toks
}

func reportUsage(f map[string]bool, n int) int {
	if f["inflate"] {
		n *= 3
	}
	return n + overheadN(f)
}

func embeddings(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     int             `json:"dimensions"`
		EncodingFormat string          `json:"encoding_format"`
	}
	_ = json.Unmarshal(body, &req)
	record(r, req.Model, body)
	f := flags(req.Model)
	if errorOut(w, f) {
		return
	}
	texts, toks := embedInputs(req.Input)
	if len(texts) == 0 {
		http.Error(w, `{"error":{"message":"mock: input is required","type":"invalid_request_error"}}`, 400)
		return
	}
	dim := req.Dimensions
	if dim <= 0 || dim > 4096 {
		dim = 16
	}
	data := make([]map[string]any, 0, len(texts))
	in := 0
	for i, t := range texts {
		d := dim
		if f["baddim"] && i > 0 {
			d = max(1, dim-1)
		}
		v := embedVector(t, d)
		var emb any = v
		if req.EncodingFormat == "base64" {
			emb = base64Vector(v)
		}
		data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": emb})
		in += toks[i]
	}
	out := map[string]any{"object": "list", "data": data, "model": req.Model}
	if !f["nousage"] {
		n := reportUsage(f, in)
		out["usage"] = map[string]any{"prompt_tokens": n, "total_tokens": n}
	}
	if f["fixedid"] {
		out["id"] = respID(f, "emb-mock-")
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// words 是小写后的词集合（字母数字连续段；中文按单字）。
func words(s string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out[cur.String()] = true
			cur.Reset()
		}
	}
	for _, c := range strings.ToLower(s) {
		switch {
		case c > 0x2E80 && unicode.IsLetter(c):
			flush()
			out[string(c)] = true
		case unicode.IsLetter(c) || unicode.IsDigit(c):
			cur.WriteRune(c)
		default:
			flush()
		}
	}
	flush()
	return out
}

// relevance 是 query 与文档的词重合度：|交集| / |并集|，完全相同为 1，保留 6 位小数。
func relevance(q, d string) float64 {
	if strings.TrimSpace(q) == strings.TrimSpace(d) {
		return 1
	}
	a, b := words(q), words(d)
	inter := 0
	for k := range a {
		if b[k] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return math.Round(float64(inter)/float64(union)*1e6) / 1e6
}

func rerank(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model           string            `json:"model"`
		Query           string            `json:"query"`
		Documents       []json.RawMessage `json:"documents"`
		TopN            int               `json:"top_n"`
		ReturnDocuments *bool             `json:"return_documents"`
	}
	_ = json.Unmarshal(body, &req)
	record(r, req.Model, body)
	f := flags(req.Model)
	if errorOut(w, f) {
		return
	}
	if strings.TrimSpace(req.Query) == "" || len(req.Documents) == 0 {
		http.Error(w, `{"error":{"message":"mock: query and documents are required","type":"invalid_request_error"}}`, 400)
		return
	}
	type res struct {
		Index int
		Score float64
		Text  string
	}
	in := tokens(req.Query)
	results := make([]res, 0, len(req.Documents))
	for i, raw := range req.Documents {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			var obj struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(raw, &obj)
			text = obj.Text
		}
		in += tokens(text)
		results = append(results, res{Index: i, Score: relevance(req.Query, text), Text: text})
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	if req.TopN > 0 && req.TopN < len(results) {
		results = results[:req.TopN]
	}
	withDoc := req.ReturnDocuments == nil || *req.ReturnDocuments
	list := make([]map[string]any, 0, len(results))
	for _, x := range results {
		m := map[string]any{"index": x.Index, "relevance_score": x.Score}
		if withDoc {
			m["document"] = map[string]any{"text": x.Text}
		}
		list = append(list, m)
	}
	out := map[string]any{"id": respID(f, "rerank-mock-"), "model": req.Model, "results": list}
	if !f["nousage"] {
		out["usage"] = map[string]any{"total_tokens": reportUsage(f, in)}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
