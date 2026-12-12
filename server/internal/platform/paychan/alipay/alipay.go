// Package alipay 是支付宝「电脑网站支付」渠道：公钥证书模式、RSA2。
//
// 实现 paychan.Channel（下单、异步通知验签、应答 success、查单）以及 paychan.Refunder、paychan.Closer；
// 退款查询需要订单号，见 QueryRefundOf（paychan.RefundQuerier 只带退款单号，支付宝做不到，接入阶段再统一接口）。
//
// SDK 用 github.com/smartwalle/alipay/v3（支付宝没有官方 Go SDK）：请求签名、应答验签、证书 SN、按 SN 自动下载新证书都由它做；
// SDK 不校验下载证书的证书链，本包在传输层拦截下载应答，用配置的根证书做 x509 校验，不通过就不让 SDK 拿到（certchain.go）；
// 异步通知的验签由本包自己按官方规则做（先用配置的支付宝公钥证书，再用 SDK 当前证书兜底），不让回调里的任意 alipay_cert_sn 触发证书下载。
package alipay

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/smartwalle/alipay/v3"

	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// Name 是回调路径名：/api/callback/pay/alipay。
const Name = "alipay"

const (
	productCode   = "FAST_INSTANT_TRADE_PAY" // 电脑网站支付
	timeLayout    = "2006-01-02 15:04:05"    // 支付宝时间格式，东八区
	maxAmount     = money.Micros(100_000_000) * money.MicrosPerYuan
	maxSubjectLen = 256
	maxBodyBytes  = 2 << 20 // 网关应答上限
	refundReason  = "充值退款"
	defaultSubj   = "SpeedToken 充值"
)

// cst 是支付宝时间所在的东八区（中国不用夏令时，固定偏移即可，不依赖系统 tzdata）。
var cst = time.FixedZone("CST", 8*3600)

// Channel 是支付宝渠道。并发安全。
type Channel struct {
	cfg    Config
	client *sdk.Client
	pub    *rsa.PublicKey // 配置的支付宝公钥证书里的公钥（异步通知验签）
}

var (
	_ paychan.Channel  = (*Channel)(nil)
	_ paychan.Refunder = (*Channel)(nil)
	_ paychan.Closer   = (*Channel)(nil)

	_ paychan.OrderRefundQuerier    = (*Channel)(nil)
	_ paychan.RefundErrorClassifier = (*Channel)(nil)
)

// New 创建渠道：加载私钥与三张证书，并核对应用私钥与应用公钥证书是同一对。不发网络请求。
func New(cfg Config) (*Channel, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	priv, err := parsePrivateKey(cfg.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	appCert, err := firstCert(cfg.AppCertPEM)
	if err != nil {
		return nil, fmt.Errorf("alipay: 应用公钥证书: %w", err)
	}
	if ap, ok := appCert.PublicKey.(*rsa.PublicKey); !ok || !ap.Equal(&priv.PublicKey) {
		return nil, errors.New("alipay: 应用私钥与应用公钥证书不是同一对密钥")
	}
	aliCert, err := firstCert(cfg.PublicCertPEM)
	if err != nil {
		return nil, fmt.Errorf("alipay: 支付宝公钥证书: %w", err)
	}
	pub, ok := aliCert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("alipay: 支付宝公钥证书不是 RSA 公钥（应选 RSA2 证书 alipayCertPublicKey_RSA2.crt）")
	}
	if n := countRSARoots(cfg.RootCertPEM); n == 0 {
		return nil, errors.New("alipay: 根证书文件里没有可用的 RSA 根证书")
	}

	hc, err := buildHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	// SDK 按新 SN 自动下载的支付宝公钥证书，必须由配置的根证书签发才放行（SDK 本身不做链校验）。
	hc.Transport = certChainTransport{base: hc.Transport, roots: rootPool(cfg.RootCertPEM), now: cfg.now}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(priv)})
	cl, err := sdk.New(cfg.AppID, string(keyPEM), true,
		sdk.WithProductionGateway(cfg.Gateway), sdk.WithHTTPClient(hc), sdk.WithTimeLocation(cst))
	if err != nil {
		return nil, fmt.Errorf("alipay: 初始化 SDK: %w", err)
	}
	if err := cl.LoadAppCertPublicKey(string(cfg.AppCertPEM)); err != nil {
		return nil, fmt.Errorf("alipay: 加载应用公钥证书: %w", err)
	}
	if err := cl.LoadAliPayRootCert(string(cfg.RootCertPEM)); err != nil {
		return nil, fmt.Errorf("alipay: 加载根证书: %w", err)
	}
	if err := cl.LoadAlipayCertPublicKey(string(cfg.PublicCertPEM)); err != nil {
		return nil, fmt.Errorf("alipay: 加载支付宝公钥证书: %w", err)
	}
	return &Channel{cfg: cfg, client: cl, pub: pub}, nil
}

// Name 实现 paychan.Channel。
func (c *Channel) Name() string { return Name }

// Create 实现 paychan.Channel：本地签名生成 alipay.trade.page.pay 跳转地址，不发网络请求。
// 同一订单重复调用时业务参数逐字节相同（只有公共参数 timestamp 和签名不同），支付宝按 out_trade_no 认作同一笔交易。
func (c *Channel) Create(_ context.Context, req paychan.CreateRequest) (p paychan.Payment, err error) {
	defer func() { requestsTotal.WithLabelValues("create", resultLabel(err)).Inc() }()
	if err := checkOutNo("订单号", req.OrderNo); err != nil {
		return paychan.Payment{}, &Error{Op: "create", Category: CategoryRejected, Cause: err}
	}
	amount, err := formatAmount(req.Amount)
	if err != nil {
		return paychan.Payment{}, &Error{Op: "create", Category: CategoryRejected, Cause: err}
	}
	param := sdk.TradePagePay{}
	param.NotifyURL = c.cfg.NotifyURL
	param.ReturnURL = c.cfg.ReturnURL
	param.Subject = subject(req.Subject)
	param.OutTradeNo = req.OrderNo
	param.TotalAmount = amount
	param.ProductCode = productCode
	if !req.ExpireAt.IsZero() {
		if !req.ExpireAt.After(c.cfg.now()) {
			return paychan.Payment{}, &Error{Op: "create", Category: CategoryRejected, Cause: errors.New("订单已过期")}
		}
		param.TimeExpire = req.ExpireAt.In(cst).Format(timeLayout)
	}
	u, err := c.client.TradePagePay(param)
	if err != nil {
		return paychan.Payment{}, &Error{Op: "create", Category: CategoryUnavailable, Cause: err}
	}
	return paychan.Payment{PayURL: u.String()}, nil
}

// ParseNotify 实现 paychan.Channel：验签（RSA2）、核对 app_id 和 seller_id，解析支付结果。
// 验签或商户不符返回 paychan.ErrBadSignature；验签通过但载荷缺字段返回普通错误。body 是 payment 已读出的原文。
func (c *Channel) ParseNotify(r *http.Request, body []byte) (n paychan.Notify, err error) {
	fail := func(reason string) (paychan.Notify, error) {
		verifyFailedTotal.WithLabelValues("pay", reason).Inc()
		callbackTotal.WithLabelValues("pay", "bad_signature").Inc()
		return paychan.Notify{}, paychan.ErrBadSignature
	}
	values, perr := url.ParseQuery(string(body))
	if perr != nil || len(values) == 0 {
		return fail(reasonMalformed)
	}
	for _, v := range values {
		if len(v) != 1 { // 同名参数重复：支付宝不会这样发
			return fail(reasonMalformed)
		}
	}
	if st := values.Get("sign_type"); st != "" && st != "RSA2" {
		return fail(reasonSignature)
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	if !c.verifyNotify(ctx, values) {
		return fail(reasonSignature)
	}
	if values.Get("app_id") != c.cfg.AppID || values.Get("seller_id") != c.cfg.SellerID {
		return fail(reasonMerchantMismatch)
	}
	defer func() {
		res := "ok"
		if err != nil {
			res = "invalid"
		}
		callbackTotal.WithLabelValues("pay", res).Inc()
	}()
	n = paychan.Notify{OrderNo: values.Get("out_trade_no"), ChannelTradeNo: values.Get("trade_no")}
	if n.OrderNo == "" || n.ChannelTradeNo == "" {
		return paychan.Notify{}, errors.New("alipay: 通知缺少 out_trade_no 或 trade_no")
	}
	if n.Amount, err = money.ParseFenYuan(values.Get("total_amount")); err != nil {
		return paychan.Notify{}, fmt.Errorf("alipay: 通知金额不对: %w", err)
	}
	status := sdk.TradeStatus(values.Get("trade_status"))
	n.Paid = status == sdk.TradeStatusSuccess || status == sdk.TradeStatusFinished
	// 退款引起的交易状态变化通知（带 gmt_refund / refund_fee / out_biz_no）：一律不当作支付结果，
	// ApplyNotify 对 Paid=false 什么也不做并应答 success，不会二次入账。
	if values.Get("gmt_refund") != "" || values.Get("out_biz_no") != "" || nonZeroAmount(values.Get("refund_fee")) {
		n.Paid = false
	}
	if t, perr := time.ParseInLocation(timeLayout, values.Get("gmt_payment"), cst); perr == nil {
		n.PaidAt = t
	}
	n.PayerAccount = values.Get("buyer_open_id")
	if n.PayerAccount == "" {
		n.PayerAccount = values.Get("buyer_id")
	}
	return n, nil
}

// AckNotify 实现 paychan.Channel：支付宝要求应答纯文本 success，其他应答会在 25 小时内重发最多 8 次。
func (c *Channel) AckNotify(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "success")
}

// Query 实现 paychan.Channel（alipay.trade.query）。支付宝没有这笔交易（买家还没登录收银台）时返回 Paid=false、无错误。
func (c *Channel) Query(ctx context.Context, orderNo string) (paychan.Notify, error) {
	if err := checkOutNo("订单号", orderNo); err != nil {
		return paychan.Notify{}, &Error{Op: "query", Category: CategoryRejected, Cause: err}
	}
	var rsp *sdk.TradeQueryRsp
	err := c.do(ctx, "query", func(ctx context.Context) error {
		r, err := c.client.TradeQuery(ctx, sdk.TradeQuery{OutTradeNo: orderNo})
		if err != nil {
			return err
		}
		if r == nil {
			return sdk.ErrBadResponse
		}
		if ae := apiError("query", r.Error); ae != nil {
			return ae
		}
		rsp = r
		return nil
	})
	if err != nil {
		if ErrorCategory(err) == CategoryTradeNotFound {
			return paychan.Notify{OrderNo: orderNo}, nil
		}
		return paychan.Notify{}, err
	}
	if rsp.OutTradeNo != "" && rsp.OutTradeNo != orderNo {
		return paychan.Notify{}, &Error{Op: "query", Category: CategoryUnavailable, Cause: fmt.Errorf("应答订单号 %q 与查询的不一致", rsp.OutTradeNo)}
	}
	n := paychan.Notify{OrderNo: orderNo, ChannelTradeNo: rsp.TradeNo,
		Paid: rsp.TradeStatus == sdk.TradeStatusSuccess || rsp.TradeStatus == sdk.TradeStatusFinished}
	if rsp.TotalAmount != "" {
		amt, err := money.ParseFenYuan(rsp.TotalAmount)
		if err != nil {
			return paychan.Notify{}, &Error{Op: "query", Category: CategoryUnavailable, Cause: fmt.Errorf("应答金额不对: %w", err)}
		}
		n.Amount = amt
	}
	if n.Paid && n.ChannelTradeNo == "" {
		return paychan.Notify{}, &Error{Op: "query", Category: CategoryUnavailable, Cause: errors.New("已支付的应答缺少 trade_no")}
	}
	if t, perr := time.ParseInLocation(timeLayout, rsp.SendPayDate, cst); perr == nil {
		n.PaidAt = t
	}
	n.PayerAccount = rsp.BuyerOpenId
	if n.PayerAccount == "" {
		n.PayerAccount = rsp.BuyerUserId
	}
	return n, nil
}

// CloseOrder 实现 paychan.Closer（alipay.trade.close）。交易不存在视为成功；交易状态不允许关闭（已付或已关）返回 ErrTradeStatus。
func (c *Channel) CloseOrder(ctx context.Context, orderNo string) error {
	if err := checkOutNo("订单号", orderNo); err != nil {
		return &Error{Op: "close", Category: CategoryRejected, Cause: err}
	}
	err := c.do(ctx, "close", func(ctx context.Context) error {
		r, err := c.client.TradeClose(ctx, sdk.TradeClose{OutTradeNo: orderNo})
		if err != nil {
			return err
		}
		if r == nil {
			return sdk.ErrBadResponse
		}
		if ae := apiError("close", r.Error); ae != nil {
			return ae
		}
		return nil
	})
	var e *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e) && e.SubCode == "ACQ.TRADE_NOT_EXIST":
		return nil
	case errors.As(err, &e) && e.SubCode == "ACQ.TRADE_STATUS_ERROR":
		return fmt.Errorf("%w: %s", ErrTradeStatus, e.SubMsg)
	}
	return err
}

// Refund 实现 paychan.Refunder（alipay.trade.refund）。out_request_no = 退款单号，是幂等键：重试沿用原单号。
// 支付宝同步给结果：fund_change=Y 即退款成功；N（多半是重试时已经退过）就查退款确认，查不到成功则报错转人工。
// 渠道退款单号记为 trade_no + "#" + 退款单号（支付宝没有退款流水号）。
func (c *Channel) Refund(ctx context.Context, req paychan.RefundRequest) (paychan.RefundResult, error) {
	if err := checkOutNo("退款单号", req.RefundNo); err != nil {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryRejected, Cause: err}
	}
	if req.OrderNo == "" && req.ChannelTradeNo == "" {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryRejected, Cause: errors.New("订单号与支付宝交易号不能都为空")}
	}
	amount, err := formatAmount(req.Amount)
	if err != nil {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryRejected, Cause: err}
	}
	if req.Total > 0 && req.Amount > req.Total {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryRejected, Cause: errors.New("退款金额大于订单金额")}
	}
	var rsp *sdk.TradeRefundRsp
	err = c.do(ctx, "refund", func(ctx context.Context) error {
		p := sdk.TradeRefund{OutTradeNo: req.OrderNo, TradeNo: req.ChannelTradeNo, RefundAmount: amount,
			RefundReason: refundReason, OutRequestNo: req.RefundNo}
		r, err := c.client.TradeRefund(ctx, p)
		if err != nil {
			return err
		}
		if r == nil {
			return sdk.ErrBadResponse
		}
		if ae := apiError("refund", r.Error); ae != nil {
			return ae
		}
		rsp = r
		return nil
	})
	if err != nil {
		return paychan.RefundResult{}, err
	}
	tradeNo := rsp.TradeNo
	if tradeNo == "" {
		tradeNo = req.ChannelTradeNo
	}
	if tradeNo == "" {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryUnavailable, Cause: errors.New("退款应答缺少 trade_no")}
	}
	if req.ChannelTradeNo != "" && tradeNo != req.ChannelTradeNo {
		return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryUnavailable, Cause: fmt.Errorf("退款应答交易号 %q 与订单记录不一致", tradeNo)}
	}
	if rsp.FundChange == "Y" {
		return paychan.RefundResult{ChannelRefundNo: channelRefundNo(tradeNo, req.RefundNo), Done: true}, nil
	}
	// fund_change=N：本次没有资金变动，用退款查询确认这笔退款是否已经成功（重试场景）。
	rn, err := c.queryRefund(ctx, req.OrderNo, tradeNo, req.RefundNo)
	if err != nil {
		return paychan.RefundResult{}, err
	}
	if rn.Success {
		return paychan.RefundResult{ChannelRefundNo: rn.ChannelRefundNo, Done: true}, nil
	}
	return paychan.RefundResult{}, &Error{Op: "refund", Category: CategoryUnavailable, Code: "fund_change=N",
		SubMsg: "退款无资金变动且查询不到退款成功，需人工核对"}
}

// QueryRefundOf 查退款（alipay.trade.fastpay.refund.query），对账用。支付宝查退款必须带订单号（或交易号），
// 所以本包不实现只带退款单号的 paychan.RefundQuerier。退款成功 → Success；支付宝没有这笔退款 → Success=false、
// ErrorCategory=not_found；没有这笔交易 → ErrorCategory=trade_not_found。这两种都不返回错误。
func (c *Channel) QueryRefundOf(ctx context.Context, orderNo, refundNo string) (paychan.RefundNotify, error) {
	if err := checkOutNo("订单号", orderNo); err != nil {
		return paychan.RefundNotify{}, &Error{Op: "refund_query", Category: CategoryRejected, Cause: err}
	}
	return c.queryRefund(ctx, orderNo, "", refundNo)
}

func (c *Channel) queryRefund(ctx context.Context, orderNo, tradeNo, refundNo string) (paychan.RefundNotify, error) {
	if err := checkOutNo("退款单号", refundNo); err != nil {
		return paychan.RefundNotify{}, &Error{Op: "refund_query", Category: CategoryRejected, Cause: err}
	}
	var rsp *sdk.TradeFastPayRefundQueryRsp
	err := c.do(ctx, "refund_query", func(ctx context.Context) error {
		r, err := c.client.TradeFastPayRefundQuery(ctx, sdk.TradeFastPayRefundQuery{OutTradeNo: orderNo, TradeNo: tradeNo, OutRequestNo: refundNo})
		if err != nil {
			return err
		}
		if r == nil {
			return sdk.ErrBadResponse
		}
		if ae := apiError("refund_query", r.Error); ae != nil {
			return ae
		}
		rsp = r
		return nil
	})
	if err != nil {
		if ErrorCategory(err) == CategoryTradeNotFound {
			return paychan.RefundNotify{RefundNo: refundNo, ErrorCategory: CategoryTradeNotFound}, nil
		}
		return paychan.RefundNotify{}, err
	}
	if rsp.OutRequestNo != "" && rsp.OutRequestNo != refundNo {
		return paychan.RefundNotify{}, &Error{Op: "refund_query", Category: CategoryUnavailable, Cause: fmt.Errorf("应答退款单号 %q 与查询的不一致", rsp.OutRequestNo)}
	}
	if rsp.RefundStatus != "REFUND_SUCCESS" {
		return paychan.RefundNotify{RefundNo: refundNo, ErrorCategory: CategoryNotFound}, nil
	}
	tn := rsp.TradeNo
	if tn == "" {
		tn = tradeNo
	}
	if tn == "" {
		return paychan.RefundNotify{}, &Error{Op: "refund_query", Category: CategoryUnavailable, Cause: errors.New("退款查询应答缺少 trade_no")}
	}
	return paychan.RefundNotify{RefundNo: refundNo, ChannelRefundNo: channelRefundNo(tn, refundNo), Success: true}, nil
}

// do 执行一次渠道调用：每次尝试单独计时；可重试的错误（网络、超时、5xx、系统繁忙）按退避最多重试 MaxRetries 次。
// 调用方只对幂等操作使用（查单、关单、按 out_request_no 的退款、查退款）。指标的 result 是 ok、错误类别或 timeout/error。
func (c *Channel) do(ctx context.Context, op string, call func(context.Context) error) (err error) {
	defer func() { requestsTotal.WithLabelValues(op, resultLabel(err)).Inc() }()
	for attempt := 0; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
		err = call(actx)
		cancel()
		if err == nil {
			return nil
		}
		err = wrapCallError(op, err)
		if attempt >= c.cfg.MaxRetries || !retryable(err) || ctx.Err() != nil {
			return err
		}
		t := time.NewTimer(c.cfg.backoff(attempt + 1))
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// verifyNotify 按官方规则验签异步通知：去掉 sign、sign_type，按参数名升序拼成 k=v&k=v，RSA2（SHA256withRSA）验签。
// 先用配置的支付宝公钥证书；不通过再用 SDK 当前持有的证书（支付宝证书轮换后，SDK 会因同步应答里的新 alipay_cert_sn 自动换证书，
// 换上的证书已经过 certChainTransport 的根证书校验）。
// 兜底时去掉通知里的 alipay_cert_sn，不让外部请求触发证书下载。
func (c *Channel) verifyNotify(ctx context.Context, values url.Values) bool {
	sig, err := base64.StdEncoding.DecodeString(values.Get("sign"))
	if err != nil || len(sig) == 0 {
		return false
	}
	sum := sha256.Sum256([]byte(signContent(values, "sign", "sign_type")))
	if rsa.VerifyPKCS1v15(c.pub, crypto.SHA256, sum[:], sig) == nil {
		return true
	}
	cp := url.Values{}
	for k, v := range values {
		if k != "alipay_cert_sn" {
			cp[k] = v
		}
	}
	return c.client.VerifySign(ctx, cp) == nil
}

// signContent 是待签名串：剔除 ignore 中的参数，按参数名 ASCII 升序拼接 k=v，用 & 连接（值为 URL 解码后的原文）。
func signContent(values url.Values, ignore ...string) string {
	skip := map[string]bool{}
	for _, k := range ignore {
		skip[k] = true
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		if !skip[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		for _, v := range values[k] {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
		}
	}
	return b.String()
}

func channelRefundNo(tradeNo, refundNo string) string { return tradeNo + "#" + refundNo }

// formatAmount 把微元换成支付宝的元（两位小数）：必须正、整分、不超过 1 亿元，不舍入。
func formatAmount(m money.Micros) (string, error) {
	if m <= 0 || !money.IsFenMultiple(m) {
		return "", fmt.Errorf("金额必须为正且是 1 分的整数倍（得到 %d 微元）", int64(m))
	}
	if m > maxAmount {
		return "", errors.New("金额超过 1 亿元上限")
	}
	return money.FormatYuan(m, 2), nil
}

func nonZeroAmount(s string) bool {
	if s == "" {
		return false
	}
	m, err := money.ParseFenYuan(s)
	return err != nil || m != 0
}

// checkOutNo：商户单号 1～64 位，只含字母、数字、下划线（支付宝 out_trade_no / out_request_no 的字符集）。
func checkOutNo(what, s string) error {
	if s == "" || len(s) > 64 {
		return fmt.Errorf("%s长度不对", what)
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '_') {
			return fmt.Errorf("%s含非法字符", what)
		}
	}
	return nil
}

// subject：去掉支付宝不允许的 / = &，截断到 256 字符；空则用默认标题。
func subject(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '/', '=', '&':
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	s = strings.TrimSpace(s)
	if s == "" {
		return defaultSubj
	}
	if utf8.RuneCountInString(s) > maxSubjectLen {
		s = string([]rune(s)[:maxSubjectLen])
	}
	return s
}

// parsePrivateKey 支持 PEM（PKCS#1 / PKCS#8）和支付宝密钥工具导出的无头 base64。
func parsePrivateKey(b []byte) (*rsa.PrivateKey, error) {
	der := b
	if blk, _ := pem.Decode(b); blk != nil {
		der = blk.Bytes
	} else {
		raw := strings.Join(strings.Fields(string(b)), "")
		d, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return nil, errors.New("alipay: 应用私钥既不是 PEM 也不是 base64")
		}
		der = d
	}
	rk, err := x509.ParsePKCS1PrivateKey(der)
	if err != nil {
		k, err := x509.ParsePKCS8PrivateKey(der)
		if err != nil {
			return nil, errors.New("alipay: 应用私钥解析失败（需 RSA PKCS#1 或 PKCS#8）")
		}
		var ok bool
		if rk, ok = k.(*rsa.PrivateKey); !ok {
			return nil, errors.New("alipay: 应用私钥不是 RSA 私钥")
		}
	}
	if rk.N.BitLen() < 2048 {
		return nil, errors.New("alipay: 应用私钥短于 2048 位")
	}
	return rk, nil
}

func mustPKCS8(k *rsa.PrivateKey) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		panic(err) // RSA 私钥序列化不会失败
	}
	return der
}

func firstCert(b []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("不是 PEM 证书")
	}
	return x509.ParseCertificate(blk.Bytes)
}

// countRSARoots 数根证书文件里能解析的 RSA 签名证书（文件里还有 Go 不支持的 SM2 / ECC 证书，跳过，与 SDK 一致）。
func countRSARoots(b []byte) int {
	n := 0
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return n
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err == nil && (cert.SignatureAlgorithm == x509.SHA256WithRSA || cert.SignatureAlgorithm == x509.SHA1WithRSA) {
			n++
		}
	}
}

// buildHTTPClient：只走配置的出站代理（不读 HTTPS_PROXY）、TLS ≥ 1.2、不跟随重定向、非 2xx 转成 statusError、应答限 2 MB。
func buildHTTPClient(cfg Config) (*http.Client, error) {
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		base := cp.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		cp.Transport = statusTransport{base}
		cp.CheckRedirect = noRedirect
		return &cp, nil
	}
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if cfg.Proxy != "" {
		u, err := url.Parse(cfg.Proxy)
		if err != nil { // url.Parse 的错误里带原始地址（可能含账号密码），不往外带
			return nil, errors.New("alipay: 出站代理地址（ST_EGRESS_BIZ_PROXY）不合法")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: statusTransport{tr}, Timeout: cfg.Timeout, CheckRedirect: noRedirect}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type statusTransport struct{ base http.RoundTripper }

func (t statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return nil, &statusError{code: resp.StatusCode}
	}
	resp.Body = limitedBody{io.LimitReader(resp.Body, maxBodyBytes), resp.Body}
	return resp, nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}
