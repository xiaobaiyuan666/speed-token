package apikey

import (
	"context"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// Playground 专用 Key。
//
// 平台只存 Key 的哈希，控制台拿不到买家已有 Key 的明文；Playground 又要在服务端用买家自己的 Key 走真实网关链路
// （鉴权、限速、余额、选路、计费、赠送余额规则全部照常）。做法：每个买家一把 created_via = playground 的专用 Key，
// 明文由 playground 模块用 HMAC(ST_HASH_PEPPER, 每把 Key 的随机盐) 在服务端派生，库里仍只存哈希，明文从不下发浏览器。
// 这把 Key 在 API Key 列表里照常可见：可设额度、模型范围、停用、删除（删除后再开通会换一把），不能重置（rotate 拒绝）。

// PlaygroundKeyName 是 Playground 专用 Key 的名称。
const PlaygroundKeyName = "Playground"

// CreatePlaygroundTx 在调用方的事务里建一把 Playground 专用 Key（明文 secret 由调用方派生）。
// 与手动创建同一套校验：账号状态、每账号 20 把上限、首次建 Key 的隐私披露确认、审计 api_key.create。
func CreatePlaygroundTx(ctx context.Context, tx pgx.Tx, userID int64, secret string, disclosureAck bool, ip, ua string, verify func(pgx.Tx) error) (*Key, error) {
	c, err := createTx(ctx, tx, createInput{UserID: userID, VerifyDevice: verify, Spec: Spec{Name: PlaygroundKeyName, RouteSource: enum.RouteAny},
		Via: enum.KeyViaPlayground, DisclosureAck: disclosureAck, IP: ip, UA: ua, Secret: secret})
	if err != nil {
		return nil, err
	}
	return c.Key, nil
}

// GetKey 读本人的一把未删除 Key（不存在或不是本人的返回 404 错误）。
func GetKey(ctx context.Context, q db.Querier, userID, keyID int64) (*Key, error) {
	return get(ctx, q, userID, keyID, false)
}

// DisclosureAcked 报告用户是否已确认过建 Key 的隐私披露（首次建 Key 要确认）。
func DisclosureAcked(ctx context.Context, q db.Querier, userID int64) (bool, error) {
	var acked bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_key_disclosure_acks WHERE user_id = $1 AND disclosure_code = $2)`,
		userID, DisclosureCode).Scan(&acked)
	return acked, err
}

// KYCGate 是建 Key 的实名闸门（buy_requires_kyc = true 时未实名 403 kyc_required），Playground 开通专用 Key 时同样适用。
func KYCGate(ctx context.Context, d *app.Deps, userID int64) error {
	return (&service{d: d}).kycGate(ctx, userID)
}
