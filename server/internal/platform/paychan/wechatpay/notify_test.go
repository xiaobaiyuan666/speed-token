package wechatpay

import (
	"context"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"

	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// 官方 SDK 仓库里的公开测试向量（wechatpay-go v0.2.21）：
// utils/aes_test.go 的 AES-GCM 解密向量，core/auth/verifiers 的公钥与 "source" 的签名。
const (
	officialAESKey        = "testAPIv3Key0000"
	officialAESCiphertext = "FsdXzxryWfKwvLJKf8LG/ToRPTRh8RN9wROC"
	officialAESNonce      = "wCq51qZv4Yfg"
	officialAESAD         = "Dl56FrqWQJF1t9LtC3vEUsniZKvbqdR8"
	officialPubKeyID      = "F5765756002FDD77"
	officialPubKey        = `-----BEGIN PUBLIC KEY-----
MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA2VCTd91fnUn73Xy9DLvt
/V62TVxRTEEstVdeRaZ3B3leO0pldE806mXO4RwdHXagHQ4vGeZN0yqm++rDsGK+
U3AH7kejyD2pXshNP9Cq5YwbptiLGtjcquw4HNxJQUOmDeJf2vg6byms9RUipiq4
SzbJKqJFlUpbuIPDpSpWz10PYmyCNeDGUUK65E5h2B834uxl1zNLYQCrkdBzb8oU
xwYeP5a2DNxmjL5lsJML7DGr5znsevnoqGRwTm9fxCGfy8wus7hwKz6clt3Whmmd
a7UAdb1c08hEQFVRbF14AR73xbnd8N0obCWJPCbzMCtkaSef4FdEEgEXJiw0VAJT
8wIDAQAB
-----END PUBLIC KEY-----`
	officialSignature = "BKyAfU4iMCuvXMXS0Wzam3V/cnxZ+JaqigPM5OhljS2iOT95OO6Fsuml2JkFANJU9K6q9bLlDhPXuoVz+pp4hAm6" +
		"pHU4ld815U4jsKu1RkyaII+1CYBUYC8TK0XtJ8FwUXXz8vZHh58rrAVN1XwNyvD1vfpxrMT4SL536GLwvpUHlCqIMzoZUguLli/K8V29QiOh" +
		"uH6IEqLNJn8e9b3nwNcQ7be3CzYGpDAKBfDGPCqCv8Rw5zndhlffk2FEA70G4hvMwe51qMN/RAJbknXG23bSlObuTCN7Ndj1aJGH6/L+hdwf" +
		"LpUtJm4QYVazzW7DFD27EpSQEqA8bX9+8m1rLg=="
)

func TestOfficialVectors(t *testing.T) {
	plain, err := decryptResource([]byte(officialAESKey), officialAESAD, officialAESNonce, officialAESCiphertext)
	if err != nil || string(plain) != "Hello World" {
		t.Fatalf("官方 AES-GCM 向量解密失败: %q %v", plain, err)
	}
	if _, err := decryptResource([]byte("testAPIv3Key1111"), officialAESAD, officialAESNonce, officialAESCiphertext); err == nil {
		t.Fatal("错误密钥应解密失败")
	}

	pub, err := utils.LoadPublicKey(officialPubKey)
	if err != nil {
		t.Fatal(err)
	}
	v := newVerifier(officialPubKeyID, pub, nil)
	ctx := context.Background()
	if err := v.Verify(ctx, officialPubKeyID, "source", officialSignature); err != nil {
		t.Fatalf("官方签名向量验签失败: %v", err)
	}
	if err := v.Verify(ctx, officialPubKeyID, "wrong source", officialSignature); err == nil || errors.Is(err, errUnknownSerial) {
		t.Fatalf("改了原文应验签失败（且不是未知序列号）: %v", err)
	}
	if err := v.Verify(ctx, "PUB_KEY_ID_OTHER", "source", officialSignature); !errors.Is(err, errUnknownSerial) {
		t.Fatalf("未知公钥 ID: %v", err)
	}
}

func TestDecryptRejectsBadNonceWithoutPanic(t *testing.T) {
	for _, n := range []string{"", "short", "thirteen-char"} {
		if _, err := decryptResource(testAPIv3Key, "transaction", n, "AAAA"); err == nil {
			t.Fatalf("nonce %q 应被拒", n)
		}
	}
}

func TestParseNotifyPublicKeyAndPlatformCert(t *testing.T) {
	k := testKeys(t)
	c := newChannel(t, nil, nil, nil)
	cases := []struct {
		name   string
		signer *rsa.PrivateKey
		serial string
	}{
		{"微信支付公钥", k.wx, testPubKeyID},
		{"平台证书", k.plat, k.platSN},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := testutil.ToFloat64(callbackTotal.WithLabelValues("pay", "ok"))
			r, body := buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(999),
				notifyOpts{signer: tc.signer, serial: tc.serial})
			n, err := c.ParseNotify(r, body)
			if err != nil {
				t.Fatal(err)
			}
			want := paychan.Notify{OrderNo: "RC20261113ABCDEFGHJKMNP", ChannelTradeNo: "4200000000202611130000000001",
				Amount: money.Micros(999 * 10_000), Paid: true, PayerAccount: "oUpF8uMuAJO_M2pxb1Q9zNjWeS6o"}
			if n.OrderNo != want.OrderNo || n.ChannelTradeNo != want.ChannelTradeNo || n.Amount != want.Amount || !n.Paid ||
				n.PayerAccount != want.PayerAccount {
				t.Fatalf("got %+v", n)
			}
			if !n.PaidAt.Equal(time.Date(2026, 11, 13, 2, 0, 5, 0, time.UTC)) {
				t.Fatalf("PaidAt %v", n.PaidAt)
			}
			if d := testutil.ToFloat64(callbackTotal.WithLabelValues("pay", "ok")) - before; d != 1 {
				t.Fatalf("ok 计数 %v", d)
			}
		})
	}
}

func TestAckNotify(t *testing.T) {
	c := newChannel(t, nil, nil, nil)
	w := httptest.NewRecorder()
	c.AckNotify(w)
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
}

func TestParseNotifyAmounts(t *testing.T) {
	c := newChannel(t, nil, nil, nil)
	for _, fen := range []int64{1, 100, 1_000_000_000} { // 1 分、1 元、1000 万元
		r, body := buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(fen), notifyOpts{})
		n, err := c.ParseNotify(r, body)
		if err != nil {
			t.Fatal(err)
		}
		if n.Amount != money.Micros(fen)*money.MicrosPerFen {
			t.Fatalf("fen=%d → %d", fen, n.Amount)
		}
	}
	for _, m := range []money.Micros{money.MicrosPerFen, money.Yuan(1), money.Yuan(10_000_000)} {
		fen, err := toFen(m)
		if err != nil || fromFen(fen) != m {
			t.Fatalf("%d → %d %v", m, fen, err)
		}
	}
	for _, m := range []money.Micros{0, -10_000, 10_001, 5} {
		if _, err := toFen(m); err == nil {
			t.Fatalf("%d 应被拒", m)
		}
	}
}

func TestParseNotifyVerifyFailures(t *testing.T) {
	k := testKeys(t)
	now := time.Unix(time.Now().Unix(), 0) // 回调时间戳到秒，时钟也取整秒，边界才准
	var hookMu sync.Mutex
	var hooked []string
	c := newChannel(t, nil, nil, func(cfg *Config) {
		cfg.Now = func() time.Time { return now }
		cfg.OnVerifyFailed = func(kind, reason string) {
			hookMu.Lock()
			hooked = append(hooked, kind+"/"+reason)
			hookMu.Unlock()
		}
	})
	good := func(t *testing.T) (*http.Request, []byte) {
		return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100), notifyOpts{ts: now})
	}
	otherMch := payPlain(100)
	otherMch["mchid"] = "1900000002"
	otherApp := payPlain(100)
	otherApp["appid"] = "wx0000000000000002"

	cases := []struct {
		name   string
		build  func(t *testing.T) (*http.Request, []byte)
		reason string
	}{
		{"未知序列号", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
				notifyOpts{ts: now, signer: k.wx, serial: "PUB_KEY_ID_UNKNOWN"})
		}, ReasonUnknownSerial},
		{"用错私钥签名", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
				notifyOpts{ts: now, signer: k.mch, serial: testPubKeyID})
		}, ReasonSignature},
		{"篡改报文", func(t *testing.T) (*http.Request, []byte) {
			r, b := good(t)
			return r, []byte(strings.Replace(string(b), `"summary":"通知"`, `"summary":"通知 "`, 1))
		}, ReasonSignature},
		{"签名不是 base64", func(t *testing.T) (*http.Request, []byte) {
			r, b := good(t)
			r.Header.Set(HeaderSignature, "!!!")
			return r, b
		}, ReasonSignature},
		{"缺少签名头", func(t *testing.T) (*http.Request, []byte) {
			r, b := good(t)
			r.Header.Del(HeaderNonce)
			return r, b
		}, ReasonSignature},
		{"空 body", func(t *testing.T) (*http.Request, []byte) {
			r, _ := good(t)
			return r, nil
		}, ReasonSignature},
		{"签名探测", func(t *testing.T) (*http.Request, []byte) {
			r, b := good(t)
			r.Header.Set(HeaderSignature, "WECHATPAY/SIGNTEST/"+r.Header.Get(HeaderSignature))
			return r, b
		}, ReasonSignTest},
		{"时间戳早 5 分钟", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100), notifyOpts{ts: now.Add(-maxSkew)})
		}, ReasonTimestamp},
		{"时间戳晚 5 分钟", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100), notifyOpts{ts: now.Add(maxSkew)})
		}, ReasonTimestamp},
		{"时间戳不是数字", func(t *testing.T) (*http.Request, []byte) {
			r, b := good(t)
			r.Header.Set(HeaderTimestamp, "abc")
			return r, b
		}, ReasonTimestamp},
		{"商户号不符", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", otherMch, notifyOpts{ts: now})
		}, ReasonMerchantMismatch},
		{"AppID 不符", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", otherApp, notifyOpts{ts: now})
		}, ReasonMerchantMismatch},
		{"APIv3 密钥不对（密文无法解开）", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
				notifyOpts{ts: now, key: []byte("ffffffffffffffffffffffffffffffff")})
		}, ReasonDecrypt},
		{"resource nonce 长度不对", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
				notifyOpts{ts: now, nonce: "0123456789abcdef"})
		}, ReasonDecrypt},
		{"算法不对", func(t *testing.T) (*http.Request, []byte) {
			return buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
				notifyOpts{ts: now, algorithm: "AEAD_SM4_GCM"})
		}, ReasonDecrypt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("pay", tc.reason))
			r, body := tc.build(t)
			_, err := c.ParseNotify(r, body)
			if !errors.Is(err, paychan.ErrBadSignature) {
				t.Fatalf("应返回 ErrBadSignature，得到 %v", err)
			}
			if got := VerifyFailReason(err); got != tc.reason {
				t.Fatalf("reason=%q，期望 %q", got, tc.reason)
			}
			if d := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("pay", tc.reason)) - before; d != 1 {
				t.Fatalf("验签失败计数增量 %v", d)
			}
		})
	}
	hookMu.Lock()
	defer hookMu.Unlock()
	if len(hooked) != len(cases) {
		t.Fatalf("钩子调用 %d 次，期望 %d", len(hooked), len(cases))
	}

	// 时间窗边界内（4 分 59 秒）通过。
	r, body := buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100),
		notifyOpts{ts: now.Add(-maxSkew + time.Second)})
	if _, err := c.ParseNotify(r, body); err != nil {
		t.Fatalf("4 分 59 秒内应通过: %v", err)
	}
}

func TestParseNotifyNotPaidAndWrongEvent(t *testing.T) {
	c := newChannel(t, nil, nil, nil)
	// 退款事件投到支付回调：签名是真的，但不是验签失败，也不能入账。
	r, body := buildNotify(t, PayCallbackPath, "REFUND.SUCCESS", "refund", refundPlain("SUCCESS"), notifyOpts{})
	if _, err := c.ParseNotify(r, body); err == nil || errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("退款事件投到支付回调: %v", err)
	}
	// 外币被拒。
	p := payPlain(100)
	p["amount"] = map[string]any{"total": 100, "currency": "USD"}
	r, body = buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", p, notifyOpts{})
	if _, err := c.ParseNotify(r, body); err == nil {
		t.Fatal("外币应被拒")
	}
}

func TestParseRefundNotify(t *testing.T) {
	k := testKeys(t)
	c := newChannel(t, nil, nil, nil)
	cases := []struct {
		event, status string
		success       bool
		category      string
	}{
		{"REFUND.SUCCESS", "SUCCESS", true, ""},
		{"REFUND.ABNORMAL", "ABNORMAL", false, CategoryAccountAbnormal},
		{"REFUND.CLOSED", "CLOSED", false, CategoryClosed},
	}
	for _, tc := range cases {
		t.Run(tc.event, func(t *testing.T) {
			r, body := buildNotify(t, RefundCallbackPath, tc.event, "refund", refundPlain(tc.status),
				notifyOpts{signer: k.plat, serial: k.platSN})
			n, err := c.ParseRefundNotify(r, body)
			if err != nil {
				t.Fatal(err)
			}
			if n.RefundNo != "RF20261113ABCDEFGHJKMNP" || n.ChannelRefundNo != "50000000382019052709732678859" ||
				n.Success != tc.success || n.ErrorCategory != tc.category {
				t.Fatalf("%+v", n)
			}
		})
	}

	other := refundPlain("SUCCESS")
	other["mchid"] = "1900000002"
	r, body := buildNotify(t, RefundCallbackPath, "REFUND.SUCCESS", "refund", other, notifyOpts{})
	before := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("refund", ReasonMerchantMismatch))
	if _, err := c.ParseRefundNotify(r, body); !errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("退款回调商户号不符: %v", err)
	}
	if d := testutil.ToFloat64(verifyFailedTotal.WithLabelValues("refund", ReasonMerchantMismatch)) - before; d != 1 {
		t.Fatalf("计数增量 %v", d)
	}

	r, body = buildNotify(t, RefundCallbackPath, "REFUND.SUCCESS", "refund", refundPlain("SUCCESS"), notifyOpts{})
	r.Header.Set(HeaderSignature, signB64(t, k.wx, "x"))
	if _, err := c.ParseRefundNotify(r, body); !errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("退款回调签名错: %v", err)
	}

	// 支付事件投到退款回调。
	r, body = buildNotify(t, RefundCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(1), notifyOpts{})
	if _, err := c.ParseRefundNotify(r, body); err == nil || errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("支付事件投到退款回调: %v", err)
	}
}

// 同一条回调重复投递（微信会重试）：每次解析结果相同，payment 按 ChannelTradeNo 幂等。
func TestParseNotifyRepeatable(t *testing.T) {
	c := newChannel(t, nil, nil, nil)
	r, body := buildNotify(t, PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", payPlain(100), notifyOpts{})
	a, err := c.ParseNotify(r, body)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.ParseNotify(r, body)
	if err != nil || a != b {
		t.Fatalf("%+v %+v %v", a, b, err)
	}
}
