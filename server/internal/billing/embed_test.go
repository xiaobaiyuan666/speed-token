package billing

import (
	"testing"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

// 向量、重排只按输入计费。

func TestEmbedBilled(t *testing.T) {
	u := engine.Usage{InputTokens: 100, OutputTokens: 30, CacheReadTokens: 5, CacheWriteTokens: 2, ReasoningTokens: 1}
	if got := EmbedBilled(enum.CallChat, u); got != u {
		t.Fatalf("chat must be unchanged: %+v", got)
	}
	for _, ct := range []int16{enum.CallEmbeddings, enum.CallRerank} {
		got := EmbedBilled(ct, u)
		if got != (engine.Usage{InputTokens: 107}) {
			t.Fatalf("call type %d: %+v", ct, got)
		}
	}
}

// 入账：上游报了 completion_tokens 也只按输入价扣；usage_records.call_type 记 embeddings。
func TestIngestEmbeddingsInputOnly(t *testing.T) {
	f := newFixture(t)
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read,
		ref_price_cache_write, count_method, kind) VALUES ('emb-x', 'Emb X', 'test', 1, 500000, 0, 500000, 500000, 2, 2)`)
	lst, _ := f.newListing(f.seller, "emb-x", 500_000, 8_000_000, 500_000, 500_000) // 输出价故意不为 0：也不能被用到
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(lst)
	m.CallType = enum.CallEmbeddings
	m.Usage = engine.Usage{InputTokens: 20_000, OutputTokens: 5_000}
	m.MeterIn, m.MeterOut = i64(20_000), i64(0)
	m.EngineCostRaw = ""
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var cost, in, out int64
	var ct int16
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, in_tokens, out_tokens, call_type FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&cost, &in, &out, &ct); err != nil {
		t.Fatal(err)
	}
	// 20,000 × 0.50 元 / 百万 = 0.01 元 = 10,000 微元
	if cost != 10_000 || in != 20_000 || out != 0 || ct != enum.CallEmbeddings {
		t.Fatalf("cost %d in %d out %d call_type %d", cost, in, out, ct)
	}
}
