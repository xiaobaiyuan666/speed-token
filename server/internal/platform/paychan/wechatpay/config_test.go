package wechatpay

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func writePEM(t *testing.T, dir, name, typ string, der []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func testEnv(t *testing.T) map[string]string {
	t.Helper()
	k := testKeys(t)
	dir := t.TempDir()
	priv, err := x509.MarshalPKCS8PrivateKey(k.mch)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&k.wx.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	v3 := filepath.Join(dir, "apiv3")
	if err := os.WriteFile(v3, append(testAPIv3Key, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		EnvMchID: testMchID, EnvAppID: testAppID, EnvCertSerial: testMchSerial,
		EnvPrivateKeyFile: writePEM(t, dir, "apiclient_key.pem", "PRIVATE KEY", priv),
		EnvAPIv3Key:       "this-plain-value-is-overridden!!", EnvAPIv3KeyFile: v3,
		EnvPublicKeyID: testPubKeyID, EnvPublicKeyFile: writePEM(t, dir, "pub_key.pem", "PUBLIC KEY", pub),
		EnvPlatformCertFiles: " " + writePEM(t, dir, "plat.pem", "CERTIFICATE", k.platCert.Raw) + " ,",
		EnvNotifyBase:        "https://pay.example.test/", EnvTimeoutMS: "2500", EnvEgressProxy: "http://egress-biz:3128",
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := testEnv(t)
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.APIv3Key) != string(testAPIv3Key) {
		t.Fatal("_FILE 应优先于明文，且去掉末尾换行")
	}
	if cfg.Timeout != 2500*time.Millisecond || len(cfg.PlatformCerts) != 1 || cfg.PublicKey == nil || cfg.PrivateKey == nil {
		t.Fatalf("%+v", cfg.Timeout)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.cfg.NotifyBase != "https://pay.example.test" || c.cfg.APIBase != "https://api.mch.weixin.qq.com" ||
		c.cfg.BackupBase != "https://api2.mch.weixin.qq.com" {
		t.Fatalf("默认值 %q %q %q", c.cfg.NotifyBase, c.cfg.APIBase, c.cfg.BackupBase)
	}
	if c.Name() != "wechat" {
		t.Fatal(c.Name())
	}
}

func TestConfigFromEnvErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]string)
		msg  string
	}{
		{"缺商户号", func(m map[string]string) { delete(m, EnvMchID) }, EnvMchID},
		{"缺私钥文件", func(m map[string]string) { delete(m, EnvPrivateKeyFile) }, EnvPrivateKeyFile},
		{"私钥文件不存在", func(m map[string]string) { m[EnvPrivateKeyFile] = "/nonexistent/key.pem" }, "商户私钥"},
		{"缺 APIv3 密钥", func(m map[string]string) { delete(m, EnvAPIv3Key); delete(m, EnvAPIv3KeyFile) }, EnvAPIv3Key},
		{"超时不对", func(m map[string]string) { m[EnvTimeoutMS] = "abc" }, EnvTimeoutMS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			tc.edit(env)
			_, err := ConfigFromEnv(func(k string) string { return env[k] })
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestNewValidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Config)
	}{
		{"APIv3 密钥长度", func(c *Config) { c.APIv3Key = []byte("short") }},
		{"没有验签材料", func(c *Config) { c.PublicKey = nil; c.PlatformCerts = nil }},
		{"公钥没有 ID", func(c *Config) { c.PublicKeyID = "" }},
		{"回调地址不是 https", func(c *Config) { c.NotifyBase = "http://pay.example.test" }},
		{"回调地址带参数", func(c *Config) { c.NotifyBase = "https://pay.example.test/?a=1" }},
		{"回调地址过长", func(c *Config) { c.NotifyBase = "https://pay.example.test/" + strings.Repeat("a", 250) }},
		{"代理地址不对", func(c *Config) { c.HTTPClient = nil; c.Proxy = "::bad" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig(t)
			tc.edit(&cfg)
			if _, err := New(cfg); err == nil {
				t.Fatal("应报错")
			}
		})
	}
	// 只配平台证书（老商户）也可以。
	cfg := baseConfig(t)
	cfg.PublicKey, cfg.PublicKeyID = nil, ""
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
}

// 同名指标与支付宝包注册进同一个 Registry 不冲突：模拟 channel="alipay" 的同名、同 Help、同标签指标。
func TestCollectorsCoexistWithOtherChannel(t *testing.T) {
	reg := prometheus.NewRegistry()
	for _, c := range Collectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	other := []prometheus.Collector{
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "st_payment_requests_total", Help: helpRequests,
			ConstLabels: prometheus.Labels{"channel": "alipay"}}, []string{"op", "result"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "st_payment_callback_total", Help: helpCallbacks,
			ConstLabels: prometheus.Labels{"channel": "alipay"}}, []string{"kind", "result"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "st_payment_callback_verify_failed_total", Help: helpVerifyFailures,
			ConstLabels: prometheus.Labels{"channel": "alipay"}}, []string{"kind", "reason"}),
	}
	for _, c := range other {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	verifyFailedTotal.WithLabelValues("pay", ReasonSignature).Add(0)
	if _, err := reg.Gather(); err != nil {
		t.Fatal(err)
	}
}
