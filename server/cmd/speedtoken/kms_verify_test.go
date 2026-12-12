package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	stcrypto "speedtoken/server/internal/platform/crypto"
)

// kms-verify 用离线密钥环副本解开样例密文（Pack 一列 / 三列两种输入），只打印用途与版本，不打印明文；
// 用另一套密钥环（同名 v1）解不开时报错。
func TestKMSVerifyCommand(t *testing.T) {
	ctx := context.Background()
	master := filepath.Join(t.TempDir(), "keyring")
	if _, _, err := stcrypto.GenerateKeyring(master, stcrypto.KeygenOptions{Init: true}); err != nil {
		t.Fatal(err)
	}
	k, err := stcrypto.LoadKeyring(master, stcrypto.KnownPurposes)
	if err != nil {
		t.Fatal(err)
	}
	env := stcrypto.NewEnvelope(k)
	const secret = "plain-secret-must-not-print"
	chSealed, err := env.SealFor(ctx, stcrypto.PurposeChannelSecret, []byte(secret), "channel_secret:sms:access_key_secret")
	if err != nil {
		t.Fatal(err)
	}
	ukSealed, err := env.SealFor(ctx, stcrypto.PurposeEngineUserKey, []byte(secret), "engine_user_key:usr_x")
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString
	input := strings.Join([]string{
		"# 注释行与空行跳过",
		"",
		"channel_secret\tchannel_secret:sms:access_key_secret\t" + b64(chSealed.Pack()),
		"engine_user_key\t-\t" + b64(ukSealed.Ciphertext) + "\t" + b64(ukSealed.WrappedDEK) + "\t" + ukSealed.KEKVersion,
	}, "\n")
	var out, errb bytes.Buffer
	if err := kmsVerify([]string{"--dir", master}, strings.NewReader(input), &out, &errb); err != nil {
		t.Fatalf("应通过: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "解开数据密钥与正文") || !strings.Contains(out.String(), "全部 2 条") {
		t.Fatalf("输出: %s", out.String())
	}
	if strings.Contains(out.String()+errb.String(), secret) {
		t.Fatal("不应打印明文")
	}

	// AAD 不对：数据密钥能解开，正文解不开
	out.Reset()
	bad := "channel_secret\tchannel_secret:sms:other\t" + b64(chSealed.Pack())
	if err := kmsVerify([]string{"--dir", master}, strings.NewReader(bad), &out, &errb); err == nil || !strings.Contains(out.String(), "正文解不开") {
		t.Fatalf("AAD 不对应失败: %v %s", err, out.String())
	}

	// 另一套同名 v1 的密钥环（例如误用 generate --init 新生成的）：数据密钥解不开
	other := filepath.Join(t.TempDir(), "keyring")
	if _, _, err := stcrypto.GenerateKeyring(other, stcrypto.KeygenOptions{Init: true}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := kmsVerify([]string{"--dir", other}, strings.NewReader(input), &out, &errb); err == nil || !strings.Contains(out.String(), "数据密钥解不开") {
		t.Fatalf("另一套密钥环应失败: %v %s", err, out.String())
	}

	// 没有样例、格式不对、缺 --dir
	if err := kmsVerify([]string{"--dir", master}, strings.NewReader("\n# 只有注释\n"), &out, &errb); err == nil || !strings.Contains(err.Error(), "没有样例") {
		t.Fatalf("空输入应失败: %v", err)
	}
	out.Reset()
	if err := kmsVerify([]string{"--dir", master}, strings.NewReader("channel_secret\tonly-two"), &out, &errb); err == nil || !strings.Contains(out.String(), "格式不对") {
		t.Fatalf("格式不对应失败: %v %s", err, out.String())
	}
	if err := kmsVerify(nil, strings.NewReader(input), &out, &errb); err == nil || !strings.Contains(err.Error(), "--dir") {
		t.Fatalf("缺 --dir 应失败: %v", err)
	}
}
