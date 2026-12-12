package notify

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/chancfg"
)

// fakeSMTP 在 conn 上跑一个最小的 SMTP 服务端，记录收到的命令与 DATA；rejectRcpt 时 RCPT 回 550。
func fakeSMTP(conn net.Conn, rejectRcpt bool, got chan<- []string) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
	var lines []string
	w("220 fake ESMTP")
	inData := false
	var data strings.Builder
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			got <- lines
			return
		}
		l = strings.TrimRight(l, "\r\n")
		if inData {
			if l == "." {
				inData = false
				lines = append(lines, "DATA:"+data.String())
				w("250 queued")
				continue
			}
			data.WriteString(l + "\n")
			continue
		}
		lines = append(lines, l)
		switch {
		case strings.HasPrefix(l, "EHLO"):
			w("250-fake")
			w("250 AUTH PLAIN LOGIN")
		case strings.HasPrefix(l, "AUTH PLAIN"):
			w("235 ok")
		case strings.HasPrefix(l, "MAIL FROM"):
			w("250 ok")
		case strings.HasPrefix(l, "RCPT TO"):
			if rejectRcpt {
				w("550 no such user")
			} else {
				w("250 ok")
			}
		case l == "DATA":
			inData = true
			w("354 go")
		case l == "QUIT":
			w("221 bye")
			got <- lines
			return
		default:
			w("250 ok")
		}
	}
}

func newTestSMTP(t *testing.T, reject bool) (*SMTPEmail, chan []string) {
	t.Helper()
	got := make(chan []string, 1)
	s, err := NewSMTPEmail(SMTPConfig{Host: "localhost", User: "notice@mail.example.com", Password: "pw-123", FromAlias: "速通",
		Dial: func(context.Context) (net.Conn, error) {
			a, b := net.Pipe()
			go fakeSMTP(b, reject, got)
			return a, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	return s, got
}

func TestSMTPEmailSend(t *testing.T) {
	s, got := newTestSMTP(t, false)
	id, err := s.SendEmail(context.Background(), EmailMsg{To: "buyer@example.com", Subject: "余额预警", Text: "您的余额不足 10 元。"})
	if err != nil || !strings.HasSuffix(id, "@mail.example.com>") {
		t.Fatalf("%q %v", id, err)
	}
	lines := <-got
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00notice@mail.example.com\x00pw-123")),
		"MAIL FROM:<notice@mail.example.com>", "RCPT TO:<buyer@example.com>", "Subject: =?UTF-8?b?", "Content-Transfer-Encoding: base64"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺 %q:\n%s", want, joined)
		}
	}
	var data string
	for _, l := range lines {
		if strings.HasPrefix(l, "DATA:") {
			data = l
		}
	}
	body := data[strings.Index(data, "\n\n")+2:]
	dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(body), "\n", ""))
	if err != nil || string(dec) != "您的余额不足 10 元。" {
		t.Fatalf("正文 %q %v", dec, err)
	}
}

func TestSMTPEmailRejectPermanent(t *testing.T) {
	s, _ := newTestSMTP(t, true)
	_, err := s.SendEmail(context.Background(), EmailMsg{To: "nobody@example.com", Subject: "x", Text: "y"})
	var pe ErrEmailPermanent
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "550") {
		t.Fatalf("550 应为不可重试: %v", err)
	}
}

func TestSMTPEmailConfig(t *testing.T) {
	for _, c := range []SMTPConfig{{User: "bad", Password: "x"}, {User: "a@b.cn"}, {User: "a@b.cn", Password: "x", Host: "evil.com:25"},
		{User: "a@b.cn", Password: "x", FromAlias: "a\r\nBcc: x@y.z"}} {
		if _, err := NewSMTPEmail(c); err == nil {
			t.Fatalf("应拒绝 %+v", c)
		}
	}
	s, err := NewSMTPEmail(SMTPConfig{User: "a@b.cn", Password: "x"})
	if err != nil || s.cfg.Host != DefaultSMTPHost || s.Name() != "aliyun_smtp" {
		t.Fatal(err)
	}
}

// 出站代理拒绝 CONNECT（未放行 465）时给出可操作的说明，且不回退直连。
func TestSMTPEmailProxyRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil || req.Method != http.MethodConnect || req.Host != "smtpdm.aliyun.com:465" {
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))
	}()
	s, err := NewSMTPEmail(SMTPConfig{User: "a@b.cn", Password: "x", Proxy: "http://" + ln.Addr().String(), Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SendEmail(context.Background(), EmailMsg{To: "c@d.cn", Subject: "s", Text: "t"})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "465") {
		t.Fatalf("%v", err)
	}
}

func TestEmailFromChannelSMTP(t *testing.T) {
	e, err := EmailFromChannel(chancfgSMTP("notice@mail.example.com", "pw"), "")
	if err != nil || e.Name() != "aliyun_smtp" {
		t.Fatalf("%v", err)
	}
	if _, err := EmailFromChannel(chancfgSMTP("notice@mail.example.com", ""), ""); err == nil || !strings.Contains(err.Error(), "SMTP 密码") {
		t.Fatalf("%v", err)
	}
}

func chancfgSMTP(user, pw string) chancfg.Config {
	c := chancfg.Config{Code: chancfg.Email, Values: map[string]string{"mode": chancfg.EmailModeSMTP, "account_name": user}, Secrets: map[string]string{}}
	if pw != "" {
		c.Secrets["smtp_password"] = pw
	}
	return c
}
