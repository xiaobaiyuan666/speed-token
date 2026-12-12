package file

import (
	"strings"
	"testing"
)

// 嗅探段截在中文字符中间时只去掉那一个不完整字符（原来固定去掉 3 字节，会切开前一个完整字符而误拒）。
func TestValidUTF8Head(t *testing.T) {
	body := []byte("# 协议\n\n" + strings.Repeat("中文正文", 200))
	for cut := 480; cut <= 512; cut++ {
		if !validUTF8Head(body[:cut], true) {
			t.Fatalf("cut at %d rejected", cut)
		}
	}
	if validUTF8Head([]byte("中文\xff正文"), true) || validUTF8Head([]byte("中文\xe4\xb8"), false) {
		t.Fatal("invalid bytes accepted")
	}
	if !validUTF8Head([]byte("中文\xe4\xb8"), true) || validUTF8Head([]byte("中文\xff"), true) {
		t.Fatal("truncation handling")
	}
}
