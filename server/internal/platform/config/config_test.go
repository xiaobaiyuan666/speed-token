package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := "# comment\nST_T_A=1\nexport ST_T_B=\"two words\"\nST_T_C='x=y'\nST_T_KEEP=fromfile\n\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ST_T_KEEP", "fromenv")
	for _, k := range []string{"ST_T_A", "ST_T_B", "ST_T_C"} {
		t.Setenv(k, "") // 注册清理
		os.Unsetenv(k)
	}
	if err := LoadDotEnv(p); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"ST_T_A": "1", "ST_T_B": "two words", "ST_T_C": "x=y", "ST_T_KEEP": "fromenv"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s=%q want %q", k, got, want)
		}
	}
	if err := os.WriteFile(p, []byte("BROKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadDotEnv(p); err == nil {
		t.Fatal("broken line accepted")
	}
}

func TestLoadDefaultsAndErrors(t *testing.T) {
	t.Setenv("ST_ENV", "prod") // 不读 .env
	t.Setenv("ST_GATEWAY_T_MAX_SECONDS", "30")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.IsDev() || c.GatewayTMax.Seconds() != 30 || !c.CookieSecure || c.HTTPAddr != "127.0.0.1:18080" {
		t.Fatalf("%+v", c)
	}
	if err := c.Require("ST_X", ""); err == nil {
		t.Fatal("require")
	}
	// worker / probe / egress 的健康端口默认只绑回环；显式设为空串则不开；指标端口默认不开
	if c.HealthAddr != "127.0.0.1:8090" || c.MetricsAddr != "" {
		t.Fatalf("health %q metrics %q", c.HealthAddr, c.MetricsAddr)
	}
	t.Setenv("ST_HEALTH_ADDR", "")
	t.Setenv("ST_METRICS_ADDR", "172.30.2.11:9464")
	c2, err := Load()
	if err != nil || c2.HealthAddr != "" || c2.MetricsAddr != "172.30.2.11:9464" {
		t.Fatalf("explicit health/metrics addr: err=%v", err)
	}
	t.Setenv("ST_GATEWAY_MAX_BODY_MB", "four")
	if _, err := Load(); err == nil {
		t.Fatal("bad int accepted")
	}
}

func TestEnvWhitelist(t *testing.T) {
	t.Setenv("ST_ENV_FILE", filepath.Join(t.TempDir(), "missing.env")) // 不读真实 .env
	for _, v := range []string{"production", "staging", "prd", "dev1", "PROD_"} {
		t.Setenv("ST_ENV", v)
		if _, err := Load(); err == nil {
			t.Errorf("ST_ENV=%q accepted", v)
		}
	}
	for v, want := range map[string]string{"prod ": "prod", " PROD": "prod", "Dev": "dev", "test\n": "test", "": "dev"} {
		t.Setenv("ST_ENV", v)
		c, err := Load()
		if err != nil {
			t.Fatalf("ST_ENV=%q: %v", v, err)
		}
		if c.Env != want {
			t.Errorf("ST_ENV=%q -> %q want %q", v, c.Env, want)
		}
		if c.IsDev() != (want != "prod") {
			t.Errorf("ST_ENV=%q IsDev=%v", v, c.IsDev())
		}
		if want == "prod" && (c.DevSMSCode != "" || c.DevRelaxations() != nil) {
			t.Errorf("prod keeps dev relaxations: %q %v", c.DevSMSCode, c.DevRelaxations())
		}
	}
}

func TestEnvFromDotEnvValidated(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte("ST_ENV=staging\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ST_ENV_FILE", p)
	t.Setenv("ST_ENV", "")
	os.Unsetenv("ST_ENV")
	if _, err := Load(); err == nil {
		t.Fatal(".env ST_ENV=staging accepted")
	}
}

func TestIsDevFailClosed(t *testing.T) {
	for env, want := range map[string]bool{"dev": true, "test": true, "prod": false, "": false, "production": false, "staging": false, "prod ": false} {
		if got := (&Config{Env: env}).IsDev(); got != want {
			t.Errorf("Env=%q IsDev=%v want %v", env, got, want)
		}
	}
}

func TestDevFlag(t *testing.T) {
	t.Setenv("ST_DEV_X", "1")
	if !(&Config{Env: "dev"}).DevFlag("ST_DEV_X") || (&Config{Env: "prod"}).DevFlag("ST_DEV_X") || (&Config{Env: "staging"}).DevFlag("ST_DEV_X") {
		t.Fatal("DevFlag")
	}
	t.Setenv("ST_DEV_X", "true")
	if (&Config{Env: "dev"}).DevFlag("ST_DEV_X") {
		t.Fatal("DevFlag must require exactly 1")
	}
	if len((&Config{Env: "dev"}).DevRelaxations()) == 0 {
		t.Fatal("dev relaxations empty")
	}
}

// ST_MODULES_OFF：逗号分隔模块名，去空白、转小写、去重；非法字符启动即报错，空 = 全部照常。
func TestModulesOff(t *testing.T) {
	t.Setenv("ST_ENV", "prod")
	t.Setenv("ST_MODULES_OFF", " procurement, BankFile ,,accounting,procurement")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.ModulesOff, ",") != "procurement,bankfile,accounting" {
		t.Fatalf("%v", c.ModulesOff)
	}
	t.Setenv("ST_MODULES_OFF", "procurement;bankfile")
	if _, err := Load(); err == nil {
		t.Fatal("bad separator accepted")
	}
	t.Setenv("ST_MODULES_OFF", "")
	if c, err := Load(); err != nil || len(c.ModulesOff) != 0 {
		t.Fatalf("empty: %v %v", c.ModulesOff, err)
	}
}

// ST_TRUSTED_PROXIES：IP 或 CIDR，主机位清零；/0 与非法值启动即报错。
func TestTrustedProxies(t *testing.T) {
	t.Setenv("ST_ENV", "prod")
	t.Setenv("ST_TRUSTED_PROXIES", " 10.0.0.7/8, 172.30.1.5 ,::ffff:192.0.2.1, fd00::1/64")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.TrustedProxyPrefixes()
	if err != nil || len(p) != 4 || p[0].String() != "10.0.0.0/8" || p[1].String() != "172.30.1.5/32" || p[2].String() != "192.0.2.1/32" ||
		p[3].String() != "fd00::/64" {
		t.Fatalf("%v %v", p, err)
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "10.0.0.0/99", "nginx"} {
		t.Setenv("ST_TRUSTED_PROXIES", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	t.Setenv("ST_TRUSTED_PROXIES", "")
	if c, err := Load(); err != nil || c.TrustedProxies != "" {
		t.Fatalf("empty: %v", err)
	}
}
