package asset

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
)

// ForcePause 是运营强制暂停（与 POST /api/admin/listings/{id}/force-pause 同一实现），给 review 的免审抽查「强制暂停」用。
// q 必须是事务；必填原因。已被运营暂停的返回 409。
func ForcePause(ctx context.Context, q db.Querier, listingID, staffID int64, reason string, now time.Time) error {
	l, err := GetListing(ctx, q, listingID, true)
	if err != nil {
		return err
	}
	return forcePause(ctx, q, l, reasonReq{Reason: reason}, staffID, now)
}
