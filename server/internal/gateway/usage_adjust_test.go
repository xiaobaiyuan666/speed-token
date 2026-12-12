package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 2026-11-24 上线联调的真实数字：上游 prompt 4228（缓存 3974），附加量快照 4215，平台计数 13 → 买家看到 13（缓存 13），与账单一致。
func TestUsageAdjust(t *testing.T) {
	snap, mn, in := int64(4215), int64(4215), int64(13)
	m := &Meter{OverheadIn: &snap, OverheadMinIn: &mn, OverheadBearer: enum.OverheadSeller, InCount: &in}
	l := &Listing{PriceIn: 332_000, PriceCR: 33_200, PriceCW: 332_000}
	a := usageAdjustOf(m, l)
	body := []byte(`{"id":"x","usage":{"prompt_tokens":4228,"completion_tokens":42,"total_tokens":4270,"prompt_tokens_details":{"cached_tokens":3974}}}`)
	out, ch := a.adjustJSON(body, false)
	var got struct {
		Usage struct {
			Prompt  int64 `json:"prompt_tokens"`
			Total   int64 `json:"total_tokens"`
			Details struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &got); err != nil || !ch || got.Usage.Prompt != 13 || got.Usage.Details.Cached != 13 || got.Usage.Total != 55 {
		t.Fatalf("chat %s", out)
	}
	// messages 流式 message_start：message.usage 里扣，去掉 iterations
	ev := []byte(`{"type":"message_start","message":{"id":"m","usage":{"input_tokens":4228,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"iterations":[{"input_tokens":4228}]}}}`)
	out, ch = a.adjustJSON(ev, true)
	if !ch || !strings.Contains(string(out), `"input_tokens":13`) || strings.Contains(string(out), "iterations") {
		t.Fatalf("messages %s", out)
	}
	// 买家承担 / 没有附加量：不改
	m.OverheadBearer = enum.OverheadBuyer
	if a := usageAdjustOf(m, l); a != nil {
		t.Fatal("买家承担不应改")
	}
	m.OverheadBearer, snap = enum.OverheadSeller, 0
	if a := usageAdjustOf(m, l); a != nil {
		t.Fatal("没有附加量不应改")
	}
	// 上游这次没注入（总量 = 平台计数）：不改
	snap = 4215
	if _, ch := usageAdjustOf(m, l).adjustJSON([]byte(`{"usage":{"prompt_tokens":13,"completion_tokens":5}}`), false); ch {
		t.Fatal("没注入时不应改")
	}
}
