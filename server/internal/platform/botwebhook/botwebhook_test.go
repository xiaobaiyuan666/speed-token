package botwebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 地址白名单（防 SSRF）。
func TestValidate(t *testing.T) {
	ok := []struct{ k, u string }{
		{"", ""},
		{WeCom, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc"},
		{DingTalk, "https://oapi.dingtalk.com/robot/send?access_token=abc"},
		{Feishu, "https://open.feishu.cn/open-apis/bot/v2/hook/abc"},
		{Feishu, "https://open.larksuite.com/open-apis/bot/v2/hook/abc"},
	}
	for _, c := range ok {
		if err := Validate(c.k, c.u, false); err != nil {
			t.Fatalf("%s %s: %v", c.k, c.u, err)
		}
	}
	bad := []struct{ k, u string }{
		{"slack", "https://hooks.slack.com/x"},
		{WeCom, ""},
		{WeCom, "http://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc"},
		{WeCom, "https://qyapi.weixin.qq.com:8443/x"},
		{WeCom, "https://oapi.dingtalk.com/robot/send"},
		{DingTalk, "https://oapi.dingtalk.com.evil.com/robot/send"},
		{Feishu, "https://user:pw@open.feishu.cn/x"},
		{WeCom, "http://127.0.0.1:9999/x"},
		{WeCom, "https://10.0.0.1/x"},
	}
	for _, c := range bad {
		if err := Validate(c.k, c.u, false); err == nil {
			t.Fatalf("%s %s should be rejected", c.k, c.u)
		}
	}
	if err := Validate(WeCom, "http://127.0.0.1:9999/x", true); err != nil {
		t.Fatalf("dev loopback: %v", err)
	}
}

func TestSignatures(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_123)
	// 钉钉：timestamp 毫秒 + "\n" + secret，HMAC-SHA256(secret)，base64 后 URL 编码
	u, body, err := Request(DingTalk, "https://oapi.dingtalk.com/robot/send?access_token=t", "SEC", "hi", now)
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha256.New, []byte("SEC"))
	m.Write([]byte("1700000000123\nSEC"))
	want := url.QueryEscape(base64.StdEncoding.EncodeToString(m.Sum(nil)))
	if u != "https://oapi.dingtalk.com/robot/send?access_token=t&timestamp=1700000000123&sign="+want {
		t.Fatalf("dingtalk url %s", u)
	}
	var dt map[string]any
	_ = json.Unmarshal(body, &dt)
	if dt["msgtype"] != "text" || dt["text"].(map[string]any)["content"] != "hi" {
		t.Fatalf("dingtalk body %s", body)
	}
	// 飞书：key = timestamp 秒 + "\n" + secret，消息为空
	_, body, _ = Request(Feishu, "https://open.feishu.cn/open-apis/bot/v2/hook/x", "SEC", "hi", now)
	var fs map[string]any
	_ = json.Unmarshal(body, &fs)
	m = hmac.New(sha256.New, []byte("1700000000\nSEC"))
	if fs["timestamp"] != "1700000000" || fs["sign"] != base64.StdEncoding.EncodeToString(m.Sum(nil)) || fs["msg_type"] != "text" {
		t.Fatalf("feishu body %s", body)
	}
	// 不加签：没有 timestamp / sign
	u, body, _ = Request(DingTalk, "https://oapi.dingtalk.com/robot/send?access_token=t", "", "hi", now)
	if strings.Contains(u, "sign=") {
		t.Fatal("unsigned dingtalk")
	}
	_, body, _ = Request(Feishu, "https://open.feishu.cn/open-apis/bot/v2/hook/x", "", "hi", now)
	if strings.Contains(string(body), "sign") {
		t.Fatal("unsigned feishu")
	}
	_, body, _ = Request(WeCom, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k", "SEC", "hi", now)
	if string(body) != `{"msgtype":"text","text":{"content":"hi"}}` {
		t.Fatalf("wecom body %s", body)
	}
}

func TestSendAgainstFakeServers(t *testing.T) {
	var reply string
	var code = 200
	var gotBody []byte
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotQuery = r.URL.Query()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	hc, _ := Client(time.Second, "")
	ctx := context.Background()
	now := time.Now()

	reply = `{"errcode":0,"errmsg":"ok"}`
	if err := Send(ctx, hc, WeCom, srv.URL+"/cgi-bin/webhook/send?key=k", "", "待办 3 件", now, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBody), "待办 3 件") {
		t.Fatalf("body %s", gotBody)
	}
	if err := Send(ctx, hc, DingTalk, srv.URL+"/robot/send?access_token=t", "SEC", "x", now, true); err != nil {
		t.Fatal(err)
	}
	if gotQuery.Get("sign") == "" || gotQuery.Get("timestamp") == "" || gotQuery.Get("access_token") != "t" {
		t.Fatalf("dingtalk query %v", gotQuery)
	}
	reply = `{"code":0,"msg":"success"}`
	if err := Send(ctx, hc, Feishu, srv.URL+"/hook/x", "SEC", "x", now, true); err != nil {
		t.Fatal(err)
	}
	// 业务错误码：可重试
	reply = `{"code":19021,"msg":"sign match fail"}`
	var be *Error
	if err := Send(ctx, hc, Feishu, srv.URL+"/hook/x", "SEC", "x", now, true); !errors.As(err, &be) || be.Permanent {
		t.Fatalf("biz err %v", err)
	}
	// 4xx：不重试；5xx、429：重试
	code, reply = 404, `{}`
	if err := Send(ctx, hc, WeCom, srv.URL+"/x", "", "x", now, true); !errors.As(err, &be) || !be.Permanent {
		t.Fatalf("404 %v", err)
	}
	for _, c := range []int{429, 502} {
		code = c
		if err := Send(ctx, hc, WeCom, srv.URL+"/x", "", "x", now, true); !errors.As(err, &be) || be.Permanent {
			t.Fatalf("%d %v", c, err)
		}
	}
	// 非开发环境不放行本机地址（不发请求）
	code = 200
	gotBody = nil
	if err := Send(ctx, hc, WeCom, srv.URL+"/x", "", "x", now, false); !errors.As(err, &be) || !be.Permanent || gotBody != nil {
		t.Fatalf("prod loopback %v", err)
	}
}

func TestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()
	hc, _ := Client(50*time.Millisecond, "")
	var be *Error
	err := Send(context.Background(), hc, WeCom, srv.URL+"/x?key=secret-key", "", "x", time.Now(), true)
	if !errors.As(err, &be) || be.Permanent || strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("timeout %v", err)
	}
}
