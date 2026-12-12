package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 缓存亲和：同一把 Key 的同一会话 60 分钟内粘在同一个挂牌上，
// 让上游的提示词缓存命中（缓存读按缓存价计费，买家省钱）。
//
//   - 会话：请求头 X-ST-Session（≤ 128 字符）；没有时取 sha256(模型 + 系统提示词 / 第一条消息的前 2KB)。
//     没有请求头且这段前缀不到 1KB 时不做亲和：各家上游的提示词缓存起步约 1024 token，短前缀本来就不会被缓存，
//     粘住只会打乱智能路由与自定义路由的分流比例，没有好处。
//   - 存 Redis（键 st:aff:{key}:{会话哈希}，值挂牌 ID，TTL 60 分钟，成功一次续一次）。
//   - 命中条件：记下的挂牌仍在本次候选集里（候选集已过完全部硬约束、偏好与能力筛选；暂停、拦截、下架的不在快照里），
//     且与候选里最优先的一层同层（不越过自定义路由的优先级、不把兜底层提到前面）。命中时先试它，失败照常换下一个。
//   - 不命中（或记下的挂牌已不是候选）照常选路，成功后改记实际用的挂牌。响应头 X-ST-Affinity: hit | miss。
//   - 「模型名@短码」指定挂牌、向量 / 重排不做亲和。

const (
	affinityTTL       = 60 * time.Minute
	affinityPrefixMax = 2 << 10
	affinitySessMax   = 128
	affinityPrefixMin = 1 << 10
)

// affinityKey 算本次请求的亲和键；不适用时返回 ""。
func (x *exchange) affinityKey() string {
	if x.c == nil || x.model == nil || x.pinned != nil || enum.IsEmbedLike(x.ct) || x.g != nil && x.g.NoCacheAffinity {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(x.model.Code))
	h.Write([]byte{0})
	if s := strings.TrimSpace(x.r.Header.Get("X-ST-Session")); s != "" {
		if len(s) > affinitySessMax {
			s = s[:affinitySessMax]
		}
		h.Write([]byte("s:"))
		h.Write([]byte(s))
	} else {
		p := affinityPrefix(x.ct, x.body)
		if len(p) < affinityPrefixMin {
			return ""
		}
		h.Write([]byte("p:"))
		h.Write(p)
	}
	sum := h.Sum(nil)
	return redisx.Key("aff", ids.Encode(x.c.KeyID), hex.EncodeToString(sum[:16]))
}

// affinityPrefix 取会话前缀：系统提示词（Anthropic system、Responses instructions）+ 第一条消息 / 第一个输入项，最多 2KB 原始字节。
func affinityPrefix(ct int16, body map[string]json.RawMessage) []byte {
	var b []byte
	add := func(raw json.RawMessage) {
		if len(raw) == 0 || string(raw) == "null" || len(b) >= affinityPrefixMax {
			return
		}
		b = append(b, raw...)
		b = append(b, 0)
	}
	first := func(raw json.RawMessage) json.RawMessage {
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			if len(arr) > 0 {
				return arr[0]
			}
			return nil
		}
		return raw // Responses 的 input 可以是字符串
	}
	switch ct {
	case enum.CallResponses:
		add(body["instructions"])
		add(first(body["input"]))
	default:
		add(body["system"])
		add(first(body["messages"]))
	}
	if len(b) > affinityPrefixMax {
		b = b[:affinityPrefixMax]
	}
	return b
}

// applyAffinity 查亲和记录，命中时把挂牌设为方案的首选（sticky），方案改为网关定向（不交给引擎组内选路，才能确保用的是它）。
func (x *exchange) applyAffinity(p *plan) {
	if x.affKey == "" || p == nil || p.pinned != nil || x.g.rdb == nil {
		return
	}
	x.affinity = "miss"
	ctx, cancel := context.WithTimeout(x.ctx, 200*time.Millisecond)
	defer cancel()
	v, err := x.g.rdb.Get(ctx, x.affKey).Result()
	if err != nil {
		return
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return
	}
	if l := p.stickyOK(id); l != nil {
		p.sticky, p.group, p.restricted = l, false, true
		x.affinity = "hit"
		x.affListing = id
	}
}

// stickyOK 返回候选里 ID 为 id、且在最优先一层的挂牌；否则 nil。
func (p *plan) stickyOK(id int64) *Listing {
	var hit *Listing
	minTier, found := 0, false
	for _, l := range p.cands {
		if p.tried[l.ID] {
			continue
		}
		if t := p.tierOf(l); !found || t < minTier {
			minTier, found = t, true
		}
		if l.ID == id {
			hit = l
		}
	}
	if hit == nil || p.tierOf(hit) != minTier {
		return nil
	}
	return hit
}

// rememberAffinity 成功后记下（或续期）实际用的挂牌；异步写，不拖慢请求。
func (x *exchange) rememberAffinity(listingID int64) {
	if x.affKey == "" || listingID == 0 || x.g.rdb == nil {
		return
	}
	key, rdb := x.affKey, x.g.rdb
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = rdb.Set(ctx, key, strconv.FormatInt(listingID, 10), affinityTTL).Err()
	}()
}
