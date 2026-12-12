package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// 追踪号只留可打印 ASCII、最长 128；标签去控制 / 零宽字符、压空白、最长 64 个字符。
func TestSanitizeTrack(t *testing.T) {
	for in, want := range map[string]string{
		"  abc-123  ":            "abc-123",
		"a b\tc\r\nd":            "abcd",
		"中文-id_1":                "-id_1",
		"\x00\x7fok":             "ok",
		strings.Repeat("x", 300): strings.Repeat("x", 128),
	} {
		if got := sanitizeClientRequestID(in); got != want {
			t.Fatalf("client id %q → %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"  团队 A  ":              "团队 A",
		"a\u200bb\u202ec":       "abc",
		"x\x00y\x1bz":           "xyz",
		"multi   \t space":      "multi space",
		"bad\xffutf8":           "badutf8",
		strings.Repeat("标", 80): strings.Repeat("标", 64),
	} {
		if got := sanitizeUsageTag(in); got != want {
			t.Fatalf("tag %q → %q, want %q", in, got, want)
		}
	}
	// 空格不会把标签撑过 64
	long := strings.Repeat("a", 63) + " b"
	if got := sanitizeUsageTag(long); utf8.RuneCountInString(got) > 64 || got != strings.Repeat("a", 63) {
		t.Fatalf("space at boundary: %q", got)
	}
}

func TestBuyerTrackPrecedence(t *testing.T) {
	body := func(s string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(s), &m)
		return m
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("X-Request-Id", "trace-1")
	r.Header.Set("X-ST-Tag", "hdr")
	if id, tag := buyerTrack(r, body(`{"user":"body"}`)); id != "trace-1" || tag != "hdr" {
		t.Fatalf("header first: %q %q", id, tag)
	}
	r.Header.Del("X-ST-Tag")
	if _, tag := buyerTrack(r, body(`{"user":"body"}`)); tag != "body" {
		t.Fatalf("body user: %q", tag)
	}
	if _, tag := buyerTrack(r, body(`{"metadata":{"user_id":"anth"}}`)); tag != "anth" {
		t.Fatalf("metadata.user_id: %q", tag)
	}
	// Claude Code 式的会话 ID、UUID、长十六进制串、过长的都不当标签
	for _, uid := range []string{
		"user_" + strings.Repeat("ab12", 16) + "_account_0f8e1c2a-1b2c-4d5e-8f90-123456789abc_session_9a8b7c6d-1111-2222-3333-444455556666",
		"0f8e1c2a-1b2c-4d5e-8f90-123456789abc", "deadbeefdeadbeef", "my-session-1", strings.Repeat("x", 33),
	} {
		if _, tag := buyerTrack(r, body(`{"metadata":{"user_id":"`+uid+`"}}`)); tag != "" {
			t.Fatalf("metadata.user_id %q should be ignored: %q", uid, tag)
		}
	}
	if _, tag := buyerTrack(r, body(`{"user":123,"metadata":"x"}`)); tag != "" {
		t.Fatalf("non-string ignored: %q", tag)
	}
	if id, tag := buyerTrack(r, nil); id != "trace-1" || tag != "" {
		t.Fatalf("nil body: %q %q", id, tag)
	}
	// 只有空白的头当没带，回落到 body
	r.Header.Set("X-ST-Tag", "   ")
	if _, tag := buyerTrack(r, body(`{"user":"u1"}`)); tag != "u1" {
		t.Fatalf("blank header: %q", tag)
	}
}
