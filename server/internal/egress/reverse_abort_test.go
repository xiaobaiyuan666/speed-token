package egress

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// 客户端读到 [DONE] 就关连接、上游还在发收尾字节时，ReverseProxy 复制出错会 panic(http.ErrAbortHandler)；
// 访问日志与计数不能因此丢（真实中转站流式请求约 15%～25% 走到这条路径）。
func TestReverseAccessLogWhenClientAbortsStream(t *testing.T) {
	logs := &lockedBuf{}
	k := newRevKit(t, func(o *ReverseOptions) { o.Log = slog.New(slog.NewTextHandler(logs, nil)) })
	release := make(chan struct{})
	up := startUpstream(t, k.ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		select { // 客户端断开后再发收尾字节
		case <-release:
		case <-time.After(5 * time.Second):
		}
		for i := 0; i < 50; i++ {
			if _, err := fmt.Fprint(w, strings.Repeat(": keepalive\n", 200)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	fp := startFakeProxy(t, "http", "", "", up, nil)
	k.expose(fp)
	_, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp.port(), "", ""), 1)
	ok0, _, _ := k.rv.Stats()

	c, err := net.Dial("tcp", strings.TrimPrefix(k.base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	body := `{"stream":true}`
	fmt.Fprintf(c, "POST /x/%s/f/v1/chat/completions HTTP/1.1\r\nHost: egress\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", ext, len(body), body)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("resp %v %v", resp, err)
	}
	got, _ := bufio.NewReader(resp.Body).ReadString(']')
	if !strings.Contains(got, "[DONE") {
		t.Fatalf("没读到 [DONE]: %q", got)
	}
	_ = c.Close() // 像 LiteLLM 那样读到 [DONE] 就断开
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), `msg="egress reverse"`) {
		time.Sleep(20 * time.Millisecond)
	}
	s := logs.String()
	if !strings.Contains(s, `msg="egress reverse"`) || !strings.Contains(s, "status=200") || !strings.Contains(s, "aborted=true") {
		t.Fatalf("客户端中途断开的流式请求没有访问日志：\n%s", s)
	}
	if ok1, _, _ := k.rv.Stats(); ok1 != ok0+1 {
		t.Fatalf("succeeded 计数 %d → %d，应 +1", ok0, ok1)
	}
	if _, _, act := k.rv.Stats(); act != 0 {
		t.Fatalf("active = %d，应归零", act)
	}
}
