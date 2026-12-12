package wechatpay

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"

	"speedtoken/server/internal/platform/paychan"
)

// 回调头（官方）。
const (
	HeaderTimestamp = "Wechatpay-Timestamp"
	HeaderNonce     = "Wechatpay-Nonce"
	HeaderSignature = "Wechatpay-Signature"
	HeaderSerial    = "Wechatpay-Serial"

	signTestPrefix = "WECHATPAY/SIGNTEST/"
	maxSkew        = 5 * time.Minute
	gcmNonceLen    = 12
)

// ---- 验签器：公钥 + 平台证书 ----

// verifier 按 Wechatpay-Serial 选择：等于公钥 ID 的用微信支付公钥，否则在平台证书表里找。
// 灰度期间微信随机用两者之一签名，两种都要验（docs/07 第 0 节第 4 条）。实际验签用 SDK 的验签器。
type verifier struct {
	pubID   string
	pub     *verifiers.SHA256WithRSAPubkeyVerifier
	certs   *core.CertificateMap
	certVer *verifiers.SHA256WithRSAVerifier
}

var errUnknownSerial = errors.New("wechatpay: 未知的公钥 ID 或平台证书序列号")

func newVerifier(pubID string, pub *rsa.PublicKey, certs []*x509.Certificate) *verifier {
	v := &verifier{pubID: pubID}
	if pub != nil {
		v.pub = verifiers.NewSHA256WithRSAPubkeyVerifier(pubID, *pub)
	}
	if len(certs) > 0 {
		v.certs = core.NewCertificateMapWithList(certs)
		v.certVer = verifiers.NewSHA256WithRSAVerifier(v.certs)
	}
	return v
}

// Verify 实现 SDK 的 auth.Verifier（出站应答验签也用它）。
func (v *verifier) Verify(ctx context.Context, serial, message, signature string) error {
	if v.pub != nil && serial == v.pubID {
		return v.pub.Verify(ctx, serial, message, signature)
	}
	if v.certs != nil {
		if _, ok := v.certs.Get(ctx, serial); ok {
			return v.certVer.Verify(ctx, serial, message, signature)
		}
	}
	return errUnknownSerial
}

// GetSerial 实现 auth.Verifier：请求头 Wechatpay-Serial 告诉微信用哪把公钥/证书签应答。
func (v *verifier) GetSerial(ctx context.Context) (string, error) {
	if v.pub != nil {
		return v.pubID, nil
	}
	return v.certs.GetNewestSerial(ctx), nil
}

// ---- 回调 ----

type notifyEnvelope struct {
	ID           string `json:"id"`
	EventType    string `json:"event_type"`
	ResourceType string `json:"resource_type"`
	Resource     struct {
		Algorithm      string `json:"algorithm"`
		Ciphertext     string `json:"ciphertext"`
		AssociatedData string `json:"associated_data"`
		Nonce          string `json:"nonce"`
		OriginalType   string `json:"original_type"`
	} `json:"resource"`
}

// verifyError 携带验签失败原因；errors.Is(err, paychan.ErrBadSignature) 为真。
type verifyError struct{ reason string }

func (e *verifyError) Error() string { return "wechatpay: 回调验签失败（" + e.reason + "）" }
func (e *verifyError) Unwrap() error { return paychan.ErrBadSignature }

// VerifyFailReason 返回回调验签失败的原因（ReasonSignature 等）；不是验签失败返回空。
func VerifyFailReason(err error) string {
	var ve *verifyError
	if errors.As(err, &ve) {
		return ve.reason
	}
	return ""
}

func (c *Channel) failVerify(kind, reason string, r *http.Request) error {
	verifyFailedTotal.WithLabelValues(kind, reason).Inc()
	callbackTotal.WithLabelValues(kind, "bad_signature").Inc()
	if c.cfg.OnVerifyFailed != nil {
		c.cfg.OnVerifyFailed(kind, reason)
	}
	c.cfg.Log.Warn("wechatpay: 回调验签失败", "kind", kind, "reason", reason, "serial", r.Header.Get(HeaderSerial),
		"request_id", r.Header.Get("Request-ID"))
	return &verifyError{reason: reason}
}

// openNotify 校验签名与时间戳并解密 resource，返回事件类型和明文。
func (c *Channel) openNotify(kind string, r *http.Request, body []byte) (string, []byte, error) {
	ts := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
	sig := strings.TrimSpace(r.Header.Get(HeaderSignature))
	serial := strings.TrimSpace(r.Header.Get(HeaderSerial))
	if ts == "" || nonce == "" || sig == "" || serial == "" || len(body) == 0 {
		return "", nil, c.failVerify(kind, ReasonSignature, r)
	}
	// 微信的签名探测流量：必须验签失败。
	if strings.HasPrefix(sig, signTestPrefix) {
		return "", nil, c.failVerify(kind, ReasonSignTest, r)
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return "", nil, c.failVerify(kind, ReasonTimestamp, r)
	}
	if d := c.cfg.Now().Sub(time.Unix(sec, 0)); d >= maxSkew || d <= -maxSkew {
		return "", nil, c.failVerify(kind, ReasonTimestamp, r)
	}
	msg := ts + "\n" + nonce + "\n" + string(body) + "\n"
	if err := c.verifier.Verify(r.Context(), serial, msg, sig); err != nil {
		if errors.Is(err, errUnknownSerial) {
			return "", nil, c.failVerify(kind, ReasonUnknownSerial, r)
		}
		return "", nil, c.failVerify(kind, ReasonSignature, r)
	}

	var env notifyEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return "", nil, errors.New("wechatpay: 回调报文不是合法 JSON")
	}
	if env.Resource.Algorithm != "AEAD_AES_256_GCM" {
		return "", nil, c.failVerify(kind, ReasonDecrypt, r)
	}
	plain, err := decryptResource(c.cfg.APIv3Key, env.Resource.AssociatedData, env.Resource.Nonce, env.Resource.Ciphertext)
	if err != nil {
		return "", nil, c.failVerify(kind, ReasonDecrypt, r)
	}
	return env.EventType, plain, nil
}

// decryptResource 用 APIv3 密钥 AES-GCM 解密回调 resource（SDK utils.DecryptAES256GCM）。
// 先检查 nonce 长度：标准库 GCM 遇到长度不对的 nonce 会 panic，回调内容不可信，不能让它打崩进程。
func decryptResource(key []byte, associatedData, nonce, ciphertext string) ([]byte, error) {
	if len(nonce) != gcmNonceLen || ciphertext == "" {
		return nil, errors.New("wechatpay: resource 参数不对")
	}
	s, err := utils.DecryptAES256GCM(string(key), associatedData, nonce, ciphertext)
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// ParseNotify 实现 paychan.Channel：验签（5 分钟时间窗、公钥或平台证书）、解密、核对商户号与 AppID。
// 任一步失败返回 paychan.ErrBadSignature（payment 回 401，不入账），并计入 st_payment_callback_verify_failed_total。
// body 是 payment 已读出的原文，不再读 r.Body。
func (c *Channel) ParseNotify(r *http.Request, body []byte) (paychan.Notify, error) {
	const kind = "pay"
	event, plain, err := c.openNotify(kind, r, body)
	if err != nil {
		return paychan.Notify{}, err
	}
	if event != "TRANSACTION.SUCCESS" {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.Notify{}, fmt.Errorf("wechatpay: 支付回调收到不支持的事件 %q", event)
	}
	var t transaction
	if err := json.Unmarshal(plain, &t); err != nil {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.Notify{}, errors.New("wechatpay: 支付回调明文不是合法 JSON")
	}
	n, err := c.toNotify(t)
	if errors.Is(err, errMerchant) {
		return paychan.Notify{}, c.failVerify(kind, ReasonMerchantMismatch, r)
	}
	if err != nil {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.Notify{}, err
	}
	if n.OrderNo == "" || n.ChannelTradeNo == "" {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.Notify{}, errors.New("wechatpay: 支付回调缺少订单号或微信支付单号")
	}
	callbackTotal.WithLabelValues(kind, "ok").Inc()
	return n, nil
}

type refundNotifyPlain struct {
	MchID        string `json:"mchid"`
	OutTradeNo   string `json:"out_trade_no"`
	OutRefundNo  string `json:"out_refund_no"`
	RefundID     string `json:"refund_id"`
	RefundStatus string `json:"refund_status"`
}

// ParseRefundNotify 实现 paychan.RefundNotifier：REFUND.SUCCESS / ABNORMAL / CLOSED。
// 退款回调明文没有 appid，只核对商户号。
func (c *Channel) ParseRefundNotify(r *http.Request, body []byte) (paychan.RefundNotify, error) {
	const kind = "refund"
	event, plain, err := c.openNotify(kind, r, body)
	if err != nil {
		return paychan.RefundNotify{}, err
	}
	if !strings.HasPrefix(event, "REFUND.") {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.RefundNotify{}, fmt.Errorf("wechatpay: 退款回调收到不支持的事件 %q", event)
	}
	var p refundNotifyPlain
	if err := json.Unmarshal(plain, &p); err != nil {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.RefundNotify{}, errors.New("wechatpay: 退款回调明文不是合法 JSON")
	}
	if p.MchID != c.cfg.MchID {
		return paychan.RefundNotify{}, c.failVerify(kind, ReasonMerchantMismatch, r)
	}
	if p.OutRefundNo == "" || p.RefundID == "" {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.RefundNotify{}, errors.New("wechatpay: 退款回调缺少退款单号")
	}
	status := p.RefundStatus
	if status == "" { // 兜底：按事件类型推断
		status = strings.TrimPrefix(event, "REFUND.")
	}
	n, err := refundOutcome(p.OutRefundNo, p.RefundID, status)
	if err != nil {
		callbackTotal.WithLabelValues(kind, "invalid").Inc()
		return paychan.RefundNotify{}, err
	}
	callbackTotal.WithLabelValues(kind, "ok").Inc()
	return n, nil
}

// AckNotify 实现 paychan.Channel 和 paychan.RefundNotifier：验签通过、处理成功后回 204 无 body（官方：200 或 204 均可）。
func (c *Channel) AckNotify(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}
