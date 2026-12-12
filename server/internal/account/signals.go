package account

import (
	"context"
	"time"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
)

// 设备指纹、登录与调用 IP、上游主机名写入 identity_signals，供人工核查，不自动暂挂。
// 原值不落库，只存 crypto.Hasher 的 HMAC；同一用户同一信号只一行，再次出现时更新 last_seen_at。

// DeviceHeader 是前端上报设备标识的请求头（浏览器本地生成并持久化的随机串，不是硬件指纹）。
const DeviceHeader = "X-ST-Device-Id"

// RecordSignal 记录一条关联比对信号（raw 是原值：IP、设备标识、付款账号、上游主机名）；hasher 为 nil 或原值为空时跳过。
// 供 account（登录 IP、设备）以及 gateway（调用 IP）、payment（付款账户）复用；实现在 account/signals（asset 直接用子包，避免 import 环）。
func RecordSignal(ctx context.Context, q db.Querier, hasher *crypto.Hasher, userID int64, kind int16, raw string, now time.Time) error {
	return signals.Record(ctx, q, hasher, userID, kind, raw, now)
}

func normalizeSignal(kind int16, raw string) string { return signals.Normalize(kind, raw) }
