package crypto

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldMaster 模拟线上 v1（上线时只有 7 个用途，没有 channel_secret）：生成后去掉 channel_secret 的公钥与私钥。
func oldMaster(t *testing.T) string {
	t.Helper()
	dir := genMaster(t)
	pub := filepath.Join(dir, KeyringPubFile)
	b, err := os.ReadFile(pub)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.Contains(l, " "+string(PurposeChannelSecret)+" ") {
			keep = append(keep, l)
		}
	}
	_ = os.Chmod(pub, 0o600)
	if err := os.WriteFile(pub, []byte(strings.Join(keep, "\n")), 0o400); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(pub, 0o400)
	rm(t, filepath.Join(dir, "v1", string(PurposeChannelSecret)+".key"))
	return dir
}

var testAPIUnwrapD78 = append(append([]Purpose{}, testAPIUnwrap...), PurposeChannelSecret)

// 线上的 7 用途密钥环在新代码下照常启动（channel_secret 可暂缺，只是加密它时报错）；
// add-purpose 在当前版本补上后，已有密钥不动，旧密文照样解得开，新用途可加解密。
func TestKeyringAddPurposeUpgradesLiveV1(t *testing.T) {
	ctx := context.Background()
	master := oldMaster(t)
	api := layoutFor(t, master, testAPIUnwrapD78)
	k, err := LoadKeyring(api, testAPIUnwrapD78)
	if err != nil {
		t.Fatalf("7 用途的线上密钥环应能加载: %v", err)
	}
	if k.CanWrap(PurposeChannelSecret) {
		t.Fatal("还没补用途时不能加密 channel_secret")
	}
	env := NewEnvelope(k)
	old, err := env.SealFor(ctx, PurposeTOTPSecret, []byte("totp-old"), "staff:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.SealFor(ctx, PurposeChannelSecret, []byte("x"), "channel_secret:sms:a"); err == nil || !strings.Contains(err.Error(), "不能加密用途") {
		t.Fatalf("缺用途时加密应报「不能加密用途」（chancfg 据此提示运维 add-purpose）: %v", err)
	}
	before, _ := os.ReadFile(filepath.Join(master, "v1", string(PurposeTOTPSecret)+".key"))

	added, files, err := AddKeyringPurposes(master)
	if err != nil || len(added) != 1 || added[0] != PurposeChannelSecret || len(files) != 1 {
		t.Fatalf("应补上 channel_secret: %v %v %v", added, files, err)
	}
	if fi, err := os.Stat(files[0]); err != nil || fi.Mode().Perm() != 0o400 {
		t.Fatalf("新私钥权限应为 0400: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(master, "v1", string(PurposeTOTPSecret)+".key"))
	if string(before) != string(after) {
		t.Fatal("已有私钥不能变")
	}
	if again, _, err := AddKeyringPurposes(master); err != nil || len(again) != 0 {
		t.Fatalf("重复执行应无事可做: %v %v", again, err)
	}
	// 重新分发后：api 有 channel_secret 私钥、能加解密；旧密文照样解得开；current 不变
	api2 := layoutFor(t, master, testAPIUnwrapD78)
	k2, err := LoadKeyring(api2, testAPIUnwrapD78)
	if err != nil || k2.CurrentVersion() != "v1" {
		t.Fatalf("补完后加载: %v", err)
	}
	env2 := NewEnvelope(k2)
	if pt, err := env2.OpenFor(ctx, PurposeTOTPSecret, old, "staff:1"); err != nil || string(pt) != "totp-old" {
		t.Fatalf("旧密文应照样解得开: %v", err)
	}
	s, err := env2.SealFor(ctx, PurposeChannelSecret, []byte("ak-secret"), "channel_secret:sms:access_key_secret")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := env2.OpenFor(ctx, PurposeChannelSecret, s, "channel_secret:sms:access_key_secret"); err != nil || string(pt) != "ak-secret" {
		t.Fatalf("channel_secret 加解密: %v", err)
	}
	// probe 的目录不该有 channel_secret 私钥：多了就拒绝启动
	probeUnwrap := testBackendUnwrap
	probe := layoutFor(t, master, probeUnwrap)
	if _, err := LoadKeyring(probe, probeUnwrap); err != nil {
		t.Fatalf("probe 照旧加载: %v", err)
	}
	wrong := layoutFor(t, master, append(append([]Purpose{}, probeUnwrap...), PurposeChannelSecret))
	loadErr(t, wrong, probeUnwrap, "channel_secret")
}

func TestKeyringAddPurposeGuards(t *testing.T) {
	master := oldMaster(t)
	// 有暂存版本时拒绝（先 promote）
	if _, _, err := GenerateKeyring(master, KeygenOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddKeyringPurposes(master); err == nil || !strings.Contains(err.Error(), "暂存") {
		t.Fatalf("有暂存版本时应拒绝: %v", err)
	}
	// 新生成的版本包含全部用途；promote 后无需补
	if _, err := PromoteKeyring(master, "v2"); err != nil {
		t.Fatal(err)
	}
	if added, _, err := AddKeyringPurposes(master); err != nil || len(added) != 0 {
		t.Fatalf("v2 已有全部用途: %v %v", added, err)
	}
	// 残留的同名私钥文件：不覆盖
	m2 := oldMaster(t)
	vdir := filepath.Join(m2, "v1")
	_ = os.Chmod(vdir, 0o700)
	if err := os.WriteFile(filepath.Join(vdir, string(PurposeChannelSecret)+".key"), []byte("junk\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddKeyringPurposes(m2); err == nil || !strings.Contains(err.Error(), "残留") {
		t.Fatalf("残留文件应拒绝: %v", err)
	}
	// 没有密钥环
	if _, _, err := AddKeyringPurposes(t.TempDir()); err == nil {
		t.Fatal("没有密钥环应拒绝")
	}
}
