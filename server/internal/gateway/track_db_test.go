package gateway

import (
	"testing"
)

// 网关把 X-Request-Id、X-ST-Tag（或请求体 user）写进 request_meters；两个头都不转发上游，请求体 user 照旧删掉。
func TestBuyerTrackHeadersMeteredNotForwarded(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-tag", "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})

	read := func(rid string) (crid, tag *string) {
		t.Helper()
		w.meters(rid) // 落表
		if err := w.pool.QueryRow(w.ctx, `SELECT client_request_id, usage_tag FROM request_meters WHERE base_request_id = $1`, rid).Scan(&crid, &tag); err != nil {
			t.Fatal(err)
		}
		return
	}

	// 1. chat：头优先于 body user
	hdr := bearer(secret)
	hdr["X-Request-Id"] = " my-trace-42 "
	hdr["X-ST-Tag"] = "团队A"
	r := w.do("POST", "/v1/chat/completions", chatBody("m-tag", map[string]any{"user": "end-user-7"}), hdr)
	if r.Status != 200 {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	rid := r.Header.Get("X-ST-Request-Id")
	if rid == "" || rid == "my-trace-42" {
		t.Fatalf("platform request id must be ours: %q", rid)
	}
	fr := w.fe.last()
	if fr.Header.Get("X-ST-Tag") != "" || fr.Header.Get("X-Request-Id") != "" {
		t.Fatalf("buyer headers forwarded: %v", fr.Header)
	}
	if _, ok := fr.Body["user"]; ok {
		t.Fatal("body user forwarded")
	}
	if crid, tag := read(rid); crid == nil || *crid != "my-trace-42" || tag == nil || *tag != "团队A" {
		t.Fatalf("meter: %v %v", crid, tag)
	}

	// 2. chat：只有 body user
	r = w.do("POST", "/v1/chat/completions", chatBody("m-tag", map[string]any{"user": "end-user-7"}), bearer(secret))
	if crid, tag := read(r.Header.Get("X-ST-Request-Id")); crid != nil || tag == nil || *tag != "end-user-7" {
		t.Fatalf("body user meter: %v %v", crid, tag)
	}

	// 3. messages：metadata.user_id 兜底，metadata 不转发
	hdr = map[string]string{"x-api-key": secret, "X-Request-Id": "m-1"}
	r = w.do("POST", "/v1/messages", msgBody("m-tag", map[string]any{"metadata": map[string]any{"user_id": "anth-u"}}), hdr)
	if r.Status != 200 {
		t.Fatalf("messages %d %s", r.Status, r.Body)
	}
	if _, ok := w.fe.last().Body["metadata"]; ok {
		t.Fatal("metadata forwarded")
	}
	if crid, tag := read(r.Header.Get("X-ST-Request-Id")); crid == nil || *crid != "m-1" || tag == nil || *tag != "anth-u" {
		t.Fatalf("messages meter: %v %v", crid, tag)
	}

	// 4. 什么都没带：两列为 NULL
	r = w.do("POST", "/v1/chat/completions", chatBody("m-tag", nil), bearer(secret))
	if crid, tag := read(r.Header.Get("X-ST-Request-Id")); crid != nil || tag != nil {
		t.Fatalf("plain meter: %v %v", crid, tag)
	}

	// 5. 拦截（Key 鉴权之后、读请求体之前的拒绝也认请求头）：模型不存在
	hdr = bearer(secret)
	hdr["X-ST-Tag"] = "blocked-tag"
	r = w.do("POST", "/v1/chat/completions", chatBody("no-such-model", nil), hdr)
	if r.Status < 400 {
		t.Fatalf("want rejection, got %d", r.Status)
	}
	if _, tag := read(r.Header.Get("X-ST-Request-Id")); tag == nil || *tag != "blocked-tag" {
		t.Fatalf("rejected meter tag: %v", tag)
	}
}
