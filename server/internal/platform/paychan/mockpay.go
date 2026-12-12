package paychan

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/redisx"
)

// mockpay 回调约定（payment 模块按这个验签，用 Mock.ParseNotify 即可）：
//
//	POST /api/callback/pay/mockpay
//	Content-Type: application/json
//	X-Mockpay-Timestamp: <unix 秒>
//	X-Mockpay-Signature: hex(HMAC-SHA256(secret, timestamp + "." + body))
//	{"order_no":"RC…","trade_no":"MOCK…","amount_micros":1000000,"status":"SUCCESS","paid_at":"2026-11-12T08:00:00Z","payer":"mock-payer"}
//
// 成功应答 200 {"code":"SUCCESS"}；其他应答视为失败（开发页会显示）。时间戳超过 5 分钟拒绝（防重放）。
const (
	MockName            = "mockpay"
	MockPayPathPrefix   = "/api/dev/mockpay/"
	MockCallbackPath    = "/api/callback/pay/mockpay"
	MockHeaderTimestamp = "X-Mockpay-Timestamp"
	MockHeaderSignature = "X-Mockpay-Signature"
	mockMaxSkew         = 5 * time.Minute
)

type mockNotifyBody struct {
	OrderNo      string `json:"order_no"`
	TradeNo      string `json:"trade_no"`
	AmountMicros int64  `json:"amount_micros"`
	Status       string `json:"status"`
	PaidAt       string `json:"paid_at"`
	Payer        string `json:"payer"`
}

// Mock 是开发环境的支付渠道替身。
type Mock struct {
	secret []byte
	rdb    *redis.Client // 记录已支付的订单，供 Query；为 nil 时 Query 一律未支付
	now    func() time.Time
}

// NewMock 创建 mockpay。secret 用于回调签名（main 从 ST_HASH_PEPPER 派生，不新增环境变量）。
func NewMock(secret []byte, rdb *redis.Client) *Mock {
	return &Mock{secret: append([]byte{}, secret...), rdb: rdb, now: time.Now}
}

// Name 实现 Channel。
func (m *Mock) Name() string { return MockName }

// Create 实现 Channel：返回本地支付页地址。
func (m *Mock) Create(_ context.Context, req CreateRequest) (Payment, error) {
	if req.OrderNo == "" || req.Amount <= 0 {
		return Payment{}, errors.New("paychan: 订单号或金额不对")
	}
	return Payment{PayURL: MockPayPathPrefix + url.PathEscape(req.OrderNo)}, nil
}

func (m *Mock) sign(ts string, body []byte) string {
	h := hmac.New(sha256.New, m.secret)
	h.Write([]byte(ts))
	h.Write([]byte("."))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// BuildNotify 生成一条已签名的支付成功回调（开发页和测试用）。
func (m *Mock) BuildNotify(orderNo string, amount money.Micros) (*http.Request, Notify, error) {
	return m.BuildNotifyFrom(orderNo, amount, "")
}

// BuildNotifyFrom 同 BuildNotify，可指定付款账户标识（空为 "mock-payer"）。支付页按下单用户区分付款账户，
// 否则所有用 mockpay 充值的账号付款账户相同，被关联交易检查判为关联方（联调发现）。
func (m *Mock) BuildNotifyFrom(orderNo string, amount money.Micros, payer string) (*http.Request, Notify, error) {
	if payer == "" {
		payer = "mock-payer"
	}
	now := m.now().UTC()
	n := Notify{OrderNo: orderNo, ChannelTradeNo: "MOCK" + ids.NewNo("T"), Amount: amount, Paid: true, PaidAt: now.Truncate(time.Second), PayerAccount: payer}
	body, err := json.Marshal(mockNotifyBody{OrderNo: n.OrderNo, TradeNo: n.ChannelTradeNo, AmountMicros: int64(amount), Status: "SUCCESS",
		PaidAt: n.PaidAt.Format(time.RFC3339), Payer: n.PayerAccount})
	if err != nil {
		return nil, Notify{}, err
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	r := httptest.NewRequest(http.MethodPost, MockCallbackPath, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(MockHeaderTimestamp, ts)
	r.Header.Set(MockHeaderSignature, m.sign(ts, body))
	r.RemoteAddr = "127.0.0.1:0"
	return r, n, nil
}

// ParseNotify 实现 Channel：校验时间戳与签名，解析载荷。
func (m *Mock) ParseNotify(r *http.Request, body []byte) (Notify, error) {
	ts := r.Header.Get(MockHeaderTimestamp)
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return Notify{}, ErrBadSignature
	}
	if d := m.now().Sub(time.Unix(sec, 0)); d > mockMaxSkew || d < -mockMaxSkew {
		return Notify{}, ErrBadSignature
	}
	want := m.sign(ts, body)
	if !hmac.Equal([]byte(want), []byte(r.Header.Get(MockHeaderSignature))) {
		return Notify{}, ErrBadSignature
	}
	var b mockNotifyBody
	if err := json.Unmarshal(body, &b); err != nil || b.OrderNo == "" || b.TradeNo == "" {
		return Notify{}, errors.New("paychan: mockpay 回调载荷不对")
	}
	paidAt, _ := time.Parse(time.RFC3339, b.PaidAt)
	return Notify{OrderNo: b.OrderNo, ChannelTradeNo: b.TradeNo, Amount: money.Micros(b.AmountMicros), Paid: b.Status == "SUCCESS",
		PaidAt: paidAt, PayerAccount: b.Payer}, nil
}

// AckNotify 实现 Channel。
func (m *Mock) AckNotify(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"code":"SUCCESS"}`))
}

func mockPaidKey(orderNo string) string { return redisx.Key("dev", "mockpay", "paid", orderNo) }

// Query 实现 Channel：返回开发页记下的支付结果。
func (m *Mock) Query(ctx context.Context, orderNo string) (Notify, error) {
	if m.rdb == nil {
		return Notify{OrderNo: orderNo}, nil
	}
	b, err := m.rdb.Get(ctx, mockPaidKey(orderNo)).Bytes()
	if errors.Is(err, redis.Nil) {
		return Notify{OrderNo: orderNo}, nil
	}
	if err != nil {
		return Notify{}, err
	}
	var n Notify
	if err := json.Unmarshal(b, &n); err != nil {
		return Notify{}, err
	}
	return n, nil
}

// OrderInfo 是开发页需要的订单信息。
type OrderInfo struct {
	Amount  money.Micros
	Pending bool   // 仍是待支付
	Status  string // 英文码，展示用
	Payer   string // 模拟的付款账户标识（按下单用户区分）；空为 "mock-payer"
}

// OrderLookup 按订单号读订单；不存在返回 ErrOrderNotFound。
type OrderLookup func(ctx context.Context, orderNo string) (OrderInfo, error)

// ErrOrderNotFound 表示订单不存在。
var ErrOrderNotFound = errors.New("paychan: 订单不存在")

var mockPage = template.Must(template.New("mockpay").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>mockpay 模拟支付</title>
<style>body{font:15px/1.6 system-ui,sans-serif;max-width:520px;margin:48px auto;padding:0 16px;color:#222}
.box{border:1px solid #ddd;border-radius:8px;padding:16px 20px}.ok{color:#137333}.bad{color:#b3261e}code{background:#f3f3f3;padding:1px 4px}</style>
</head><body><h2>mockpay 模拟支付（仅开发环境）</h2><div class="box">
<p>订单号：<code>{{.OrderNo}}</code></p>
{{if .Amount}}<p>金额：{{.Amount}} 元</p>{{end}}
<p class="{{if .OK}}ok{{else}}bad{{end}}">{{.Result}}</p>
{{if .Detail}}<p>回调应答：<code>{{.Detail}}</code></p>{{end}}
</div></body></html>`))

type mockPageData struct {
	OrderNo, Amount, Result, Detail string
	OK                              bool
}

// PageHandler 返回开发支付页 GET /api/dev/mockpay/{order_no}：访问即模拟支付成功，
// 生成签名回调并交给 deliver（装配层传入经完整中间件链的主处理器），把回调应答显示在页面上。
// 只能在非生产环境注册。
func (m *Mock) PageHandler(lookup OrderLookup, deliver func() http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orderNo := r.PathValue("order_no")
		data := mockPageData{OrderNo: orderNo}
		render := func(status int) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(status)
			_ = mockPage.Execute(w, data)
		}
		info, err := lookup(r.Context(), orderNo)
		switch {
		case errors.Is(err, ErrOrderNotFound):
			data.Result = "订单不存在"
			render(http.StatusNotFound)
			return
		case err != nil:
			data.Result = "读取订单失败"
			render(http.StatusInternalServerError)
			return
		}
		data.Amount = money.FormatYuan(info.Amount, 2)
		if !info.Pending {
			data.Result = fmt.Sprintf("订单状态为 %s，无需支付", info.Status)
			render(http.StatusOK)
			return
		}
		req, n, err := m.BuildNotifyFrom(orderNo, info.Amount, info.Payer)
		if err != nil {
			data.Result = "生成回调失败"
			render(http.StatusInternalServerError)
			return
		}
		if m.rdb != nil {
			if b, err := json.Marshal(n); err == nil {
				_ = m.rdb.Set(r.Context(), mockPaidKey(orderNo), b, 24*time.Hour).Err()
			}
		}
		rec := httptest.NewRecorder()
		deliver().ServeHTTP(rec, req.WithContext(context.WithoutCancel(r.Context())))
		data.Detail = fmt.Sprintf("HTTP %d %s", rec.Code, truncate(rec.Body.String(), 300))
		data.OK = rec.Code == http.StatusOK
		if data.OK {
			data.Result = "已模拟支付成功，回调已按真实流程送达"
		} else {
			data.Result = "已模拟支付，但回调处理失败（payment 模块未实现或验签、入账失败）"
		}
		render(http.StatusOK)
	})
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
