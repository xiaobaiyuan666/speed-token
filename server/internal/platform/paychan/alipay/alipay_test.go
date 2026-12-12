package alipay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// ---------- Create ----------

func TestCreateBuildsSignedURLWithoutNetwork(t *testing.T) {
	e := newEnv(t, nil)
	now := time.Now()
	expire := time.Date(2026, 11, 13, 2, 30, 0, 0, time.UTC) // 东八区 10:30
	e.ch.cfg.now = func() time.Time { return time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC) }
	req := paychan.CreateRequest{OrderNo: "RC20261113ABCDEFGHJKMNP", Amount: money.Micros(12_340_000), Subject: "SpeedToken 充值 a/b=c&d",
		ClientIP: "1.2.3.4", ExpireAt: expire}
	p, err := e.ch.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if e.guard.n.Load() != 0 {
		t.Fatalf("Create 不应发网络请求，实际 %d 次", e.guard.n.Load())
	}
	u, err := url.Parse(p.PayURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.PayURL, e.cfg.Gateway+"?") {
		t.Fatalf("PayURL 应指向网关: %s", p.PayURL)
	}
	q := u.Query()
	if !rsaVerify(&appKey.PublicKey, []byte(tContent(q, "sign")), q.Get("sign")) {
		t.Fatal("PayURL 签名用应用公钥验不过")
	}
	checks := map[string]string{"method": "alipay.trade.page.pay", "app_id": testAppID, "sign_type": "RSA2", "charset": "utf-8",
		"notify_url": e.cfg.NotifyURL, "return_url": e.cfg.ReturnURL, "alipay_root_cert_sn": officialRootSN, "app_cert_sn": e.gw.wantSN}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	ts, err := time.ParseInLocation(timeLayout, q.Get("timestamp"), cst)
	if err != nil || ts.Sub(now) > time.Minute || now.Sub(ts) > time.Minute {
		t.Errorf("timestamp 应为东八区当前时间: %q", q.Get("timestamp"))
	}
	var biz map[string]any
	if err := json.Unmarshal([]byte(q.Get("biz_content")), &biz); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"out_trade_no": req.OrderNo, "total_amount": "12.34", "product_code": "FAST_INSTANT_TRADE_PAY",
		"subject": "SpeedToken 充值 abcd", "time_expire": "2026-11-13 10:30:00"}
	if !reflect.DeepEqual(biz, want) {
		t.Errorf("biz_content = %v\nwant %v", biz, want)
	}

	// 幂等：同一订单再下一次，业务参数逐字节相同。
	p2, err := e.ch.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(p2.PayURL)
	if u2.Query().Get("biz_content") != q.Get("biz_content") || u2.Query().Get("notify_url") != q.Get("notify_url") {
		t.Error("同一订单两次下单的业务参数不一致")
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	e := newEnv(t, nil)
	e.ch.cfg.now = func() time.Time { return time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC) }
	cases := map[string]paychan.CreateRequest{
		"非整分":   {OrderNo: "RC1", Amount: 12_345_678},
		"零金额":   {OrderNo: "RC1", Amount: 0},
		"负金额":   {OrderNo: "RC1", Amount: -10_000},
		"超上限":   {OrderNo: "RC1", Amount: maxAmount + money.MicrosPerFen},
		"空订单号":  {OrderNo: "", Amount: 10_000},
		"订单号非法": {OrderNo: "RC-1", Amount: 10_000},
		"已过期":   {OrderNo: "RC1", Amount: 10_000, ExpireAt: time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC)},
	}
	for name, req := range cases {
		if _, err := e.ch.Create(context.Background(), req); ErrorCategory(err) != CategoryRejected {
			t.Errorf("%s: err = %v, want rejected", name, err)
		}
	}
	// 1 分、1 亿元边界
	for _, m := range []money.Micros{money.MicrosPerFen, maxAmount} {
		if _, err := e.ch.Create(context.Background(), paychan.CreateRequest{OrderNo: "RC1", Amount: m}); err != nil {
			t.Errorf("金额 %d 应可下单: %v", m, err)
		}
	}
	if e.guard.n.Load() != 0 {
		t.Fatal("Create 不应发网络请求")
	}
}

// ---------- 异步通知 ----------

func notifyReq(body []byte) *http.Request {
	r := httptest.NewRequest(http.MethodPost, CallbackPath, strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	return r
}

func TestParseNotifySuccess(t *testing.T) {
	e := newEnv(t, nil)
	body := signedNotify(t, aliKey, baseNotify())
	n, err := e.ch.ParseNotify(notifyReq(body), body)
	if err != nil {
		t.Fatal(err)
	}
	want := paychan.Notify{OrderNo: "RC20261113ABCDEFGHJKMNP", ChannelTradeNo: "2026111322001400000000000001", Amount: 12_340_000, Paid: true,
		PaidAt: time.Date(2026, 11, 13, 2, 0, 4, 0, time.UTC), PayerAccount: "test-open-id-buyer-0001"}
	if n.OrderNo != want.OrderNo || n.ChannelTradeNo != want.ChannelTradeNo || n.Amount != want.Amount || !n.Paid ||
		!n.PaidAt.Equal(want.PaidAt) || n.PayerAccount != want.PayerAccount {
		t.Fatalf("got %+v\nwant %+v", n, want)
	}
	// 幂等：同一条通知重复投递，解析结果完全相同（入账幂等由 payment 按 trade_no 保证）。
	n2, err := e.ch.ParseNotify(notifyReq(body), body)
	if err != nil || !reflect.DeepEqual(n, n2) {
		t.Fatalf("重复通知解析不一致: %v %+v", err, n2)
	}
	if e.guard.n.Load() != 0 {
		t.Fatal("验签不应发网络请求")
	}
}

func TestParseNotifyStatuses(t *testing.T) {
	e := newEnv(t, nil)
	cases := []struct {
		name  string
		mod   map[string]string
		del   []string
		paid  bool
		payer string
	}{
		{"TRADE_FINISHED", map[string]string{"trade_status": "TRADE_FINISHED"}, nil, true, "test-open-id-buyer-0001"},
		{"WAIT_BUYER_PAY", map[string]string{"trade_status": "WAIT_BUYER_PAY"}, []string{"gmt_payment"}, false, "test-open-id-buyer-0001"},
		{"关单", map[string]string{"trade_status": "TRADE_CLOSED", "gmt_close": "2026-11-13 10:30:00"}, nil, false, "test-open-id-buyer-0001"},
		{"全额退款", map[string]string{"trade_status": "TRADE_CLOSED", "gmt_refund": "2026-11-14 10:00:00.123", "refund_fee": "12.34", "out_biz_no": "RF20261114ABCDEFGHJKMNP"}, nil, false, "test-open-id-buyer-0001"},
		{"部分退款仍 TRADE_SUCCESS", map[string]string{"gmt_refund": "2026-11-14 10:00:00.123", "refund_fee": "1.00", "out_biz_no": "RF20261114ABCDEFGHJKMNP"}, nil, false, "test-open-id-buyer-0001"},
		{"无 buyer_open_id 用 buyer_id", nil, []string{"buyer_open_id"}, true, "2088000000000001"},
	}
	for _, c := range cases {
		f := baseNotify()
		for k, v := range c.mod {
			f[k] = v
		}
		for _, k := range c.del {
			delete(f, k)
		}
		body := signedNotify(t, aliKey, f)
		n, err := e.ch.ParseNotify(notifyReq(body), body)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if n.Paid != c.paid || n.PayerAccount != c.payer || n.ChannelTradeNo == "" {
			t.Errorf("%s: got %+v", c.name, n)
		}
	}
}

func TestParseNotifyRejects(t *testing.T) {
	e := newEnv(t, nil)
	good := signedNotify(t, aliKey, baseNotify())
	tamper := func(k, v string) []byte {
		vals, _ := url.ParseQuery(string(good))
		vals.Set(k, v)
		return []byte(vals.Encode())
	}
	resign := func(mod map[string]string) []byte {
		f := baseNotify()
		for k, v := range mod {
			f[k] = v
		}
		return signedNotify(t, aliKey, f)
	}
	rsaSHA1 := func() []byte {
		vals, _ := url.ParseQuery(string(good))
		vals.Set("sign_type", "RSA")
		return []byte(vals.Encode())
	}
	cases := []struct {
		name   string
		body   []byte
		reason string
	}{
		{"篡改金额", tamper("total_amount", "1234.00"), "signature"},
		{"篡改订单号", tamper("out_trade_no", "RC20261113ZZZZZZZZZZZZZ"), "signature"},
		{"签名乱码", tamper("sign", "!!!"), "signature"},
		{"缺签名", tamper("sign", ""), "signature"},
		{"别人的私钥", signedNotify(t, appKey, baseNotify()), "signature"},
		{"sign_type=RSA", rsaSHA1(), "signature"},
		{"app_id 不符", resign(map[string]string{"app_id": "2021000000000099"}), "merchant_mismatch"},
		{"seller_id 不符", resign(map[string]string{"seller_id": "2088000000000099"}), "merchant_mismatch"},
		{"空 body", []byte(""), "malformed"},
		{"坏 body", []byte("%zz=1"), "malformed"},
		{"重复参数", append(append([]byte{}, good...), []byte("&total_amount=0.01")...), "malformed"},
	}
	for _, c := range cases {
		before := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("pay", c.reason))
		_, err := e.ch.ParseNotify(notifyReq(c.body), c.body)
		if !errors.Is(err, paychan.ErrBadSignature) {
			t.Errorf("%s: err = %v, want ErrBadSignature", c.name, err)
		}
		if d := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("pay", c.reason)) - before; d != 1 {
			t.Errorf("%s: verify_failed{reason=%s} 增量 %v", c.name, c.reason, d)
		}
	}
	// 验签通过但载荷不对：普通错误（不是验签失败）。
	for name, mod := range map[string]map[string]string{
		"缺 trade_no": {"trade_no": ""}, "金额三位小数": {"total_amount": "12.345"}, "金额非数字": {"total_amount": "abc"},
	} {
		body := resign(mod)
		if _, err := e.ch.ParseNotify(notifyReq(body), body); err == nil || errors.Is(err, paychan.ErrBadSignature) {
			t.Errorf("%s: err = %v, want 普通错误", name, err)
		}
	}
	if e.guard.n.Load() != 0 {
		t.Fatal("验签失败不应触发网络请求（例如证书下载）")
	}
}

// 通知里带一个陌生的 alipay_cert_sn：不能触发证书下载，仍按配置的证书验签。
func TestParseNotifyIgnoresCertSNFromRequest(t *testing.T) {
	e := newEnv(t, nil)
	f := baseNotify()
	f["alipay_cert_sn"] = "ffffffffffffffffffffffffffffffff"
	v := url.Values{}
	for a, b := range f {
		v.Set(a, b)
	}
	v.Set("sign_type", "RSA2")
	v.Set("sign", rsaSign(t, aliK2, []byte(tContent(v, "sign", "sign_type")))) // 伪造者自己的密钥
	body := []byte(v.Encode())
	if _, err := e.ch.ParseNotify(notifyReq(body), body); !errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("err = %v", err)
	}
	if e.guard.n.Load() != 0 {
		t.Fatalf("回调里的 alipay_cert_sn 触发了 %d 次网络请求", e.guard.n.Load())
	}
}

func TestAckNotify(t *testing.T) {
	e := newEnv(t, nil)
	w := httptest.NewRecorder()
	e.ch.AckNotify(w)
	if w.Code != 200 || w.Body.String() != "success" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("ack = %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
}

// ---------- 查单 ----------

func TestQuery(t *testing.T) {
	const orderNo = "RC20261113ABCDEFGHJKMNP"
	cases := []struct {
		name string
		rep  gwReply
		want paychan.Notify
	}{
		{"已支付", ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "TRADE_SUCCESS", "total_amount": "12.34",
			"send_pay_date": "2026-11-13 10:00:04", "buyer_open_id": "OPEN1", "buyer_user_id": "2088X"}),
			paychan.Notify{OrderNo: orderNo, ChannelTradeNo: "T1", Amount: 12_340_000, Paid: true, PaidAt: time.Date(2026, 11, 13, 2, 0, 4, 0, time.UTC), PayerAccount: "OPEN1"}},
		{"已结束", ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "TRADE_FINISHED", "total_amount": "0.01", "buyer_user_id": "2088X"}),
			paychan.Notify{OrderNo: orderNo, ChannelTradeNo: "T1", Amount: 10_000, Paid: true, PayerAccount: "2088X"}},
		{"待支付", ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "WAIT_BUYER_PAY", "total_amount": "12.34"}),
			paychan.Notify{OrderNo: orderNo, ChannelTradeNo: "T1", Amount: 12_340_000}},
		{"交易不存在", bizErr("ACQ.TRADE_NOT_EXIST", "交易不存在"), paychan.Notify{OrderNo: orderNo}},
	}
	for _, c := range cases {
		e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
			if m != "alipay.trade.query" || biz["out_trade_no"] != orderNo {
				t.Errorf("请求不对: %s %v", m, biz)
			}
			return c.rep
		})
		n, err := e.ch.Query(context.Background(), orderNo)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if n.OrderNo != c.want.OrderNo || n.ChannelTradeNo != c.want.ChannelTradeNo || n.Amount != c.want.Amount || n.Paid != c.want.Paid ||
			!n.PaidAt.Equal(c.want.PaidAt) || n.PayerAccount != c.want.PayerAccount {
			t.Errorf("%s: got %+v\nwant %+v", c.name, n, c.want)
		}
		if e.gw.count("alipay.trade.query") != 1 {
			t.Errorf("%s: 不该重试", c.name)
		}
	}
}

func TestQueryErrors(t *testing.T) {
	const orderNo = "RC20261113ABCDEFGHJKMNP"
	paid := ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "TRADE_SUCCESS", "total_amount": "1.00"})
	t.Run("5xx 后重试成功", func(t *testing.T) {
		e := newEnv(t, func(_ string, _ map[string]any, n int) gwReply {
			if n == 1 {
				return gwReply{status: 502}
			}
			return paid
		})
		n, err := e.ch.Query(context.Background(), orderNo)
		if err != nil || !n.Paid || e.gw.total() != 2 {
			t.Fatalf("n=%+v err=%v calls=%d", n, err, e.gw.total())
		}
	})
	t.Run("系统繁忙重试", func(t *testing.T) {
		e := newEnv(t, func(_ string, _ map[string]any, n int) gwReply {
			if n < 3 {
				return gwReply{biz: map[string]any{"code": "20000", "msg": "Service Currently Unavailable", "sub_code": "isp.unknow-error", "sub_msg": "系统繁忙"}}
			}
			return paid
		})
		if n, err := e.ch.Query(context.Background(), orderNo); err != nil || !n.Paid || e.gw.total() != 3 {
			t.Fatalf("n=%+v err=%v calls=%d", n, err, e.gw.total())
		}
	})
	t.Run("一直 5xx 用完重试次数", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply { return gwReply{status: 503} })
		_, err := e.ch.Query(context.Background(), orderNo)
		var se *statusError
		if !errors.As(err, &se) || ErrorCategory(err) != CategoryUnavailable || e.gw.total() != 1+DefaultMaxRetries {
			t.Fatalf("err=%v calls=%d", err, e.gw.total())
		}
	})
	t.Run("超时", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply { return gwReply{delay: time.Second} },
			func(c *Config) { c.Timeout = 50 * time.Millisecond; c.MaxRetries = 1 })
		before := testutil.ToFloat64(requestsTotal.WithLabelValues("query", "timeout"))
		start := time.Now()
		_, err := e.ch.Query(context.Background(), orderNo)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || e.gw.total() != 2 {
			t.Fatalf("err=%v calls=%d", err, e.gw.total())
		}
		if time.Since(start) > 900*time.Millisecond {
			t.Fatal("超时没有生效")
		}
		if testutil.ToFloat64(requestsTotal.WithLabelValues("query", "timeout"))-before != 1 {
			t.Error("timeout 指标没有计数")
		}
	})
	t.Run("调用方 ctx 取消后不重试", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply { return gwReply{delay: time.Second} })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := e.ch.Query(ctx, orderNo); err == nil || e.gw.total() != 1 {
			t.Fatalf("err=%v calls=%d", err, e.gw.total())
		}
	})
	t.Run("应答验签失败不重试", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply {
			r := paid
			r.signer = aliK2 // 用错的私钥签
			return r
		})
		before := testutil.ToFloat64(requestsTotal.WithLabelValues("query", "bad_signature"))
		if _, err := e.ch.Query(context.Background(), orderNo); !errors.Is(err, errResponseSign) || e.gw.total() != 1 {
			t.Fatalf("err=%v calls=%d", err, e.gw.total())
		}
		if testutil.ToFloat64(requestsTotal.WithLabelValues("query", "bad_signature"))-before != 1 {
			t.Error("bad_signature 指标没有计数")
		}
	})
	t.Run("成功应答缺签名", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply { r := paid; r.noSign = true; return r })
		if _, err := e.ch.Query(context.Background(), orderNo); !errors.Is(err, errResponseSign) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("不是 JSON 的 200 应答重试", func(t *testing.T) {
		e := newEnv(t, func(_ string, _ map[string]any, n int) gwReply {
			if n == 1 {
				return gwReply{raw: "<html>proxy error</html>"}
			}
			return paid
		})
		if n, err := e.ch.Query(context.Background(), orderNo); err != nil || !n.Paid || e.gw.total() != 2 {
			t.Fatalf("n=%+v err=%v calls=%d", n, err, e.gw.total())
		}
	})
	t.Run("网关公共错误", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply {
			return gwReply{raw: `{"error_response":{"code":"40002","msg":"Invalid Arguments","sub_code":"isv.invalid-signature","sub_msg":"验签出错"}}`}
		})
		_, err := e.ch.Query(context.Background(), orderNo)
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != "40002" || ae.SubCode != "isv.invalid-signature" || e.gw.total() != 1 {
			t.Fatalf("err=%v calls=%d", err, e.gw.total())
		}
	})
	t.Run("应答订单号不符", func(t *testing.T) {
		e := newEnv(t, func(string, map[string]any, int) gwReply {
			return ok(map[string]any{"out_trade_no": "RC_OTHER", "trade_no": "T1", "trade_status": "TRADE_SUCCESS", "total_amount": "1.00"})
		})
		if _, err := e.ch.Query(context.Background(), orderNo); err == nil {
			t.Fatal("应拒绝订单号不符的应答")
		}
	})
}

// 支付宝证书轮换：同步应答带新的 alipay_cert_sn → SDK 自动下载新证书并验签；之后用新证书签的通知也能验过。
func TestCertRotation(t *testing.T) {
	const orderNo = "RC20261113ABCDEFGHJKMNP"
	keys(t)
	newPEM, newCert := issue(t, "支付宝(中国)网络技术有限公司-"+testSellerID+"-2", &aliK2.PublicKey)
	newSN := certSN(newCert)
	e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
		switch m {
		case "alipay.open.app.alipaycert.download":
			if biz["alipay_cert_sn"] != newSN {
				t.Errorf("下载的 SN = %v", biz["alipay_cert_sn"])
			}
			return gwReply{noSign: true, biz: map[string]any{"code": "10000", "msg": "Success",
				"alipay_cert_content": base64.StdEncoding.EncodeToString(newPEM)}}
		case "alipay.trade.query":
			r := ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "TRADE_SUCCESS", "total_amount": "1.00"})
			r.signer, r.certSN = aliK2, newSN
			return r
		}
		return gwReply{status: 500}
	}, withTestRoot)
	e.gw.rootSN = officialRootSN + "_" + certSN(caCert)
	if n, err := e.ch.Query(context.Background(), orderNo); err != nil || !n.Paid {
		t.Fatalf("n=%+v err=%v", n, err)
	}
	if e.gw.count("alipay.open.app.alipaycert.download") != 1 {
		t.Fatal("应下载一次新证书")
	}
	body := signedNotify(t, aliK2, baseNotify())
	if _, err := e.ch.ParseNotify(notifyReq(body), body); err != nil {
		t.Fatalf("新证书签的通知: %v", err)
	}
	// 旧证书签的在途通知仍然能验过（配置的证书）。
	body = signedNotify(t, aliKey, baseNotify())
	if _, err := e.ch.ParseNotify(notifyReq(body), body); err != nil {
		t.Fatalf("旧证书签的通知: %v", err)
	}
	if _, err := e.ch.Query(context.Background(), orderNo); err != nil || e.gw.count("alipay.open.app.alipaycert.download") != 1 {
		t.Fatalf("新证书应已缓存: %v", err)
	}
}

// withTestRoot 把测试 CA 追加进根证书文件（真实部署里根证书文件就是支付宝的 alipayRootCert.crt）。
func withTestRoot(c *Config) {
	c.RootCertPEM = append(append([]byte{}, c.RootCertPEM...), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})...)
}

// 下载来的证书不由配置的根证书签发（自签、或别的 CA 签发、或已过期）：不加载，同步应答验签失败且不重试，
// 用该证书私钥签的通知也验不过。
func TestCertRotationRejectsUntrustedCert(t *testing.T) {
	const orderNo = "RC20261113ABCDEFGHJKMNP"
	keys(t)
	// 自签名证书，CN 与真证书一样。
	selfTpl := &x509.Certificate{SerialNumber: big.NewInt(99), Subject: pkix.Name{CommonName: "支付宝(中国)网络技术有限公司-" + testSellerID + "-2"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	selfDER, err := x509.CreateCertificate(rand.Reader, selfTpl, selfTpl, &aliK2.PublicKey, aliK2)
	if err != nil {
		t.Fatal(err)
	}
	selfCert, _ := x509.ParseCertificate(selfDER)
	// 由测试 CA 签发但已过期。
	expTpl := &x509.Certificate{SerialNumber: big.NewInt(98), Subject: pkix.Name{CommonName: "expired"},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-24 * time.Hour)}
	expDER, err := x509.CreateCertificate(rand.Reader, expTpl, caCert, &aliK2.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	expCert, _ := x509.ParseCertificate(expDER)
	cases := []struct {
		name string
		der  []byte
		cert *x509.Certificate
		root bool // 根证书文件里是否带测试 CA
	}{
		{"自签名证书", selfDER, selfCert, true},
		{"已过期", expDER, expCert, true},
		{"根证书文件里没有签发它的 CA", nil, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			der, cert := tc.der, tc.cert
			if der == nil {
				p, c := issue(t, "支付宝(中国)网络技术有限公司-"+testSellerID+"-3", &aliK2.PublicKey)
				blk, _ := pem.Decode(p)
				der, cert = blk.Bytes, c
			}
			newSN := certSN(cert)
			content := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
			var mods []func(*Config)
			if tc.root {
				mods = append(mods, withTestRoot)
			}
			e := newEnv(t, func(m string, _ map[string]any, _ int) gwReply {
				switch m {
				case "alipay.open.app.alipaycert.download":
					return gwReply{noSign: true, biz: map[string]any{"code": "10000", "msg": "Success", "alipay_cert_content": content}}
				case "alipay.trade.query":
					r := ok(map[string]any{"out_trade_no": orderNo, "trade_no": "T1", "trade_status": "TRADE_SUCCESS", "total_amount": "1.00"})
					r.signer, r.certSN = aliK2, newSN
					return r
				}
				return gwReply{status: 500}
			}, mods...)
			if tc.root {
				e.gw.rootSN = officialRootSN + "_" + certSN(caCert)
			}
			_, err := e.ch.Query(context.Background(), orderNo)
			if err == nil || !errors.Is(err, errResponseSign) {
				t.Fatalf("应因证书链校验失败报错，得到 %v", err)
			}
			if n := e.gw.count("alipay.trade.query"); n != 1 {
				t.Fatalf("证书链校验失败不应重试，查单请求 %d 次", n)
			}
			body := signedNotify(t, aliK2, baseNotify())
			if _, err := e.ch.ParseNotify(notifyReq(body), body); !errors.Is(err, paychan.ErrBadSignature) {
				t.Fatalf("未通过链校验的证书签的通知应验签失败，得到 %v", err)
			}
			// 配置的证书照常可用。
			body = signedNotify(t, aliKey, baseNotify())
			if _, err := e.ch.ParseNotify(notifyReq(body), body); err != nil {
				t.Fatalf("配置证书签的通知: %v", err)
			}
		})
	}
}

// 出站代理地址不合法时，错误里不能带出代理 URL 里的账号密码。
func TestProxyErrorRedactsCredentials(t *testing.T) {
	base := newEnv(t, nil).cfg
	for _, p := range []string{"socks5://user:s3cretPW@squid:3128", "http://user:s3cretPW@", "ftp://user:s3cretPW@squid:21"} {
		c := base
		c.HTTPClient = nil
		c.Proxy = p
		_, err := New(c)
		if err == nil {
			t.Fatalf("%s: 应报错", p)
		}
		if strings.Contains(err.Error(), "s3cretPW") || strings.Contains(err.Error(), "user:") {
			t.Fatalf("错误信息带出了代理账号密码: %v", err)
		}
	}
}

// ---------- 关单 ----------

func TestCloseOrder(t *testing.T) {
	cases := []struct {
		name string
		rep  gwReply
		want error
	}{
		{"成功", ok(map[string]any{"out_trade_no": "RC1", "trade_no": "T1"}), nil},
		{"交易不存在视为成功", bizErr("ACQ.TRADE_NOT_EXIST", "交易不存在"), nil},
		{"状态不对", bizErr("ACQ.TRADE_STATUS_ERROR", "交易状态不合法"), ErrTradeStatus},
	}
	for _, c := range cases {
		e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
			if m != "alipay.trade.close" || biz["out_trade_no"] != "RC1" {
				t.Errorf("请求不对 %s %v", m, biz)
			}
			return c.rep
		})
		err := e.ch.CloseOrder(context.Background(), "RC1")
		if (c.want == nil && err != nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
}

// ---------- 退款 ----------

func refundReq() paychan.RefundRequest {
	return paychan.RefundRequest{OrderNo: "RC20261113ABCDEFGHJKMNP", ChannelTradeNo: "T1", RefundNo: "RF20261114ABCDEFGHJKMNP", Amount: 12_340_000, Total: 20_000_000}
}

func TestRefundFundChangeY(t *testing.T) {
	e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
		want := map[string]any{"out_trade_no": "RC20261113ABCDEFGHJKMNP", "trade_no": "T1", "refund_amount": "12.34",
			"out_request_no": "RF20261114ABCDEFGHJKMNP", "refund_reason": refundReason}
		if m != "alipay.trade.refund" || !reflect.DeepEqual(biz, want) {
			t.Errorf("请求不对 %s %v", m, biz)
		}
		return ok(map[string]any{"trade_no": "T1", "out_trade_no": "RC20261113ABCDEFGHJKMNP", "fund_change": "Y", "refund_fee": "12.34"})
	})
	res, err := e.ch.Refund(context.Background(), refundReq())
	if err != nil || !res.Done || res.ChannelRefundNo != "T1#RF20261114ABCDEFGHJKMNP" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestRefundFundChangeN(t *testing.T) {
	for _, status := range []string{"REFUND_SUCCESS", ""} {
		e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
			switch m {
			case "alipay.trade.refund":
				return ok(map[string]any{"trade_no": "T1", "fund_change": "N", "refund_fee": "12.34"})
			case "alipay.trade.fastpay.refund.query":
				if biz["out_request_no"] != "RF20261114ABCDEFGHJKMNP" || biz["trade_no"] != "T1" {
					t.Errorf("查退款请求不对 %v", biz)
				}
				m := map[string]any{"trade_no": "T1", "out_trade_no": "RC20261113ABCDEFGHJKMNP", "out_request_no": "RF20261114ABCDEFGHJKMNP", "refund_amount": "12.34"}
				if status != "" {
					m["refund_status"] = status
				}
				return ok(m)
			}
			return gwReply{status: 500}
		})
		res, err := e.ch.Refund(context.Background(), refundReq())
		if status == "REFUND_SUCCESS" {
			if err != nil || !res.Done || res.ChannelRefundNo != "T1#RF20261114ABCDEFGHJKMNP" {
				t.Fatalf("res=%+v err=%v", res, err)
			}
		} else if err == nil || ErrorCategory(err) != CategoryUnavailable {
			t.Fatalf("查不到退款成功应报错转人工: res=%+v err=%v", res, err)
		}
		if e.gw.count("alipay.trade.fastpay.refund.query") != 1 {
			t.Fatal("fund_change=N 应查一次退款")
		}
	}
}

func TestRefundRetryKeepsRequestNo(t *testing.T) {
	e := newEnv(t, func(_ string, _ map[string]any, n int) gwReply {
		if n == 1 {
			return gwReply{status: 500}
		}
		if n == 2 {
			return bizErr("ACQ.SYSTEM_ERROR", "系统错误")
		}
		return ok(map[string]any{"trade_no": "T1", "fund_change": "Y"})
	})
	res, err := e.ch.Refund(context.Background(), refundReq())
	if err != nil || !res.Done || e.gw.count("alipay.trade.refund") != 3 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, e.gw.count("alipay.trade.refund"))
	}
	e.gw.mu.Lock()
	defer e.gw.mu.Unlock()
	for _, c := range e.gw.calls {
		var biz map[string]any
		_ = json.Unmarshal([]byte(c.Get("biz_content")), &biz)
		if biz["out_request_no"] != "RF20261114ABCDEFGHJKMNP" || biz["refund_amount"] != "12.34" {
			t.Fatalf("重试改变了幂等键或金额: %v", biz)
		}
	}
}

func TestRefundErrorMapping(t *testing.T) {
	cases := map[string]string{
		"ACQ.SELLER_BALANCE_NOT_ENOUGH":   CategoryInsufficientFunds,
		"ACQ.TRADE_NOT_EXIST":             CategoryTradeNotFound,
		"ACQ.REFUND_AMT_NOT_EQUAL_TOTAL":  CategoryRejected,
		"ACQ.TRADE_HAS_FINISHED":          CategoryRejected,
		"ACQ.REASON_TRADE_REFUND_FEE_ERR": CategoryRejected,
		"ACQ.SOMETHING_NEW":               CategoryUnavailable,
	}
	for sub, want := range cases {
		e := newEnv(t, func(string, map[string]any, int) gwReply { return bizErr(sub, "x") })
		before := testutil.ToFloat64(requestsTotal.WithLabelValues("refund", want))
		_, err := e.ch.Refund(context.Background(), refundReq())
		var ae *Error
		if !errors.As(err, &ae) || ae.SubCode != sub || ErrorCategory(err) != want {
			t.Errorf("%s: err=%v category=%s want %s", sub, err, ErrorCategory(err), want)
		}
		if e.gw.total() != 1 {
			t.Errorf("%s: 业务错误不该重试，调用 %d 次", sub, e.gw.total())
		}
		if testutil.ToFloat64(requestsTotal.WithLabelValues("refund", want))-before != 1 {
			t.Errorf("%s: 指标 result=%s 没有计数", sub, want)
		}
	}
}

func TestRefundRejectsBadInput(t *testing.T) {
	e := newEnv(t, nil)
	bad := []paychan.RefundRequest{
		{OrderNo: "RC1", RefundNo: "RF1", Amount: 12_345},
		{OrderNo: "RC1", RefundNo: "RF1", Amount: 0},
		{OrderNo: "RC1", RefundNo: "RF1", Amount: 30_000_000, Total: 20_000_000},
		{OrderNo: "RC1", RefundNo: "", Amount: 10_000},
		{OrderNo: "RC1", RefundNo: "RF 1", Amount: 10_000},
		{RefundNo: "RF1", Amount: 10_000},
	}
	for i, r := range bad {
		if _, err := e.ch.Refund(context.Background(), r); ErrorCategory(err) != CategoryRejected {
			t.Errorf("#%d err=%v", i, err)
		}
	}
	if e.gw.total() != 0 {
		t.Fatal("参数错误不应发请求")
	}
}

func TestQueryRefundOf(t *testing.T) {
	cases := []struct {
		name string
		rep  gwReply
		want paychan.RefundNotify
	}{
		{"成功", ok(map[string]any{"trade_no": "T1", "out_request_no": "RF1", "refund_status": "REFUND_SUCCESS"}),
			paychan.RefundNotify{RefundNo: "RF1", ChannelRefundNo: "T1#RF1", Success: true}},
		{"没有这笔退款", ok(map[string]any{"trade_no": "T1"}), paychan.RefundNotify{RefundNo: "RF1", ErrorCategory: CategoryNotFound}},
		{"交易不存在", bizErr("ACQ.TRADE_NOT_EXIST", "x"), paychan.RefundNotify{RefundNo: "RF1", ErrorCategory: CategoryTradeNotFound}},
	}
	for _, c := range cases {
		e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
			if m != "alipay.trade.fastpay.refund.query" || biz["out_trade_no"] != "RC1" || biz["out_request_no"] != "RF1" {
				t.Errorf("请求不对 %s %v", m, biz)
			}
			return c.rep
		})
		got, err := e.ch.QueryRefundOf(context.Background(), "RC1", "RF1")
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v err=%v", c.name, got, err)
		}
	}
	e := newEnv(t, func(string, map[string]any, int) gwReply { return bizErr("ACQ.SYSTEM_ERROR", "x") })
	if _, err := e.ch.QueryRefundOf(context.Background(), "RC1", "RF1"); err == nil || e.gw.total() != 1+DefaultMaxRetries {
		t.Fatalf("err=%v calls=%d", err, e.gw.total())
	}
}

// ---------- 配置与初始化 ----------

func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigFromEnv(t *testing.T) {
	keys(t)
	dir := t.TempDir()
	appPEM, _ := issue(t, "app", &appKey.PublicKey)
	aliPEM, _ := issue(t, "ali", &aliKey.PublicKey)
	root, _ := os.ReadFile("testdata/alipayRootCert.crt")
	// 支付宝密钥工具导出的无头 base64 私钥（PKCS#1）
	raw := base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(appKey))
	m := map[string]string{
		"ST_PAY_ALIPAY_APP_ID": testAppID, "ST_PAY_ALIPAY_SELLER_ID": testSellerID,
		"ST_PAY_ALIPAY_PRIVATE_KEY_FILE": writeFile(t, dir, "key.txt", []byte(raw)),
		"ST_PAY_ALIPAY_PRIVATE_KEY":      "ignored-because-file-wins",
		"ST_PAY_ALIPAY_APP_CERT_FILE":    writeFile(t, dir, "app.crt", appPEM),
		"ST_PAY_ALIPAY_PUBLIC_CERT_FILE": writeFile(t, dir, "ali.crt", aliPEM),
		"ST_PAY_ALIPAY_ROOT_CERT_FILE":   writeFile(t, dir, "root.crt", root),
		"ST_PAY_ALIPAY_RETURN_URL":       "https://www.example.test/console/wallet",
		"ST_PAY_NOTIFY_BASE":             "https://pay.example.test/",
		"ST_PAY_TIMEOUT_MS":              "1500",
		"ST_EGRESS_BIZ_PROXY":            "http://egress-biz:3128",
	}
	envf := func(mm map[string]string) func(string) string { return func(k string) string { return mm[k] } }
	cfg, err := ConfigFromEnv(envf(m))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NotifyURL != "https://pay.example.test/api/callback/pay/alipay" || cfg.Timeout != 1500*time.Millisecond ||
		cfg.Proxy != "http://egress-biz:3128" || string(cfg.PrivateKeyPEM) != raw {
		t.Fatalf("cfg = %+v", cfg)
	}
	ch, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if ch.cfg.Gateway != DefaultGateway || ch.cfg.MaxRetries != DefaultMaxRetries {
		t.Fatalf("默认值不对 %+v", ch.cfg)
	}

	bad := map[string]map[string]string{
		"缺 APPID":        {"ST_PAY_ALIPAY_APP_ID": ""},
		"缺私钥":            {"ST_PAY_ALIPAY_PRIVATE_KEY_FILE": "", "ST_PAY_ALIPAY_PRIVATE_KEY": ""},
		"私钥文件不存在":        {"ST_PAY_ALIPAY_PRIVATE_KEY_FILE": filepath.Join(dir, "nope")},
		"回调基址 http":      {"ST_PAY_NOTIFY_BASE": "http://pay.example.test"},
		"回调基址带查询":        {"ST_PAY_NOTIFY_BASE": "https://pay.example.test/?a=1"},
		"超时不是数字":         {"ST_PAY_TIMEOUT_MS": "abc"},
		"网关 http":        {"ST_PAY_ALIPAY_GATEWAY": "http://openapi.alipay.com/gateway.do"},
		"SellerID 不是PID": {"ST_PAY_ALIPAY_SELLER_ID": "123"},
		"代理地址不对":         {"ST_EGRESS_BIZ_PROXY": "socks5://x:1"},
	}
	for name, mod := range bad {
		mm := map[string]string{}
		for k, v := range m {
			mm[k] = v
		}
		for k, v := range mod {
			mm[k] = v
		}
		if _, err := ConfigFromEnv(envf(mm)); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}

func TestNewRejectsBadCredentials(t *testing.T) {
	keys(t)
	base := newEnv(t, nil).cfg
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecPEM, _ := issue(t, "ec", &ecKey.PublicKey)
	otherApp, _ := issue(t, "other", &aliKey.PublicKey)
	// 自签名的 ECDSA 根（签名算法不是 RSA）
	ecTpl := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	ecDER, err := x509.CreateCertificate(rand.Reader, ecTpl, ecTpl, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecRoot := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ecDER})
	cases := map[string]func(*Config){
		"私钥与应用证书不配对":  func(c *Config) { c.AppCertPEM = otherApp },
		"支付宝证书不是 RSA": func(c *Config) { c.PublicCertPEM = ecPEM },
		"根证书没有 RSA":   func(c *Config) { c.RootCertPEM = ecRoot },
		"私钥乱码":        func(c *Config) { c.PrivateKeyPEM = []byte("not a key") },
		"缺根证书":        func(c *Config) { c.RootCertPEM = nil },
		"应用证书不是 PEM":  func(c *Config) { c.AppCertPEM = []byte("x") },
	}
	for name, mod := range cases {
		c := base
		mod(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
	// PKCS#8 PEM 私钥也接受
	c := base
	der, _ := x509.MarshalPKCS8PrivateKey(appKey)
	c.PrivateKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if _, err := New(c); err != nil {
		t.Fatalf("PKCS#8: %v", err)
	}
}

// ---------- 其他 ----------

func TestSignContentMatchesIndependentImpl(t *testing.T) {
	v := url.Values{"b": {"2"}, "a": {"1"}, "sign": {"x"}, "sign_type": {"RSA2"}, "c_d": {"中文 空格&="}, "e": {""}}
	if got, want := signContent(v, "sign", "sign_type"), tContent(v, "sign", "sign_type"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRetryableClassification(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&Error{Cause: &statusError{502}}, true},
		{&Error{Cause: &statusError{429}}, true},
		{&Error{Cause: &statusError{404}}, false},
		{&Error{Cause: context.DeadlineExceeded}, true},
		{&Error{Cause: errResponseSign}, false},
		{&Error{Code: "20000", SubCode: "isp.unknow-error"}, true},
		{&Error{Code: "40004", SubCode: "ACQ.SYSTEM_ERROR"}, true},
		{&Error{Code: "40004", SubCode: "ACQ.TRADE_NOT_EXIST"}, false},
		{&Error{Code: "40002", SubCode: "isv.invalid-signature"}, false},
		{errors.New("plain"), false},
	}
	for _, c := range cases {
		if got := retryable(c.err); got != c.want {
			t.Errorf("retryable(%v) = %v", c.err, got)
		}
	}
}

func TestCollectorsRegister(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	for _, c := range Collectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	if len(Collectors()) != 3 {
		t.Fatal("应导出 3 个指标")
	}
}
