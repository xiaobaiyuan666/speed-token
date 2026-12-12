// Package sealbox 是「egress 自持密钥对」的公钥封装：
// api 只持有 egress 的公钥（ST_EGRESS_SEAL_PUBLIC），把卖家出站代理的地址与凭证封装成密文存库；只有 egress 持有私钥
// （ST_EGRESS_SEAL_KEYS / ST_EGRESS_SEAL_KEYS_FILE），能解开。与主密钥体系（platform/crypto）完全独立：主密钥泄露解不开代理凭证，
// egress 泄露也拿不到主密钥。
//
// 算法：X25519（crypto/ecdh）临时密钥协商 + HKDF-SHA256 派生 AES-256-GCM 密钥（ECIES 形态），全部是标准库。
// 密文格式（二进制）：
//
//	0x01 | len(kid) 1 字节 | kid | 临时公钥 32 字节 | nonce 12 字节 | GCM 密文（含 16 字节标签）
//
// HKDF 的 salt = 临时公钥 ‖ 接收方公钥，info = "speedtoken-sealbox-v1|" + kid；GCM 的附加数据 = 密文头（版本到临时公钥）‖ 调用方 aad，
// 所以改 kid、换临时公钥、把密文挪给别的资产（aad 不同）都会解封失败。
//
// 密钥文本格式：kid:base64(32 字节)，私钥与公钥同形；kid 只允许字母、数字、- _ .，最长 32。私钥可以配多把（逗号分隔），第一把为当前，
// 其余是轮换前的旧钥，保留到卖家重新填写代理为止。
package sealbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
)

const (
	version  byte = 1
	keyLen        = 32
	nonceLen      = 12
	infoPref      = "speedtoken-sealbox-v1|"
)

var (
	// ErrUnknownKid 表示密文的 kid 不在本机私钥里（换了密钥对又没保留旧钥）。
	ErrUnknownKid = errors.New("sealbox: unknown kid")
	// ErrOpen 表示解封失败（被篡改、aad 不符、格式不对）。不区分具体原因，避免成为预言机。
	ErrOpen = errors.New("sealbox: open failed")
)

// PublicKey 是带 kid 的接收方公钥（api 用）。
type PublicKey struct {
	Kid string
	key *ecdh.PublicKey
}

// Bytes 返回 32 字节公钥。
func (p *PublicKey) Bytes() []byte { return p.key.Bytes() }

// String 返回 kid:base64 文本形式。
func (p *PublicKey) String() string {
	return p.Kid + ":" + base64.StdEncoding.EncodeToString(p.key.Bytes())
}

// Keyring 是 egress 持有的私钥集合：第一把为当前，其余为旧钥。并发安全；Wipe 后一律解封失败。
type Keyring struct {
	mu      sync.RWMutex
	current string
	keys    map[string]*ecdh.PrivateKey
	order   []string
}

func validKid(k string) bool {
	if k == "" || len(k) > 32 {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func splitKey(s string) (kid string, raw []byte, err error) {
	kid, b64, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || !validKid(kid) {
		return "", nil, errors.New("sealbox: 密钥格式应为 kid:base64")
	}
	raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(raw) != keyLen {
		return "", nil, errors.New("sealbox: 密钥应为 32 字节的 base64")
	}
	return kid, raw, nil
}

// ParsePublicKey 解析 kid:base64 公钥。错误信息不含密钥内容。
func ParsePublicKey(s string) (*PublicKey, error) {
	kid, raw, err := splitKey(s)
	if err != nil {
		return nil, err
	}
	k, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, errors.New("sealbox: 公钥无效")
	}
	return &PublicKey{Kid: kid, key: k}, nil
}

// ParseKeyring 解析逗号（或换行）分隔的 kid:base64 私钥列表，第一把为当前。kid 不能重复。错误信息不含密钥内容。
func ParseKeyring(s string) (*Keyring, error) {
	kr := &Keyring{keys: map[string]*ecdh.PrivateKey{}}
	for _, item := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if strings.TrimSpace(item) == "" {
			continue
		}
		kid, raw, err := splitKey(item)
		if err != nil {
			return nil, err
		}
		if _, dup := kr.keys[kid]; dup {
			return nil, fmt.Errorf("sealbox: kid %q 重复", kid)
		}
		k, err := ecdh.X25519().NewPrivateKey(raw)
		clear(raw)
		if err != nil {
			return nil, errors.New("sealbox: 私钥无效")
		}
		kr.keys[kid] = k
		kr.order = append(kr.order, kid)
		if kr.current == "" {
			kr.current = kid
		}
	}
	if kr.current == "" {
		return nil, errors.New("sealbox: 没有私钥")
	}
	return kr, nil
}

// Current 返回当前私钥对应的公钥（运维核对 api 的 ST_EGRESS_SEAL_PUBLIC 用）。
func (kr *Keyring) Current() *PublicKey {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	k := kr.keys[kr.current]
	if k == nil {
		return nil
	}
	return &PublicKey{Kid: kr.current, key: k.PublicKey()}
}

// Kids 返回全部 kid（第一把为当前）。
func (kr *Keyring) Kids() []string {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	return append([]string(nil), kr.order...)
}

// Wipe 丢弃全部私钥（ecdh.PrivateKey 不暴露可清零的内存，这里只断开引用）。
func (kr *Keyring) Wipe() {
	kr.mu.Lock()
	kr.keys, kr.order, kr.current = map[string]*ecdh.PrivateKey{}, nil, ""
	kr.mu.Unlock()
}

// GenerateKey 生成一对新密钥，返回私钥与公钥的 kid:base64 文本（sealbox-keygen 子命令用）。
func GenerateKey(kid string) (priv, pub string, err error) {
	if !validKid(kid) {
		return "", "", errors.New("sealbox: kid 只允许字母、数字、- _ .，最长 32")
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return kid + ":" + base64.StdEncoding.EncodeToString(k.Bytes()), kid + ":" + base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

func deriveAEAD(shared, ephPub, recipPub []byte, kid string) (cipher.AEAD, error) {
	salt := make([]byte, 0, 2*keyLen)
	salt = append(append(salt, ephPub...), recipPub...)
	key, err := hkdf.Key(sha256.New, shared, salt, infoPref+kid, 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal 用接收方公钥封装 plaintext；aad 是调用方绑定的上下文（例如资产 ID），解封时必须相同。
func Seal(pub *PublicKey, plaintext, aad []byte) ([]byte, error) {
	if pub == nil || pub.key == nil {
		return nil, errors.New("sealbox: 未配置公钥")
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := eph.ECDH(pub.key)
	if err != nil {
		return nil, err
	}
	defer clear(shared)
	ephPub := eph.PublicKey().Bytes()
	aead, err := deriveAEAD(shared, ephPub, pub.key.Bytes(), pub.Kid)
	if err != nil {
		return nil, err
	}
	head := make([]byte, 0, 2+len(pub.Kid)+keyLen+nonceLen)
	head = append(head, version, byte(len(pub.Kid)))
	head = append(head, pub.Kid...)
	head = append(head, ephPub...)
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ad := append(append([]byte(nil), head...), aad...)
	out := append(head, nonce...)
	return aead.Seal(out, nonce, plaintext, ad), nil
}

// Kid 返回密文头里的 kid（不解封）。
func Kid(sealed []byte) (string, error) {
	if len(sealed) < 2 || sealed[0] != version {
		return "", ErrOpen
	}
	n := int(sealed[1])
	if len(sealed) < 2+n {
		return "", ErrOpen
	}
	return string(sealed[2 : 2+n]), nil
}

// Open 解封。kid 不在本机返回 ErrUnknownKid，其余失败一律 ErrOpen。返回的明文由调用方用完后清零。
func (kr *Keyring) Open(sealed, aad []byte) ([]byte, error) {
	kid, err := Kid(sealed)
	if err != nil {
		return nil, err
	}
	kr.mu.RLock()
	priv := kr.keys[kid]
	kr.mu.RUnlock()
	if priv == nil {
		return nil, ErrUnknownKid
	}
	headLen := 2 + len(kid) + keyLen
	if len(sealed) < headLen+nonceLen+16 {
		return nil, ErrOpen
	}
	ephPub := sealed[2+len(kid) : headLen]
	ek, err := ecdh.X25519().NewPublicKey(ephPub)
	if err != nil {
		return nil, ErrOpen
	}
	shared, err := priv.ECDH(ek)
	if err != nil {
		return nil, ErrOpen
	}
	defer clear(shared)
	aead, err := deriveAEAD(shared, ephPub, priv.PublicKey().Bytes(), kid)
	if err != nil {
		return nil, ErrOpen
	}
	ad := append(append([]byte(nil), sealed[:headLen]...), aad...)
	nonce := sealed[headLen : headLen+nonceLen]
	pt, err := aead.Open(nil, nonce, sealed[headLen+nonceLen:], ad)
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}
