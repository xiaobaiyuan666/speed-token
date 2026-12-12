package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // TOTP（RFC 6238）规定用 HMAC-SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// argon2id 参数（OWASP 推荐的最低配置：19 MiB、2 轮、1 并行）。改参数不影响已有哈希，校验按哈希里记录的参数。
const (
	argonMemory  = 19 * 1024
	argonTime    = 2
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

// HashPassword 用 argon2id 生成 PHC 格式哈希。
func HashPassword(pw string) (string, error) {
	if len(pw) < 8 {
		return "", errors.New("密码至少 8 位")
	}
	if len(pw) > 128 {
		return "", errors.New("密码过长")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// VerifyPassword 校验密码；哈希格式不对也返回 false。
func VerifyPassword(pw, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var ver int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &ver); err != nil || ver != argon2.Version {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := b64.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---- TOTP（后台强制两步验证，auth、7.9）----

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret 生成 160 位 TOTP 密钥（base32，无填充）。存库时用 crypto 信封加密到 staff.totp_secret_enc。
func NewTOTPSecret() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b32.EncodeToString(b)
}

// TOTPURI 返回给认证器 App 扫码用的 otpauth URI。
func TOTPURI(issuer, account, secret string) string {
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=6&period=30", issuer, account, secret, issuer)
}

// TOTPCode 计算时刻 t 的 6 位验证码。
func TOTPCode(secret string, t time.Time) (string, error) {
	return totpAt(secret, uint64(t.Unix()/30))
}

func totpAt(secret string, step uint64) (string, error) {
	key, err := b32.DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil {
		return "", errors.New("TOTP 密钥格式不对")
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], step)
	h := hmac.New(sha1.New, key)
	h.Write(msg[:])
	sum := h.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1_000_000), nil
}

// VerifyTOTP 校验验证码，允许前后各一个 30 秒窗口。返回匹配到的时间步，调用方应记录并拒绝重复使用同一步（防重放）。
func VerifyTOTP(secret, code string, t time.Time) (step int64, ok bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return 0, false
	}
	cur := t.Unix() / 30
	for _, d := range []int64{0, -1, 1} {
		c, err := totpAt(secret, uint64(cur+d))
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(c), []byte(code)) == 1 {
			return cur + d, true
		}
	}
	return 0, false
}

// ---- 手机号 ----

var cnMobile = regexp.MustCompile(`^1[3-9]\d{9}$`)

// NormalizePhone 规范化中国大陆手机号（去空格、去 +86），不合法返回错误。
func NormalizePhone(s string) (string, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "+86"), "86")
	if !cnMobile.MatchString(s) {
		return "", errors.New("手机号格式不对")
	}
	return s, nil
}

// MaskPhone 脱敏为 138****1234。
func MaskPhone(p string) string {
	if len(p) != 11 {
		return "***"
	}
	return p[:3] + "****" + p[7:]
}
