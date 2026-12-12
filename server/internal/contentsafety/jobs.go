package contentsafety

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/retention"
)

// purgeBatch 是正文清除每批处理的行数（避免一次锁太多行）。
const purgeBatch = 2000

// PurgeBodies 清除到期正文（任务 contentsafety.body_purge，每小时）：body_purge_at 已到、不在法律保全期的命中，
// body_enc 置空、写 body_purged_at（正文 6 个月）。返回清除的行数。
func PurgeBodies(ctx context.Context, q db.Querier, now time.Time) (int64, error) {
	var total int64
	for {
		tag, err := q.Exec(ctx, `UPDATE content_hits SET body_enc = NULL, body_purged_at = $1
			WHERE id IN (SELECT id FROM content_hits WHERE body_enc IS NOT NULL AND body_purge_at <= $1
				AND (legal_hold_until IS NULL OR legal_hold_until <= $1) LIMIT $2)`, now, purgeBatch)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < purgeBatch {
			return total, nil
		}
	}
}

// CleanupHits 删除超过留存期的命中元数据（任务 contentsafety.cleanup，每天）：created_at 早于
// retention.MetadataLogCutoff(now, content_hit_meta_days)（不低于 190 天）、不在法律保全期的行；查看申请随之级联删除。
func CleanupHits(ctx context.Context, q db.Querier, metaDays int, now time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `DELETE FROM content_hits WHERE created_at < $1 AND (legal_hold_until IS NULL OR legal_hold_until <= $2)`,
		retention.MetadataLogCutoff(now, metaDays), now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
