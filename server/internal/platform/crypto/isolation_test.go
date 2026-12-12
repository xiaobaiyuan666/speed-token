package crypto

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// api 进程拿到的 KMS 是受限视图：即使绕过 Scoped 的用途检查直接用 Envelope，也解不开卖家上游 Key。
func TestRestrictedKMSIsCryptographic(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	worker := NewEnvelope(k)
	up, err := worker.SealFor(ctx, PurposeUpstreamKey, []byte("sk-upstream"), "asset:9")
	if err != nil {
		t.Fatal(err)
	}
	ek, _ := worker.SealFor(ctx, PurposeEngineUserKey, []byte("sk-st-engine"), "engine_user_key:usr_1")
	legacy, _ := worker.Seal(ctx, []byte("sk-legacy"), "asset:9")

	r := k.Restrict(PurposeEngineUserKey, PurposeTOTPSecret)
	if r.masters != nil {
		t.Fatal("受限视图不应持有主密钥")
	}
	if len(r.privs) != 2 {
		t.Fatalf("受限视图只应有两把解包私钥，实际 %d", len(r.privs))
	}
	bypass := NewEnvelope(r) // 绕过 Scoped，直接用完整的 Envelope 方法
	if _, err := bypass.OpenFor(ctx, PurposeUpstreamKey, up, "asset:9"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatalf("受限视图不应能解上游 Key: %v", err)
	}
	if _, err := bypass.Open(ctx, legacy, "asset:9"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatalf("受限视图不应能解不带用途的密文: %v", err)
	}
	if _, err := bypass.Rewrap(ctx, up); err == nil {
		t.Fatal("受限视图不应能重新包裹上游 Key")
	}
	if pt, err := bypass.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-st-engine" {
		t.Fatalf("受限视图应能解引擎 Key: %v", err)
	}
	// 受限视图能加密其他用途，worker 能解
	up2, err := bypass.SealFor(ctx, PurposeUpstreamKey, []byte("sk-up-2"), "asset:10")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := worker.OpenFor(ctx, PurposeUpstreamKey, up2, "asset:10"); err != nil || string(pt) != "sk-up-2" {
		t.Fatalf("worker 应能解 api 加密的上游 Key: %v", err)
	}
	if _, err := bypass.OpenFor(ctx, PurposeUpstreamKey, up2, "asset:10"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatal("api 自己加密的上游 Key 自己也不应能解")
	}
	// 未登记的用途受限视图不能加密
	if _, err := bypass.SealFor(ctx, "new_purpose", []byte("x"), "a:1"); err == nil {
		t.Fatal("受限视图不应能加密未登记的用途")
	}
	// Scoped 也自动用受限视图
	sc := NewScoped(k, PurposeEngineUserKey)
	if lk := sc.e.kms.(*LocalKMS); lk.masters != nil {
		t.Fatal("NewScoped 应换成受限视图")
	}
	if _, err := sc.e.OpenFor(ctx, PurposeUpstreamKey, up, "asset:9"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatal("Scoped 内部的 Envelope 不应能解上游 Key")
	}
	eo := NewEncryptOnly(k)
	if _, err := eo.e.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatal("EncryptOnly 内部不应有任何解包能力")
	}
}

// 每个用途一把 KEK：把包裹里的用途标签改成 api 允许的用途也解不开。
func TestPurposeKEKSeparation(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	worker := NewEnvelope(k)
	up, _ := worker.SealFor(ctx, PurposeUpstreamKey, []byte("sk-upstream"), "asset:9")

	// 完整 KMS 用错用途解包也失败（不是同一把 KEK）
	if _, err := k.UnwrapDEK(ctx, PurposeEngineUserKey, up.WrappedDEK, up.KEKVersion); err == nil {
		t.Fatal("用途不同仍解开了 DEK")
	}
	_, ephPub, ct, err := parseWrapped(up.WrappedDEK)
	if err != nil {
		t.Fatal(err)
	}
	label := string(PurposeEngineUserKey)
	forged := append([]byte{wrapV2, byte(len(label))}, label...)
	forged = append(forged, ephPub...)
	forged = append(forged, ct...)
	for _, kk := range []*LocalKMS{k, k.Restrict(PurposeEngineUserKey)} {
		if _, err := kk.UnwrapDEK(ctx, PurposeEngineUserKey, forged, up.KEKVersion); err == nil {
			t.Fatal("伪造用途标签后解开了 DEK")
		}
	}
	if _, err := NewScoped(k, PurposeEngineUserKey).OpenFor(ctx, PurposeEngineUserKey,
		Sealed{Ciphertext: up.Ciphertext, WrappedDEK: forged, KEKVersion: up.KEKVersion}, "asset:9"); err == nil {
		t.Fatal("伪造用途标签后解开了上游 Key")
	}
	if _, _, err := k.WrapDEK(ctx, "unscoped", make([]byte, 32)); err == nil {
		t.Fatal("保留用途名 unscoped 不应被接受")
	}
}

func TestRestrictNarrowsOnly(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	worker := NewEnvelope(k)
	ek, _ := worker.SealFor(ctx, PurposeEngineUserKey, []byte("e"), "engine_user_key:usr_1")
	totp, _ := worker.SealFor(ctx, PurposeTOTPSecret, []byte("t"), "staff_totp:stf_1")

	r := k.Restrict(PurposeEngineUserKey, PurposeTOTPSecret)
	rr := r.Restrict(PurposeEngineUserKey, PurposeUpstreamKey) // 不能借此拿到 upstream_key
	if rr.CanUnwrap(PurposeUpstreamKey) || rr.CanUnwrap(PurposeTOTPSecret) || !rr.CanUnwrap(PurposeEngineUserKey) {
		t.Fatalf("二次收窄结果不对: %v", rr.UnwrapPurposes())
	}
	if _, err := NewEnvelope(rr).OpenFor(ctx, PurposeTOTPSecret, totp, "staff_totp:stf_1"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatal("收窄后仍能解 totp")
	}
	if pt, err := NewEnvelope(rr).OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "e" {
		t.Fatal(err)
	}
}

// 轮换：受限视图带上旧版本的解包私钥，能解开旧版本加密的引擎 Key；新密文用当前版本。
func TestRestrictedRotation(t *testing.T) {
	ctx := context.Background()
	oldKey := GenerateKeyB64()
	k1, _ := NewLocalKMS("v1", oldKey, "")
	ek, _ := NewEnvelope(k1).SealFor(ctx, PurposeEngineUserKey, []byte("e"), "engine_user_key:usr_1")
	k2, _ := NewLocalKMS("v2", GenerateKeyB64(), "v1:"+oldKey)
	api := NewScoped(k2, PurposeEngineUserKey)
	if pt, err := api.OpenFor(ctx, PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "e" {
		t.Fatalf("受限视图读不了旧版本: %v", err)
	}
	s, _ := api.SealFor(ctx, PurposeUpstreamKey, []byte("u"), "asset:1")
	if s.KEKVersion != "v2" {
		t.Fatalf("新密文应用当前版本: %s", s.KEKVersion)
	}
	rw, err := NewEnvelope(k2).Rewrap(ctx, ek)
	if err != nil || rw.KEKVersion != "v2" {
		t.Fatalf("rewrap: %v", err)
	}
	if pt, err := api.OpenFor(ctx, PurposeEngineUserKey, rw, "engine_user_key:usr_1"); err != nil || string(pt) != "e" {
		t.Fatal(err)
	}
}

// 旧格式（主密钥直接包裹 DEK）：只有完整 KMS 能解，RewrapFor 迁到按用途包裹后 api 才能解。
func TestLegacyWrapMigration(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	dek := bytes.Repeat([]byte{7}, 32)
	full, err := purposeAAD(PurposeEngineUserKey, "engine_user_key:usr_1")
	if err != nil {
		t.Fatal(err)
	}
	ct, _ := gcmSeal(dek, []byte("sk-old"), []byte(full))
	wrapped, _ := gcmSeal(k.masters["v1"], dek, []byte("st-dek:v1"))
	old := Sealed{Ciphertext: ct, WrappedDEK: wrapped, KEKVersion: "v1"}

	worker := NewEnvelope(k)
	if pt, err := worker.OpenFor(ctx, PurposeEngineUserKey, old, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-old" {
		t.Fatalf("worker 读不了旧格式: %v", err)
	}
	api := NewScoped(k, PurposeEngineUserKey)
	if _, err := api.OpenFor(ctx, PurposeEngineUserKey, old, "engine_user_key:usr_1"); !errors.Is(err, ErrDecryptNotPermitted) {
		t.Fatalf("api 不应能解旧格式（需要主密钥）: %v", err)
	}
	// 旧格式 Rewrap 保持旧格式（不知道用途）
	if rw, err := worker.Rewrap(ctx, old); err != nil || len(rw.WrappedDEK) != legacyWrapN {
		t.Fatalf("legacy rewrap: %v", err)
	}
	mig, err := worker.RewrapFor(ctx, PurposeEngineUserKey, old)
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := api.OpenFor(ctx, PurposeEngineUserKey, mig, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-old" {
		t.Fatalf("迁移后 api 应能解: %v", err)
	}
	if _, err := worker.RewrapFor(ctx, "", old); err == nil {
		t.Fatal("RewrapFor 不接受空用途")
	}
}

func TestWipe(t *testing.T) {
	k, _ := newKMS(t)
	mk := k.masters["v1"]
	r := k.Restrict(PurposeEngineUserKey)
	k.Wipe()
	if !bytes.Equal(mk, make([]byte, 32)) || k.masters != nil {
		t.Fatal("Wipe 没有清零主密钥")
	}
	if _, _, err := k.WrapDEK(context.Background(), PurposeEngineUserKey, make([]byte, 32)); err == nil {
		t.Fatal("Wipe 之后不应还能用")
	}
	// 受限视图不受影响
	if _, err := NewEnvelope(r).SealFor(context.Background(), PurposeEngineUserKey, []byte("x"), "a:1"); err != nil {
		t.Fatal(err)
	}
}
