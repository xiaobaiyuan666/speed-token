// Package crypto 实现卖家上游 Key 等敏感字段的信封加密。
//
//  1. 每次加密生成一个随机 256 位数据密钥（DEK）。
//  2. 用 DEK 以 AES-256-GCM 加密明文，附加认证数据（AAD）绑定所属行（如 "asset:<id>"），防止密文被挪到别的行。
//  3. DEK 由 KMS 主密钥包裹后存 dek_wrapped，并记录 kek_version。
//  4. api 进程只有加密权限（EncryptOnly）；解密只在 worker、probe 进程（Envelope）。
//     例外是按用途区分的解密（SealFor / OpenFor）：用途既绑进正文 AAD，也决定用哪把 KEK 包裹 DEK（每个用途一把 KEK）。
//     api 拿到的 KMS 是受限视图（LocalKMS.Restrict），只有 engine_user_key、totp_secret 两把 KEK 的解包能力和其他 KEK 的
//     加密能力，所以卖家上游 Key 等其他用途在 api 进程里从密码学上解不开，不靠 Scoped 的用途检查。
//  5. 主密钥轮换：Rewrap / RewrapFor 只重新包裹 DEK，不重加密正文。
//
// 开发环境的 KMS 是 LocalKMS：主密钥来自环境变量 ST_MASTER_KEY（base64 编码的 32 字节）。
// 生产接入云 KMS 时实现 KMS 接口即可，调用方不变。KMS 解密调用要进审计，由调用方用 audit 记录。
package crypto

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// KMS 按用途包裹和解开数据密钥。每个用途一把 KEK：生产 KMS 按用途用不同的 key id（或在 encryption context 里带上用途），
// 这样进程权限能用 IAM 分开（api 只有 engine_user_key、totp_secret 的 Decrypt）。用途 "" 表示不带用途的旧接口（Seal / Open）。
type KMS interface {
	// WrapDEK 用该用途当前版本的 KEK 包裹 DEK，返回密文和主密钥版本。
	WrapDEK(ctx context.Context, p Purpose, dek []byte) (wrapped []byte, kekVersion string, err error)
	// UnwrapDEK 用该用途指定版本的 KEK 解开 DEK；没有该用途的解包权限返回 ErrDecryptNotPermitted。
	UnwrapDEK(ctx context.Context, p Purpose, wrapped []byte, kekVersion string) ([]byte, error)
	// RewrapDEK 用当前版本重新包裹（用途不变），对应云 KMS 的 ReEncrypt。
	RewrapDEK(ctx context.Context, wrapped []byte, kekVersion string) ([]byte, string, error)
}

// Sealed 是一次信封加密的结果，对应表里的三列：*_cipher / dek_wrapped / kek_version。
type Sealed struct {
	Ciphertext []byte // nonce(12) || GCM 密文
	WrappedDEK []byte
	KEKVersion string
}

// Pack 把 Sealed 打包成一个字节串，用于只有一列密文的字段（staff.totp_secret_enc、identity_verifications.id_no_enc、
// payout_accounts.account_no_enc、verification_questions.payload_enc）。assets 表按文档分三列存，不用 Pack。
// 格式：0x01 | len(kek_version) u8 | kek_version | len(wrapped) u16 | wrapped | ciphertext。
func (s Sealed) Pack() []byte {
	out := make([]byte, 0, 4+len(s.KEKVersion)+len(s.WrappedDEK)+len(s.Ciphertext))
	out = append(out, 1, byte(len(s.KEKVersion)))
	out = append(out, s.KEKVersion...)
	out = append(out, byte(len(s.WrappedDEK)>>8), byte(len(s.WrappedDEK)))
	out = append(out, s.WrappedDEK...)
	return append(out, s.Ciphertext...)
}

// Unpack 是 Pack 的逆运算。
func Unpack(b []byte) (Sealed, error) {
	bad := errors.New("crypto: 打包格式不对")
	if len(b) < 2 || b[0] != 1 {
		return Sealed{}, bad
	}
	vl := int(b[1])
	if len(b) < 2+vl+2 {
		return Sealed{}, bad
	}
	ver := string(b[2 : 2+vl])
	p := 2 + vl
	wl := int(b[p])<<8 | int(b[p+1])
	p += 2
	if len(b) < p+wl {
		return Sealed{}, bad
	}
	return Sealed{KEKVersion: ver, WrappedDEK: append([]byte{}, b[p:p+wl]...), Ciphertext: append([]byte{}, b[p+wl:]...)}, nil
}

// Purpose 是密文的用途标签。SealFor / OpenFor 把它绑进 AAD（"st-purpose:<purpose>|<aad>"），
// 所以用一个用途的权限解不开另一个用途的密文。新密文一律用 SealFor；Seal / Open 是不带用途的旧接口，只有完整权限能解。
type Purpose string

const (
	PurposeUpstreamKey    Purpose = "upstream_key"    // 卖家上游 Key（assets.api_key_cipher），只有 worker、probe 能解
	PurposeEngineUserKey  Purpose = "engine_user_key" // 买家在引擎里的 Key（engine_user_keys），api 也能解（网关调 LiteLLM 用）
	PurposeTOTPSecret     Purpose = "totp_secret"     // staff.totp_secret_enc
	PurposeIDNo           Purpose = "id_no"           // identity_verifications.id_no_enc
	PurposeAccountNo      Purpose = "account_no"      // payout_accounts.account_no_enc
	PurposeVerifyQuestion Purpose = "verify_question" // verification_questions.payload_enc
	// PurposeContentHit 是内容安全命中留存的正文（content_hits.body_enc）。api 也能解：
	// 只在两人审批通过后的「查看正文」接口里解开（写 kms.decrypt 审计），明文不进日志、不进 audit_logs。
	PurposeContentHit Purpose = "content_hit"
	// PurposeChannelSecret 是管理端「系统设置 › 渠道与站点」里填的渠道密钥（channel_secrets.cipher）：
	// 阿里云 AccessKey Secret、微信支付商户私钥与 APIv3 密钥、支付宝应用私钥与证书、群机器人地址与加签密钥等。
	// api、worker 能解（发短信、下单与回调验签、查单退款、护栏、邮件、告警转发）；probe 不能解（不用这些渠道，暴露面最大）。
	PurposeChannelSecret Purpose = "channel_secret"
)

const purposeAADPrefix = "st-purpose:"

func purposeAAD(p Purpose, aad string) (string, error) {
	if p == "" || strings.ContainsAny(string(p), "|:") {
		return "", errors.New("crypto: 用途标签为空或含非法字符")
	}
	if aad == "" {
		return "", errors.New("crypto: AAD 不能为空（须绑定所属行，如 asset:<id>）")
	}
	return purposeAADPrefix + string(p) + "|" + aad, nil
}

// Encrypter 只能加密。api 进程拿到的是这个接口。
type Encrypter interface {
	Seal(ctx context.Context, plaintext []byte, aad string) (Sealed, error)
	// SealFor 按用途加密（新代码一律用它）。
	SealFor(ctx context.Context, p Purpose, plaintext []byte, aad string) (Sealed, error)
}

// Decrypter 能解密。只给 worker、probe。
type Decrypter interface {
	Encrypter
	PurposeOpener
	Open(ctx context.Context, s Sealed, aad string) ([]byte, error)
	Rewrap(ctx context.Context, s Sealed) (Sealed, error)
	// RewrapFor 按用途重新包裹，也用于把旧格式（主密钥直接包裹）迁到按用途包裹。
	RewrapFor(ctx context.Context, p Purpose, s Sealed) (Sealed, error)
}

// PurposeOpener 按用途解密。所有进程都有：api 的实现（Scoped）只允许 PurposeEngineUserKey、PurposeTOTPSecret，worker、probe 的允许全部用途。
// 没有权限时返回 ErrDecryptNotPermitted。
type PurposeOpener interface {
	OpenFor(ctx context.Context, p Purpose, s Sealed, aad string) ([]byte, error)
}

// ErrDecryptNotPermitted 表示当前进程没有解密权限。
var ErrDecryptNotPermitted = errors.New("crypto: 当前进程没有解密权限")

// Envelope 是完整的信封加密实现。
type Envelope struct{ kms KMS }

// NewEnvelope 返回可加解密的实现。
func NewEnvelope(k KMS) *Envelope { return &Envelope{kms: k} }

// EncryptOnly 包装 Envelope，只暴露加密。
type EncryptOnly struct{ e *Envelope }

// NewEncryptOnly 返回只能加密的实现。传入 *LocalKMS 时自动换成不含任何解包能力的受限视图。
func NewEncryptOnly(k KMS) EncryptOnly {
	if lk, ok := k.(*LocalKMS); ok {
		k = lk.Restrict()
	}
	return EncryptOnly{e: NewEnvelope(k)}
}

// Seal 加密。
func (o EncryptOnly) Seal(ctx context.Context, plaintext []byte, aad string) (Sealed, error) {
	return o.e.Seal(ctx, plaintext, aad)
}

// SealFor 按用途加密。
func (o EncryptOnly) SealFor(ctx context.Context, p Purpose, plaintext []byte, aad string) (Sealed, error) {
	return o.e.SealFor(ctx, p, plaintext, aad)
}

// Scoped 能加密，并且只能解开允许的用途的密文。api 进程用 NewScoped(kms, PurposeEngineUserKey, PurposeTOTPSecret)。
// 用途检查只是第一道；传入 *LocalKMS 时自动换成只含 allowed 用途解包密钥的受限视图（密码学隔离）。
type Scoped struct {
	e       *Envelope
	allowed map[Purpose]bool
}

// NewScoped 返回只能解开 allowed 用途的实现。
func NewScoped(k KMS, allowed ...Purpose) *Scoped {
	m := make(map[Purpose]bool, len(allowed))
	for _, p := range allowed {
		m[p] = true
	}
	if lk, ok := k.(*LocalKMS); ok {
		k = lk.Restrict(allowed...)
	}
	return &Scoped{e: NewEnvelope(k), allowed: m}
}

// Seal 加密（不带用途）。
func (s *Scoped) Seal(ctx context.Context, plaintext []byte, aad string) (Sealed, error) {
	return s.e.Seal(ctx, plaintext, aad)
}

// SealFor 按用途加密。
func (s *Scoped) SealFor(ctx context.Context, p Purpose, plaintext []byte, aad string) (Sealed, error) {
	return s.e.SealFor(ctx, p, plaintext, aad)
}

// OpenFor 解密；用途不在允许清单内返回 ErrDecryptNotPermitted。
func (s *Scoped) OpenFor(ctx context.Context, p Purpose, sealed Sealed, aad string) ([]byte, error) {
	if !s.allowed[p] {
		countDecrypt(p, ErrDecryptNotPermitted)
		return nil, ErrDecryptNotPermitted
	}
	return s.e.OpenFor(ctx, p, sealed, aad)
}

// SealFor 按用途加密：用途标签绑进 AAD。
func (e *Envelope) SealFor(ctx context.Context, p Purpose, plaintext []byte, aad string) (Sealed, error) {
	full, err := purposeAAD(p, aad)
	if err != nil {
		return Sealed{}, err
	}
	return e.seal(ctx, p, plaintext, full)
}

// OpenFor 按用途解密（Envelope 允许全部用途）。调用方用完明文后应调用 Zero 清零，不得写日志。
func (e *Envelope) OpenFor(ctx context.Context, p Purpose, s Sealed, aad string) ([]byte, error) {
	full, err := purposeAAD(p, aad)
	if err != nil {
		return nil, err
	}
	return e.open(ctx, p, s, full)
}

// Seal 用新的 DEK 加密 plaintext，AAD 绑定所属行。不带用途的旧接口，新代码用 SealFor。
func (e *Envelope) Seal(ctx context.Context, plaintext []byte, aad string) (Sealed, error) {
	if aad == "" {
		return Sealed{}, errors.New("crypto: AAD 不能为空（须绑定所属行，如 asset:<id>）")
	}
	if strings.HasPrefix(aad, purposeAADPrefix) {
		return Sealed{}, errors.New("crypto: AAD 不能以 st-purpose: 开头（按用途加密请用 SealFor）")
	}
	return e.seal(ctx, "", plaintext, aad)
}

func (e *Envelope) seal(ctx context.Context, p Purpose, plaintext []byte, aad string) (Sealed, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return Sealed{}, err
	}
	defer Zero(dek)
	ct, err := gcmSeal(dek, plaintext, []byte(aad))
	if err != nil {
		return Sealed{}, err
	}
	wrapped, ver, err := e.kms.WrapDEK(ctx, p, dek)
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Ciphertext: ct, WrappedDEK: wrapped, KEKVersion: ver}, nil
}

// Open 解密不带用途的密文（Seal 的结果）。调用方用完明文后应调用 Zero 清零，不得写日志。
func (e *Envelope) Open(ctx context.Context, s Sealed, aad string) ([]byte, error) {
	if strings.HasPrefix(aad, purposeAADPrefix) {
		return nil, errors.New("crypto: 带用途的密文请用 OpenFor")
	}
	return e.open(ctx, "", s, aad)
}

func (e *Envelope) open(ctx context.Context, p Purpose, s Sealed, aad string) ([]byte, error) {
	dek, err := e.kms.UnwrapDEK(ctx, p, s.WrappedDEK, s.KEKVersion)
	countDecrypt(p, err)
	if err != nil {
		return nil, err
	}
	defer Zero(dek)
	return gcmOpen(dek, s.Ciphertext, []byte(aad))
}

// Rewrap 用当前主密钥重新包裹 DEK（主密钥轮换），用途不变，正文密文不变。
func (e *Envelope) Rewrap(ctx context.Context, s Sealed) (Sealed, error) {
	wrapped, ver, err := e.kms.RewrapDEK(ctx, s.WrappedDEK, s.KEKVersion)
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Ciphertext: s.Ciphertext, WrappedDEK: wrapped, KEKVersion: ver}, nil
}

// RewrapFor 按用途 p 用当前版本重新包裹 DEK，正文密文不变。旧格式（主密钥直接包裹）的 SealFor 密文用它迁到按用途包裹，
// 迁移后受限进程（api）才能解开它允许的用途。
func (e *Envelope) RewrapFor(ctx context.Context, p Purpose, s Sealed) (Sealed, error) {
	if _, err := purposeAAD(p, "x"); err != nil {
		return Sealed{}, err
	}
	dek, err := e.kms.UnwrapDEK(ctx, p, s.WrappedDEK, s.KEKVersion)
	if err != nil {
		return Sealed{}, err
	}
	defer Zero(dek)
	wrapped, ver, err := e.kms.WrapDEK(ctx, p, dek)
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Ciphertext: s.Ciphertext, WrappedDEK: wrapped, KEKVersion: ver}, nil
}

func gcmSeal(key, plaintext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plaintext, aad), nil
}

func gcmOpen(key, ct, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ct) < g.NonceSize() {
		return nil, errors.New("crypto: 密文太短")
	}
	pt, err := g.Open(nil, ct[:g.NonceSize()], ct[g.NonceSize():], aad)
	if err != nil {
		return nil, errors.New("crypto: 解密失败（密文、AAD 或密钥不匹配）")
	}
	return pt, nil
}

// Zero 把字节切片清零。
func Zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// GenerateKeyB64 生成一把新的 32 字节 base64 主密钥（写 .env 用）。
func GenerateKeyB64() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Hasher 计算查重与关联比对用的哈希（证件号、收付款账户号、设备指纹等，*_hash 列）。
// 用带密钥的 HMAC-SHA256，防止对低熵的证件号做彩虹表反查；密钥是 ST_HASH_PEPPER，不能轮换（轮换即全部重算）。
type Hasher struct{ pepper []byte }

// NewHasher 创建 Hasher。
func NewHasher(pepper string) (*Hasher, error) {
	if len(pepper) < 16 {
		return nil, errors.New("ST_HASH_PEPPER 至少 16 个字符")
	}
	return &Hasher{pepper: []byte(pepper)}, nil
}

// Hash 返回规范化（去空格、转大写）后的 HMAC 十六进制串。kind 区分用途，相同值在不同用途下哈希不同。
func (h *Hasher) Hash(kind, value string) string {
	m := hmac.New(sha256.New, h.pepper)
	m.Write([]byte(kind))
	m.Write([]byte{0})
	m.Write([]byte(strings.ToUpper(strings.Join(strings.Fields(value), ""))))
	return hex.EncodeToString(m.Sum(nil))
}

// MAC 返回不做任何规范化的 HMAC-SHA256 十六进制串（kind 区分用途）。用于需要逐字区分的值：内容安全已通过分片的
// Redis 缓存键、传给审核服务的 accountId（Redis 与服务商那里只有 HMAC，没有正文和用户 ID）。
func (h *Hasher) MAC(kind string, value []byte) string {
	m := hmac.New(sha256.New, h.pepper)
	m.Write([]byte(kind))
	m.Write([]byte{0})
	m.Write(value)
	return hex.EncodeToString(m.Sum(nil))
}

// SHA256 返回 SHA-256 摘要（API Key 的 key_hash 列：高熵随机串，不需要加盐）。
func SHA256(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// Fingerprint 返回「SHA-256 前 16 位十六进制 + 后四位明文」，用于上游 Key 的展示与查重（assets.api_key_fingerprint）。
func Fingerprint(secret string) string {
	s := sha256.Sum256([]byte(secret))
	tail := secret
	if len(tail) > 4 {
		tail = tail[len(tail)-4:]
	}
	return hex.EncodeToString(s[:])[:16] + "…" + tail
}

// Tail 返回末尾 n 个字符（证件号、账号的 *_tail 列）。
func Tail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// DenyUnwrap 包一层 KMS：列出的用途不许解包（UnwrapDEK 返回 ErrDecryptNotPermitted），加密与重新包裹照转。
// 开发环境 worker、probe 拿完整本地 KMS 时用它去掉不该有的解包权限（内容安全命中正文只在 api 解）。
func DenyUnwrap(k KMS, deny ...Purpose) KMS {
	m := make(map[Purpose]bool, len(deny))
	for _, p := range deny {
		m[p] = true
	}
	return denyKMS{k: k, deny: m}
}

type denyKMS struct {
	k    KMS
	deny map[Purpose]bool
}

func (d denyKMS) WrapDEK(ctx context.Context, p Purpose, dek []byte) ([]byte, string, error) {
	return d.k.WrapDEK(ctx, p, dek)
}

func (d denyKMS) UnwrapDEK(ctx context.Context, p Purpose, wrapped []byte, kekVersion string) ([]byte, error) {
	if d.deny[p] {
		return nil, ErrDecryptNotPermitted
	}
	return d.k.UnwrapDEK(ctx, p, wrapped, kekVersion)
}

func (d denyKMS) RewrapDEK(ctx context.Context, wrapped []byte, kekVersion string) ([]byte, string, error) {
	return d.k.RewrapDEK(ctx, wrapped, kekVersion)
}
