// Package wechatpay 是微信支付 APIv3 渠道（Native 支付，直连商户），实现 paychan.Channel 以及
// paychan.Refunder / RefundNotifier / Closer / RefundQuerier（docs/07 第 2.4 节）。
//
// 出站请求用官方 SDK github.com/wechatpay-apiv3/wechatpay-go 的 core.Client 做请求签名和应答验签；
// 回调验签和解密自己实现（复用 SDK 的验签器和 AES-GCM 工具函数），以便注入时钟、使用 payment 已读出的 body。
package wechatpay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/option"

	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// Name 是回调路径名：/api/callback/pay/wechat、/api/callback/refund/wechat。
const Name = "wechat"

// 回调路径（拼在 NotifyBase 后面）。
const (
	PayCallbackPath    = "/api/callback/pay/" + Name
	RefundCallbackPath = "/api/callback/refund/" + Name
)

const (
	codeURLTTL      = 2 * time.Hour // Native code_url 有效期（官方）
	maxCacheEntries = 10_000
	maxAttempts     = 3 // 首次 + 最多重试 2 次
	maxDescRunes    = 127
	maxRespBytes    = 1 << 20
)

// cst 是东八区。不用 time.LoadLocation，免得容器没有 tzdata。
var cst = time.FixedZone("CST", 8*3600)

// Channel 是微信支付渠道。
type Channel struct {
	cfg      Config
	api      *core.Client
	verifier *verifier

	mu    sync.Mutex
	cache map[string]cachedCode // key = 订单号 + 请求体摘要
}

type cachedCode struct {
	codeURL string
	exp     time.Time
}

var (
	_ paychan.Channel        = (*Channel)(nil)
	_ paychan.Refunder       = (*Channel)(nil)
	_ paychan.RefundNotifier = (*Channel)(nil)
	_ paychan.Closer         = (*Channel)(nil)
	_ paychan.RefundQuerier  = (*Channel)(nil)

	_ paychan.RefundErrorClassifier = (*Channel)(nil)
)

// New 创建渠道。不发任何网络请求。
func New(cfg Config) (*Channel, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	v := newVerifier(cfg.PublicKeyID, cfg.PublicKey, cfg.PlatformCerts)
	api, err := core.NewClient(context.Background(),
		option.WithMerchantCredential(cfg.MchID, cfg.CertSerial, cfg.PrivateKey),
		option.WithVerifier(v),
		option.WithHTTPClient(cfg.HTTPClient),
	)
	if err != nil {
		return nil, fmt.Errorf("wechatpay: 初始化 SDK 客户端失败: %w", err)
	}
	return &Channel{cfg: cfg, api: api, verifier: v, cache: map[string]cachedCode{}}, nil
}

// Name 实现 paychan.Channel。
func (c *Channel) Name() string { return Name }

// ---- 金额 ----

// toFen 把微元换成分，必须整除（不舍入）。
func toFen(m money.Micros) (int64, error) {
	if m <= 0 {
		return 0, errors.New("wechatpay: 金额必须大于 0")
	}
	if !money.IsFenMultiple(m) {
		return 0, fmt.Errorf("wechatpay: 金额 %d 微元不是整分", int64(m))
	}
	return int64(m / money.MicrosPerFen), nil
}

func fromFen(fen int64) money.Micros { return money.Micros(fen) * money.MicrosPerFen }

// ---- 下单 ----

type amountReq struct {
	Total    int64  `json:"total"`
	Currency string `json:"currency"`
}

// nativeReq 的字段顺序固定，同一订单两次下单的请求体逐字节相同（官方要求同单号参数一致）。
// 故意不带 scene_info.payer_client_ip：「继续支付」再次下单时拿不到原来的 IP。
type nativeReq struct {
	AppID       string    `json:"appid"`
	MchID       string    `json:"mchid"`
	Description string    `json:"description"`
	OutTradeNo  string    `json:"out_trade_no"`
	TimeExpire  string    `json:"time_expire,omitempty"`
	NotifyURL   string    `json:"notify_url"`
	Amount      amountReq `json:"amount"`
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

func (c *Channel) buildNativeBody(req paychan.CreateRequest) ([]byte, error) {
	if req.OrderNo == "" || len(req.OrderNo) < 6 || len(req.OrderNo) > 32 {
		return nil, errors.New("wechatpay: 订单号必须是 6–32 位")
	}
	fen, err := toFen(req.Amount)
	if err != nil {
		return nil, err
	}
	desc := strings.TrimSpace(req.Subject)
	if desc == "" {
		desc = "SpeedToken 充值"
	}
	body := nativeReq{
		AppID: c.cfg.AppID, MchID: c.cfg.MchID, Description: truncateRunes(desc, maxDescRunes), OutTradeNo: req.OrderNo,
		NotifyURL: c.cfg.NotifyBase + PayCallbackPath, Amount: amountReq{Total: fen, Currency: "CNY"},
	}
	if !req.ExpireAt.IsZero() {
		body.TimeExpire = req.ExpireAt.In(cst).Truncate(time.Second).Format(time.RFC3339)
	}
	return json.Marshal(body)
}

// Create 实现 paychan.Channel：Native 下单，PayURL 为 code_url（前端生成二维码）。
// 同一订单、同样参数再次下单时直接返回进程内缓存的 code_url。
func (c *Channel) Create(ctx context.Context, req paychan.CreateRequest) (paychan.Payment, error) {
	now := c.cfg.Now()
	if !req.ExpireAt.IsZero() && !req.ExpireAt.After(now) {
		return paychan.Payment{}, errors.New("wechatpay: 订单已过期，不能下单")
	}
	body, err := c.buildNativeBody(req)
	if err != nil {
		return paychan.Payment{}, err
	}
	sum := sha256.Sum256(body)
	key := req.OrderNo + "|" + fmt.Sprintf("%x", sum[:8])
	if code, ok := c.cached(key, now); ok {
		return paychan.Payment{PayURL: code}, nil
	}
	var out struct {
		CodeURL string `json:"code_url"`
	}
	if _, err := c.call(ctx, "create", http.MethodPost, "/v3/pay/transactions/native", body, &out); err != nil {
		return paychan.Payment{}, err
	}
	if out.CodeURL == "" {
		return paychan.Payment{}, &Error{Op: "create", Class: ClassInvalid, Message: "应答缺少 code_url"}
	}
	exp := now.Add(codeURLTTL)
	if !req.ExpireAt.IsZero() && req.ExpireAt.Before(exp) {
		exp = req.ExpireAt
	}
	c.store(key, out.CodeURL, exp, now)
	return paychan.Payment{PayURL: out.CodeURL}, nil
}

func (c *Channel) cached(key string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[key]
	if !ok || !now.Before(e.exp) {
		return "", false
	}
	return e.codeURL, true
}

func (c *Channel) store(key, code string, exp, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= maxCacheEntries {
		for k, e := range c.cache {
			if !now.Before(e.exp) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= maxCacheEntries {
			clear(c.cache)
		}
	}
	c.cache[key] = cachedCode{codeURL: code, exp: exp}
}

// ---- 查单 ----

type transaction struct {
	AppID         string `json:"appid"`
	MchID         string `json:"mchid"`
	OutTradeNo    string `json:"out_trade_no"`
	TransactionID string `json:"transaction_id"`
	TradeState    string `json:"trade_state"`
	SuccessTime   string `json:"success_time"`
	Payer         struct {
		OpenID string `json:"openid"`
	} `json:"payer"`
	Amount struct {
		Total      int64  `json:"total"`
		PayerTotal int64  `json:"payer_total"`
		Currency   string `json:"currency"`
	} `json:"amount"`
}

// toNotify 把交易（回调明文或查单应答）映射成 paychan.Notify；商户号、AppID 不符返回 errMerchant。
func (c *Channel) toNotify(t transaction) (paychan.Notify, error) {
	if t.MchID != c.cfg.MchID || t.AppID != c.cfg.AppID {
		return paychan.Notify{}, errMerchant
	}
	n := paychan.Notify{OrderNo: t.OutTradeNo, ChannelTradeNo: t.TransactionID, PayerAccount: t.Payer.OpenID}
	if t.TradeState != "SUCCESS" && t.TradeState != "REFUND" {
		return n, nil
	}
	if t.OutTradeNo == "" || t.TransactionID == "" || t.Amount.Total <= 0 {
		return paychan.Notify{}, errors.New("wechatpay: 已支付交易缺少单号或金额")
	}
	if t.Amount.Currency != "" && t.Amount.Currency != "CNY" {
		return paychan.Notify{}, fmt.Errorf("wechatpay: 不支持的币种 %q", t.Amount.Currency)
	}
	paidAt, err := time.Parse(time.RFC3339, t.SuccessTime)
	if err != nil {
		return paychan.Notify{}, fmt.Errorf("wechatpay: success_time 格式不对 %q", t.SuccessTime)
	}
	if t.Amount.PayerTotal != 0 && t.Amount.PayerTotal != t.Amount.Total {
		// 平台不发优惠券，两者应相等；以订单金额 total 为准，记一笔 Warn 供人工看。
		c.cfg.Log.Warn("wechatpay: payer_total 与 total 不等", "order_no", t.OutTradeNo, "total", t.Amount.Total, "payer_total", t.Amount.PayerTotal)
	}
	n.Paid = true
	n.Amount = fromFen(t.Amount.Total)
	n.PaidAt = paidAt
	return n, nil
}

var errMerchant = errors.New("wechatpay: 商户号或 AppID 不符")

// Query 实现 paychan.Channel：按商户订单号查单。微信侧没有这笔订单时返回 Paid=false 且不报错。
func (c *Channel) Query(ctx context.Context, orderNo string) (paychan.Notify, error) {
	if orderNo == "" {
		return paychan.Notify{}, errors.New("wechatpay: 订单号为空")
	}
	path := "/v3/pay/transactions/out-trade-no/" + url.PathEscape(orderNo) + "?mchid=" + url.QueryEscape(c.cfg.MchID)
	var t transaction
	if _, err := c.call(ctx, "query", http.MethodGet, path, nil, &t); err != nil {
		if Classify(err) == ClassNotFound {
			return paychan.Notify{OrderNo: orderNo}, nil
		}
		return paychan.Notify{}, err
	}
	if t.OutTradeNo != orderNo {
		return paychan.Notify{}, &Error{Op: "query", Class: ClassInvalid, Message: "应答订单号与请求不符"}
	}
	n, err := c.toNotify(t)
	if err != nil {
		return paychan.Notify{}, &Error{Op: "query", Class: ClassInvalid, Err: err}
	}
	return n, nil
}

// ---- 关单 ----

// CloseOrder 实现 paychan.Closer。微信侧没有这笔订单视为成功；已支付返回 ErrOrderPaid。
func (c *Channel) CloseOrder(ctx context.Context, orderNo string) error {
	if orderNo == "" {
		return errors.New("wechatpay: 订单号为空")
	}
	body, _ := json.Marshal(struct {
		MchID string `json:"mchid"`
	}{c.cfg.MchID})
	_, err := c.call(ctx, "close", http.MethodPost, "/v3/pay/transactions/out-trade-no/"+url.PathEscape(orderNo)+"/close", body, nil)
	var we *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &we) && we.Code == "ORDERPAID":
		return fmt.Errorf("%w: %v", ErrOrderPaid, err)
	case Classify(err) == ClassNotFound:
		return nil
	}
	return err
}

// ---- 退款 ----

type refundReq struct {
	OutTradeNo  string `json:"out_trade_no"`
	OutRefundNo string `json:"out_refund_no"`
	NotifyURL   string `json:"notify_url"`
	Amount      struct {
		Refund   int64  `json:"refund"`
		Total    int64  `json:"total"`
		Currency string `json:"currency"`
	} `json:"amount"`
}

type refundResp struct {
	RefundID    string `json:"refund_id"`
	OutRefundNo string `json:"out_refund_no"`
	OutTradeNo  string `json:"out_trade_no"`
	Status      string `json:"status"`
}

// Refund 实现 paychan.Refunder。SUCCESS → Done；PROCESSING → 受理中，等退款回调；ABNORMAL/CLOSED 和错误码 →
// *Error（Category 为退款错误类别，payment 写 channel_error 后 FailRefund 转人工）。重试沿用原退款单号，渠道侧幂等。
func (c *Channel) Refund(ctx context.Context, req paychan.RefundRequest) (paychan.RefundResult, error) {
	if req.OrderNo == "" || req.RefundNo == "" || len(req.RefundNo) > 64 {
		return paychan.RefundResult{}, errors.New("wechatpay: 订单号或退款单号不对")
	}
	refund, err := toFen(req.Amount)
	if err != nil {
		return paychan.RefundResult{}, err
	}
	total, err := toFen(req.Total)
	if err != nil {
		return paychan.RefundResult{}, err
	}
	if refund > total {
		return paychan.RefundResult{}, errors.New("wechatpay: 退款金额大于订单金额")
	}
	r := refundReq{OutTradeNo: req.OrderNo, OutRefundNo: req.RefundNo, NotifyURL: c.cfg.NotifyBase + RefundCallbackPath}
	r.Amount.Refund, r.Amount.Total, r.Amount.Currency = refund, total, "CNY"
	body, _ := json.Marshal(r)
	var out refundResp
	if _, err := c.call(ctx, "refund", http.MethodPost, "/v3/refund/domestic/refunds", body, &out); err != nil {
		var we *Error
		if errors.As(err, &we) {
			we.Category = refundCategory(we.Class, we.Code)
		}
		return paychan.RefundResult{}, err
	}
	if out.OutRefundNo != req.RefundNo || out.RefundID == "" {
		return paychan.RefundResult{}, &Error{Op: "refund", Class: ClassInvalid, Category: CategoryUnavailable, Message: "应答退款单号不符或缺少 refund_id"}
	}
	switch out.Status {
	case "SUCCESS":
		return paychan.RefundResult{ChannelRefundNo: out.RefundID, Done: true}, nil
	case "PROCESSING":
		return paychan.RefundResult{ChannelRefundNo: out.RefundID}, nil
	case "ABNORMAL":
		return paychan.RefundResult{}, &Error{Op: "refund", Class: ClassInvalid, Code: "ABNORMAL", Category: CategoryAccountAbnormal, Message: "退款异常，需在商户平台处理"}
	case "CLOSED":
		return paychan.RefundResult{}, &Error{Op: "refund", Class: ClassInvalid, Code: "CLOSED", Category: CategoryClosed, Message: "退款已关闭"}
	}
	return paychan.RefundResult{}, &Error{Op: "refund", Class: ClassInvalid, Category: CategoryUnavailable, Message: "未知退款状态 " + out.Status}
}

// QueryRefund 实现 paychan.RefundQuerier（对账补结果）。PROCESSING 返回 ErrRefundProcessing；
// 渠道侧没有这笔退款返回 ErrRefundNotFound；ABNORMAL/CLOSED 返回 Success=false 和错误类别。
func (c *Channel) QueryRefund(ctx context.Context, refundNo string) (paychan.RefundNotify, error) {
	if refundNo == "" {
		return paychan.RefundNotify{}, errors.New("wechatpay: 退款单号为空")
	}
	var out refundResp
	if _, err := c.call(ctx, "refund_query", http.MethodGet, "/v3/refund/domestic/refunds/"+url.PathEscape(refundNo), nil, &out); err != nil {
		if Classify(err) == ClassNotFound {
			return paychan.RefundNotify{}, fmt.Errorf("%w: %v", ErrRefundNotFound, err)
		}
		return paychan.RefundNotify{}, err
	}
	if out.OutRefundNo != refundNo {
		return paychan.RefundNotify{}, &Error{Op: "refund_query", Class: ClassInvalid, Message: "应答退款单号与请求不符"}
	}
	return refundOutcome(refundNo, out.RefundID, out.Status)
}

func refundOutcome(refundNo, refundID, status string) (paychan.RefundNotify, error) {
	n := paychan.RefundNotify{RefundNo: refundNo, ChannelRefundNo: refundID}
	switch status {
	case "SUCCESS":
		n.Success = true
	case "PROCESSING":
		return paychan.RefundNotify{}, ErrRefundProcessing
	case "ABNORMAL":
		n.ErrorCategory = CategoryAccountAbnormal
	case "CLOSED":
		n.ErrorCategory = CategoryClosed
	default:
		return paychan.RefundNotify{}, fmt.Errorf("wechatpay: 未知退款状态 %q", status)
	}
	return n, nil
}

// ---- 出站请求 ----

// call 发一次带重试的请求：网络错误、超时、5xx、SYSTEM_ERROR 重试，第 1 次重试起切到备域名；
// FREQUENCY_LIMITED 退避 ThrottleDelay 后重试。所有操作都按商户单号幂等，重试安全。
// body 为 nil 时发不带 body 的请求；out 为 nil 时不解析应答。
func (c *Channel) call(ctx context.Context, op, method, path string, body []byte, out any) (int, error) {
	start := time.Now()
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(0)
			if Classify(lastErr) == ClassThrottled {
				delay = c.cfg.ThrottleDelay
			}
			if err := sleepCtx(ctx, delay); err != nil {
				break
			}
		}
		base := c.cfg.APIBase
		if attempt > 0 {
			base = c.cfg.BackupBase
		}
		status, err := c.once(ctx, op, method, base+path, body, out)
		if err == nil {
			requestsTotal.WithLabelValues(op, "ok").Inc()
			return status, nil
		}
		lastErr = err
		cl := Classify(err)
		c.cfg.Log.Warn("wechatpay: 请求失败", "op", op, "attempt", attempt+1, "class", cl.String(), "err", err.Error(), "elapsed", time.Since(start))
		if cl != ClassRetryable && cl != ClassThrottled {
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	requestsTotal.WithLabelValues(op, resultLabel(lastErr)).Inc()
	return 0, lastErr
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Channel) once(ctx context.Context, op, method, rawURL string, body []byte, out any) (int, error) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	var postBody any // 必须是无类型 nil：SDK 用 postBody == nil 判断有没有 body
	if body != nil {
		postBody = body
	}
	res, err := c.api.Request(actx, method, rawURL, nil, nil, postBody, "application/json")
	var resp *http.Response
	if res != nil {
		resp = res.Response
	}
	if err != nil {
		var ae *core.APIError
		switch {
		case errors.As(err, &ae):
			return ae.StatusCode, &Error{Op: op, Class: classifyAPI(ae.StatusCode, ae.Code), HTTPStatus: ae.StatusCode, Code: ae.Code,
				Message: ae.Message, RequestID: ae.Header.Get("Request-Id")}
		case resp != nil:
			// HTTP 成功但应答验签失败（SDK 的 validator）：不可信，不重试。
			drain(resp)
			return resp.StatusCode, &Error{Op: op, Class: ClassInvalid, HTTPStatus: resp.StatusCode, Message: "应答验签失败",
				RequestID: resp.Header.Get("Request-Id"), Err: err}
		case ctx.Err() != nil:
			return 0, &Error{Op: op, Class: ClassRetryable, Message: "调用方的 context 已结束", Err: ctx.Err()}
		default:
			return 0, &Error{Op: op, Class: ClassRetryable, Err: err}
		}
	}
	defer drain(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		return resp.StatusCode, &Error{Op: op, Class: ClassRetryable, Err: err}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, &Error{Op: op, Class: ClassInvalid, HTTPStatus: resp.StatusCode, Message: "应答不是合法 JSON",
				RequestID: resp.Header.Get("Request-Id")}
		}
	}
	return resp.StatusCode, nil
}

func drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRespBytes))
	_ = resp.Body.Close()
}
