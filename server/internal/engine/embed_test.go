package engine

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// 向量模型照用 openai/，重排模型用 hosted_vllm/（…/v1 → …/v1/rerank）；只支持 OpenAI 协议。
func TestBuildEmbedKinds(t *testing.T) {
	base := DeploymentSpec{ListingID: "lst_x", ModelCode: "m", Protocol: enum.ProtocolOpenAI, UpstreamModel: "bge-m3",
		BaseURL: "https://relay.example.com", Prices: money.Prices{In: 500_000}, Weight: 1, RouteTier: enum.TierNormal}
	cases := []struct {
		kind   int16
		prefix string
	}{{0, "openai/"}, {enum.ModelChat, "openai/"}, {enum.ModelEmbedding, "openai/"}, {enum.ModelRerank, "hosted_vllm/"}}
	for _, c := range cases {
		s := base
		s.Kind = c.kind
		d, err := Build(s)
		if err != nil || d.LiteLLMParams.Model != c.prefix+"bge-m3" || d.LiteLLMParams.APIBase != "https://relay.example.com/v1" {
			t.Fatalf("kind %d: %+v %v", c.kind, d.LiteLLMParams, err)
		}
	}
	s := base
	s.Kind, s.Protocol = enum.ModelEmbedding, enum.ProtocolAnthropic
	if _, err := Build(s); err == nil {
		t.Fatal("anthropic embedding should fail")
	}
	for in, want := range map[string]int16{"aembedding": enum.CallEmbeddings, "embedding": enum.CallEmbeddings, "arerank": enum.CallRerank, "acompletion": enum.CallChat} {
		if got := callTypeOf(in); got != want {
			t.Fatalf("callTypeOf(%s) = %d", in, got)
		}
	}
}
