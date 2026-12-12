package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"speedtoken/server/internal/platform/crypto"
)

// kmsVerify：speedtoken kms-verify --dir <完整密钥环目录>（恢复演练里「用离线密钥环副本解密样例密文」）。
//
// 从标准输入读样例密文，每行一条，制表符分隔：
//
//	<用途> \t <AAD 或 -> \t <base64 Pack()>                                  一列密文（Sealed.Pack，如 channel_secrets.cipher）
//	<用途> \t <AAD 或 -> \t <base64 正文密文> \t <base64 dek_wrapped> \t <kek_version>   三列存的（如 engine_user_keys）
//
// 每条都用密钥环里对应版本、对应用途的私钥解开数据密钥（DEK）——这一步证明离线副本就是加密时用的那套密钥；
// 给了 AAD 时再用 DEK 解开正文（AES-GCM 校验通过即可），明文立即清零。只打印用途、版本、结果，不打印任何明文、DEK 或密文。
// 没有任何样例、或有一条失败时返回错误（退出码非 0）。不加载配置与 .env、不连库（样例由调用方从恢复出的临时库里取）。
func kmsVerify(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("kms-verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "完整密钥环目录（离线备份的副本：keyring.pub + <版本>/<用途>.key）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数 %q", fs.Arg(0))
	}
	if *dir == "" {
		return errors.New("--dir 必填")
	}
	k, err := crypto.LoadKeyring(*dir, crypto.KnownPurposes)
	if err != nil {
		return fmt.Errorf("读密钥环: %w", err)
	}
	defer k.Wipe()
	env := crypto.NewEnvelope(k)
	ctx := context.Background()

	sc := bufio.NewScanner(stdin)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	n, failed, line := 0, 0, 0
	for sc.Scan() {
		line++
		raw := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(raw) == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		n++
		p, mode, err := verifySample(ctx, k, env, raw)
		if err != nil {
			failed++
			fmt.Fprintf(stdout, "FAIL 第 %d 行 用途=%s：%v\n", line, p, err)
			continue
		}
		fmt.Fprintf(stdout, "ok   第 %d 行 用途=%s %s\n", line, p, mode)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("读标准输入: %w", err)
	}
	if n == 0 {
		return errors.New("没有样例密文：恢复出的库里一条密文都没取到（标准输入为空）")
	}
	if failed > 0 {
		return fmt.Errorf("%d / %d 条样例解不开：离线密钥环副本与加密时用的密钥不一致（或副本缺版本 / 用途）", failed, n)
	}
	fmt.Fprintf(stdout, "全部 %d 条样例用离线密钥环解开\n", n)
	return nil
}

// verifySample 校验一条样例；返回用途与说明（解开了数据密钥 / 正文）。
func verifySample(ctx context.Context, k *crypto.LocalKMS, env *crypto.Envelope, raw string) (string, string, error) {
	f := strings.Split(raw, "\t")
	if len(f) != 3 && len(f) != 5 {
		return "?", "", fmt.Errorf("格式不对：要 3 列（用途、AAD、Pack）或 5 列（用途、AAD、正文密文、dek_wrapped、kek_version），实际 %d 列", len(f))
	}
	p := crypto.Purpose(strings.TrimSpace(f[0]))
	known := false
	for _, x := range crypto.KnownPurposes {
		known = known || x == p
	}
	if !known {
		return string(p), "", errors.New("不认识的用途")
	}
	var s crypto.Sealed
	b64 := func(v string) ([]byte, error) { return base64.StdEncoding.DecodeString(strings.TrimSpace(v)) }
	if len(f) == 3 {
		b, err := b64(f[2])
		if err != nil {
			return string(p), "", fmt.Errorf("密文不是 base64: %v", err)
		}
		if s, err = crypto.Unpack(b); err != nil {
			return string(p), "", err
		}
	} else {
		ct, err := b64(f[2])
		if err != nil {
			return string(p), "", fmt.Errorf("正文密文不是 base64: %v", err)
		}
		w, err := b64(f[3])
		if err != nil {
			return string(p), "", fmt.Errorf("dek_wrapped 不是 base64: %v", err)
		}
		s = crypto.Sealed{Ciphertext: ct, WrappedDEK: w, KEKVersion: strings.TrimSpace(f[4])}
	}
	dek, err := k.UnwrapDEK(ctx, p, s.WrappedDEK, s.KEKVersion)
	if err != nil {
		return string(p), "", fmt.Errorf("版本 %s 的数据密钥解不开: %v", s.KEKVersion, err)
	}
	crypto.Zero(dek)
	aad := strings.TrimSpace(f[1])
	if aad == "" || aad == "-" {
		return string(p), "版本=" + s.KEKVersion + " 解开数据密钥", nil
	}
	pt, err := env.OpenFor(ctx, p, s, aad)
	if err != nil {
		return string(p), "", fmt.Errorf("版本 %s 的数据密钥解开了，但正文解不开（AAD 不对或密文损坏）: %v", s.KEKVersion, err)
	}
	crypto.Zero(pt)
	return string(p), "版本=" + s.KEKVersion + " 解开数据密钥与正文", nil
}
