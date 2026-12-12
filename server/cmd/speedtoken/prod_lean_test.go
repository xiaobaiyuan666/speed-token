package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/storage"
)

// leanEnv 把整套假环境改成「精简上线」：本机目录存储、不接短信、不接任何在线支付渠道。
func leanEnv(e map[string]string, dir string) map[string]string {
	out := map[string]string{}
	for k, v := range e {
		if strings.HasPrefix(k, "ST_OSS_") || strings.HasPrefix(k, "ST_SMS_") || strings.HasPrefix(k, "ST_PAY_") || k == "ST_AUDIT_ROOT_BUCKET" {
			continue
		}
		out[k] = v
	}
	if _, ok := e["ST_STORAGE_PROVIDER"]; ok {
		out["ST_STORAGE_PROVIDER"], out["ST_STORAGE_DIR"] = "local", dir
	}
	return out
}

func filesDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "files")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// 精简上线三个进程都能装配：api / probe 用同一个本机目录（probe 写的审计根文件 api 读得到，主存储读不到），
// api 没有短信（发码 503 sms_unavailable，不碰 Redis）、api / worker 没有在线渠道。
func TestProdLeanLaunchAssembly(t *testing.T) {
	f := newProdFixture(t)
	dir := filesDir(t)
	for _, p := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		f.env[p] = leanEnv(f.env[p], dir)
	}
	pc, err := loadProdConfig(func(k string) string { return f.env[app.ProcAPI][k] }, app.ProcAPI)
	if err != nil {
		t.Fatal(err)
	}
	if pc.StorageProvider != storageLocal || pc.StorageDir != dir || pc.OSS != nil || pc.SMS != nil || !pc.SMSOff ||
		pc.Wechat != nil || pc.Alipay != nil || !pc.PayOff {
		t.Fatalf("%+v", pc)
	}
	api, worker, probe := f.build(app.ProcAPI, nil), f.build(app.ProcWorker, nil), f.build(app.ProcProbe, nil)
	for name, ch := range map[string]*prodChannels{"api": api, "probe": probe} {
		ld, ok := ch.Storage.(*storage.LocalDir)
		if !ok || ld.Root() != dir {
			t.Fatalf("%s 主存储 %T", name, ch.Storage)
		}
		ad, ok := ch.AuditStorage.(*storage.LocalDir)
		if !ok || ad.Root() != filepath.Join(dir, storage.AuditRootSubdir) {
			t.Fatalf("%s 审计存储 %T", name, ch.AuditStorage)
		}
	}
	if worker.Storage != nil || worker.AuditStorage != nil {
		t.Fatal("worker 不应有文件存储")
	}
	ctx := context.Background()
	if _, err := probe.AuditStorage.Put(ctx, "audit/roots/2026-11-21.json", strings.NewReader("root"), 0); err != nil {
		t.Fatal(err)
	}
	rc, err := api.AuditStorage.Open(ctx, "audit/roots/2026-11-21.json")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "root" {
		t.Fatal(string(b))
	}
	if _, err := api.Storage.Open(ctx, "audit/roots/2026-11-21.json"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("根文件不应落在主存储: %v", err)
	}
	if _, err := probe.Storage.Put(ctx, "verification/2026/11/ev.json", strings.NewReader("{}"), 0); err != nil {
		t.Fatal(err)
	}
	if rc, err := api.Storage.Open(ctx, "verification/2026/11/ev.json"); err != nil {
		t.Fatal("probe 写的证据包 api 应读得到:", err)
	} else {
		rc.Close()
	}
	// 短信：没有发送器；生产 Codes 不可用，发码在碰 Redis 之前就返回 503 sms_unavailable
	if api.SMS != nil {
		t.Fatal("没接短信时 SMS 应为 nil")
	}
	codes := auth.NewCodes(nil, false, "", api.SMS, quietLog())
	if codes.Available() {
		t.Fatal("生产没接短信时 Available 应为 false")
	}
	var he *httpx.Error
	if err := codes.Send(ctx, "13800000000", auth.PurposeRegister); !errors.As(err, &he) || he.Code != httpx.CodeSMSUnavailable ||
		he.Status != 0 && he.Status != 503 || he.Code.Status() != 503 || he.Message != "短信服务暂不可用，无法注册或使用验证码登录" {
		t.Fatalf("%v", err)
	}
	if !auth.NewCodes(nil, true, "", nil, quietLog()).Available() {
		t.Fatal("开发环境固定验证码，始终可用")
	}
	for name, ch := range map[string]*prodChannels{"api": api, "worker": worker} {
		if ch.Pay.Has(enum.ChannelWechat) || ch.Pay.Has(enum.ChannelAlipay) || ch.Pay.Mock() != nil {
			t.Fatalf("%s 不应有在线渠道", name)
		}
	}
}

// 支付渠道各自独立：只开通微信 / 只开通支付宝都能启动；配了一半拒绝启动并点出缺的变量。
func TestProdPayChannelsOptional(t *testing.T) {
	f := newProdFixture(t)
	full := f.env[app.ProcWorker]
	only := func(prefix string) map[string]string {
		e := map[string]string{}
		for k, v := range full {
			if strings.HasPrefix(k, "ST_PAY_") && k != "ST_PAY_NOTIFY_BASE" && !strings.HasPrefix(k, prefix) {
				continue
			}
			e[k] = v
		}
		return e
	}
	f.env[app.ProcWorker] = only("ST_PAY_WECHAT_")
	w := f.build(app.ProcWorker, nil)
	if !w.Pay.Has(enum.ChannelWechat) || w.Pay.Has(enum.ChannelAlipay) {
		t.Fatal("只开通微信")
	}
	f.env[app.ProcWorker] = only("ST_PAY_ALIPAY_")
	w = f.build(app.ProcWorker, nil)
	if w.Pay.Has(enum.ChannelWechat) || !w.Pay.Has(enum.ChannelAlipay) {
		t.Fatal("只开通支付宝")
	}
	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	partial := func(e map[string]string, want ...string) {
		t.Helper()
		_, err := loadProdConfig(get(e), app.ProcWorker)
		if err == nil {
			t.Fatal("配了一半应拒绝启动")
		}
		for _, x := range want {
			if !strings.Contains(err.Error(), x) {
				t.Errorf("错误里应有 %q:\n%v", x, err)
			}
		}
	}
	base := leanEnv(full, "")
	wx := map[string]string{}
	for k, v := range base {
		wx[k] = v
	}
	wx["ST_PAY_WECHAT_MCH_ID"] = "1900000001"
	partial(wx, "微信支付配置不完整", "ST_PAY_WECHAT_MCH_ID", "ST_PAY_WECHAT_APP_ID", "ST_PAY_NOTIFY_BASE", "全部删掉或注释")
	ali := map[string]string{}
	for k, v := range base {
		ali[k] = v
	}
	ali["ST_PAY_ALIPAY_PRIVATE_KEY_FILE"] = "/run/secrets/alipay_app_private_key"
	partial(ali, "支付宝配置不完整", "ST_PAY_ALIPAY_APP_ID")
	// 只有共用的回调基址不算开通
	base["ST_PAY_NOTIFY_BASE"] = "https://www.example.test"
	if pc, err := loadProdConfig(get(base), app.ProcWorker); err != nil || !pc.PayOff {
		t.Fatalf("%v %+v", err, pc)
	}
}

// 短信可选：留空 / none 照常启动；留空却设了其他 ST_SMS_* 拒绝启动；aliyun 缺项照旧报错。
func TestProdSMSOptional(t *testing.T) {
	f := newProdFixture(t)
	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	e := leanEnv(f.env[app.ProcAPI], filesDir(t))
	for _, p := range []string{"", "none", "NONE"} {
		e["ST_SMS_PROVIDER"] = p
		if pc, err := loadProdConfig(get(e), app.ProcAPI); err != nil || !pc.SMSOff || pc.SMS != nil {
			t.Fatalf("%q: %v", p, err)
		}
	}
	e["ST_SMS_PROVIDER"] = ""
	e["ST_SMS_GLOBAL_DAILY_MAX"] = "20000" // 限额设置不算「配了短信」
	if _, err := loadProdConfig(get(e), app.ProcAPI); err != nil {
		t.Fatal(err)
	}
	e["ST_SMS_SIGN_NAME"] = "速通"
	e["ST_SMS_ACCESS_KEY_SECRET_FILE"] = "/run/secrets/aliyun_ak_secret_api"
	_, err := loadProdConfig(get(e), app.ProcAPI)
	if err == nil || !strings.Contains(err.Error(), "短信只配了一半") || !strings.Contains(err.Error(), "ST_SMS_SIGN_NAME") ||
		!strings.Contains(err.Error(), "ST_SMS_ACCESS_KEY_SECRET_FILE") {
		t.Fatalf("%v", err)
	}
	e["ST_SMS_PROVIDER"] = "aliyun"
	if _, err := loadProdConfig(get(e), app.ProcAPI); err == nil || !strings.Contains(err.Error(), "ST_SMS_TEMPLATE_CODE") {
		t.Fatalf("aliyun 缺项照旧报错: %v", err)
	}
	e["ST_SMS_PROVIDER"] = "tencent"
	if _, err := loadProdConfig(get(e), app.ProcAPI); err == nil {
		t.Fatal("不支持的 provider 应报错")
	}
}

// 对象存储模式：local 缺目录、相对路径、不支持的取值在读配置时就报；目录不存在、权限过宽在构造时拒绝启动。
func TestProdStorageProvider(t *testing.T) {
	f := newProdFixture(t)
	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	for _, tc := range []struct{ prov, dir, want string }{
		{"local", "", "缺少环境变量 ST_STORAGE_DIR"},
		{"local", "data/files", "绝对路径"},
		{"oss", "", "ST_STORAGE_PROVIDER=\"oss\" 不支持"},
		{"", "", "缺少环境变量 ST_STORAGE_PROVIDER"},
	} {
		e := leanEnv(f.env[app.ProcProbe], tc.dir)
		e["ST_STORAGE_PROVIDER"] = tc.prov
		if _, err := loadProdConfig(get(e), app.ProcProbe); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	// local 时不读 ST_OSS_*（残留也不报）
	e := leanEnv(f.env[app.ProcProbe], filesDir(t))
	e["ST_OSS_BUCKET"] = "leftover"
	if pc, err := loadProdConfig(get(e), app.ProcProbe); err != nil || pc.OSS != nil {
		t.Fatalf("%v", err)
	}
	// aliyun 照旧要求 ST_OSS_*
	e = leanEnv(f.env[app.ProcProbe], "")
	e["ST_STORAGE_PROVIDER"] = "aliyun"
	delete(e, "ST_STORAGE_DIR")
	if _, err := loadProdConfig(get(e), app.ProcProbe); err == nil || !strings.Contains(err.Error(), "ST_OSS_REGION") {
		t.Fatalf("%v", err)
	}
	// 构造时检查目录
	for _, tc := range []struct {
		mode os.FileMode
		want string
	}{{0, "不存在"}, {0o755, "过宽"}} {
		d := filepath.Join(t.TempDir(), "files")
		if tc.mode != 0 {
			if err := os.Mkdir(d, tc.mode); err != nil {
				t.Fatal(err)
			}
			os.Chmod(d, tc.mode)
		}
		pc, err := loadProdConfig(get(leanEnv(f.env[app.ProcAPI], d)), app.ProcAPI)
		if err != nil {
			t.Fatal(err)
		}
		pc.KMS.HTTPClient = guarded(t, nil)
		if _, err := buildProd(pc, quietLog(), nil); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "ST_STORAGE_PROVIDER=local") {
			t.Fatalf("%v: %v", tc.mode, err)
		}
	}
}
