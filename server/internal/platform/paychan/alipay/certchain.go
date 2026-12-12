package alipay

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// certDownloadField 是 alipay.open.app.alipaycert.download 应答里的业务字段名。
const certDownloadField = "alipay_open_app_alipaycert_download_response"

// errCertChain：运行时下载的支付宝公钥证书不由配置的根证书签发（或已过期、格式不对）。
// 包了 errResponseSign：不重试，指标记 bad_signature。
var errCertChain = fmt.Errorf("%w: 下载的支付宝公钥证书未通过根证书校验", errResponseSign)

// rootPool 把根证书文件里 Go 能解析的证书都放进池子（SM2 / 部分 ECC 根解析不了，跳过；RSA 根至少一张由 New 保证）。
func rootPool(b []byte) *x509.CertPool {
	pool := x509.NewCertPool()
	b = splitPEM(b)
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return pool
		}
		if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
			pool.AddCert(c)
		}
	}
}

// verifyAlipayCert 用配置的根证书校验一份支付宝公钥证书（PEM，第一张是公钥证书，其余当中间证书）。
func verifyAlipayCert(pemBytes []byte, roots *x509.CertPool, now time.Time) error {
	var certs []*x509.Certificate
	for b := splitPEM(pemBytes); ; {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return fmt.Errorf("证书解析失败: %w", err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return errors.New("没有 PEM 证书")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	return err
}

// certChainTransport 拦截「下载支付宝公钥证书」的应答：证书不由配置的根证书签发时直接返回错误，
// SDK 拿不到证书，也就不会把它加载成验签公钥（smartwalle/alipay 自己不做链校验）。
// 这样同步应答验签和异步通知的兜底验签都只会用到配置的证书或校验过的轮换证书。
type certChainTransport struct {
	base  http.RoundTripper
	roots *x509.CertPool
	now   func() time.Time
}

func (t certChainTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body) // base 已限 2 MB
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if bytes.Contains(body, []byte(certDownloadField)) {
		if err := t.check(body); err != nil {
			return nil, err
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func (t certChainTransport) check(body []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil // 不是 JSON：交给 SDK 按原逻辑报错
	}
	f, ok := raw[certDownloadField]
	if !ok {
		return nil
	}
	var biz struct {
		Content string `json:"alipay_cert_content"`
	}
	if err := json.Unmarshal(f, &biz); err != nil {
		return errCertChain
	}
	if biz.Content == "" {
		return nil // 业务失败（无证书内容）：SDK 自己会报错，不会加载证书
	}
	pemBytes, err := base64.StdEncoding.DecodeString(biz.Content)
	if err != nil {
		return errCertChain
	}
	if err := verifyAlipayCert(pemBytes, t.roots, t.now()); err != nil {
		return fmt.Errorf("%w: %v", errCertChain, err)
	}
	return nil
}

// splitPEM 在每个 BEGIN 前补换行：支付宝的证书文件常常是几张证书首尾直接相连（END 后没有换行），
// encoding/pem 要求 BEGIN 在行首，否则会漏掉后面的证书（SDK 是按 END 标记切分的，这里与它保持一致）。
func splitPEM(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("-----BEGIN"), []byte("\n-----BEGIN"))
}
