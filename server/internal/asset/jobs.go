package asset

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 定时任务（worker）。每个挂牌单独一个事务，单条失败不影响其他。

func listingIDs(ctx context.Context, q db.Querier, sql string, args ...any) ([]int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func eachListing(ctx context.Context, d *app.Deps, ids_ []int64, fn func(tx pgx.Tx, l *Listing) error) {
	var models []string
	for _, id := range ids_ {
		var code string
		var before int16
		var after int16
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := GetListing(ctx, tx, id, true)
			if err != nil {
				return err
			}
			code, before = l.ModelCode, l.Status
			err = fn(tx, l)
			after = l.Status
			return err
		})
		if err != nil && d.Log != nil {
			d.Log.Error("asset: job item failed", "listing", ids.Format(ids.Listing, id), "err", err)
		}
		if err == nil && before != after {
			models = append(models, code)
		}
	}
	listingsync.RefreshMarket(ctx, d, models...)
}

// RunPauseTimeout 是 asset.pause_timeout：连续暂停超过 pause_max_days（30 天）的挂牌自动下架（第 3 节 PAUSED → DELISTED）。
func RunPauseTimeout(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	days := settingInt(ctx, d.Settings, "pause_max_days", 30)
	cut := now.Add(-time.Duration(days) * 24 * time.Hour)
	lids, err := listingIDs(ctx, d.DB, `SELECT id FROM listings WHERE status = $1 AND paused_at < $2 ORDER BY id LIMIT 500`, enum.ListingPaused, cut)
	if err != nil {
		return err
	}
	eachListing(ctx, d, lids, func(tx pgx.Tx, l *Listing) error {
		if l.Status != enum.ListingPaused || l.PausedAt == nil || !l.PausedAt.Before(cut) {
			return nil
		}
		if err := Transition(ctx, tx, l, Move{To: enum.ListingDelisted, ActorType: enum.ActorSystem, Note: "暂停超过 pause_max_days", Now: now,
			Action: "listing.pause_timeout"}); err != nil {
			return err
		}
		return CancelVerification(ctx, tx, l.ID, "delisted")
	})
	return nil
}

// RunIdleCheck 是 asset.idle_check：已上架满 7 天、近 7 天没有任何成功请求（真实流量 listing_stats_5m、探针含探活 verification_probe_calls）的挂牌暂停，
// pause_reason = idle（5.3）。重新验真通过后自动恢复。
func RunIdleCheck(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	cut := now.Add(-7 * 24 * time.Hour)
	lids, err := listingIDs(ctx, d.DB, `
		SELECT l.id FROM listings l
		 WHERE l.status = $1 AND l.status_changed_at < $2 AND COALESCE(l.listed_at, l.status_changed_at) < $2
		   AND NOT EXISTS (SELECT 1 FROM listing_stats_5m s WHERE s.listing_id = l.id AND s.bucket_start >= $2 AND s.success_n > 0)
		   AND NOT EXISTS (SELECT 1 FROM verification_probe_calls c WHERE c.listing_id = l.id AND c.created_at >= $2 AND c.success)
		 ORDER BY l.id LIMIT 500`, enum.ListingListed, cut)
	if err != nil {
		return err
	}
	eachListing(ctx, d, lids, func(tx pgx.Tx, l *Listing) error {
		if l.Status != enum.ListingListed {
			return nil
		}
		return Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem, PauseReason: enum.PauseIdle,
			Note: "7 天内无任何成功请求", Now: now, Action: "listing.system_pause"})
	})
	return nil
}

// RunPriceCapCheck 是 asset.price_cap_check（6.2）：参考价或汇率更新导致限价下调后，挂牌价高于新上限的开始计时；
// 超过 cap_grace_days 仍未调整的暂停（price_cap）。价格回到限价以内的清除计时，因 price_cap 暂停的自动恢复。
func RunPriceCapCheck(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	grace := time.Duration(settingInt(ctx, d.Settings, settings.CapGraceDays, 7)) * 24 * time.Hour
	lids, err := listingIDs(ctx, d.DB, `
		SELECT l.id FROM listings l
		  JOIN listing_prices p ON p.id = l.current_price_id
		  JOIN models_catalog m ON m.model_code = l.model_code
		 WHERE (l.status = $1 AND ((p.price_in * 1000000::numeric > m.ref_price_in * m.cap_ratio_ppm::numeric OR p.price_out * 1000000::numeric > m.ref_price_out * m.cap_ratio_ppm::numeric)
		         OR l.price_cap_exceeded_since IS NOT NULL))
		    OR (l.status = $2 AND l.pause_reason = $3)
		 ORDER BY l.id LIMIT 1000`, enum.ListingListed, enum.ListingPaused, enum.PausePriceCap)
	if err != nil {
		return err
	}
	eachListing(ctx, d, lids, func(tx pgx.Tx, l *Listing) error {
		ok, err := withinCap(ctx, tx, l)
		if err != nil {
			return err
		}
		switch {
		case l.Status == enum.ListingPaused && l.PauseReason != nil && *l.PauseReason == enum.PausePriceCap:
			if !ok {
				return nil
			}
			// 卖家冻结、禁用、实名失效期间不自动恢复，等卖家恢复正常后下一轮再恢复
			if may, err := SellerMayList(ctx, tx, l.SellerID); err != nil || !may {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listings SET price_cap_exceeded_since = NULL WHERE id = $1`, l.ID); err != nil {
				return err
			}
			return Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Now: now, Action: "listing.system_resume"})
		case l.Status != enum.ListingListed:
			return nil
		case ok:
			if l.PriceCapSince != nil {
				_, err := tx.Exec(ctx, `UPDATE listings SET price_cap_exceeded_since = NULL WHERE id = $1`, l.ID)
				return err
			}
			return nil
		case l.PriceCapSince == nil:
			if _, err := tx.Exec(ctx, `UPDATE listings SET price_cap_exceeded_since = $2 WHERE id = $1`, l.ID, now); err != nil {
				return err
			}
			// 通知卖家（开了自动调价规则的由系统先按规则尝试代调，没调成的进待办；没开的在待办里一键「降到上限」）
			days := settingInt(ctx, d.Settings, settings.CapGraceDays, 7)
			_, err := notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindPriceAboveCap, Title: "挂牌价高于新的限价上限：" + l.ModelCode,
				Body: fmt.Sprintf("平台下调了 %s 的限价上限，你的挂牌价超出了。请在 %d 天内调整，到期仍超出会自动暂停。可以在资产详情点「降到上限」一键调整；"+
					"设了自动调价规则的，系统会在下一次执行时尝试按规则调整；没能调到上限以内（比如暂无指导价、改价次数用完）时，会出现在你的待办里，请手动处理。", l.ModelCode, days),
				Target: "/sell/assets/" + ids.Format(ids.Asset, l.AssetID), DedupeKey: fmt.Sprintf("price_cap:%d:%d", l.ID, now.Unix()/86400)})
			return err
		case now.Sub(*l.PriceCapSince) > grace:
			return Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem, PauseReason: enum.PausePriceCap,
				Note: "挂牌价高于限价上限超过 cap_grace_days", Now: now, Action: "listing.system_pause"})
		}
		return nil
	})
	return nil
}

// RunKeyPurge 是 asset.key_purge：资产下的挂牌全部下架满 key_retention_days 后销毁业务库里的 Key 密文（三列清空）。
// 卖家之后要重新上架这个资产，需要先「更换 Key」。
func RunKeyPurge(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	days := settingInt(ctx, d.Settings, "key_retention_days", 7)
	cut := now.Add(-time.Duration(days) * 24 * time.Hour)
	aids, err := listingIDs(ctx, d.DB, `
		SELECT a.id FROM assets a
		 WHERE a.deleted_at IS NULL AND a.key_destroyed_at IS NULL AND a.pending_kind IS NULL
		   AND EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status = $1)
		   AND NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND (l.status <> $1 OR l.delisted_at >= $2))
		 ORDER BY a.id LIMIT 200`, enum.ListingDelisted, cut)
	if err != nil {
		return err
	}
	for _, id := range aids {
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE assets SET api_key_cipher = '\x'::bytea, dek_wrapped = '\x'::bytea, key_destroyed_at = $2, updated_at = $2
				WHERE id = $1 AND key_destroyed_at IS NULL`, id, now)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "asset.key_destroyed", ObjectType: "asset", ObjectID: ids.Format(ids.Asset, id)})
		})
		if err != nil && d.Log != nil {
			d.Log.Error("asset: key purge failed", "asset", ids.Format(ids.Asset, id), "err", err)
		}
	}
	return nil
}
