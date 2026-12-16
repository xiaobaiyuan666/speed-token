package verification

import (
	"context"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 旧的重测不能给新一轮暂停、人工接管或已经换过凭据的挂牌放行。
// 开始前核对一次，返回时锁定挂牌再次核对。旧报告保留已有的探测成本和证据。
func (s *Service) recoveryCurrent(ctx context.Context, q db.Querier, rep *reportRow, lock bool) (bool, error) {
	if rep.Trigger == enum.TriggerChange || rep.Trigger == enum.TriggerListing {
		return true, nil
	}
	auto := isAutoRetest(rep)
	if !auto && !lock {
		return true, nil
	}
	query := `SELECT CASE
 WHEN l.status<>$2 THEN NOT $3::bool
 WHEN l.paused_at>$4 OR a.current_version_id IS DISTINCT FROM $5::bigint OR
		(r.recovery_reason IS NOT NULL AND r.recovery_reason IS DISTINCT FROM l.pause_reason) THEN false
 WHEN NOT $3::bool THEN true
 ELSE l.paused_by=$6 AND l.paused_at>$7
   AND (l.pause_reason=$8 OR (l.pause_reason=ANY($9) AND EXISTS(
     SELECT 1 FROM listing_auto_retests t WHERE t.listing_id=l.id AND t.last_report_id=$10
       AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason AND t.human_reason IS NULL)))
   AND EXISTS (SELECT 1 FROM users u JOIN seller_profiles sp ON sp.user_id=u.id
     WHERE u.id=l.seller_id AND u.status=$11 AND u.can_sell AND sp.status=$12)
 END FROM listings l JOIN assets a ON a.id=l.asset_id JOIN verification_reports r ON r.id=$10 WHERE l.id=$1`
	if lock {
		query += " FOR UPDATE OF l"
	}
	var current *bool
	err := q.QueryRow(ctx, query, rep.ListingID, enum.ListingPaused, auto, rep.CreatedAt, rep.AssetVersionID, enum.PausedBySystem, s.now().Add(-pauseLimit(ctx, s.Settings)), enum.PauseUpstreamAuth, AutoRetestReasons, rep.ID, enum.UserActive, enum.SellerApproved).Scan(&current)
	return current != nil && *current, err
}

func (s *Service) cancelRecovery(ctx context.Context, rep *reportRow) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE verification_reports SET state=$2, error_code='superseded',
     finished_at=now(),lease_until=NULL,updated_at=now()
     WHERE id=$1 AND state=$3 AND attempts=$4`, rep.ID, StateCancelled, StateRunning, rep.Attempts)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errFenced
		}
		return s.Channel.Release(ctx, tx, rep.ListingID, rep.ID)
	})
}
