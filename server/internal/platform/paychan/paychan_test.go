package paychan

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

func TestMockSignAndParse(t *testing.T) {
	m := NewMock([]byte("secret"), nil)
	reg := NewDevRegistry(m)
	c, err := reg.ForChannel(enum.ChannelWechat)
	if err != nil || c.Name() != "mockpay" {
		t.Fatal(err)
	}
	if _, err := reg.ForChannel(enum.ChannelOffline); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("offline has no online channel")
	}
	if _, err := NewRegistry().ForChannel(enum.ChannelAlipay); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("prod registry should be empty")
	}
	p, err := c.Create(context.Background(), CreateRequest{OrderNo: "RC20261112ABC", Amount: money.Yuan(10)})
	if err != nil || p.PayURL != "/api/dev/mockpay/RC20261112ABC" {
		t.Fatalf("%+v %v", p, err)
	}

	req, want, err := m.BuildNotify("RC20261112ABC", money.Yuan(10))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	got, err := m.ParseNotify(req, body)
	if err != nil || got.OrderNo != want.OrderNo || got.ChannelTradeNo != want.ChannelTradeNo || got.Amount != money.Yuan(10) || !got.Paid {
		t.Fatalf("%+v %v", got, err)
	}
	// 篡改载荷、换密钥、时间戳过期都拒绝
	if _, err := m.ParseNotify(req, []byte(strings.Replace(string(body), "10000000", "99000000", 1))); !errors.Is(err, ErrBadSignature) {
		t.Fatal("tampered body accepted")
	}
	if _, err := NewMock([]byte("other"), nil).ParseNotify(req, body); !errors.Is(err, ErrBadSignature) {
		t.Fatal("wrong secret accepted")
	}
	late := NewMock([]byte("secret"), nil)
	late.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	if _, err := late.ParseNotify(req, body); !errors.Is(err, ErrBadSignature) {
		t.Fatal("stale timestamp accepted")
	}
	rec := httptest.NewRecorder()
	m.AckNotify(rec)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "SUCCESS") {
		t.Fatal("ack")
	}
}

func TestMockPage(t *testing.T) {
	m := NewMock([]byte("secret"), nil)
	var delivered Notify
	callback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != MockCallbackPath {
			w.WriteHeader(404)
			return
		}
		b, _ := io.ReadAll(r.Body)
		n, err := m.ParseNotify(r, b)
		if err != nil {
			w.WriteHeader(401)
			return
		}
		delivered = n
		m.AckNotify(w)
	})
	lookup := func(_ context.Context, no string) (OrderInfo, error) {
		switch no {
		case "RC1":
			return OrderInfo{Amount: money.Yuan(5), Pending: true, Status: "pending"}, nil
		case "RC2":
			return OrderInfo{Amount: money.Yuan(5), Status: "paid"}, nil
		}
		return OrderInfo{}, ErrOrderNotFound
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+MockPayPathPrefix+"{order_no}", m.PageHandler(lookup, func() http.Handler { return callback }))

	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := get("/api/dev/mockpay/RC1"); code != 200 || !strings.Contains(body, "已模拟支付成功") || delivered.OrderNo != "RC1" || delivered.Amount != money.Yuan(5) {
		t.Fatalf("%d %s %+v", code, body, delivered)
	}
	if code, body := get("/api/dev/mockpay/RC2"); code != 200 || !strings.Contains(body, "无需支付") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := get("/api/dev/mockpay/RC404"); code != 404 {
		t.Fatal(code)
	}
}
