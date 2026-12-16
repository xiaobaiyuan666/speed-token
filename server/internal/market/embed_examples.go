package market

import (
	"fmt"

	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/enum"
)

// modelKind 是目录模型类型（没设时按对话）。
func modelKind(m *catalog.Model) int16 { return catalog.KindOf(m) }

// 向量与重排模型的调用示例：模型详情的快速买入面板、Key 创建弹窗里用。
// 对话模型返回 nil（沿用 Examples）。键：curl_embeddings / python_embeddings / typescript_embeddings，
// curl_rerank / python_rerank / typescript_rerank。Key 用占位符 KeyPlaceholder，前端拿明文替换。
func EmbedExamples(base, model string, kind int16, fallback bool) map[string]string {
	return embedExamples(base, model, kind, exampleHeader(fallback, ""))
}
func embedExamples(base, model string, kind int16, h requestHeader) map[string]string {
	fb, fbPy, fbTS := h.snippets()
	k := KeyPlaceholder
	switch kind {
	case enum.ModelEmbedding:
		return map[string]string{
			"curl_embeddings": fmt.Sprintf("curl %s/v1/embeddings \\\n  -H 'Authorization: Bearer %s' \\\n  -H 'Content-Type: application/json'%s \\\n  -d '{\"model\": \"%s\", \"input\": [\"今天天气不错\", \"The weather is nice today\"]}'",
				base, k, fb, model),
			"python_embeddings": fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=\"%s/v1\", api_key=\"%s\")\nresp = client.embeddings.create(\n    model=\"%s\",\n    input=[\"今天天气不错\", \"The weather is nice today\"],%s\n)\nprint(len(resp.data[0].embedding), resp.usage.prompt_tokens)",
				base, k, model, fbPy),
			"typescript_embeddings": fmt.Sprintf("import OpenAI from 'openai';\n\nconst client = new OpenAI({ baseURL: '%s/v1', apiKey: '%s' });\nconst resp = await client.embeddings.create({\n  model: '%s',\n  input: ['今天天气不错', 'The weather is nice today'],\n}, {%s\n});\nconsole.log(resp.data[0].embedding.length, resp.usage.prompt_tokens);",
				base, k, model, fbTS),
		}
	case enum.ModelRerank:
		hdrPy := ""
		hdrTS := ""
		if h.key != "" {
			hdrPy = fmt.Sprintf(`, "%s": "%s"`, h.key, h.value)
			hdrTS = fmt.Sprintf(`, '%s': '%s'`, h.key, h.value)
		}
		return map[string]string{
			"curl_rerank": fmt.Sprintf("curl %s/v1/rerank \\\n  -H 'Authorization: Bearer %s' \\\n  -H 'Content-Type: application/json'%s \\\n  -d '{\"model\": \"%s\", \"query\": \"法国的首都是哪里？\", \"documents\": [\"巴黎是法国的首都。\", \"长城很长。\", \"光合作用产生氧气。\"], \"top_n\": 2}'",
				base, k, fb, model),
			"python_rerank": fmt.Sprintf("import requests\n\nresp = requests.post(\n    \"%s/v1/rerank\",\n    headers={\"Authorization\": \"Bearer %s\"%s},\n    json={\n        \"model\": \"%s\",\n        \"query\": \"法国的首都是哪里？\",\n        \"documents\": [\"巴黎是法国的首都。\", \"长城很长。\", \"光合作用产生氧气。\"],\n        \"top_n\": 2,\n    },\n)\nfor r in resp.json()[\"results\"]:\n    print(r[\"index\"], r[\"relevance_score\"])",
				base, k, hdrPy, model),
			"typescript_rerank": fmt.Sprintf("const resp = await fetch('%s/v1/rerank', {\n  method: 'POST',\n  headers: { 'Authorization': 'Bearer %s', 'Content-Type': 'application/json'%s },\n  body: JSON.stringify({\n    model: '%s',\n    query: '法国的首都是哪里？',\n    documents: ['巴黎是法国的首都。', '长城很长。', '光合作用产生氧气。'],\n    top_n: 2,\n  }),\n});\nconst { results } = await resp.json();\nconsole.log(results);",
				base, k, hdrTS, model),
		}
	}
	return nil
}

// interfacesOf 按模型类型给出支持的推理接口。
func interfacesOf(kind int16, native int64) Interfaces {
	switch kind {
	case enum.ModelEmbedding:
		return Interfaces{Embeddings: true}
	case enum.ModelRerank:
		return Interfaces{Rerank: true}
	}
	return Interfaces{ChatCompletions: true, Messages: true, MessagesNativeListings: native}
}
