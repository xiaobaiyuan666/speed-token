package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"speedtoken/server/internal/platform/redisx"
)

// 平台托管账号的一次性交接码：管理端签发、前台换会话。Redis 里只存令牌的 SHA-256，值为「用户 ID:后台账号 ID」。

// HandoffTTL 是交接码有效期。
const HandoffTTL = 60 * time.Second

// HandoffKey 是交接码在 Redis 里的键。
func HandoffKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return redisx.Key("auth", "handoff", hex.EncodeToString(sum[:]))
}
