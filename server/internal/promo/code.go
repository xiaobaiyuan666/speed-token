package promo

import (
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"strings"

	"speedtoken/server/internal/platform/crypto"
)

// 兑换码格式：16 位，字母表去掉易混的 0 O 1 I L，按 4 位一组用短横线展示（ABCD-EFGH-JKMN-PQRS）；
// 兑换时不分大小写、忽略空格与短横线。31^16 ≈ 2^79，配合每人每小时失败次数限制，猜中的概率可忽略。
const (
	CodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	CodeLen      = 16
)

// NewCode 生成一个随机兑换码（不带短横线）。
func NewCode() (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(CodeAlphabet)))
	for i := 0; i < CodeLen; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(CodeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// NormalizeCode 去掉空白与短横线并转大写；格式不对（长度、字符）返回空串。
func NormalizeCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch {
		case r == '-' || r == ' ' || r == '\t' || r == '\n' || r == '\r':
			continue
		case strings.ContainsRune(CodeAlphabet, r):
			b.WriteRune(r)
		default:
			return ""
		}
	}
	if b.Len() != CodeLen {
		return ""
	}
	return b.String()
}

// FormatCode 按 4 位一组加短横线。
func FormatCode(norm string) string {
	var parts []string
	for i := 0; i < len(norm); i += 4 {
		j := min(i+4, len(norm))
		parts = append(parts, norm[i:j])
	}
	return strings.Join(parts, "-")
}

// CodeHash 是库里存的码哈希（规范化后的 SHA-256 十六进制）。
func CodeHash(norm string) string { return hex.EncodeToString(crypto.SHA256([]byte(norm))) }

// CodeTail 是码的后 4 位（管理端、流水备注展示用）。
func CodeTail(norm string) string {
	if len(norm) < 4 {
		return norm
	}
	return norm[len(norm)-4:]
}
