package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/sealbox"
)

func TestApplyCryptoAPIIsRestricted(t *testing.T) {
	ctx := context.Background()
	key := crypto.GenerateKeyB64()
	workerKMS, _ := crypto.NewLocalKMS("v1", key, "")
	worker := crypto.NewEnvelope(workerKMS)
	up, _ := worker.SealFor(ctx, crypto.PurposeUpstreamKey, []byte("sk-up"), "asset:1")
	ek, _ := worker.SealFor(ctx, crypto.PurposeEngineUserKey, []byte("sk-st"), "engine_user_key:usr_1")
	totp, _ := worker.SealFor(ctx, crypto.PurposeTOTPSecret, []byte("totp"), "staff_totp:stf_1")
	hit, _ := worker.SealFor(ctx, crypto.PurposeContentHit, []byte("body"), "content_hit:csh_1")

	apiKMS, _ := crypto.NewLocalKMS("v1", key, "")
	d := &app.Deps{}
	applyCrypto(d, apiKMS, app.ProcAPI)
	if d.Decrypter != nil {
		t.Fatal("api 不应有 Decrypter")
	}
	if apiKMS.CanUnwrap(crypto.PurposeUpstreamKey) || apiKMS.CanUnwrap(crypto.PurposeEngineUserKey) {
		t.Fatal("api 的完整 KMS 应已被清零")
	}
	if _, err := d.Opener.OpenFor(ctx, crypto.PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, crypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 不应能解上游 Key: %v", err)
	}
	if pt, err := d.Opener.OpenFor(ctx, crypto.PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-st" {
		t.Fatalf("api 应能解引擎 Key: %v", err)
	}
	if pt, err := d.Opener.OpenFor(ctx, crypto.PurposeTOTPSecret, totp, "staff_totp:stf_1"); err != nil || string(pt) != "totp" {
		t.Fatalf("api 应能解 TOTP: %v", err)
	}
	if pt, err := d.Opener.OpenFor(ctx, crypto.PurposeContentHit, hit, "content_hit:csh_1"); err != nil || string(pt) != "body" {
		t.Fatalf("api 应能解内容安全命中正文（00 D74 第 11 条）: %v", err)
	}
	// api 加密的上游 Key worker 能解
	s, err := d.Encrypter.SealFor(ctx, crypto.PurposeUpstreamKey, []byte("sk-up-2"), "asset:2")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := worker.OpenFor(ctx, crypto.PurposeUpstreamKey, s, "asset:2"); err != nil || string(pt) != "sk-up-2" {
		t.Fatal(err)
	}

	for _, proc := range []app.Process{app.ProcWorker, app.ProcProbe} {
		k, _ := crypto.NewLocalKMS("v1", key, "")
		dd := &app.Deps{}
		applyCrypto(dd, k, proc)
		if dd.Decrypter == nil {
			t.Fatalf("%s 应有 Decrypter", proc)
		}
		if pt, err := dd.Opener.OpenFor(ctx, crypto.PurposeUpstreamKey, up, "asset:1"); err != nil || string(pt) != "sk-up" {
			t.Fatalf("%s 应能解上游 Key: %v", proc, err)
		}
		// 命中正文只在 api 解：worker、probe 能加密、不能解
		if _, err := dd.Opener.OpenFor(ctx, crypto.PurposeContentHit, hit, "content_hit:csh_1"); !errors.Is(err, crypto.ErrDecryptNotPermitted) {
			t.Fatalf("%s 不应能解命中正文: %v", proc, err)
		}
		if _, err := dd.Encrypter.SealFor(ctx, crypto.PurposeContentHit, []byte("b"), "content_hit:csh_2"); err != nil {
			t.Fatalf("%s 应能加密命中正文: %v", proc, err)
		}
	}
}

func TestScrubSecrets(t *testing.T) {
	vars := []string{"ST_MASTER_KEY", "ST_MASTER_KEY_PREVIOUS", "ST_HASH_PEPPER", "ST_ENGINE_MASTER_KEY", "ST_ENGINE_SPENDLOG_DSN", "ST_VERIFY_INTERNAL_KEY"}
	for _, tc := range []struct {
		proc                app.Process
		master, dsn, verify bool // 期望保留
	}{
		{app.ProcAPI, false, false, false},
		{app.ProcWorker, true, true, false},
		{app.ProcProbe, false, false, true},
	} {
		for _, v := range vars {
			t.Setenv(v, "x")
		}
		cfg := &config.Config{MasterKey: "m", MasterKeyPrevious: "p", HashPepper: "h", EngineMasterKey: "em",
			EngineSpendLogDSN: "dsn", VerifyInternalKey: "vk"}
		scrubSecrets(cfg, tc.proc)
		if cfg.MasterKey != "" || cfg.MasterKeyPrevious != "" || cfg.HashPepper != "" {
			t.Fatalf("%s: 主密钥 / pepper 未清空", tc.proc)
		}
		if (cfg.EngineMasterKey != "") != tc.master || (cfg.EngineSpendLogDSN != "") != tc.dsn || (cfg.VerifyInternalKey != "") != tc.verify {
			t.Fatalf("%s: 清理结果不对 %+v", tc.proc, cfg)
		}
		for _, v := range []string{"ST_MASTER_KEY", "ST_MASTER_KEY_PREVIOUS", "ST_HASH_PEPPER"} {
			if _, ok := os.LookupEnv(v); ok {
				t.Fatalf("%s: 环境变量 %s 未清除", tc.proc, v)
			}
		}
		if _, ok := os.LookupEnv("ST_ENGINE_SPENDLOG_DSN"); ok != tc.dsn {
			t.Fatalf("%s: ST_ENGINE_SPENDLOG_DSN 保留情况不对", tc.proc)
		}
		if _, ok := os.LookupEnv("ST_VERIFY_INTERNAL_KEY"); ok != tc.verify {
			t.Fatalf("%s: ST_VERIFY_INTERNAL_KEY 保留情况不对", tc.proc)
		}
	}
}

// egress 封装私钥只留给 egress：其他进程 scrubSecrets 后环境变量里没有它。
func TestScrubSecretsSealKeys(t *testing.T) {
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe, procEgress} {
		t.Setenv("ST_EGRESS_SEAL_KEYS", "k:x")
		t.Setenv("ST_EGRESS_SEAL_KEYS_FILE", "/run/secrets/x")
		t.Setenv("ST_MASTER_KEY", "m")
		scrubSecrets(&config.Config{}, proc)
		_, keys := os.LookupEnv("ST_EGRESS_SEAL_KEYS")
		_, file := os.LookupEnv("ST_EGRESS_SEAL_KEYS_FILE")
		if keys != (proc == procEgress) || file != (proc == procEgress) {
			t.Fatalf("%s: 封装私钥保留情况不对 keys=%v file=%v", proc, keys, file)
		}
		if _, ok := os.LookupEnv("ST_MASTER_KEY"); ok {
			t.Fatalf("%s: 主密钥未清", proc)
		}
	}
}

func TestSealboxKeygen(t *testing.T) {
	var b strings.Builder
	if err := sealboxKeygen(&b, "", time.Date(2026, 11, 12, 8, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	vals := map[string]string{}
	for _, line := range strings.Split(b.String(), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			vals[k] = v
		}
	}
	kr, err := sealbox.ParseKeyring(vals["ST_EGRESS_SEAL_KEYS"])
	if err != nil {
		t.Fatal(err)
	}
	pub, err := sealbox.ParsePublicKey(vals["ST_EGRESS_SEAL_PUBLIC"])
	if err != nil || pub.Kid != "e202611120830" || kr.Current().String() != pub.String() {
		t.Fatalf("公私钥不配对或 kid 不对：%v %s", err, b.String())
	}
	if err := sealboxKeygen(&b, "坏 kid", time.Now()); err == nil {
		t.Fatal("非法 kid 应报错")
	}
}

func TestReadPassword(t *testing.T) {
	var prompt strings.Builder
	// 管道：读第一行，去掉换行
	if pw, err := readPassword(strings.NewReader("Abcdef12345\r\nignored\n"), false, nil, &prompt); err != nil || pw != "Abcdef12345" {
		t.Fatalf("pipe: %q %v", pw, err)
	}
	if _, err := readPassword(strings.NewReader("\n"), false, nil, &prompt); err == nil {
		t.Fatal("empty pipe should fail")
	}
	if prompt.Len() != 0 {
		t.Fatal("pipe mode must not prompt")
	}
	// 终端：读两遍（不回显由 readNoEcho 负责），不一致报错
	seq := func(vals ...string) func() ([]byte, error) {
		i := 0
		return func() ([]byte, error) { i++; return []byte(vals[i-1]), nil }
	}
	if pw, err := readPassword(nil, true, seq("Abcdef12345", "Abcdef12345"), &prompt); err != nil || pw != "Abcdef12345" {
		t.Fatalf("tty: %q %v", pw, err)
	}
	if _, err := readPassword(nil, true, seq("Abcdef12345", "Abcdef12346"), &prompt); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("tty mismatch: %v", err)
	}
	if strings.Contains(prompt.String(), "Abcdef") {
		t.Fatal("password echoed into prompt output")
	}
}

func TestInitCommandsArgs(t *testing.T) {
	ctx := context.Background()
	prod := &config.Config{Env: "prod"}
	var out strings.Builder
	// 密码不能写在命令行上；未定义的 --password 直接报错
	if err := runAdminCreate(ctx, prod, []string{"--username", "root", "--role", "super", "Secret12345"}, os.Stdin, &out, &out); err == nil ||
		!strings.Contains(err.Error(), "标准输入") {
		t.Fatalf("positional password: %v", err)
	}
	if err := runAdminCreate(ctx, prod, []string{"--username", "root", "--role", "super", "--password", "Secret12345"}, os.Stdin, &out, &out); err == nil {
		t.Fatal("--password flag must not exist")
	}
	if err := runAdminCreate(ctx, prod, []string{"--username", "root", "--role", "boss"}, os.Stdin, &out, &out); err == nil || !strings.Contains(err.Error(), "--role") {
		t.Fatalf("bad role: %v", err)
	}
	if err := runAdminCreate(ctx, prod, []string{"--role", "super"}, os.Stdin, &out, &out); err == nil {
		t.Fatal("username required")
	}
	// 生产不接受 --allow-example；--requested-by 必填
	if err := runImportInit(ctx, prod, []string{"--file", "x.json", "--requested-by", "ops", "--allow-example"}, &out); err == nil ||
		!strings.Contains(err.Error(), "开发环境") {
		t.Fatalf("allow-example in prod: %v", err)
	}
	if err := runImportInit(ctx, prod, []string{"--file", "x.json"}, &out); err == nil || !strings.Contains(err.Error(), "--requested-by") {
		t.Fatalf("requested-by: %v", err)
	}
	if strings.Contains(out.String(), "Secret12345") {
		t.Fatal("password leaked to output")
	}
}
