package market

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 向量、重排模型的示例与接口说明。
func TestEmbedExamples(t *testing.T) {
	if EmbedExamples("https://x", "m", enum.ModelChat, false) != nil {
		t.Fatal("chat uses Examples")
	}
	e := EmbedExamples("https://x", "bge-m3", enum.ModelEmbedding, true)
	for _, k := range []string{"curl_embeddings", "python_embeddings", "typescript_embeddings"} {
		if !strings.Contains(e[k], "bge-m3") || !strings.Contains(e[k], KeyPlaceholder) || !strings.Contains(e[k], "X-ST-Fallback") {
			t.Fatalf("%s: %s", k, e[k])
		}
	}
	if !strings.Contains(e["curl_embeddings"], "https://x/v1/embeddings") {
		t.Fatal(e["curl_embeddings"])
	}
	r := EmbedExamples("https://x", "rr", enum.ModelRerank, false)
	for _, k := range []string{"curl_rerank", "python_rerank", "typescript_rerank"} {
		if !strings.Contains(r[k], "https://x/v1/rerank") || !strings.Contains(r[k], "documents") || strings.Contains(r[k], "X-ST-Fallback") {
			t.Fatalf("%s: %s", k, r[k])
		}
	}
	if i := interfacesOf(enum.ModelEmbedding, 3); !i.Embeddings || i.ChatCompletions || i.Messages || i.Rerank {
		t.Fatalf("%+v", i)
	}
	if i := interfacesOf(enum.ModelChat, 3); !i.ChatCompletions || !i.Messages || i.MessagesNativeListings != 3 || i.Embeddings {
		t.Fatalf("%+v", i)
	}
}
