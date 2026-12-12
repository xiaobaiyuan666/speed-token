package crypto

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 与 cmd/speedtoken 的 unwrapPurposes 同口径（这里不能引用 main 包）：api 三个，worker / probe 去掉 content_hit。
var (
	testAPIUnwrap     = []Purpose{PurposeEngineUserKey, PurposeTOTPSecret, PurposeContentHit}
	testBackendUnwrap = []Purpose{PurposeUpstreamKey, PurposeEngineUserKey, PurposeTOTPSecret, PurposeIDNo, PurposeAccountNo, PurposeVerifyQuestion}
)

// layoutFor 模仿 deploy/prod/scripts/kms-keyring.sh layout：从完整密钥环复制公钥环与 allowed 用途的私钥（全部版本）。
func layoutFor(t *testing.T, master string, allowed []Purpose) string {
	t.Helper()
	dst := t.TempDir()
	if err := os.Chmod(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile := func(src, dst string) {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(filepath.Join(master, KeyringPubFile), filepath.Join(dst, KeyringPubFile))
	entries, err := os.ReadDir(master)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := os.Mkdir(filepath.Join(dst, e.Name()), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, p := range allowed {
			src := filepath.Join(master, e.Name(), string(p)+".key")
			if _, err := os.Stat(src); err == nil {
				copyFile(src, filepath.Join(dst, e.Name(), string(p)+".key"))
			}
		}
	}
	return dst
}

func genMaster(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "keyring")
	ver, files, err := GenerateKeyring(dir, KeygenOptions{Init: true})
	if err != nil {
		t.Fatal(err)
	}
	if ver != "v1" || len(files) != len(KnownPurposes) {
		t.Fatalf("首版应为 v1、%d 个私钥: %s %v", len(KnownPurposes), ver, files)
	}
	for _, f := range append(files, filepath.Join(dir, KeyringPubFile)) {
		fi, err := os.Stat(f)
		if err != nil || fi.Mode().Perm() != 0o400 {
			t.Fatalf("%s 权限应为 0400: %v %v", f, fi.Mode(), err)
		}
	}
	return dir
}

func loadErr(t *testing.T, dir string, unwrap []Purpose, want ...string) {
	t.Helper()
	k, err := LoadKeyring(dir, unwrap)
	if err == nil {
		t.Fatalf("应拒绝加载（%v），实际成功: %v", want, k.UnwrapPurposes())
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("错误里应有 %q:\n%v", w, err)
		}
	}
}

func TestKeyringGoodRoundTrip(t *testing.T) {
	ctx := context.Background()
	master := genMaster(t)
	api, err := LoadKeyring(layoutFor(t, master, testAPIUnwrap), testAPIUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := LoadKeyring(layoutFor(t, master, testBackendUnwrap), testBackendUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	if api.CurrentVersion() != "v1" || api.full() || !api.CanUnwrap(PurposeContentHit) || api.CanUnwrap(PurposeUpstreamKey) {
		t.Fatalf("api 受限视图不对: %v", api.UnwrapPurposes())
	}
	if worker.CanUnwrap(PurposeContentHit) || !worker.CanUnwrap(PurposeUpstreamKey) {
		t.Fatalf("worker 受限视图不对: %v", worker.UnwrapPurposes())
	}
	eAPI, eWorker := NewScoped(api, testAPIUnwrap...), NewEnvelope(worker)

	// api 加密的上游 Key：worker 能解，api 自己解不开（没有私钥，不只是 Scoped 拦下）
	up, err := eAPI.SealFor(ctx, PurposeUpstreamKey, []byte("sk-up"), "asset:1")
	if err != nil {
		t.Fatal(err)
	}
	if up.KEKVersion != "v1" || up.WrappedDEK[0] != wrapV2 {
		t.Fatalf("包裹格式应与 LocalKMS 受限视图相同: ver=%s first=%d", up.KEKVersion, up.WrappedDEK[0])
	}
	if pt, err := eWorker.OpenFor(ctx, PurposeUpstreamKey, up, "asset:1"); err != nil || string(pt) != "sk-up" {
		t.Fatalf("worker 解上游 Key: %q %v", pt, err)
	}
	if _, err := NewEnvelope(api).OpenFor(ctx, PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatalf("api 绕过 Scoped 也不应能解上游 Key: %v", err)
	}
	// worker 加密的命中正文：api 能解，worker 解不开
	hit, err := eWorker.SealFor(ctx, PurposeContentHit, []byte("body"), "content_hit:1")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := eAPI.OpenFor(ctx, PurposeContentHit, hit, "content_hit:1"); err != nil || string(pt) != "body" {
		t.Fatalf("api 解命中正文: %v", err)
	}
	if _, err := eWorker.OpenFor(ctx, PurposeContentHit, hit, "content_hit:1"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatalf("worker 不应能解命中正文: %v", err)
	}
	// 不带用途的旧接口不在密钥环里（与云 KMS 一致：生产代码只用 SealFor）
	if _, err := eWorker.Seal(ctx, []byte("x"), "row:1"); err == nil {
		t.Fatal("本地密钥环不应支持不带用途的 Seal")
	}
	// 用途挪用：把上游 Key 的密文当作引擎 Key 解，标签不匹配
	if _, err := eAPI.OpenFor(ctx, PurposeEngineUserKey, up, "asset:1"); err == nil {
		t.Fatal("用途不同不应解开")
	}
}

func TestKeyringRotation(t *testing.T) {
	ctx := context.Background()
	master := genMaster(t)
	w1, err := LoadKeyring(layoutFor(t, master, testBackendUnwrap), testBackendUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	old, err := NewEnvelope(w1).SealFor(ctx, PurposeIDNo, []byte("110101"), "kyc:1")
	if err != nil {
		t.Fatal(err)
	}
	// 已存在的版本不覆盖；自动递增出 v2（只暂存：current 仍是 v1）
	if _, _, err := GenerateKeyring(master, KeygenOptions{Version: "v1"}); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("重复版本应拒绝: %v", err)
	}
	if _, _, err := GenerateKeyring(master, KeygenOptions{Init: true}); err == nil || !strings.Contains(err.Error(), "--init") {
		t.Fatalf("已有密钥环时 --init 应拒绝: %v", err)
	}
	if ver, _, err := GenerateKeyring(master, KeygenOptions{}); err != nil || ver != "v2" {
		t.Fatalf("轮换应生成 v2: %s %v", ver, err)
	}
	staged, err := LoadKeyring(layoutFor(t, master, testBackendUnwrap), testBackendUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	if staged.CurrentVersion() != "v1" {
		t.Fatalf("暂存后仍应按 v1 加密: %s", staged.CurrentVersion())
	}
	if _, _, err := GenerateKeyring(master, KeygenOptions{}); err == nil || !strings.Contains(err.Error(), "暂存") {
		t.Fatalf("有暂存未启用的版本时应拒绝再生成: %v", err)
	}
	// 暂存期间（任何进程先重启）写的数据仍按 v1，没重建的 w1 照样能解
	mid, err := NewEnvelope(staged).SealFor(ctx, PurposeIDNo, []byte("110100"), "kyc:0")
	if err != nil || mid.KEKVersion != "v1" {
		t.Fatalf("暂存期间应按 v1 加密: %v %v", mid.KEKVersion, err)
	}
	if pt, err := NewEnvelope(w1).OpenFor(ctx, PurposeIDNo, mid, "kyc:0"); err != nil || string(pt) != "110100" {
		t.Fatalf("没重建的进程应能解暂存期间的数据: %v", err)
	}
	if _, err := PromoteKeyring(master, "v9"); err == nil {
		t.Fatal("promote 不存在的版本应拒绝")
	}
	if prev, err := PromoteKeyring(master, "v2"); err != nil || prev != "v1" {
		t.Fatalf("promote v2: %s %v", prev, err)
	}
	if _, err := PromoteKeyring(master, "v2"); err == nil {
		t.Fatal("已经是当前版本应拒绝")
	}
	w2, err := LoadKeyring(layoutFor(t, master, testBackendUnwrap), testBackendUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	if w2.CurrentVersion() != "v2" {
		t.Fatalf("当前版本应为 v2: %s", w2.CurrentVersion())
	}
	e2 := NewEnvelope(w2)
	if pt, err := e2.OpenFor(ctx, PurposeIDNo, old, "kyc:1"); err != nil || string(pt) != "110101" {
		t.Fatalf("新版本密钥环应能解旧版本数据: %v", err)
	}
	nw, err := e2.SealFor(ctx, PurposeIDNo, []byte("110102"), "kyc:2")
	if err != nil || nw.KEKVersion != "v2" {
		t.Fatalf("新数据应按 v2 加密: %v %v", nw.KEKVersion, err)
	}
	// Rewrap 把旧数据迁到 v2，正文不变
	re, err := e2.Rewrap(ctx, old)
	if err != nil || re.KEKVersion != "v2" {
		t.Fatalf("Rewrap 应迁到 v2: %v %v", re.KEKVersion, err)
	}
	if pt, err := e2.OpenFor(ctx, PurposeIDNo, re, "kyc:1"); err != nil || string(pt) != "110101" {
		t.Fatalf("迁移后解密: %v", err)
	}
	// 旧版本密钥环（只有 v1）解不开 v2 的新数据
	if _, err := NewEnvelope(w1).OpenFor(ctx, PurposeIDNo, nw, "kyc:2"); err == nil {
		t.Fatal("只有 v1 的密钥环不应解开 v2 数据")
	}
	// 显式版本号也行；不合法的拒绝
	if ver, _, err := GenerateKeyring(master, KeygenOptions{Version: "2027-q1"}); err != nil || ver != "2027-q1" {
		t.Fatalf("显式版本号: %s %v", ver, err)
	}
	if _, err := PromoteKeyring(master, "2027-q1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GenerateKeyring(master, KeygenOptions{}); err == nil || !strings.Contains(err.Error(), "--version") {
		t.Fatalf("当前版本不是 vN 时应要求 --version: %v", err)
	}
	for _, bad := range []string{"../x", "v|1", "v:1", ".hidden", strings.Repeat("v", 33)} {
		if _, _, err := GenerateKeyring(master, KeygenOptions{Version: bad}); err == nil {
			t.Fatalf("版本号 %q 应拒绝", bad)
		}
	}
	// 旧版本缺私钥：拒绝启动（v1 的数据会解不开）
	dir := layoutFor(t, master, testAPIUnwrap)
	rm(t, filepath.Join(dir, "v1", "totp_secret.key"))
	loadErr(t, dir, testAPIUnwrap, "缺少私钥", filepath.Join("v1", "totp_secret.key"))
}

func rm(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
}

// 生成失败不留半成品；目录权限过宽、版本目录已存在一律拒绝；首次必须 --init。
func TestGenerateKeyringGuards(t *testing.T) {
	base := t.TempDir()
	if _, _, err := GenerateKeyring(filepath.Join(base, "none"), KeygenOptions{}); err == nil || !strings.Contains(err.Error(), "--init") {
		t.Fatalf("没有密钥环又不带 Init 应拒绝: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "none")); err == nil {
		t.Fatal("拒绝时不应建目录")
	}
	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GenerateKeyring(loose, KeygenOptions{Init: true}); err == nil || !strings.Contains(err.Error(), "过宽") {
		t.Fatalf("目录 0755 应拒绝: %v", err)
	}
	nonEmpty := filepath.Join(base, "nonempty")
	if err := os.MkdirAll(filepath.Join(nonEmpty, "v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GenerateKeyring(nonEmpty, KeygenOptions{Init: true}); err == nil || !strings.Contains(err.Error(), "不是空目录") {
		t.Fatalf("没有公钥环的非空目录应拒绝: %v", err)
	}
	master := genMaster(t)
	// 退役后没移走的 v2/：不覆盖，也不留临时目录
	if err := os.Mkdir(filepath.Join(master, "v2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GenerateKeyring(master, KeygenOptions{}); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("版本目录已存在应拒绝: %v", err)
	}
	ents, _ := os.ReadDir(master)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("不应留下临时目录 %s", e.Name())
		}
	}
	if err := os.Remove(filepath.Join(master, "v2")); err != nil {
		t.Fatal(err)
	}
	if ver, _, err := GenerateKeyring(master, KeygenOptions{}); err != nil || ver != "v2" {
		t.Fatalf("清掉残留后应能生成 v2: %s %v", ver, err)
	}
	ents, _ = os.ReadDir(master)
	if len(ents) != 3 {
		t.Fatalf("应只有 keyring.pub、v1、v2: %v", ents)
	}
}

func TestKeyringRejects(t *testing.T) {
	master := genMaster(t)

	// 缺目录、缺公钥环
	loadErr(t, filepath.Join(t.TempDir(), "none"), testAPIUnwrap, "缺少")
	empty := t.TempDir()
	loadErr(t, empty, testAPIUnwrap, "缺少", KeyringPubFile)

	// 缺需要的私钥
	dir := layoutFor(t, master, testAPIUnwrap)
	rm(t, filepath.Join(dir, "v1", "content_hit.key"))
	loadErr(t, dir, testAPIUnwrap, "缺少私钥", "content_hit.key")

	// 多了不该有的私钥（最小权限强制）：api 目录里放了 upstream_key
	dir = layoutFor(t, master, append(append([]Purpose{}, testAPIUnwrap...), PurposeUpstreamKey))
	loadErr(t, dir, testAPIUnwrap, "不该持有", "upstream_key.key")
	// worker 拿到 content_hit 同样拒绝
	dir = layoutFor(t, master, KnownPurposes)
	loadErr(t, dir, testBackendUnwrap, "不该持有", "content_hit.key")

	// 私钥权限过宽（组可读）
	dir = layoutFor(t, master, testAPIUnwrap)
	if err := os.Chmod(filepath.Join(dir, "v1", "totp_secret.key"), 0o440); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, "权限", "totp_secret.key", "组或其他用户可读")
	// 公钥环可被组写、目录可被其他用户写
	dir = layoutFor(t, master, testAPIUnwrap)
	if err := os.Chmod(filepath.Join(dir, KeyringPubFile), 0o420); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, KeyringPubFile, "可写")
	dir = layoutFor(t, master, testAPIUnwrap)
	if err := os.Chmod(filepath.Join(dir, "v1"), 0o707); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, "v1", "可写")

	// 用途放错文件：把 totp_secret 的私钥写成 engine_user_key.key（与公钥环对不上）
	dir = layoutFor(t, master, testAPIUnwrap)
	b, _ := os.ReadFile(filepath.Join(master, "v1", "totp_secret.key"))
	p := filepath.Join(dir, "v1", "engine_user_key.key")
	_ = os.Chmod(p, 0o600)
	if err := os.WriteFile(p, b, 0o400); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, "对不上", "engine_user_key.key")

	// 不认识的用途文件、多余的文件与目录
	dir = layoutFor(t, master, testAPIUnwrap)
	if err := os.WriteFile(filepath.Join(dir, "v1", "id_card.key"), b, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "v9"), 0o700); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, "不认识的文件", "id_card.key", "多余的", "README", "v9")

	// 私钥内容不对：报文件名，不回显内容
	dir = layoutFor(t, master, testAPIUnwrap)
	p = filepath.Join(dir, "v1", "totp_secret.key")
	_ = os.Chmod(p, 0o600)
	if err := os.WriteFile(p, []byte("not-a-key-SECRETVALUE\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	_, err := LoadKeyring(dir, testAPIUnwrap)
	if err == nil || !strings.Contains(err.Error(), "totp_secret.key") || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Fatalf("应报文件名且不回显内容: %v", err)
	}

	// 符号链接不认
	dir = layoutFor(t, master, testAPIUnwrap)
	p = filepath.Join(dir, "v1", "totp_secret.key")
	rm(t, p)
	if err := os.Symlink(filepath.Join(master, "v1", "totp_secret.key"), p); err != nil {
		t.Fatal(err)
	}
	loadErr(t, dir, testAPIUnwrap, "符号链接")

	// 公钥环缺当前版本某个用途 / 不认识的用途 / 缺 format
	for name, body := range map[string]string{
		"缺这些用途":     "format " + KeyringFormat + "\ncurrent v1\nv1 upstream_key " + base64.StdEncoding.EncodeToString(make([]byte, 32)) + "\n",
		"不认识的用途":    "format " + KeyringFormat + "\ncurrent v1\nv1 foo " + base64.StdEncoding.EncodeToString(make([]byte, 32)) + "\n",
		"缺少 format": "current v1\n",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, KeyringPubFile), []byte(body), 0o400); err != nil {
			t.Fatal(err)
		}
		loadErr(t, dir, testAPIUnwrap, name)
	}

	// 不支持的解包用途（不带用途的旧接口）
	loadErr(t, layoutFor(t, master, testAPIUnwrap), append([]Purpose{purposeUnscoped}, testAPIUnwrap...), "不能用本地密钥环解包")
}

// 与开发环境 LocalKMS 受限视图的格式兼容：把开发主密钥派生出的 KEK 写成密钥环，两边的密文互相解得开
// （说明 LoadKeyring 构造的就是同一种受限视图，Envelope.RewrapFor 等迁移工具对两者通用）。
func TestKeyringCompatWithDevLocalKMS(t *testing.T) {
	ctx := context.Background()
	dev, err := NewLocalKMS("v1", GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	kr := &keyringPub{current: "v1", versions: map[string]map[Purpose]*ecdh.PublicKey{"v1": {}}, order: []string{"v1"}}
	for _, p := range KnownPurposes {
		priv, err := dev.derivePriv("v1", p)
		if err != nil {
			t.Fatal(err)
		}
		kr.versions["v1"][p] = priv.PublicKey()
		if slicesContains(testBackendUnwrap, p) {
			if err := os.WriteFile(filepath.Join(dir, "v1", string(p)+".key"), []byte(base64.StdEncoding.EncodeToString(priv.Bytes())+"\n"), 0o400); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, KeyringPubFile), kr.encode(), 0o400); err != nil {
		t.Fatal(err)
	}
	ring, err := LoadKeyring(dir, testBackendUnwrap)
	if err != nil {
		t.Fatal(err)
	}
	devView := dev.Restrict(testBackendUnwrap...)
	a, err := NewEnvelope(devView).SealFor(ctx, PurposeAccountNo, []byte("6222"), "payout:1")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := NewEnvelope(ring).OpenFor(ctx, PurposeAccountNo, a, "payout:1"); err != nil || string(pt) != "6222" {
		t.Fatalf("密钥环应能解开发受限视图的密文: %v", err)
	}
	b, err := NewEnvelope(ring).SealFor(ctx, PurposeUpstreamKey, []byte("sk"), "asset:9")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := NewEnvelope(dev).OpenFor(ctx, PurposeUpstreamKey, b, "asset:9"); err != nil || string(pt) != "sk" {
		t.Fatalf("开发完整 KMS 应能解密钥环的密文: %v", err)
	}
	// RewrapFor 在密钥环上照常工作（迁移工具通用）
	if _, err := NewEnvelope(ring).RewrapFor(ctx, PurposeAccountNo, a); err != nil {
		t.Fatal(err)
	}
}

func slicesContains(ps []Purpose, p Purpose) bool {
	for _, x := range ps {
		if x == p {
			return true
		}
	}
	return false
}
