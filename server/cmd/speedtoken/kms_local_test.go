package main

// 生产本地密钥环（ST_KMS_PROVIDER=local）的装配测试：按进程分发的密钥环目录、最小权限强制、
// 与云 KMS 同一套信封层计数、kms-keygen 命令、部署脚本的按进程私钥名单与 unwrapPurposes 一致。

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/app/wiring"
	"speedtoken/server/internal/platform/clock"
	stcrypto "speedtoken/server/internal/platform/crypto"
)

// keyringLayout 模仿 deploy/prod/scripts/kms-keyring.sh layout：完整密钥环 → 本进程目录（公钥环 + 允许的私钥，全部版本）。
func keyringLayout(t *testing.T, master string, allowed []stcrypto.Purpose) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "kms")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	cp := func(src, dst string) {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	cp(filepath.Join(master, stcrypto.KeyringPubFile), filepath.Join(dst, stcrypto.KeyringPubFile))
	vers, err := os.ReadDir(master)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vers {
		if !v.IsDir() {
			continue
		}
		if err := os.Mkdir(filepath.Join(dst, v.Name()), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, p := range allowed {
			cp(filepath.Join(master, v.Name(), string(p)+".key"), filepath.Join(dst, v.Name(), string(p)+".key"))
		}
	}
	return dst
}

// localKMSEnv 把夹具的 env 改成本地密钥环：去掉全部 ST_KMS_*（不需要阿里云 KMS），设 ST_KMS_PROVIDER=local 与目录。
func localKMSEnv(e map[string]string, dir string) map[string]string {
	out := map[string]string{}
	for k, v := range e {
		if !strings.HasPrefix(k, "ST_KMS_") {
			out[k] = v
		}
	}
	out["ST_KMS_PROVIDER"], out["ST_KMS_KEYRING_DIR"] = "local", dir
	return out
}

func decryptCount(t *testing.T, proc app.Process, purpose, result string) float64 {
	t.Helper()
	mfs, err := wiring.MetricsRegistry(proc).Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "st_kms_decrypt_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, lp := range m.GetLabel() {
				l[lp.GetName()] = lp.GetValue()
			}
			if l["purpose"] == purpose && l["result"] == result {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestProdLocalKeyring(t *testing.T) {
	ctx := context.Background()
	f := newProdFixture(t)
	master := filepath.Join(t.TempDir(), "keyring")
	if _, _, err := stcrypto.GenerateKeyring(master, stcrypto.KeygenOptions{Init: true}); err != nil {
		t.Fatal(err)
	}
	dirs := map[app.Process]string{}
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		dirs[proc] = keyringLayout(t, master, unwrapPurposes(proc))
		f.env[proc] = localKMSEnv(f.env[proc], dirs[proc])
	}
	// local 不要求任何阿里云 KMS 变量（ST_KMS_KEY_* 等），也不发 KMS 请求
	var logs bytes.Buffer
	pc, err := loadProdConfig(func(k string) string { return f.env[app.ProcAPI][k] }, app.ProcAPI)
	if err != nil {
		t.Fatalf("local 配置应通过: %v", err)
	}
	pc.OSS.HTTPClient, pc.AuditOSS.HTTPClient, pc.SMS.HTTPClient = guarded(t, nil), guarded(t, nil), guarded(t, f.sms.srv.Client())
	pc.Wechat.HTTPClient, pc.Alipay.HTTPClient = guarded(t, nil), guarded(t, nil)
	api, err := buildProd(pc, slog.New(slog.NewTextHandler(&logs, nil)), clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "本地密钥环") {
		t.Fatalf("启动日志应说明用本地密钥环: %s", logs.String())
	}
	worker, probe := f.build(app.ProcWorker, nil), f.build(app.ProcProbe, nil)
	if _, ok := api.KMS.(*stcrypto.LocalKMS); !ok {
		t.Fatalf("local 模式应是 LocalKMS 受限视图: %T", api.KMS)
	}

	dAPI, dWorker, dProbe := &app.Deps{}, &app.Deps{}, &app.Deps{}
	applyCloudCrypto(dAPI, api.KMS, app.ProcAPI)
	applyCloudCrypto(dWorker, worker.KMS, app.ProcWorker)
	applyCloudCrypto(dProbe, probe.KMS, app.ProcProbe)
	if dAPI.Decrypter != nil || dWorker.Decrypter == nil || dProbe.Decrypter == nil {
		t.Fatal("只有 worker、probe 有 Decrypter")
	}
	up, err := dAPI.Encrypter.SealFor(ctx, stcrypto.PurposeUpstreamKey, []byte("sk-upstream"), "asset:1")
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*app.Deps{"worker": dWorker, "probe": dProbe} {
		if pt, err := d.Opener.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); err != nil || string(pt) != "sk-upstream" {
			t.Fatalf("%s 解上游 Key: %v", name, err)
		}
	}
	denied := decryptCount(t, app.ProcAPI, "upstream_key", "denied")
	if _, err := dAPI.Opener.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 解上游 Key 应被拒: %v", err)
	}
	// 绕过 Scoped 也解不开：api 的密钥环里没有 upstream_key 私钥
	if _, err := stcrypto.NewEnvelope(api.KMS).OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 密钥环不应能解上游 Key: %v", err)
	}
	if got := decryptCount(t, app.ProcAPI, "upstream_key", "denied"); got < denied+1 {
		t.Fatalf("被拦下的解密应计入 st_kms_decrypt_total{result=denied}: %v → %v", denied, got)
	}
	okBefore := decryptCount(t, app.ProcAPI, "content_hit", "ok")
	hit, err := dWorker.Encrypter.SealFor(ctx, stcrypto.PurposeContentHit, []byte("body"), "content_hit:csh_1")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := dAPI.Opener.OpenFor(ctx, stcrypto.PurposeContentHit, hit, "content_hit:csh_1"); err != nil || string(pt) != "body" {
		t.Fatalf("api 解命中正文: %v", err)
	}
	if got := decryptCount(t, app.ProcAPI, "content_hit", "ok"); got < okBefore+1 {
		t.Fatalf("st_kms_decrypt_total{result=ok} 应计数: %v → %v", okBefore, got)
	}
	if _, err := dWorker.Opener.OpenFor(ctx, stcrypto.PurposeContentHit, hit, "content_hit:csh_1"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("worker 不应能解命中正文: %v", err)
	}
	for _, ak := range []string{f.apiAK, f.wkAK, f.prAK} {
		if n := f.kms.count(ak, "Encrypt") + f.kms.count(ak, "Decrypt"); n != 0 {
			t.Fatalf("local 模式不应请求云 KMS，%s 发了 %d 次", ak, n)
		}
	}

	// 最小权限强制：api 挂了 worker 的目录（多了 upstream_key 等私钥）→ 拒绝启动，点出文件
	wrong := localKMSEnv(f.env[app.ProcAPI], dirs[app.ProcWorker])
	pc, err = loadProdConfig(func(k string) string { return wrong[k] }, app.ProcAPI)
	if err != nil {
		t.Fatal(err)
	}
	pc.OSS, pc.AuditOSS, pc.SMS, pc.Wechat, pc.Alipay = nil, nil, nil, nil, nil
	if _, err := buildProd(pc, quietLog(), clock.Real{}); err == nil || !strings.Contains(err.Error(), "不该持有") ||
		!strings.Contains(err.Error(), "upstream_key.key") || !strings.Contains(err.Error(), "ST_KMS_KEYRING_DIR") {
		t.Fatalf("api 拿到 worker 的密钥环应拒绝启动: %v", err)
	}
	// worker 挂了 api 的目录：缺 upstream_key 等私钥、多了 content_hit
	pc.KMS.AllowUnwrap, pc.KeyringDir = unwrapPurposes(app.ProcWorker), dirs[app.ProcAPI]
	if _, err := buildProd(pc, quietLog(), clock.Real{}); err == nil || !strings.Contains(err.Error(), "缺少私钥") || !strings.Contains(err.Error(), "content_hit.key") {
		t.Fatalf("worker 拿到 api 的密钥环应拒绝启动: %v", err)
	}
	// 目录不存在
	pc.KeyringDir = filepath.Join(t.TempDir(), "none")
	if _, err := buildProd(pc, quietLog(), clock.Real{}); err == nil || !strings.Contains(err.Error(), "缺少") {
		t.Fatalf("目录不存在应报错: %v", err)
	}
}

func TestLoadProdConfigKMSProvider(t *testing.T) {
	f := newProdFixture(t)
	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	for _, tc := range []struct {
		edit func(map[string]string)
		want []string
		ok   bool
	}{
		{func(e map[string]string) { e["ST_KMS_KEYRING_DIR"] = "/run/kms" }, nil, true},
		{func(e map[string]string) { delete(e, "ST_KMS_KEYRING_DIR") }, []string{"缺少环境变量 ST_KMS_KEYRING_DIR"}, false},
		{func(e map[string]string) { e["ST_KMS_KEYRING_DIR"] = "run/kms" }, []string{"绝对路径"}, false},
		{func(e map[string]string) { e["ST_MASTER_KEY"] = stcrypto.GenerateKeyB64() }, []string{"不得设置 ST_MASTER_KEY"}, false},
		{func(e map[string]string) { e["ST_KMS_PROVIDER"] = "vault" }, []string{"ST_KMS_PROVIDER=\"vault\" 不支持"}, false},
		{func(e map[string]string) { e["ST_KMS_PROVIDER"] = "" }, []string{"缺少环境变量 ST_KMS_PROVIDER"}, false},
	} {
		e := localKMSEnv(f.env[app.ProcWorker], "/run/kms")
		tc.edit(e)
		pc, err := loadProdConfig(get(e), app.ProcWorker)
		if tc.ok {
			if err != nil || pc.KMSProvider != kmsLocal || pc.KeyringDir != "/run/kms" ||
				!slices.Equal(pc.KMS.AllowUnwrap, unwrapPurposes(app.ProcWorker)) {
				t.Fatalf("local 应通过: %+v %v", pc.KMS.AllowUnwrap, err)
			}
			continue
		}
		for _, w := range tc.want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Fatalf("应报 %q: %v", w, err)
			}
		}
		// local 下不应要求阿里云 KMS 的变量
		if err != nil && strings.Contains(err.Error(), "ST_KMS_KEY_") {
			t.Fatalf("local 不应要求 ST_KMS_KEY_*: %v", err)
		}
	}
	// aliyun 照旧要求 ST_KMS_*
	_, err := loadProdConfig(get(map[string]string{"ST_KMS_PROVIDER": "aliyun"}), app.ProcProbe)
	for _, w := range []string{"ST_KMS_REGION", "ST_KMS_ENDPOINT", "ST_KMS_ACCESS_KEY_ID", "ST_KMS_KEY_UPSTREAM_KEY", "ST_KMS_KEY_CONTENT_HIT"} {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Fatalf("aliyun 缺项应点出 %s: %v", w, err)
		}
	}
}

func TestKMSKeygenCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keyring")
	var out, errOut bytes.Buffer
	if err := kmsKeygen([]string{"--out", dir}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "--init") {
		t.Fatalf("没有密钥环又不带 --init 应拒绝（恢复服务器时防止生成同名 v1）: %v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("拒绝时不应建目录")
	}
	if err := kmsKeygen([]string{"--out", dir, "--init"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "版本 v1") || !strings.Contains(out.String(), "离线备份") {
		t.Fatalf("输出: %s", out.String())
	}
	// 不打印私钥：私钥文件的内容不出现在输出里
	keys, _ := filepath.Glob(filepath.Join(dir, "v1", "*.key"))
	if len(keys) != len(stcrypto.KnownPurposes) {
		t.Fatalf("应有 %d 个私钥文件: %v", len(stcrypto.KnownPurposes), keys)
	}
	for _, k := range keys {
		b, _ := os.ReadFile(k)
		if strings.Contains(out.String()+errOut.String(), strings.TrimSpace(string(b))) {
			t.Fatal("kms-keygen 不应打印私钥")
		}
		if fi, _ := os.Stat(k); fi.Mode().Perm() != 0o400 {
			t.Fatalf("%s 权限 %v", k, fi.Mode())
		}
	}
	out.Reset()
	if err := kmsKeygen([]string{"--out", dir}, &out, &errOut); err != nil || !strings.Contains(out.String(), "版本 v2") || !strings.Contains(out.String(), "--promote v2") {
		t.Fatalf("再次执行应暂存 v2 并提示 promote: %v %s", err, out.String())
	}
	if k, err := stcrypto.LoadKeyring(keyringLayout(t, dir, unwrapPurposes(app.ProcAPI)), unwrapPurposes(app.ProcAPI)); err != nil || k.CurrentVersion() != "v1" {
		t.Fatalf("暂存后仍按 v1 加密: %v", err)
	}
	out.Reset()
	if err := kmsKeygen([]string{"--out", dir, "--promote", "v2"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "切到 v2") {
		t.Fatalf("promote: %v %s", err, out.String())
	}
	if err := kmsKeygen([]string{"--out", dir, "--version", "v2"}, &out, &errOut); err == nil {
		t.Fatal("已有版本不应覆盖")
	}
	t.Setenv("ST_BACKUP_DIR", filepath.Dir(dir))
	if err := kmsKeygen([]string{"--out", filepath.Join(filepath.Dir(dir), "k2"), "--init"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "备份目录") {
		t.Fatalf("--out 在备份目录里应拒绝: %v", err)
	}
	t.Setenv("ST_BACKUP_DIR", "")
	if err := kmsKeygen(nil, &out, &errOut); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("缺 --out 应报错: %v", err)
	}
	// 生成的密钥环按进程分发后能加载
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		k, err := stcrypto.LoadKeyring(keyringLayout(t, dir, unwrapPurposes(proc)), unwrapPurposes(proc))
		if err != nil || k.CurrentVersion() != "v2" {
			t.Fatalf("%s: %v", proc, err)
		}
	}
}

// deploy/prod/scripts/kms-keyring.sh 按进程分发的私钥名单必须与 unwrapPurposes 一致（脚本多给 → 进程拒绝启动；少给 → 解不开）。
func TestKeyringScriptPolicyMatchesUnwrapPurposes(t *testing.T) {
	b, err := os.ReadFile("../../../deploy/prod/scripts/kms-keyring.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		re := regexp.MustCompile(`(?m)^\s*POLICY_` + strings.ToUpper(string(proc)) + `="([a-z_ ]+)"`)
		m := re.FindSubmatch(b)
		if m == nil {
			t.Fatalf("脚本里没有 POLICY_%s", strings.ToUpper(string(proc)))
		}
		var want []string
		for _, p := range unwrapPurposes(proc) {
			want = append(want, string(p))
		}
		got := strings.Fields(string(m[1]))
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: 脚本 %v ≠ unwrapPurposes %v", proc, got, want)
		}
	}
	var all []string
	for _, p := range stcrypto.KnownPurposes {
		all = append(all, string(p))
	}
	m := regexp.MustCompile(`(?m)^PURPOSES=\(([a-z_ ]+)\)`).FindSubmatch(b)
	if m == nil || !slices.Equal(strings.Fields(string(m[1])), all) {
		t.Fatalf("脚本的 PURPOSES 应与 crypto.KnownPurposes 一致: %q", m)
	}
}

// 部署脚本（openssl 生成）与 Go 加载器同一格式：脚本生成、分发、轮换后，三个进程的目录都能加载，旧版本数据照样解得开。
func TestKeyringScriptOutputLoads(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("没有 openssl")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("没有 bash")
	}
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "kms")
	// 各进程目录是 0500：清理前放开写权限，否则 TempDir 删不掉
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", root).Run() })
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("bash", append([]string{"../../../deploy/prod/scripts/kms-keyring.sh"}, args...)...)
		cmd.Env = append(os.Environ(), "ST_COMPOSE_ENV_FILE=/dev/null", "ST_KMS_KEYRING_ROOT="+root, "ST_BACKUP_DIR="+filepath.Join(t.TempDir(), "backup"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("kms-keyring.sh %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("generate", "--init")
	load := func(proc app.Process) *stcrypto.LocalKMS {
		t.Helper()
		k, err := stcrypto.LoadKeyring(filepath.Join(root, string(proc)), unwrapPurposes(proc))
		if err != nil {
			t.Fatalf("%s: %v", proc, err)
		}
		return k
	}
	old, err := stcrypto.NewEnvelope(load(app.ProcAPI)).SealFor(ctx, stcrypto.PurposeUpstreamKey, []byte("sk-v1"), "asset:1")
	if err != nil {
		t.Fatal(err)
	}
	out := run("generate")
	for _, k := range []string{"BEGIN", "PRIVATE"} {
		if strings.Contains(out, k) {
			t.Fatalf("脚本输出不应带私钥: %s", out)
		}
	}
	// 轮换第一步只暂存：三个进程都带上 v2 私钥、仍按 v1 加密
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		if v := load(proc).CurrentVersion(); v != "v1" {
			t.Fatalf("暂存后 %s 当前版本应仍为 v1: %s", proc, v)
		}
	}
	run("promote", "v2")
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		if v := load(proc).CurrentVersion(); v != "v2" {
			t.Fatalf("%s 当前版本 %s", proc, v)
		}
	}
	if pt, err := stcrypto.NewEnvelope(load(app.ProcWorker)).OpenFor(ctx, stcrypto.PurposeUpstreamKey, old, "asset:1"); err != nil || string(pt) != "sk-v1" {
		t.Fatalf("轮换后 worker 应能解 v1 数据: %v", err)
	}
	// 退役 v1：从完整密钥环的 keyring.pub 删掉 v1 的行（v1/ 目录还在），layout 只分发公钥环里的版本，进程照常启动
	mp := filepath.Join(root, "keyring", stcrypto.KeyringPubFile)
	pb, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(pb), "\n") {
		if !strings.HasPrefix(l, "v1 ") {
			kept = append(kept, l)
		}
	}
	if err := os.Chmod(mp, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mp, []byte(strings.Join(kept, "\n")), 0o400); err != nil {
		t.Fatal(err)
	}
	if out := run("layout"); !strings.Contains(out, "不在 keyring.pub 里") {
		t.Fatalf("layout 应提示退役目录: %s", out)
	}
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		if _, err := os.Stat(filepath.Join(root, string(proc), "v1")); err == nil {
			t.Fatalf("%s 不应再分到退役的 v1", proc)
		}
		load(proc)
	}
	// 没有密钥环时不带 --init 拒绝（恢复服务器时防止生成同名 v1）
	cmd0 := exec.Command("bash", "../../../deploy/prod/scripts/kms-keyring.sh", "generate")
	cmd0.Env = append(os.Environ(), "ST_COMPOSE_ENV_FILE=/dev/null", "ST_KMS_KEYRING_ROOT="+filepath.Join(t.TempDir(), "kms"), "ST_BACKUP_DIR="+filepath.Join(t.TempDir(), "backup"))
	if b, err := cmd0.CombinedOutput(); err == nil || !strings.Contains(string(b), "--init") {
		t.Fatalf("没有密钥环时应要求 --init: %v %s", err, b)
	}
	// 密钥环放在备份目录里：拒绝
	cmd := exec.Command("bash", "../../../deploy/prod/scripts/kms-keyring.sh", "layout")
	cmd.Env = append(os.Environ(), "ST_COMPOSE_ENV_FILE=/dev/null", "ST_KMS_KEYRING_ROOT="+root, "ST_BACKUP_DIR="+filepath.Dir(root))
	if b, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(b), "备份目录") {
		t.Fatalf("密钥环在备份目录里应拒绝: %v %s", err, b)
	}
}

// 线上 v1 密钥环只有 7 个用途（没有 channel_secret）。新代码照常加载；kms-keyring.sh add-purpose 在当前版本里补上
// channel_secret（已有密钥不动、current 不变）并重新分发：api、worker 拿到它的私钥，probe 没有；旧数据照样解得开。
func TestKeyringScriptAddPurposeUpgradesLiveV1(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("没有 openssl")
	}
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "kms")
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", root).Run() })
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("bash", append([]string{"../../../deploy/prod/scripts/kms-keyring.sh"}, args...)...)
		cmd.Env = append(os.Environ(), "ST_COMPOSE_ENV_FILE=/dev/null", "ST_KMS_KEYRING_ROOT="+root, "ST_BACKUP_DIR="+filepath.Join(t.TempDir(), "backup"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("kms-keyring.sh %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("generate", "--init")
	// 退回线上 v1 的样子：完整密钥环里去掉 channel_secret，再按进程分发
	master := filepath.Join(root, "keyring")
	mp := filepath.Join(master, stcrypto.KeyringPubFile)
	pb, _ := os.ReadFile(mp)
	var kept []string
	for _, l := range strings.Split(string(pb), "\n") {
		if !strings.Contains(l, " channel_secret ") {
			kept = append(kept, l)
		}
	}
	_ = os.Chmod(mp, 0o600)
	if err := os.WriteFile(mp, []byte(strings.Join(kept, "\n")), 0o400); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(master, "v1"), 0o700)
	if err := os.Remove(filepath.Join(master, "v1", "channel_secret.key")); err != nil {
		t.Fatal(err)
	}
	run("layout")
	load := func(proc app.Process) *stcrypto.LocalKMS {
		t.Helper()
		k, err := stcrypto.LoadKeyring(filepath.Join(root, string(proc)), unwrapPurposes(proc))
		if err != nil {
			t.Fatalf("%s: %v", proc, err)
		}
		return k
	}
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		if load(proc).CanWrap(stcrypto.PurposeChannelSecret) {
			t.Fatalf("%s：v1 还没有 channel_secret", proc)
		}
	}
	old, err := stcrypto.NewEnvelope(load(app.ProcAPI)).SealFor(ctx, stcrypto.PurposeTOTPSecret, []byte("totp"), "staff:1")
	if err != nil {
		t.Fatal(err)
	}
	out := run("add-purpose")
	if !strings.Contains(out, "channel_secret") || strings.Contains(out, "PRIVATE") {
		t.Fatalf("add-purpose 输出: %s", out)
	}
	if again := run("add-purpose"); !strings.Contains(again, "不需要补") {
		t.Fatalf("重复执行应无事可做: %s", again)
	}
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker} {
		k := load(proc)
		if k.CurrentVersion() != "v1" || !k.CanUnwrap(stcrypto.PurposeChannelSecret) {
			t.Fatalf("%s 应能解 channel_secret 且仍是 v1", proc)
		}
		env := stcrypto.NewEnvelope(k)
		s, err := env.SealFor(ctx, stcrypto.PurposeChannelSecret, []byte("ak"), "channel_secret:sms:access_key_secret")
		if err != nil {
			t.Fatal(err)
		}
		if pt, err := env.OpenFor(ctx, stcrypto.PurposeChannelSecret, s, "channel_secret:sms:access_key_secret"); err != nil || string(pt) != "ak" {
			t.Fatalf("%s 解 channel_secret: %v", proc, err)
		}
	}
	if pt, err := stcrypto.NewEnvelope(load(app.ProcAPI)).OpenFor(ctx, stcrypto.PurposeTOTPSecret, old, "staff:1"); err != nil || string(pt) != "totp" {
		t.Fatalf("旧数据应照样解得开: %v", err)
	}
	p := load(app.ProcProbe)
	if p.CanUnwrap(stcrypto.PurposeChannelSecret) || !p.CanWrap(stcrypto.PurposeChannelSecret) {
		t.Fatal("probe 能加密 channel_secret、不能解")
	}
	if _, err := os.Stat(filepath.Join(root, "probe", "v1", "channel_secret.key")); err == nil {
		t.Fatal("probe 的目录不该有 channel_secret 私钥")
	}
}
