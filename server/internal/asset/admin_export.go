package asset

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
)

// AdminUnpause 是运营解除暂停（与 POST /api/admin/listings/{id}/unpause 同一实现，检查一条不少），
// 给风控事件处理弹窗的一键操作用。q 必须是事务；返回挂牌的模型（调用方提交后刷新行情）。
func AdminUnpause(ctx context.Context, q db.Querier, listingID, staffID int64, reason string, now time.Time) (string, error) {
	l, err := GetListing(ctx, q, listingID, true)
	if err != nil {
		return "", asHTTP(err)
	}
	return l.ModelCode, asHTTP(unpause(ctx, q, l, reasonReq{Reason: reason}, staffID, now))
}

// AdminDelist 是运营下架（与 POST /api/admin/listings/{id}/force-delist 同一实现，按违规下架），给风控事件一键「维持暂停并下架」用。
func AdminDelist(ctx context.Context, q db.Querier, listingID, staffID int64, reason string, now time.Time) (string, error) {
	l, err := GetListing(ctx, q, listingID, true)
	if err != nil {
		return "", asHTTP(err)
	}
	return l.ModelCode, asHTTP(forceDelist(ctx, q, l, reasonReq{Reason: reason}, staffID, now))
}

// AdminForcePause 同 ForcePause，另返回模型（「暂停该挂牌」）。
func AdminForcePause(ctx context.Context, q db.Querier, listingID, staffID int64, reason string, now time.Time) (string, error) {
	l, err := GetListing(ctx, q, listingID, true)
	if err != nil {
		return "", asHTTP(err)
	}
	return l.ModelCode, asHTTP(forcePause(ctx, q, l, reasonReq{Reason: reason}, staffID, now))
}
