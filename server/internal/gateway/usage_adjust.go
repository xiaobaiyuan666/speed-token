package gateway

import (
	"encoding/json"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/overhead"
)

// 响应里的 usage 扣掉卖家承担的附加提示词（2026-11-24，上线联调发现）：上游中转每次注入的隐藏提示词（附加量）在
// 「卖家承担」时计费已经扣掉，但响应 usage 原样转发了上游的数（例如 prompt_tokens 4228，实际只按 13 计费），买家对账会困惑。
// 这里用与计费同一套纯函数（overhead.Adj / ClampUncal / Deduct）从输入桶里扣掉附加量再写回：
//   - chat：prompt_tokens（含缓存）、prompt_tokens_details.cached_tokens、total_tokens；
//   - messages：input_tokens、cache_read_input_tokens、cache_creation_input_tokens；去掉 iterations（上游的逐轮明细，含附加量）。
// 买家承担、没有附加量、平台没有输入计数时不改。计费若因计量偏差改用平台计数，响应与账单可能仍有细小差别，以账单为准。

type usageAdj struct {
	snap, min, inCount int64
	uncal              bool
	prices             overhead.Prices
}

func usageAdjustOf(m *Meter, l *Listing) *usageAdj {
	if m == nil || l == nil || m.OverheadIn == nil || *m.OverheadIn <= 0 || m.OverheadBearer != enum.OverheadSeller || m.InCount == nil {
		return nil
	}
	a := &usageAdj{snap: *m.OverheadIn, inCount: *m.InCount, uncal: m.InUncalibrated,
		prices: overhead.Prices{Input: l.PriceIn, CacheRead: l.PriceCR, CacheWrite: l.PriceCW}}
	if m.OverheadMinIn != nil {
		a.min = *m.OverheadMinIn
	}
	return a
}

func (a *usageAdj) deduct(b overhead.Buckets) overhead.Buckets {
	up := b.Total()
	adj := overhead.Adj(a.snap, up, a.inCount)
	if a.uncal {
		adj = overhead.ClampUncal(adj, a.min, a.snap, up)
	}
	return overhead.Deduct(b, adj, a.prices)
}

func numOf(raw json.RawMessage) (int64, bool) {
	var n int64
	if raw == nil || json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

func numRaw(n int64) json.RawMessage { b, _ := json.Marshal(n); return b }

// chatUsage 改一个 chat usage 对象；返回是否改过。
func (a *usageAdj) chatUsage(u map[string]json.RawMessage) bool {
	prompt, ok := numOf(u["prompt_tokens"])
	if !ok {
		return false
	}
	var details map[string]json.RawMessage
	var cached int64
	if raw, ok := u["prompt_tokens_details"]; ok && json.Unmarshal(raw, &details) == nil {
		cached, _ = numOf(details["cached_tokens"])
	}
	cached = min(max(cached, 0), prompt)
	nb := a.deduct(overhead.Buckets{Input: prompt - cached, CacheRead: cached})
	np := nb.Input + nb.CacheRead
	if np == prompt {
		return false
	}
	u["prompt_tokens"] = numRaw(np)
	if details != nil {
		details["cached_tokens"] = numRaw(nb.CacheRead)
		if b, err := json.Marshal(details); err == nil {
			u["prompt_tokens_details"] = b
		}
	}
	if comp, ok := numOf(u["completion_tokens"]); ok {
		u["total_tokens"] = numRaw(np + comp)
	}
	return true
}

// messagesUsage 改一个 Anthropic usage 对象；返回是否改过。
func (a *usageAdj) messagesUsage(u map[string]json.RawMessage) bool {
	in, ok := numOf(u["input_tokens"])
	if !ok {
		return false
	}
	cr, _ := numOf(u["cache_read_input_tokens"])
	cw, _ := numOf(u["cache_creation_input_tokens"])
	nb := a.deduct(overhead.Buckets{Input: in, CacheRead: cr, CacheWrite: cw})
	if nb == (overhead.Buckets{Input: in, CacheRead: cr, CacheWrite: cw}) {
		return false
	}
	u["input_tokens"] = numRaw(nb.Input)
	if _, ok := u["cache_read_input_tokens"]; ok {
		u["cache_read_input_tokens"] = numRaw(nb.CacheRead)
	}
	if _, ok := u["cache_creation_input_tokens"]; ok {
		u["cache_creation_input_tokens"] = numRaw(nb.CacheWrite)
	}
	delete(u, "iterations")
	return true
}

// adjustTop 改顶层对象里的 usage（以及 messages 流式 message_start 的 message.usage）。
func (a *usageAdj) adjustTop(top map[string]json.RawMessage, messages bool) bool {
	edit := func(holder map[string]json.RawMessage) bool {
		raw, ok := holder["usage"]
		if !ok {
			return false
		}
		var u map[string]json.RawMessage
		if json.Unmarshal(raw, &u) != nil || u == nil {
			return false
		}
		var ch bool
		if messages {
			ch = a.messagesUsage(u)
		} else {
			ch = a.chatUsage(u)
		}
		if ch {
			if b, err := json.Marshal(u); err == nil {
				holder["usage"] = b
			}
		}
		return ch
	}
	changed := edit(top)
	if messages {
		if raw, ok := top["message"]; ok {
			var msg map[string]json.RawMessage
			if json.Unmarshal(raw, &msg) == nil && msg != nil && edit(msg) {
				if b, err := json.Marshal(msg); err == nil {
					top["message"], changed = b, true
				}
			}
		}
	}
	return changed
}

// adjustJSON 改一段 JSON（非流式响应体或一个流式事件的 data）；a 为 nil 或没改时原样返回。
func (a *usageAdj) adjustJSON(d []byte, messages bool) ([]byte, bool) {
	if a == nil {
		return d, false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(d, &top) != nil || top == nil || !a.adjustTop(top, messages) {
		return d, false
	}
	return encodeJSON(top), true
}
