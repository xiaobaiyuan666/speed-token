package sealbox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func pair(t *testing.T, kid string) (priv, pub string) {
	t.Helper()
	priv, pub, err := GenerateKey(kid)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func TestSealOpenRoundTrip(t *testing.T) {
	priv, pub := pair(t, "e1")
	kr, err := ParseKeyring(priv)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ParsePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if kr.Current().String() != pk.String() {
		t.Fatal("当前私钥的公钥与配置的公钥不一致")
	}
	msg := []byte(`{"scheme":"socks5","host":"p.example.com","port":1080,"user":"u","pass":"secret"}`)
	aad := []byte("asset:ast_1")
	s1, err := Seal(pk, msg, aad)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := Seal(pk, msg, aad)
	if bytes.Equal(s1, s2) {
		t.Fatal("两次封装结果相同（临时密钥或 nonce 没有随机化）")
	}
	if bytes.Contains(s1, []byte("secret")) {
		t.Fatal("密文里出现明文")
	}
	if kid, _ := Kid(s1); kid != "e1" {
		t.Fatalf("kid = %q", kid)
	}
	got, err := kr.Open(s1, aad)
	if err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("open = %q, %v", got, err)
	}
}

func TestOpenRejectsTamperAndWrongAAD(t *testing.T) {
	priv, pub := pair(t, "e1")
	kr, _ := ParseKeyring(priv)
	pk, _ := ParsePublicKey(pub)
	sealed, _ := Seal(pk, []byte("hello"), []byte("asset:ast_1"))
	if _, err := kr.Open(sealed, []byte("asset:ast_2")); !errors.Is(err, ErrOpen) {
		t.Fatalf("换 aad（挪给别的资产）应失败：%v", err)
	}
	for i := range sealed {
		if i == 2 { // kid 首字节改了会变成「未知 kid」，下面单测
			continue
		}
		bad := append([]byte(nil), sealed...)
		bad[i] ^= 0x01
		if _, err := kr.Open(bad, []byte("asset:ast_1")); err == nil {
			t.Fatalf("第 %d 字节被篡改仍解封成功", i)
		}
	}
	if _, err := kr.Open(sealed[:len(sealed)-1], []byte("asset:ast_1")); !errors.Is(err, ErrOpen) {
		t.Fatal("截断应失败")
	}
	if _, err := kr.Open(nil, nil); !errors.Is(err, ErrOpen) {
		t.Fatal("空密文应失败")
	}
}

func TestWrongKid(t *testing.T) {
	privA, _ := pair(t, "a")
	_, pubB := pair(t, "b")
	krA, _ := ParseKeyring(privA)
	pkB, _ := ParsePublicKey(pubB)
	sealed, _ := Seal(pkB, []byte("x"), nil)
	if _, err := krA.Open(sealed, nil); !errors.Is(err, ErrUnknownKid) {
		t.Fatalf("别的 kid 应返回 ErrUnknownKid：%v", err)
	}
	// 同 kid、不同私钥（kid 撞名）：解封失败但不是 unknown kid
	privA2, _ := pair(t, "b")
	kr2, _ := ParseKeyring(privA2)
	if _, err := kr2.Open(sealed, nil); !errors.Is(err, ErrOpen) {
		t.Fatalf("同 kid 不同私钥应 ErrOpen：%v", err)
	}
}

func TestRotation(t *testing.T) {
	oldPriv, oldPub := pair(t, "2026a")
	newPriv, newPub := pair(t, "2026b")
	oldPK, _ := ParsePublicKey(oldPub)
	newPK, _ := ParsePublicKey(newPub)
	sOld, _ := Seal(oldPK, []byte("old"), []byte("a"))
	sNew, _ := Seal(newPK, []byte("new"), []byte("a"))
	// 轮换后：新钥在前，旧钥保留
	kr, err := ParseKeyring(newPriv + ",\n" + oldPriv)
	if err != nil {
		t.Fatal(err)
	}
	if kr.Current().Kid != "2026b" || len(kr.Kids()) != 2 {
		t.Fatalf("current=%s kids=%v", kr.Current().Kid, kr.Kids())
	}
	if pt, err := kr.Open(sOld, []byte("a")); err != nil || string(pt) != "old" {
		t.Fatalf("旧钥密文：%q %v", pt, err)
	}
	if pt, err := kr.Open(sNew, []byte("a")); err != nil || string(pt) != "new" {
		t.Fatalf("新钥密文：%q %v", pt, err)
	}
	// 旧钥下线后，旧密文解不开（卖家需要重新填写）
	kr2, _ := ParseKeyring(newPriv)
	if _, err := kr2.Open(sOld, []byte("a")); !errors.Is(err, ErrUnknownKid) {
		t.Fatalf("旧钥下线后应 unknown kid：%v", err)
	}
	kr.Wipe()
	if _, err := kr.Open(sNew, []byte("a")); err == nil {
		t.Fatal("Wipe 后仍能解封")
	}
}

func TestParseErrorsDoNotLeakKey(t *testing.T) {
	priv, _ := pair(t, "k1")
	_, b64, _ := strings.Cut(priv, ":")
	cases := []string{"", "nokid", "k1:@@@", "bad kid:" + b64, "k1:" + b64[:10], priv + "," + priv}
	for _, c := range cases {
		_, err := ParseKeyring(c)
		if err == nil {
			t.Fatalf("应拒绝 %q", c)
		}
		if strings.Contains(err.Error(), b64) || strings.Contains(err.Error(), b64[:10]) {
			t.Fatalf("错误信息带出了密钥：%v", err)
		}
	}
	if _, err := ParsePublicKey("k1"); err == nil {
		t.Fatal("公钥缺 base64 应失败")
	}
	if _, _, err := GenerateKey("有中文"); err == nil {
		t.Fatal("非法 kid 应失败")
	}
	if _, err := Seal(nil, []byte("x"), nil); err == nil {
		t.Fatal("没有公钥应失败")
	}
}
