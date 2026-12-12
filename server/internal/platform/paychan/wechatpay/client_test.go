package wechatpay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

const orderNo = "RC20261113ABCDEFGHJKMNP"

func createReq() paychan.CreateRequest {
	return paychan.CreateRequest{OrderNo: orderNo, Amount: money.Yuan(100), Subject: "SpeedToken 充值", ClientIP: "203.0.113.9",
		ExpireAt: time.Now().Add(30 * time.Minute)}
}

func codeHandler(r *http.Request, body []byte) (int, string) {
	if r.Method == http.MethodPost && r.URL.Path == "/v3/pay/transactions/native" {
		return http.StatusOK, `{"code_url":"weixin://wxpay/bizpayurl?pr=abc123"}`
	}
	return http.StatusNotFound, `{"code":"NOT_FOUND","message":"no route"}`
}

func TestCreate(t *testing.T) {
	f := newFakeWX(t, codeHandler)
	c := newChannel(t, f, nil, nil)
	req := createReq()
	p, err := c.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if p.PayURL != "weixin://wxpay/bizpayurl?pr=abc123" {
		t.Fatalf("PayURL %q", p.PayURL)
	}
	reqs := f.requests()
	if len(reqs) != 1 || f.authFail != 0 {
		t.Fatalf("请求 %d 次，签名失败 %d 次", len(reqs), f.authFail)
	}
	var got map[string]any
	if err := json.Unmarshal(reqs[0].Body, &got); err != nil {
		t.Fatal(err)
	}
	amount := got["amount"].(map[string]any)
	if got["appid"] != testAppID || got["mchid"] != testMchID || got["out_trade_no"] != orderNo ||
		got["notify_url"] != testNotify+"/api/callback/pay/wechat" || amount["total"] != float64(10000) || amount["currency"] != "CNY" {
		t.Fatalf("请求体 %s", reqs[0].Body)
	}
	if _, ok := got["scene_info"]; ok {
		t.Fatal("请求体不应带 scene_info（继续支付时参数要一致）")
	}
	te, _ := got["time_expire"].(string)
	if !strings.HasSuffix(te, "+08:00") {
		t.Fatalf("time_expire 应为东八区: %q", te)
	}
	if pt, err := time.Parse(time.RFC3339, te); err != nil || !pt.Equal(req.ExpireAt.Truncate(time.Second)) {
		t.Fatalf("time_expire %q %v", te, err)
	}

	// 同一订单再次下单（继续支付，不带 ClientIP）：走进程内缓存，不再请求。
	req2 := req
	req2.ClientIP = ""
	p2, err := c.Create(context.Background(), req2)
	if err != nil || p2 != p {
		t.Fatalf("%+v %v", p2, err)
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("缓存未命中，请求 %d 次", n)
	}

	// 另一个进程（缓存是空的）再次下单：请求体必须逐字节相同（官方要求同单号参数一致）。
	c2 := newChannel(t, f, nil, nil)
	if _, err := c2.Create(context.Background(), req2); err != nil {
		t.Fatal(err)
	}
	reqs = f.requests()
	if len(reqs) != 2 || !bytes.Equal(reqs[0].Body, reqs[1].Body) {
		t.Fatalf("两次下单请求体不同:\n%s\n%s", reqs[0].Body, reqs[1].Body)
	}

	// 金额变了（不应发生）：不命中缓存，重新下单。
	req3 := req
	req3.Amount = money.Yuan(200)
	if _, err := c.Create(context.Background(), req3); err != nil {
		t.Fatal(err)
	}
	if n := len(f.requests()); n != 3 {
		t.Fatalf("金额变了应重新请求，请求 %d 次", n)
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	f := newFakeWX(t, codeHandler)
	c := newChannel(t, f, nil, nil)
	bad := []paychan.CreateRequest{
		{OrderNo: orderNo, Amount: money.Yuan(1) + 1, ExpireAt: time.Now().Add(time.Hour)},             // 不是整分
		{OrderNo: orderNo, Amount: 0, ExpireAt: time.Now().Add(time.Hour)},                             // 0 元
		{OrderNo: "RC1", Amount: money.Yuan(1), ExpireAt: time.Now().Add(time.Hour)},                   // 单号太短
		{OrderNo: orderNo, Amount: money.Yuan(1), ExpireAt: time.Now().Add(-time.Minute)},              // 已过期
		{OrderNo: strings.Repeat("A", 33), Amount: money.Yuan(1), ExpireAt: time.Now().Add(time.Hour)}, // 单号太长
	}
	for i, r := range bad {
		if _, err := c.Create(context.Background(), r); err == nil {
			t.Fatalf("第 %d 个应被拒", i)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("参数错误不应发请求，发了 %d 次", n)
	}
}

func TestCreateConcurrent(t *testing.T) {
	f := newFakeWX(t, codeHandler)
	c := newChannel(t, f, nil, nil)
	req := createReq()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := c.Create(context.Background(), req); err != nil || p.PayURL == "" {
				t.Errorf("%+v %v", p, err)
			}
		}()
	}
	wg.Wait()
}

func TestQuery(t *testing.T) {
	state := "SUCCESS"
	var mu sync.Mutex
	f := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/v3/pay/transactions/out-trade-no/"+orderNo || r.URL.Query().Get("mchid") != testMchID {
			return http.StatusBadRequest, `{"code":"PARAM_ERROR","message":"bad"}`
		}
		if state == "NOTEXIST" {
			return http.StatusNotFound, `{"code":"ORDER_NOT_EXIST","message":"订单不存在"}`
		}
		p := payPlain(999)
		p["trade_state"] = state
		if state != "SUCCESS" && state != "REFUND" {
			delete(p, "transaction_id")
			delete(p, "success_time")
			delete(p, "payer")
			p["amount"] = map[string]any{"total": 999}
		}
		if state == "OTHERMCH" {
			p["trade_state"] = "SUCCESS"
			p["mchid"] = "1900000002"
		}
		b, _ := json.Marshal(p)
		return http.StatusOK, string(b)
	})
	c := newChannel(t, f, nil, nil)
	for _, tc := range []struct {
		state string
		paid  bool
	}{{"SUCCESS", true}, {"REFUND", true}, {"NOTPAY", false}, {"CLOSED", false}, {"USERPAYING", false}, {"NOTEXIST", false}} {
		mu.Lock()
		state = tc.state
		mu.Unlock()
		n, err := c.Query(context.Background(), orderNo)
		if err != nil {
			t.Fatalf("%s: %v", tc.state, err)
		}
		if n.Paid != tc.paid || n.OrderNo != orderNo {
			t.Fatalf("%s: %+v", tc.state, n)
		}
		if tc.paid && (n.Amount != 999*money.MicrosPerFen || n.ChannelTradeNo == "" || n.PaidAt.IsZero()) {
			t.Fatalf("%s: %+v", tc.state, n)
		}
	}
	mu.Lock()
	state = "OTHERMCH"
	mu.Unlock()
	if _, err := c.Query(context.Background(), orderNo); err == nil {
		t.Fatal("应答商户号不符应报错")
	}
	if f.authFail != 0 {
		t.Fatalf("请求签名失败 %d 次", f.authFail)
	}
}

func TestResponseSignatureChecked(t *testing.T) {
	f := newFakeWX(t, codeHandler)
	f.badSign = true
	c := newChannel(t, f, nil, nil)
	_, err := c.Create(context.Background(), createReq())
	if err == nil || Classify(err) != ClassInvalid {
		t.Fatalf("应答签名错误应失败且不可重试: %v", err)
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("应答验签失败不应重试，请求 %d 次", n)
	}
}

func TestCloseOrder(t *testing.T) {
	code := ""
	var mu sync.Mutex
	f := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/v3/pay/transactions/out-trade-no/"+orderNo+"/close" ||
			string(body) != `{"mchid":"`+testMchID+`"}` {
			return http.StatusBadRequest, `{"code":"PARAM_ERROR","message":"bad"}`
		}
		switch code {
		case "ORDERPAID":
			return http.StatusBadRequest, `{"code":"ORDERPAID","message":"订单已支付"}`
		case "ORDER_NOT_EXIST":
			return http.StatusNotFound, `{"code":"ORDER_NOT_EXIST","message":"订单不存在"}`
		}
		return http.StatusNoContent, ""
	})
	c := newChannel(t, f, nil, nil)
	if err := c.CloseOrder(context.Background(), orderNo); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	code = "ORDERPAID"
	mu.Unlock()
	if err := c.CloseOrder(context.Background(), orderNo); !errors.Is(err, ErrOrderPaid) {
		t.Fatalf("已支付: %v", err)
	}
	mu.Lock()
	code = "ORDER_NOT_EXIST"
	mu.Unlock()
	if err := c.CloseOrder(context.Background(), orderNo); err != nil {
		t.Fatalf("微信侧没有订单应视为成功: %v", err)
	}
}

func refundServer(t *testing.T, respond func() (int, string)) *fakeWX {
	return newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		if r.Method == http.MethodPost && r.URL.Path == "/v3/refund/domestic/refunds" {
			return respond()
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/refund/domestic/refunds/") {
			return respond()
		}
		return http.StatusNotFound, `{"code":"NOT_FOUND"}`
	})
}

func refundBody(status string) string {
	return fmt.Sprintf(`{"refund_id":"50000000382019052709732678859","out_refund_no":"RF20261113ABCDEFGHJKMNP","out_trade_no":"%s","status":"%s"}`,
		orderNo, status)
}

func refundReqFixture() paychan.RefundRequest {
	return paychan.RefundRequest{OrderNo: orderNo, ChannelTradeNo: "4200000000202611130000000001", RefundNo: "RF20261113ABCDEFGHJKMNP",
		Amount: money.Yuan(50), Total: money.Yuan(100)}
}

func TestRefund(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		done     bool
		category string // 空表示成功
		attempts int
	}{
		{"同步成功", 200, refundBody("SUCCESS"), true, "", 1},
		{"受理中", 200, refundBody("PROCESSING"), false, "", 1},
		{"退款异常", 200, refundBody("ABNORMAL"), false, CategoryAccountAbnormal, 1},
		{"退款关闭", 200, refundBody("CLOSED"), false, CategoryClosed, 1},
		{"余额不足", 403, `{"code":"NOT_ENOUGH","message":"基本账户余额不足"}`, false, CategoryInsufficientFunds, 1},
		{"交易不存在", 404, `{"code":"RESOURCE_NOT_EXISTS","message":"订单不存在"}`, false, CategoryTradeNotFound, 1},
		{"用户账户异常", 403, `{"code":"USER_ACCOUNT_ABNORMAL","message":"退款请求失败"}`, false, CategoryAccountAbnormal, 1},
		{"请求不被接受", 400, `{"code":"INVALID_REQUEST","message":"订单已超过退款期限"}`, false, CategoryRejected, 1},
		{"系统错误重试后仍失败", 500, `{"code":"SYSTEM_ERROR","message":"系统超时"}`, false, CategoryUnavailable, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := refundServer(t, func() (int, string) { return tc.status, tc.body })
			c := newChannel(t, f, nil, nil)
			res, err := c.Refund(context.Background(), refundReqFixture())
			if n := len(f.requests()); n != tc.attempts {
				t.Fatalf("请求 %d 次，期望 %d", n, tc.attempts)
			}
			if tc.category == "" {
				if err != nil || res.Done != tc.done || res.ChannelRefundNo != "50000000382019052709732678859" {
					t.Fatalf("%+v %v", res, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应失败，得到 %+v", res)
			}
			if got := RefundCategory(err); got != tc.category {
				t.Fatalf("类别 %q，期望 %q（%v）", got, tc.category, err)
			}
		})
	}

	f := refundServer(t, func() (int, string) { return 200, refundBody("SUCCESS") })
	c := newChannel(t, f, nil, nil)
	r := refundReqFixture()
	body := func() []byte { reqs := f.requests(); return reqs[len(reqs)-1].Body }
	if _, err := c.Refund(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(body(), &got)
	amt := got["amount"].(map[string]any)
	if got["out_refund_no"] != r.RefundNo || got["notify_url"] != testNotify+"/api/callback/refund/wechat" ||
		amt["refund"] != float64(5000) || amt["total"] != float64(10000) || amt["currency"] != "CNY" {
		t.Fatalf("退款请求体 %s", body())
	}
	first := body()
	// 财务重试：沿用原退款单号，请求体相同，渠道侧幂等。
	if _, err := c.Refund(context.Background(), r); err != nil || !bytes.Equal(first, body()) {
		t.Fatalf("重试请求体不同: %v", err)
	}

	before := len(f.requests())
	for _, bad := range []paychan.RefundRequest{
		{OrderNo: orderNo, RefundNo: "RF1", Amount: money.Yuan(1) + 5, Total: money.Yuan(100)}, // 不是整分
		{OrderNo: orderNo, RefundNo: "RF1", Amount: money.Yuan(101), Total: money.Yuan(100)},   // 超过原单
		{OrderNo: orderNo, RefundNo: "", Amount: money.Yuan(1), Total: money.Yuan(100)},        // 没有退款单号
	} {
		if _, err := c.Refund(context.Background(), bad); err == nil {
			t.Fatalf("应被拒: %+v", bad)
		}
	}
	if len(f.requests()) != before {
		t.Fatal("参数错误不应发请求")
	}
}

func TestQueryRefund(t *testing.T) {
	var mu sync.Mutex
	status, code := "SUCCESS", 200
	body := ""
	f := refundServer(t, func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if body != "" {
			return code, body
		}
		return code, refundBody(status)
	})
	c := newChannel(t, f, nil, nil)
	set := func(s string, c int, b string) { mu.Lock(); status, code, body = s, c, b; mu.Unlock() }

	n, err := c.QueryRefund(context.Background(), "RF20261113ABCDEFGHJKMNP")
	if err != nil || !n.Success || n.ChannelRefundNo == "" || n.RefundNo != "RF20261113ABCDEFGHJKMNP" {
		t.Fatalf("%+v %v", n, err)
	}
	if got := f.requests()[0].URI; got != "/v3/refund/domestic/refunds/RF20261113ABCDEFGHJKMNP" {
		t.Fatalf("URI %s", got)
	}
	set("PROCESSING", 200, "")
	if _, err := c.QueryRefund(context.Background(), "RF20261113ABCDEFGHJKMNP"); !errors.Is(err, ErrRefundProcessing) {
		t.Fatalf("处理中: %v", err)
	}
	set("ABNORMAL", 200, "")
	if n, err := c.QueryRefund(context.Background(), "RF20261113ABCDEFGHJKMNP"); err != nil || n.Success || n.ErrorCategory != CategoryAccountAbnormal {
		t.Fatalf("%+v %v", n, err)
	}
	set("", 404, `{"code":"RESOURCE_NOT_EXISTS","message":"退款单不存在"}`)
	if _, err := c.QueryRefund(context.Background(), "RF20261113ABCDEFGHJKMNP"); !errors.Is(err, ErrRefundNotFound) {
		t.Fatalf("不存在: %v", err)
	}
	set("SUCCESS", 200, "")
	if _, err := c.QueryRefund(context.Background(), "RF20261113OTHER0000000000"); err == nil {
		t.Fatal("应答退款单号与请求不符应报错")
	}
}

// 主域名 5xx 或连不上 → 第 1 次重试切到 api2 备域名。
func TestFailoverToBackup(t *testing.T) {
	primary := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		return http.StatusInternalServerError, `{"code":"SYSTEM_ERROR","message":"系统繁忙"}`
	})
	backup := newFakeWX(t, codeHandler)
	c := newChannel(t, primary, backup, nil)
	before := testutil.ToFloat64(requestsTotal.WithLabelValues("create", "ok"))
	p, err := c.Create(context.Background(), createReq())
	if err != nil || p.PayURL == "" {
		t.Fatalf("%+v %v", p, err)
	}
	if len(primary.requests()) != 1 || len(backup.requests()) != 1 {
		t.Fatalf("主 %d 次、备 %d 次", len(primary.requests()), len(backup.requests()))
	}
	if !bytes.Equal(primary.requests()[0].Body, backup.requests()[0].Body) {
		t.Fatal("重试请求体应相同")
	}
	if d := testutil.ToFloat64(requestsTotal.WithLabelValues("create", "ok")) - before; d != 1 {
		t.Fatalf("ok 计数 %v", d)
	}

	// 主域名连不上（端口 1 没人监听）。
	backup2 := newFakeWX(t, codeHandler)
	c2 := newChannel(t, nil, backup2, nil)
	if _, err := c2.Create(context.Background(), createReq()); err != nil {
		t.Fatal(err)
	}
	if len(backup2.requests()) != 1 {
		t.Fatal("应切到备域名")
	}
}

func TestThrottledRetry(t *testing.T) {
	var calls atomic.Int32
	f := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		if calls.Add(1) == 1 {
			return http.StatusTooManyRequests, `{"code":"FREQUENCY_LIMITED","message":"频率超限"}`
		}
		return codeHandler(r, body)
	})
	c := newChannel(t, f, nil, nil)
	if _, err := c.Create(context.Background(), createReq()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("调用 %d 次", calls.Load())
	}
}

func TestTimeout(t *testing.T) {
	hang := func(r *http.Request, body []byte) (int, string) {
		<-r.Context().Done() // 一直不应答，直到客户端放弃
		return http.StatusOK, `{}`
	}
	primary, backup := newFakeWX(t, hang), newFakeWX(t, hang)
	c := newChannel(t, primary, backup, func(cfg *Config) { cfg.Timeout = 50 * time.Millisecond })
	before := testutil.ToFloat64(requestsTotal.WithLabelValues("query", "retryable"))
	start := time.Now()
	_, err := c.Query(context.Background(), orderNo)
	if err == nil || Classify(err) != ClassRetryable {
		t.Fatalf("超时应是可重试错误: %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("超时控制无效，耗时 %v", el)
	}
	if n := len(primary.requests()) + len(backup.requests()); n != maxAttempts {
		t.Fatalf("应尝试 %d 次，实际 %d", maxAttempts, n)
	}
	if d := testutil.ToFloat64(requestsTotal.WithLabelValues("query", "retryable")) - before; d != 1 {
		t.Fatalf("retryable 计数 %v", d)
	}
}

func TestCallerCancelStopsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		cancel()
		return http.StatusInternalServerError, `{"code":"SYSTEM_ERROR"}`
	})
	c := newChannel(t, f, nil, nil)
	if _, err := c.Query(ctx, orderNo); err == nil {
		t.Fatal("应失败")
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("调用方取消后不应重试，请求 %d 次", n)
	}
}

func TestDeniedNotRetried(t *testing.T) {
	f := newFakeWX(t, func(r *http.Request, body []byte) (int, string) {
		return http.StatusForbidden, `{"code":"NO_AUTH","message":"商户无权限"}`
	})
	c := newChannel(t, f, nil, nil)
	_, err := c.Create(context.Background(), createReq())
	if Classify(err) != ClassDenied || len(f.requests()) != 1 {
		t.Fatalf("%v，请求 %d 次", err, len(f.requests()))
	}
	var we *Error
	if !errors.As(err, &we) || we.Code != "NO_AUTH" || we.HTTPStatus != 403 || !strings.Contains(err.Error(), "NO_AUTH") {
		t.Fatalf("%#v", err)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   Class
	}{
		{500, "SYSTEM_ERROR", ClassRetryable},
		{502, "", ClassRetryable},
		{429, "FREQUENCY_LIMITED", ClassThrottled},
		{403, "FREQUENCY_LIMITED", ClassThrottled},
		{429, "", ClassThrottled},
		{401, "SIGN_ERROR", ClassDenied},
		{403, "NO_AUTH", ClassDenied},
		{404, "ORDER_NOT_EXIST", ClassNotFound},
		{404, "RESOURCE_NOT_EXISTS", ClassNotFound},
		{400, "PARAM_ERROR", ClassInvalid},
		{403, "NOT_ENOUGH", ClassDenied},
	}
	for _, tc := range cases {
		if got := classifyAPI(tc.status, tc.code); got != tc.want {
			t.Errorf("%d %s → %v，期望 %v", tc.status, tc.code, got, tc.want)
		}
	}
	if Classify(nil) != ClassNone || Classify(context.DeadlineExceeded) != ClassRetryable || Classify(errors.New("x")) != ClassInvalid {
		t.Fatal("Classify 基本情况")
	}
}
