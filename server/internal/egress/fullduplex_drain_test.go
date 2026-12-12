package egress

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 回归（真实中转站实测「卖家代理宕机」时 egress 日志每笔失败一次 "http: panic serving …: invalid concurrent Body.Read call"）。
// 根因：处理器开了全双工，上游连不上时请求正文一个字节没读；处理器返回后 finishRequest 先 abortPendingRead、再 Close 正文，
// Close 读到 EOF 启动后台读，serve 循环随即为下一个请求 Peek → panic，keep-alive 连接被打断。
// 这里用同一条 keep-alive 连接连发两笔带正文的 POST：修好后两笔都回 502、服务端不 panic、连接不断。

// startLoggedServer 起一个记录 http.Server 内部日志（panic 会写到这里）的测试服务。
func startLoggedServer(t *testing.T, h http.Handler) (addr string, errLog *lockedBuf) {
	t.Helper()
	errLog = &lockedBuf{}
	s := httptest.NewUnstartedServer(h)
	s.Config.ErrorLog = log.New(errLog, "", 0)
	s.Start()
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://"), errLog
}

// postKeepAlive 在同一条连接上依次发 n 笔 POST（target 为请求行里的目标），返回各自状态码；连接中途被断开则 t.Fatal。
func postKeepAlive(t *testing.T, addr, target, body string, n int) []int {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	var codes []int
	for i := 0; i < n; i++ {
		if _, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: mockupstream:9100\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			target, len(body), body); err != nil {
			t.Fatalf("第 %d 笔写请求失败（连接已被服务端断开）: %v", i+1, err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("第 %d 笔读响应失败（连接已被服务端断开）: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		codes = append(codes, resp.StatusCode)
		if resp.Close {
			t.Fatalf("第 %d 笔响应要求关闭连接，正文本应已读完、连接可复用", i+1)
		}
	}
	return codes
}

func waitNoPanic(t *testing.T, errLog *lockedBuf) {
	t.Helper()
	time.Sleep(100 * time.Millisecond) // panic 发生在处理器返回之后，给 serve 循环一点时间
	if s := errLog.String(); strings.Contains(s, "panic") {
		t.Fatalf("http.Server 记录了 panic：\n%s", s)
	}
}

func TestReverseProxyDownNoConcurrentBodyReadPanic(t *testing.T) {
	k := newRevKit(t, nil)
	// 代理端口没有挂上（expose）：拨号直接失败，模拟卖家代理宕机
	_, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", 3128, "", ""), 1)
	addr, errLog := startLoggedServer(t, k.rv)
	body := `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("你好", 200) + `"}]}`
	codes := postKeepAlive(t, addr, "/x/"+ext+"/f/v1/chat/completions", body, 3)
	for i, c := range codes {
		if c != http.StatusBadGateway {
			t.Fatalf("第 %d 笔状态 %d，应 502", i+1, c)
		}
	}
	waitNoPanic(t, errLog)
}

func TestPlainUpstreamDownNoConcurrentBodyReadPanic(t *testing.T) {
	// 开发白名单主机指向一个没人监听的端口
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	p := New(Options{Hosts: staticHosts{}, DevHosts: map[string]string{"mockupstream:9100": dead}})
	addr, errLog := startLoggedServer(t, p)
	codes := postKeepAlive(t, addr, "http://mockupstream:9100/v1/chat/completions", `{"model":"m","stream":true}`, 3)
	for i, c := range codes {
		if c != http.StatusBadGateway {
			t.Fatalf("第 %d 笔状态 %d，应 502", i+1, c)
		}
	}
	waitNoPanic(t, errLog)
}

// 成功路径不受影响：上游不读正文直接回响应，连接照常复用、不 panic（处理器返回前补读剩余正文是空操作）。
func TestPlainUpstreamIgnoresBodyKeepAlive(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"error":"bad"}`)
	}))
	defer up.Close()
	p := New(Options{Hosts: staticHosts{}, DevHosts: map[string]string{"mockupstream:9100": strings.TrimPrefix(up.URL, "http://")}})
	addr, errLog := startLoggedServer(t, p)
	codes := postKeepAlive(t, addr, "http://mockupstream:9100/v1/chat/completions", strings.Repeat("x", 64<<10), 3)
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("第 %d 笔状态 %d，应 200", i+1, c)
		}
	}
	waitNoPanic(t, errLog)
}

// 正文超过 256KB 读不完：错误响应带 Connection: close，不复用连接，同样不 panic。
func TestPlainUpstreamDownLargeBodyClosesConn(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	p := New(Options{Hosts: staticHosts{}, DevHosts: map[string]string{"mockupstream:9100": dead}})
	addr, errLog := startLoggedServer(t, p)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	body := strings.Repeat("x", drainErrorLimit+4096)
	go fmt.Fprintf(c, "POST http://mockupstream:9100/v1/chat/completions HTTP/1.1\r\nHost: mockupstream:9100\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || !resp.Close {
		t.Fatalf("status=%d close=%v，应 502 且 Connection: close", resp.StatusCode, resp.Close)
	}
	waitNoPanic(t, errLog)
}
