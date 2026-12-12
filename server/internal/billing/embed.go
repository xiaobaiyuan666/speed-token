package billing

import (
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

// EmbedBilled 是向量、重排调用（call_type = embeddings / rerank）的计费 token：只按输入计费，四项单价里只用输入价。
// 上游若在 usage 里报了 completion_tokens，不计费、输出记 0；缓存字段并进输入、按输入价。
// 对话类调用原样返回。
func EmbedBilled(callType int16, u engine.Usage) engine.Usage {
	if !enum.IsEmbedLike(callType) {
		return u
	}
	return engine.Usage{InputTokens: u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens}
}
