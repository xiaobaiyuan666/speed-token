package crypto

import (
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// LocalKMS 是开发环境的本地 KMS：主密钥在进程内存里，支持多版本以演练轮换。
//
// 每个用途一把独立的 KEK（密码学隔离，不靠调用方传的用途参数）：
//   - 由「主密钥版本 + 用途」用 HMAC-SHA256 派生一把 X25519 私钥，公钥用于包裹、私钥用于解包。
//   - 包裹 DEK 用临时 X25519 密钥对做 ECDH，派生出一次性的包裹密钥，AES-256-GCM 加密 DEK；
//     用途标签与版本绑进 KDF 和 GCM 的 AAD，挪用到别的用途解不开。
//   - 不带用途的旧接口（Seal / Open）也是一个用途（"unscoped"），同样只有拿到它私钥的进程能解。
//
// NewLocalKMS 返回完整的 KMS（持有主密钥，能派生任意用途的私钥），只给 worker、probe。
// Restrict 返回一个受限视图：不含主密钥，只含所有已知用途当前版本的公钥（加密能力）
// 与指定用途各版本的私钥（解密能力）。api 进程只拿受限视图，即使绕过 Scoped 的用途检查、
// 或进程被拿下，内存里也没有卖家上游 Key 等用途的解包密钥。
//
// 兼容：本次改动前的包裹格式（主密钥直接 GCM 包裹，固定 60 字节）只有完整 KMS 能解，受限视图一律拒绝；
// 用 Envelope.RewrapFor 迁移到按用途包裹。
//
// 生产本地密钥环（ST_KMS_PROVIDER=local）：LoadKeyring 直接构造受限视图（pubs / privs / unwrap），密钥是每个用途、
// 每个版本独立随机生成的 X25519 密钥对（不经主密钥派生），包裹格式与这里完全相同，见 keyring.go。
//
// 生产 KMS 的对应做法：每个用途一个 key id（或在 encryption context 里带上用途并在 key policy 里按它授权），
// api 的 IAM 只有全部 key 的 Encrypt 与 engine_user_key、totp_secret 两把 key 的 Decrypt。
type LocalKMS struct {
	current string
	masters map[string][]byte // 受限视图为 nil

	// 受限视图才有：
	pubs   map[Purpose]*ecdh.PublicKey // 当前版本、全部已知用途
	privs  map[string]*ecdh.PrivateKey // kekID(ver, purpose) → 私钥，只含允许解包的用途
	unwrap map[Purpose]bool            // 允许解包的用途
}

// KnownPurposes 是受限视图可以加密的全部用途（新增用途要加在这里，否则 api 进程无法加密该用途）。
var KnownPurposes = []Purpose{
	PurposeUpstreamKey, PurposeEngineUserKey, PurposeTOTPSecret, PurposeIDNo, PurposeAccountNo, PurposeVerifyQuestion,
	PurposeContentHit, PurposeChannelSecret,
}

// OptionalPurposes 是首批生产密钥环（v1 七个用途）之后新增的用途（channel_secret）。
// 已上线的密钥环当前版本里可以暂时没有它们：LoadKeyring 照常启动，只是这些用途加密时报错（「密钥环缺 channel_secret」），
// 补上的办法是 kms-keyring.sh add-purpose（AddKeyringPurposes，在当前版本里补生成缺的用途，不换版本、不动已有密钥）。
// 新生成的版本（generate --init / 轮换）一律包含全部 KnownPurposes。
var OptionalPurposes = []Purpose{PurposeChannelSecret}

// IsOptionalPurpose 报告 p 是否是可以暂缺的新增用途。
func IsOptionalPurpose(p Purpose) bool {
	for _, o := range OptionalPurposes {
		if o == p {
			return true
		}
	}
	return false
}

// CanWrap 报告是否能加密该用途（受限视图：当前版本有该用途的公钥）。
func (k *LocalKMS) CanWrap(p Purpose) bool {
	if k.full() {
		return true
	}
	_, ok := k.pubs[p]
	return ok
}

// purposeUnscoped 是不带用途的旧接口在 KMS 层的用途名（Purpose 不允许含 ':'、'|'，"" 不会与它冲突）。
const purposeUnscoped Purpose = ""

const (
	wrapV2      byte = 2
	legacyWrapN      = 12 + 32 + 16 // nonce + DEK + tag
)

func kmsLabel(p Purpose) string {
	if p == purposeUnscoped {
		return "unscoped"
	}
	return string(p)
}

func checkKMSPurpose(p Purpose) error {
	if strings.ContainsAny(string(p), "|:") || len(p) > 64 || p == "unscoped" {
		return errors.New("crypto: 用途标签含非法字符")
	}
	return nil
}

func kekID(ver string, p Purpose) string { return ver + "|" + kmsLabel(p) }

// NewLocalKMS 用当前版本主密钥和若干旧版本（"ver:base64,ver:base64"）创建本地 KMS（完整权限）。
func NewLocalKMS(currentVersion, currentKeyB64, previous string) (*LocalKMS, error) {
	k := &LocalKMS{current: currentVersion, masters: map[string][]byte{}}
	if currentVersion == "" || strings.ContainsAny(currentVersion, "|:") {
		return nil, errors.New("crypto: 主密钥版本不能为空，也不能含 ':' 或 '|'")
	}
	key, err := decodeKey(currentKeyB64)
	if err != nil {
		return nil, fmt.Errorf("ST_MASTER_KEY: %w", err)
	}
	k.masters[currentVersion] = key
	for _, item := range strings.Split(previous, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		ver, b64, ok := strings.Cut(item, ":")
		if !ok || ver == "" || strings.Contains(ver, "|") {
			return nil, errors.New("ST_MASTER_KEY_PREVIOUS 格式应为 ver:base64[,ver:base64]")
		}
		pk, err := decodeKey(b64)
		if err != nil {
			return nil, fmt.Errorf("ST_MASTER_KEY_PREVIOUS %s: %w", ver, err)
		}
		k.masters[ver] = pk
	}
	return k, nil
}

// derivePriv 从主密钥派生某版本、某用途的 X25519 私钥（只有完整 KMS 能调用）。
func (k *LocalKMS) derivePriv(ver string, p Purpose) (*ecdh.PrivateKey, error) {
	mk, ok := k.masters[ver]
	if !ok {
		return nil, fmt.Errorf("crypto: 未知的主密钥版本 %q", ver)
	}
	m := hmac.New(sha256.New, mk)
	m.Write([]byte("st-kek-v2|" + kmsLabel(p)))
	seed := m.Sum(nil)
	defer Zero(seed)
	return ecdh.X25519().NewPrivateKey(seed)
}

func (k *LocalKMS) full() bool { return k.masters != nil }

func (k *LocalKMS) pubFor(p Purpose) (*ecdh.PublicKey, error) {
	if k.full() {
		priv, err := k.derivePriv(k.current, p)
		if err != nil {
			return nil, err
		}
		return priv.PublicKey(), nil
	}
	pub, ok := k.pubs[p]
	if !ok {
		return nil, fmt.Errorf("crypto: 当前进程不能加密用途 %q", kmsLabel(p))
	}
	return pub, nil
}

func (k *LocalKMS) privFor(ver string, p Purpose) (*ecdh.PrivateKey, error) {
	if k.full() {
		return k.derivePriv(ver, p)
	}
	if !k.unwrap[p] {
		return nil, ErrDecryptNotPermitted
	}
	priv, ok := k.privs[kekID(ver, p)]
	if !ok {
		return nil, fmt.Errorf("crypto: 未知的主密钥版本 %q", ver)
	}
	return priv, nil
}

// Restrict 返回不含主密钥的受限视图：能加密全部已知用途（当前版本），只能解开 unwrap 列出的用途（全部版本）。
// 在受限视图上再调用 Restrict 只能进一步收窄。
func (k *LocalKMS) Restrict(unwrap ...Purpose) *LocalKMS {
	r := &LocalKMS{current: k.current, pubs: map[Purpose]*ecdh.PublicKey{}, privs: map[string]*ecdh.PrivateKey{}, unwrap: map[Purpose]bool{}}
	for _, p := range append([]Purpose{purposeUnscoped}, KnownPurposes...) {
		if pub, err := k.pubFor(p); err == nil {
			r.pubs[p] = pub
		}
	}
	for _, p := range unwrap {
		if checkKMSPurpose(p) != nil {
			continue
		}
		if k.full() {
			for ver := range k.masters {
				if priv, err := k.derivePriv(ver, p); err == nil {
					r.privs[kekID(ver, p)] = priv
				}
			}
			r.unwrap[p] = true
			continue
		}
		if !k.unwrap[p] {
			continue
		}
		r.unwrap[p] = true
		for id, priv := range k.privs {
			if strings.HasSuffix(id, "|"+kmsLabel(p)) {
				r.privs[id] = priv
			}
		}
	}
	return r
}

// CanUnwrap 报告是否能解开该用途（"" 为不带用途的旧接口）。
func (k *LocalKMS) CanUnwrap(p Purpose) bool { return k.full() || k.unwrap[p] }

// UnwrapPurposes 列出受限视图允许解开的用途（完整 KMS 返回 nil 表示全部）。
func (k *LocalKMS) UnwrapPurposes() []Purpose {
	if k.full() {
		return nil
	}
	out := make([]Purpose, 0, len(k.unwrap))
	for p := range k.unwrap {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Wipe 清零并丢弃主密钥（构造完受限视图后，在不该持有主密钥的进程里调用）。之后这个对象不能再用。
func (k *LocalKMS) Wipe() {
	for v, b := range k.masters {
		Zero(b)
		delete(k.masters, v)
	}
	k.masters = nil
	k.pubs, k.privs, k.unwrap = map[Purpose]*ecdh.PublicKey{}, map[string]*ecdh.PrivateKey{}, map[Purpose]bool{}
}

func wrapAAD(ver string, p Purpose) []byte { return []byte("st-dek-v2:" + ver + "|" + kmsLabel(p)) }

func wrapKey(shared, ephPub, pub []byte, ver string, p Purpose) []byte {
	m := hmac.New(sha256.New, shared)
	m.Write([]byte("st-wrap-v2|" + ver + "|" + kmsLabel(p) + "|"))
	m.Write(ephPub)
	m.Write(pub)
	return m.Sum(nil)
}

// WrapDEK 实现 KMS：用该用途当前版本的 KEK 包裹 DEK。
// 格式：0x02 | len(label) u8 | label | 临时公钥(32) | GCM(nonce‖DEK‖tag)。
func (k *LocalKMS) WrapDEK(_ context.Context, p Purpose, dek []byte) ([]byte, string, error) {
	if err := checkKMSPurpose(p); err != nil {
		return nil, "", err
	}
	pub, err := k.pubFor(p)
	if err != nil {
		return nil, "", err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	shared, err := eph.ECDH(pub)
	if err != nil {
		return nil, "", err
	}
	defer Zero(shared)
	ephPub := eph.PublicKey().Bytes()
	wk := wrapKey(shared, ephPub, pub.Bytes(), k.current, p)
	defer Zero(wk)
	ct, err := gcmSeal(wk, dek, wrapAAD(k.current, p))
	if err != nil {
		return nil, "", err
	}
	label := kmsLabel(p)
	out := make([]byte, 0, 2+len(label)+len(ephPub)+len(ct))
	out = append(out, wrapV2, byte(len(label)))
	out = append(out, label...)
	out = append(out, ephPub...)
	return append(out, ct...), k.current, nil
}

func parseWrapped(w []byte) (label string, ephPub, ct []byte, err error) {
	bad := errors.New("crypto: 包裹的数据密钥格式不对")
	if len(w) < 2 || w[0] != wrapV2 {
		return "", nil, nil, bad
	}
	ll := int(w[1])
	if len(w) < 2+ll+32+legacyWrapN {
		return "", nil, nil, bad
	}
	return string(w[2 : 2+ll]), w[2+ll : 2+ll+32], w[2+ll+32:], nil
}

// UnwrapDEK 实现 KMS：用指定版本、指定用途的 KEK 解开 DEK。受限视图没有该用途的私钥时返回 ErrDecryptNotPermitted。
func (k *LocalKMS) UnwrapDEK(_ context.Context, p Purpose, wrapped []byte, ver string) ([]byte, error) {
	if err := checkKMSPurpose(p); err != nil {
		return nil, err
	}
	if len(wrapped) == legacyWrapN {
		// 旧格式：主密钥直接包裹，不区分用途，只有完整 KMS 能解
		if !k.full() {
			return nil, ErrDecryptNotPermitted
		}
		mk, ok := k.masters[ver]
		if !ok {
			return nil, fmt.Errorf("crypto: 未知的主密钥版本 %q", ver)
		}
		return gcmOpen(mk, wrapped, []byte("st-dek:"+ver))
	}
	label, ephPub, ct, err := parseWrapped(wrapped)
	if err != nil {
		return nil, err
	}
	if label != kmsLabel(p) {
		return nil, errors.New("crypto: 数据密钥的用途不匹配")
	}
	priv, err := k.privFor(ver, p)
	if err != nil {
		return nil, err
	}
	epk, err := ecdh.X25519().NewPublicKey(ephPub)
	if err != nil {
		return nil, errors.New("crypto: 包裹的数据密钥格式不对")
	}
	shared, err := priv.ECDH(epk)
	if err != nil {
		return nil, errors.New("crypto: 解包失败")
	}
	defer Zero(shared)
	wk := wrapKey(shared, ephPub, priv.PublicKey().Bytes(), ver, p)
	defer Zero(wk)
	return gcmOpen(wk, ct, wrapAAD(ver, p))
}

// RewrapDEK 实现 KMS：按包裹里记录的用途用当前版本重新包裹（对应云 KMS 的 ReEncrypt）。
// 旧格式不带用途，用当前主密钥按旧格式重新包裹；要迁到按用途包裹用 Envelope.RewrapFor。
func (k *LocalKMS) RewrapDEK(ctx context.Context, wrapped []byte, ver string) ([]byte, string, error) {
	if len(wrapped) == legacyWrapN {
		if !k.full() {
			return nil, "", ErrDecryptNotPermitted
		}
		dek, err := k.UnwrapDEK(ctx, purposeUnscoped, wrapped, ver)
		if err != nil {
			return nil, "", err
		}
		defer Zero(dek)
		ct, err := gcmSeal(k.masters[k.current], dek, []byte("st-dek:"+k.current))
		return ct, k.current, err
	}
	label, _, _, err := parseWrapped(wrapped)
	if err != nil {
		return nil, "", err
	}
	p := Purpose(label)
	if label == "unscoped" {
		p = purposeUnscoped
	}
	dek, err := k.UnwrapDEK(ctx, p, wrapped, ver)
	if err != nil {
		return nil, "", err
	}
	defer Zero(dek)
	return k.WrapDEK(ctx, p, dek)
}

func decodeKey(b64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, errors.New("不是合法的 base64")
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("需要 32 字节，实际 %d 字节", len(key))
	}
	return key, nil
}
