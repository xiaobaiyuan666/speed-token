package upstream

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 亏损提醒、暂停与恢复（方案 3.7.6，实施细则 3.6）：
//   - mix = 近 24 小时 usage_hourly 该挂牌四类 token；upcost.CheckLoss（阈值取三个设置），成本未知不判断；
//   - 提醒（总是发）：加权净利润率 < 2%，或输入、输出任一项净收入低于成本 → 消息 39；
//   - 暂停（平台开了「亏损时暂停挂牌」）：成本来自倍率接口、未标降幅异常、加权净收入 < 加权成本 × 95%、该模型全站还有其他在售挂牌、
//     本挂牌 7 天内自动暂停不到 2 次 → asset.PauseUpstreamCost + automation.Done + 消息 39；第 3 次起只提醒；
//   - 恢复（滞回）：ResumeOK 首次成立写 upstream_resume_ok_at，再过 ≥ 30 分钟仍成立 → asset.ResumeUpstreamCost；不成立清空；
//   - 暂停满 1 小时：消息 77 通知近 7 天调用过的买家与在自定义路由里指定了该挂牌的买家。
// upstream_cost 暂停期间挂牌不参与路由，没有请求统计，不计入可用率与卖家分级；不在自动复测原因里（report 的白名单不含它）。

func lossListing(ctx context.Context, tx pgx.Tx, d *app.Deps, lid int64, p params, now time.Time) error {
	u, err := pricing.LoadUpstreamCost(ctx, tx, lid, now)
	if errors.Is(err, pricing.ErrNotUpstream) || db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.Current == nil || u.POItem {
		return nil
	}
	var status int16
	var reason *string
	var okAt, pausedAt *time.Time
	var short string
	if err := tx.QueryRow(ctx, `SELECT status, pause_reason, upstream_resume_ok_at, paused_at, short_code FROM listings WHERE id = $1 FOR UPDATE`, lid).
		Scan(&status, &reason, &okAt, &pausedAt, &short); err != nil {
		return err
	}
	mix, err := mix24(ctx, tx, lid, now)
	if err != nil {
		return err
	}
	w := pricing.CompositeWeights(ctx, d.Settings)
	cur := pricing.Price4Of(u.Current.Prices)
	l := upcost.CheckLoss(cur, u.Cost, u.FeePPM, mix, w.In, w.Out, u.CacheSupported, p.alertPPM, p.pausePPM, p.resumePPM)
	if !l.Known {
		return nil
	}
	lst := ids.Format(ids.Listing, lid)
	c, err := latestChange(ctx, tx, u.AssetID, true)
	if err != nil {
		return err
	}
	// 去重键：最新变动记录晚于当前价格版本时按变动记录，否则按价格版本（改价后再评估）
	lossKey := "loss:" + lst + ":p" + ids.Format(ids.ListingPrice, u.Current.ID)
	if c != nil && !c.ConfirmedAt.Before(u.Current.EffectiveFrom) {
		lossKey = "loss:" + lst + ":" + ids.Format(ids.UpstreamCostChange, c.ID)
	}
	lossText := lossDetail(u, cur, l)
	send := func(title, body, key string) error {
		_, err := notify.Send(ctx, tx, notify.Message{UserID: u.SellerID, Kind: notify.KindUpstreamLoss, Title: title, Body: body,
			Target: costTarget(u.AssetID), DedupeKey: key})
		return err
	}
	basis := func(op string) map[string]any {
		b := map[string]any{"op": op, "margin_ppm": l.MarginPPM, "cost": cost4Map(u.Cost), "price": targetMap(cur), "fee_ppm": u.FeePPM,
			"mix":             map[string]int64{"in": mix.In, "out": mix.Out, "cache_read": mix.CacheRead, "cache_write": mix.CacheWrite},
			"pause_ratio_ppm": p.pausePPM, "resume_ratio_ppm": p.resumePPM}
		if c != nil {
			b["upstream_change_id"] = ids.Format(ids.UpstreamCostChange, c.ID)
		}
		return b
	}
	record := func(action, note string) error {
		if c == nil {
			return nil
		}
		if c.Results.set(resultEntry{ListingID: lst, Action: action, Note: note}) {
			return saveResults(ctx, tx, c, now)
		}
		return nil
	}

	if status == enum.ListingListed {
		if !l.Alert {
			return nil
		}
		canPause := u.PauseOnLoss && u.CostSource == enum.CostSourceBillingAPI && !u.AnomalyPending && l.Pause
		note := ""
		if canPause {
			var others bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listings WHERE model_code = $1 AND status = $2 AND id <> $3)`,
				u.ModelCode, enum.ListingListed, lid).Scan(&others); err != nil {
				return err
			}
			var n int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = $1 AND repeat_key = $2 AND outcome = $3 AND created_at > $4`,
				rulePause.Name, "listing:"+lst, automation.OutcomeDone, now.Add(-7*24*time.Hour)).Scan(&n); err != nil {
				return err
			}
			switch {
			case !others:
				canPause, note = false, "该模型全站没有其他在售挂牌，未暂停。"
			case n >= pauseMaxIn7d:
				canPause, note = false, fmt.Sprintf("该挂牌 7 天内已因上游成本自动暂停 %d 次，本次只提醒、不暂停。", n)
			}
		}
		if !canPause {
			return send("上游成本高于净收入："+u.ModelCode, lossText+note+"请调整售价或上游分组。", lossKey)
		}
		ok, err := asset.PauseUpstreamCost(ctx, tx, lid, "上游成本高于净收入，卖家调价中", now)
		if err != nil || !ok {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE listings SET upstream_resume_ok_at = NULL WHERE id = $1`, lid); err != nil {
			return err
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: rulePause, ObjectType: "listing", ObjectID: lst, UserID: u.SellerID,
			RepeatKey: "listing:" + lst, Basis: basis("pause"), AuditAction: "listing.system_pause"}, now); err != nil {
			return err
		}
		if err := send("挂牌已暂停服务："+u.ModelCode, lossText+"你开启了「亏损时暂停挂牌」，系统已暂停该挂牌（买家侧显示「卖家调价中，暂停服务」）；"+
			"调价生效后加权净收入不低于成本的 "+pctText(p.resumePPM)+" 且持续 30 分钟，系统自动恢复，也可以手动恢复。", "loss_pause:"+lst+":"+beijingDay(now)); err != nil {
			return err
		}
		return record(actPaused, "上游成本高于净收入，已暂停")
	}

	// 已因 upstream_cost 暂停：滞回恢复
	if status != enum.ListingPaused || reason == nil || *reason != enum.PauseUpstreamCost || u.AnomalyPending {
		return nil
	}
	if !l.ResumeOK {
		if okAt != nil {
			_, err := tx.Exec(ctx, `UPDATE listings SET upstream_resume_ok_at = NULL WHERE id = $1`, lid)
			return err
		}
		return nil
	}
	if okAt == nil {
		_, err := tx.Exec(ctx, `UPDATE listings SET upstream_resume_ok_at = $2 WHERE id = $1`, lid, now)
		return err
	}
	if now.Sub(*okAt) < resumeHold {
		return nil
	}
	ok, err := asset.ResumeUpstreamCost(ctx, tx, lid, now)
	if err != nil || !ok {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listings SET upstream_resume_ok_at = NULL WHERE id = $1`, lid); err != nil {
		return err
	}
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: rulePause, ObjectType: "listing", ObjectID: lst, UserID: u.SellerID,
		RepeatKey: "listing:" + lst + ":resume", Basis: basis("resume"), AuditAction: "listing.system_resume"}, now); err != nil {
		return err
	}
	pk := "0"
	if pausedAt != nil {
		pk = strconv.FormatInt(pausedAt.Unix(), 10)
	}
	if err := send("挂牌已恢复服务："+u.ModelCode, fmt.Sprintf("挂牌 %s（%s）按当前生效价，加权净收入已不低于上游成本的 %s 并持续 30 分钟，系统已恢复在售。",
		short, u.ModelCode, pctText(p.resumePPM)), "loss_resume:"+lst+":"+pk); err != nil {
		return err
	}
	return record(actResumed, "加权净收入回到成本以上，已恢复")
}

// lossDetail 是亏损提醒的正文开头（只放我方算出的数字）。
func lossDetail(u *pricing.UpstreamCost, cur upcost.Price4, l upcost.Loss) string {
	s := fmt.Sprintf("挂牌 %s 按当前价计算，加权净利润率为 %s（扣除服务费后）。", u.ModelCode, pctText(l.MarginPPM))
	if l.InLoss {
		s += fmt.Sprintf("输入净收入 %s 元低于成本 %s 元 / 百万 token。", yuan(upcost.NetIncome(cur.In, u.FeePPM)), yuan(*u.Cost.In))
	}
	if l.OutLoss {
		s += fmt.Sprintf("输出净收入 %s 元低于成本 %s 元 / 百万 token。", yuan(upcost.NetIncome(cur.Out, u.FeePPM)), yuan(*u.Cost.Out))
	}
	return s
}

// pausedBuyerNotices：upstream_cost 暂停满 1 小时的挂牌，通知近 7 天调用过的买家和在自定义路由里指定了它的买家（消息 77，实施细则第 0 节第 15 条）。
// 先给卖家写一条「已通知在用买家」（同一次暂停只一条），写入成功才通知买家，避免每轮重复扫描买家。
func pausedBuyerNotices(ctx context.Context, d *app.Deps, now time.Time) error {
	rows, err := d.DB.Query(ctx, `SELECT l.id FROM listings l JOIN assets a ON a.id = l.asset_id
		WHERE a.platform_id IS NOT NULL AND l.status = $1 AND l.pause_reason = $2 AND l.paused_at <= $3 LIMIT $4`,
		enum.ListingPaused, enum.PauseUpstreamCost, now.Add(-buyerNotifyWait), evalBatch)
	if err != nil {
		return err
	}
	var lids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		lids = append(lids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lid := range lids {
		if err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return pausedBuyerNotice(ctx, tx, lid, now) }); err != nil {
			return err
		}
	}
	return nil
}

func pausedBuyerNotice(ctx context.Context, tx pgx.Tx, lid int64, now time.Time) error {
	var seller int64
	var model, short string
	var pausedAt time.Time
	if err := tx.QueryRow(ctx, `SELECT seller_id, model_code, short_code, paused_at FROM listings WHERE id = $1 AND status = $2 AND pause_reason = $3 FOR UPDATE`,
		lid, enum.ListingPaused, enum.PauseUpstreamCost).Scan(&seller, &model, &short, &pausedAt); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	key := "ucpause:" + ids.Format(ids.Listing, lid) + ":" + strconv.FormatInt(pausedAt.Unix(), 10)
	m := notify.Message{Kind: notify.KindListingGoneBuyer, Title: "在用挂牌暂停服务：" + model,
		Body: "你近期使用的挂牌 " + short + "（" + model + "）卖家调价中，暂停服务，期间请求不会路由到它。同模型还有其他卖家在售时会自动换路由；" +
			"如果你在 Key 的自定义路由里指定了该挂牌且不回退，请到模型详情另选。",
		Target: "/hall/" + model, DedupeKey: key}
	// 卖家侧标记（同一次暂停只写一次）；已写过说明买家已通知
	id, err := notify.Send(ctx, tx, notify.Message{UserID: seller, Kind: notify.KindUpstreamLoss, Title: "挂牌暂停已超过 1 小时：" + model,
		Body:   "挂牌 " + short + "（" + model + "）因上游成本暂停已超过 1 小时，系统已通知近 7 天调用过它、以及在自定义路由里指定了它的买家。",
		Target: "/sell/listings", DedupeKey: key})
	if err != nil || id == 0 {
		return err
	}
	n, err := notify.SendToRecentBuyers(ctx, tx, lid, seller, now, m)
	if err != nil {
		return err
	}
	_ = n
	rows, err := tx.Query(ctx, `SELECT DISTINCT user_id FROM api_keys WHERE status = 1 AND user_id <> $2 AND custom_routes IS NOT NULL
		AND custom_routes @> jsonb_build_array(jsonb_build_object('targets', jsonb_build_array(jsonb_build_object('listing_id', $1::bigint)))) LIMIT $3`,
		lid, seller, notify.MaxRecentBuyers)
	if err != nil {
		return err
	}
	var users []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return err
		}
		users = append(users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range users {
		x := m
		x.UserID = u
		if _, err := notify.Send(ctx, tx, x); err != nil {
			return err
		}
	}
	return nil
}

// refreshOverhead 每小时刷新平台挂牌的开销系数（实施细则 3.6）：近 7 天 usage_records 中纯净计费（卖家承担）的附加 token ÷ 计费 token 总数。
func refreshOverhead(ctx context.Context, d *app.Deps, now time.Time) error {
	lids, err := queryIDs(ctx, d.DB, `SELECT l.id FROM listings l JOIN assets a ON a.id = l.asset_id
		WHERE a.platform_id IS NOT NULL AND a.deleted_at IS NULL AND l.status IN ($1, $2, $3, $4)
		  AND (l.upstream_overhead_at IS NULL OR l.upstream_overhead_at <= $5) ORDER BY l.upstream_overhead_at NULLS FIRST LIMIT $6`,
		enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused, now.Add(-time.Hour), evalBatch)
	if err != nil {
		return err
	}
	for _, lid := range lids {
		var over, billed int64
		if err := d.DB.QueryRow(ctx, `SELECT COALESCE(sum(overhead_tokens) FILTER (WHERE overhead_bearer = $3), 0),
			COALESCE(sum(in_tokens + out_tokens + cache_read_tokens + cache_write_tokens), 0)
			FROM usage_records WHERE listing_id = $1 AND request_time >= $2 AND billing_state = 1`,
			lid, now.Add(-7*24*time.Hour), enum.OverheadSeller).Scan(&over, &billed); err != nil {
			return err
		}
		var ppm any
		if billed > 0 {
			ppm = ratioPPM(over, billed)
		}
		if _, err := d.DB.Exec(ctx, `UPDATE listings SET upstream_overhead_ppm = $2, upstream_overhead_at = $3 WHERE id = $1`, lid, ppm, now); err != nil {
			return err
		}
	}
	return nil
}
