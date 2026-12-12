package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// （D-D）：指定挂牌、受限选路、组内选路三种情况下，返回给买家的 model 都是统一模型名，
// 流式每个分片、Claude 格式 message.model 也一样；LiteLLM / 上游加的非标准字段被删掉，挂牌 ID 不出现在响应里。
func TestResponseModelRewrittenAndPrivateFieldsDropped(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-dd", Aliases: []string{"m-dd-alias"}, MaxOutput: 4096})
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	own := w.listing(listingSpec{Model: "m-dd", Seller: uid}) // 买家自己的挂牌：候选集受限，网关定向调用
	a := w.listing(listingSpec{Model: "m-dd", Seller: w.seller, Protocol: enum.ProtocolAnthropic})
	b := w.listing(listingSpec{Model: "m-dd", Seller: w.seller})
	w.fe.add("m-dd", a, "ok")
	w.fe.add("m-dd", b, "ok")
	w.fe.add("m-dd", own, "ok")
	g := w.simpleModel("m-dd-grp", "ok") // 只有一个挂牌，买家不是卖家：组内选路

	check := func(name string, r resp, want string) {
		t.Helper()
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
		for _, bad := range []string{"lst_", "provider_specific_fields", "weight_version", "seed_echo", "SECRET"} {
			if strings.Contains(r.Body, bad) {
				t.Fatalf("%s leaked %q: %s", name, bad, r.Body)
			}
		}
		n := 0
		for _, block := range strings.Split(r.Body, "\n\n") {
			for _, ln := range strings.Split(block, "\n") {
				d := strings.TrimSpace(strings.TrimPrefix(ln, "data:"))
				if !strings.HasPrefix(ln, "data:") && !strings.HasPrefix(ln, "{") {
					continue
				}
				if !strings.HasPrefix(d, "{") {
					continue
				}
				var obj map[string]json.RawMessage
				if json.Unmarshal([]byte(d), &obj) != nil {
					t.Fatalf("%s bad json: %s", name, d)
				}
				if m, ok := obj["message"]; ok {
					obj = nil
					_ = json.Unmarshal(m, &obj)
				}
				if v, ok := obj["model"]; ok {
					n++
					if string(v) != `"`+want+`"` {
						t.Fatalf("%s model = %s, want %s: %s", name, v, want, r.Body)
					}
				}
			}
		}
		if n == 0 {
			t.Fatalf("%s: no model field seen: %s", name, r.Body)
		}
	}
	stream := map[string]any{"stream": true, "stream_options": map[string]any{"include_usage": true}}

	// 指定挂牌（模型名@短码）
	check("pinned", w.do("POST", "/v1/chat/completions", chatBody("m-dd@"+b.Short, nil), bearer(secret)), "m-dd")
	check("pinned-stream", w.do("POST", "/v1/chat/completions", chatBody("m-dd@"+b.Short, stream), bearer(secret)), "m-dd")
	// 受限选路（排除了买家自己的挂牌，网关以挂牌 ID 定向）；别名解析成统一模型名
	r := w.do("POST", "/v1/chat/completions", chatBody("m-dd-alias", nil), bearer(secret))
	check("restricted", r, "m-dd")
	if last := w.fe.last(); !strings.HasPrefix(last.Model, "lst_") {
		t.Fatalf("restricted should call by listing id, got %s", last.Model)
	}
	check("restricted-stream", w.do("POST", "/v1/chat/completions", chatBody("m-dd", stream), bearer(secret)), "m-dd")
	// Claude 格式（非流式 message.model、流式 message_start.message.model）
	check("messages", w.do("POST", "/v1/messages", msgBody("m-dd@"+a.Short, nil), bearer(secret)), "m-dd")
	check("messages-stream", w.do("POST", "/v1/messages", msgBody("m-dd@"+a.Short, map[string]any{"stream": true}), bearer(secret)), "m-dd")
	// 组内选路：引擎回组名，同样只剩标准字段
	check("group", w.do("POST", "/v1/chat/completions", chatBody("m-dd-grp", nil), bearer(secret)), "m-dd-grp")
	check("group-stream", w.do("POST", "/v1/chat/completions", chatBody("m-dd-grp", stream), bearer(secret)), "m-dd-grp")
	_ = g
}
