package crypto

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func newKMS(t *testing.T) (*LocalKMS, string) {
	t.Helper()
	key := GenerateKeyB64()
	k, err := NewLocalKMS("v1", key, "")
	if err != nil {
		t.Fatal(err)
	}
	return k, key
}

func TestSealOpen(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	e := NewEnvelope(k)
	s, err := e.Seal(ctx, []byte("sk-upstream-secret"), "asset:42")
	if err != nil {
		t.Fatal(err)
	}
	if s.KEKVersion != "v1" || len(s.WrappedDEK) == 0 || bytes.Contains(s.Ciphertext, []byte("secret")) {
		t.Fatalf("bad sealed %+v", s)
	}
	pt, err := e.Open(ctx, s, "asset:42")
	if err != nil || string(pt) != "sk-upstream-secret" {
		t.Fatalf("open: %q %v", pt, err)
	}
	// AAD 绑定所属行：挪到别的行解不开
	if _, err := e.Open(ctx, s, "asset:43"); err == nil {
		t.Fatal("ciphertext moved to another row should fail")
	}
	// 篡改密文
	s2 := s
	s2.Ciphertext = append([]byte{}, s.Ciphertext...)
	s2.Ciphertext[len(s2.Ciphertext)-1] ^= 1
	if _, err := e.Open(ctx, s2, "asset:42"); err == nil {
		t.Fatal("tampered ciphertext accepted")
	}
	if _, err := e.Seal(ctx, []byte("x"), ""); err == nil {
		t.Fatal("empty AAD accepted")
	}
	// 同一明文两次加密结果不同（每次新 DEK、新 nonce）
	s3, _ := e.Seal(ctx, []byte("sk-upstream-secret"), "asset:42")
	if bytes.Equal(s3.Ciphertext, s.Ciphertext) || bytes.Equal(s3.WrappedDEK, s.WrappedDEK) {
		t.Fatal("not randomized")
	}
}

func TestPackUnpack(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	e := NewEnvelope(k)
	s, _ := e.Seal(ctx, []byte("110101199003071234"), "kyc:7")
	u, err := Unpack(s.Pack())
	if err != nil {
		t.Fatal(err)
	}
	pt, err := e.Open(ctx, u, "kyc:7")
	if err != nil || string(pt) != "110101199003071234" {
		t.Fatalf("%q %v", pt, err)
	}
	for _, bad := range [][]byte{nil, {2}, {1, 5, 'a'}, {1, 0, 0, 9, 1}} {
		if _, err := Unpack(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestRotation(t *testing.T) {
	ctx := context.Background()
	oldKey := GenerateKeyB64()
	k1, _ := NewLocalKMS("v1", oldKey, "")
	s, err := NewEnvelope(k1).Seal(ctx, []byte("hello"), "asset:1")
	if err != nil {
		t.Fatal(err)
	}
	// 轮换到 v2，旧版本作为 previous 保留
	k2, err := NewLocalKMS("v2", GenerateKeyB64(), "v1:"+oldKey)
	if err != nil {
		t.Fatal(err)
	}
	e2 := NewEnvelope(k2)
	pt, err := e2.Open(ctx, s, "asset:1")
	if err != nil || string(pt) != "hello" {
		t.Fatalf("old data unreadable after rotation: %v", err)
	}
	r, err := e2.Rewrap(ctx, s)
	if err != nil || r.KEKVersion != "v2" || !bytes.Equal(r.Ciphertext, s.Ciphertext) {
		t.Fatalf("rewrap: %+v %v", r, err)
	}
	pt, err = e2.Open(ctx, r, "asset:1")
	if err != nil || string(pt) != "hello" {
		t.Fatal("rewrapped unreadable")
	}
	// 只有 v2 的 KMS 读不了 v1 数据
	k3, _ := NewLocalKMS("v2", GenerateKeyB64(), "")
	if _, err := NewEnvelope(k3).Open(ctx, s, "asset:1"); err == nil {
		t.Fatal("unknown version accepted")
	}
}

func TestEncryptOnly(t *testing.T) {
	k, _ := newKMS(t)
	var enc Encrypter = NewEncryptOnly(k)
	s, err := enc.Seal(context.Background(), []byte("x"), "asset:9")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := enc.(Decrypter); ok {
		t.Fatal("EncryptOnly must not satisfy Decrypter")
	}
	// 有解密权限的进程能解开 api 进程加密的数据
	pt, err := NewEnvelope(k).Open(context.Background(), s, "asset:9")
	if err != nil || string(pt) != "x" {
		t.Fatal(err)
	}
}

func TestBadKeys(t *testing.T) {
	if _, err := NewLocalKMS("v1", "not-base64!", ""); err == nil {
		t.Fatal("bad base64 accepted")
	}
	if _, err := NewLocalKMS("v1", "AAAA", ""); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := NewLocalKMS("v1", GenerateKeyB64(), "garbage"); err == nil {
		t.Fatal("bad previous accepted")
	}
}

func TestHasherAndHelpers(t *testing.T) {
	h, err := NewHasher("0123456789abcdef-pepper")
	if err != nil {
		t.Fatal(err)
	}
	a := h.Hash("id_no", "11010119900307 123x")
	b := h.Hash("id_no", "11010119900307123X")
	if a != b || len(a) != 64 {
		t.Fatal("normalization")
	}
	if h.Hash("account_no", "11010119900307123X") == a {
		t.Fatal("kind not separated")
	}
	if _, err := NewHasher("short"); err == nil {
		t.Fatal("short pepper accepted")
	}
	fp := Fingerprint("sk-abcdefgh1234")
	if !strings.HasSuffix(fp, "…1234") || len(SHA256([]byte("x"))) != 32 {
		t.Fatalf("fp %s", fp)
	}
	if Tail("6222020200112233", 4) != "2233" {
		t.Fatal("tail")
	}
	b2 := []byte("secret")
	Zero(b2)
	if !bytes.Equal(b2, make([]byte, 6)) {
		t.Fatal("zero")
	}
}

func TestPurposeScopedDecrypt(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	full := NewEnvelope(k)
	api := NewScoped(k, PurposeEngineUserKey)
	encOnly := NewEncryptOnly(k)

	// api 进程能加密、能解开引擎用户 Key
	ek, err := encOnly.SealFor(ctx, PurposeEngineUserKey, []byte("sk-st-engine"), "engine_user_key:usr_1")
	if err != nil {
		t.Fatal(err)
	}
	pt, err := api.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1")
	if err != nil || string(pt) != "sk-st-engine" {
		t.Fatalf("api open engine key: %q %v", pt, err)
	}
	// worker（完整权限）也能解
	if pt, err := full.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-st-engine" {
		t.Fatal("full open", err)
	}
	// 换了行解不开
	if _, err := api.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_2"); err == nil {
		t.Fatal("moved row accepted")
	}

	// 卖家上游 Key：api 没有权限
	up, err := api.SealFor(ctx, PurposeUpstreamKey, []byte("sk-upstream"), "asset:9")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.OpenFor(ctx, PurposeUpstreamKey, up, "asset:9"); err != ErrDecryptNotPermitted {
		t.Fatalf("api 不应能解上游 Key: %v", err)
	}
	// 冒充用途也解不开：用途绑在 AAD 里
	if _, err := api.OpenFor(ctx, PurposeEngineUserKey, up, "asset:9"); err == nil {
		t.Fatal("用途标签没有绑进 AAD")
	}
	// 旧接口（不带用途）的密文也不能被 Scoped 用任何用途解开
	legacy, _ := full.Seal(ctx, []byte("sk-legacy"), "asset:9")
	if _, err := api.OpenFor(ctx, PurposeEngineUserKey, legacy, "asset:9"); err == nil {
		t.Fatal("legacy ciphertext opened via purpose")
	}
	if pt, err := full.OpenFor(ctx, PurposeUpstreamKey, up, "asset:9"); err != nil || string(pt) != "sk-upstream" {
		t.Fatal("worker open upstream", err)
	}
	// 旧接口不能伪造带用途前缀的 AAD
	if _, err := full.Seal(ctx, []byte("x"), "st-purpose:engine_user_key|usr_1"); err == nil {
		t.Fatal("legacy Seal accepted purpose prefix")
	}
	if _, err := full.SealFor(ctx, "bad|purpose", []byte("x"), "a"); err == nil {
		t.Fatal("bad purpose accepted")
	}
	// Rewrap 后仍按用途可解
	rw, err := full.Rewrap(ctx, ek)
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := api.OpenFor(ctx, PurposeEngineUserKey, rw, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-st-engine" {
		t.Fatal("rewrap", err)
	}
	var _ Decrypter = full
	var _ Encrypter = api
	var _ PurposeOpener = api
}
