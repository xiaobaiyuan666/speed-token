package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 自动跟随（sync_mode = 2；方案 3.7.4，实施细则 3.5）：
//  1. 有启用的规则 → skipped_rule；挂牌支持缓存而缓存成本未知 → skipped_cache_unknown；降幅异常未确认 → skipped_anomaly（确认后下一轮重做）；
//  0. 只跟随倍率接口读到的真实改价（source 3 且改前倍率已知）；导入公布、卖家手动、恢复同步值、首次读到都不代调；
//     挂牌最新价格版本建于该变动之后（卖家之后改过价、变动后才上架）→ notified，按卖家的价格；
//  2. 目标价 = pricing.SuggestedInput（四项各自算、超过限价按限价；输入、输出都下降时缓存价不上调）；与当前价相同且无待生效版本 → notified（终结，不再重算）；
//  3. 方向：全部不高于当前价 → 降价，须稳定期满（follow_due_at ≤ now、连续读到相同倍率 ≥ upstream_follow_down_stable_reads 次且观测值仍等于确认值），
//     降价后 In 或 Out 低于下限 → need_seller（不代调）；全部不低于 → 涨价，立即提交，不受模型下限限制；
//     升降混合：上游倍率下降时同样等稳定期，下降的那一项（In 或 Out）低于下限 → need_seller；
//  4. 有待生效版本：upcost.DecidePending(auto=true)，Keep → kept_pending；Replace → 撤销重提；
//  5. 同一挂牌 7 天内第 4 次起（automation.Repeated）→ Escalate + need_seller；
//  6. 24 小时改价次数用完 → 写 listings.cost_follow_pending（queued），额度恢复后按最新目标价重做 2～6 步；
//  7. 保存点内 pricing.SubmitChange(System, UpstreamChangeID)；业务错误回滚到保存点记 need_seller；成功 automation.Done + 消息 37，
//     涨价被限价截断另发消息 39。

// followAsset 是每轮的跟随：按资产最新一条变动记录，处理还没有结论或结论可重做的挂牌（排队、等稳定期、等确认异常、新上架的挂牌）。
func followAsset(ctx context.Context, tx pgx.Tx, d *app.Deps, aid int64, p params, now time.Time) error {
	x, err := loadAssetCost(ctx, tx, aid, true)
	if err != nil {
		return err
	}
	if x.mode != enum.SyncAuto || x.manual || x.costSource != enum.CostSourceBillingAPI {
		return nil
	}
	c, err := latestChange(ctx, tx, aid, true)
	if err != nil || c == nil {
		return err
	}
	if !c.followable() {
		// 最新一条不是倍率接口读到的改价（导入时公布、卖家手动、恢复同步值、首次读到）：没有可跟随的变动，清掉遗留的排队
		_, err := tx.Exec(ctx, `UPDATE listings SET cost_follow_pending = NULL WHERE asset_id = $1 AND cost_follow_pending IS NOT NULL`, aid)
		return err
	}
	us, err := pricing.LoadUpstreamCostsByAsset(ctx, tx, aid, now)
	if errors.Is(err, pricing.ErrNotUpstream) {
		return nil
	}
	if err != nil {
		return err
	}
	before, _ := json.Marshal(c.Results)
	if err := followChange(ctx, tx, d, x, c, us, p, now); err != nil {
		return err
	}
	if after, _ := json.Marshal(c.Results); string(after) == string(before) {
		return nil
	}
	return saveResults(ctx, tx, c, now)
}

// followChange 对资产下每个在售或暂停、非平台采购的挂牌做一次跟随判断，结论写进 c.Results（调用方保存）。
func followChange(ctx context.Context, tx pgx.Tx, d *app.Deps, x *assetCost, c *change, us []*pricing.UpstreamCost, p params, now time.Time) error {
	for _, u := range us {
		if u.POItem || (u.Status != enum.ListingListed && u.Status != enum.ListingPaused) {
			continue
		}
		lst := ids.Format(ids.Listing, u.ListingID)
		if !c.followable() {
			if _, ok := c.Results.follow(lst); !ok {
				c.Results.set(resultEntry{ListingID: lst, Action: actNotified, Note: "首次读到上游倍率，按当前价格，未自动改价"})
			}
			continue
		}
		if e, ok := c.Results.follow(lst); ok && !e.retryable() {
			if err := clearQueue(ctx, tx, u.ListingID); err != nil {
				return err
			}
			continue
		}
		e, err := followOne(ctx, tx, d, x, c, u, p, now)
		if err != nil {
			return err
		}
		if e == nil {
			continue
		}
		if e.Action != actQueued {
			if err := clearQueue(ctx, tx, u.ListingID); err != nil {
				return err
			}
		}
		c.Results.set(*e)
	}
	return nil
}

func clearQueue(ctx context.Context, tx pgx.Tx, lid int64) error {
	_, err := tx.Exec(ctx, `UPDATE listings SET cost_follow_pending = NULL WHERE id = $1 AND cost_follow_pending IS NOT NULL`, lid)
	return err
}

func price4Of(in pricing.PriceInput) upcost.Price4 {
	return upcost.Price4{In: in.In, Out: in.Out, CacheRead: *in.CacheRead, CacheWrite: *in.CacheWrite}
}

func anyGT(a, b upcost.Price4) bool {
	return a.In > b.In || a.Out > b.Out || a.CacheRead > b.CacheRead || a.CacheWrite > b.CacheWrite
}

// followable 表示这条变动记录是倍率接口读到的真实改价（source 3 且有改前倍率），自动跟随只跟这种变动。
// 导入时公布（source 2）、卖家手动设（1）、恢复同步值（4）、首次读到倍率（改前未知）都不触发代调，卖家当时定的价保持不动。
func (c *change) followable() bool { return c.Source == enum.CostSourceBillingAPI && c.OldMult != nil }

// sellerPricedAfter 表示挂牌最新的价格版本（含待生效）在这条变动记录之后才建：卖家在上游改价后自己改过价，或挂牌是变动后才上架的。
// 价格版本与变动记录的 ID 都是按时间递增的雪花 ID，直接比较。
func sellerPricedAfter(ctx context.Context, tx pgx.Tx, lid, changeID int64) (bool, error) {
	var after bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing_prices WHERE listing_id = $1 AND id > $2)`, lid, changeID).Scan(&after)
	return after, err
}

// followOne 返回该挂牌的跟随结论；nil 表示不记录（挂牌还没有生效价格）。
func followOne(ctx context.Context, tx pgx.Tx, d *app.Deps, x *assetCost, c *change, u *pricing.UpstreamCost, p params, now time.Time) (*resultEntry, error) {
	lst := ids.Format(ids.Listing, u.ListingID)
	ucc := ids.Format(ids.UpstreamCostChange, c.ID)
	entry := func(action, note string) *resultEntry {
		return &resultEntry{ListingID: lst, Action: action, Note: note}
	}
	needMsg := func(title, body string) error {
		_, err := notify.Send(ctx, tx, notify.Message{UserID: u.SellerID, Kind: notify.KindUpstreamCost, Title: title, Body: body,
			Target: costTarget(u.AssetID), DedupeKey: "follow_need:" + lst + ":" + ucc})
		return err
	}
	switch {
	case !u.Follow:
		return entry(actNotified, "该挂牌已关闭跟随上游成本，未自动改价"), nil
	case u.RuleEnabled:
		return entry(actSkippedRule, u.ModelCode+" 设有自动调价规则，按你的规则执行，未按上游成本自动改价"), nil
	case u.CacheSupported && !u.Cost.CacheKnown():
		return entry(actSkippedCache, u.ModelCode+" 支持缓存计价但目录缺少缓存基准价，无法计算缓存成本，未自动改价"), nil
	case u.AnomalyPending:
		return entry(actSkippedAnom, "上游倍率降幅超过 50%，确认前不自动改价"), nil
	case u.Current == nil:
		return nil, nil
	}
	if after, err := sellerPricedAfter(ctx, tx, u.ListingID, c.ID); err != nil {
		return nil, err
	} else if after {
		return entry(actNotified, "挂牌在本次上游改价之后由你定过价，按你的价格，本次不自动改价"), nil
	}
	in, ok := pricing.SuggestedInput(u)
	if !ok {
		return entry(actNotified, u.ModelCode+" 缺少成本基准价，无法计算建议价"), nil
	}
	target := price4Of(in)
	cur := pricing.Price4Of(u.Current.Prices)
	var sch *upcost.Price4
	if u.Scheduled != nil {
		s := pricing.Price4Of(u.Scheduled.Prices)
		sch = &s
	}
	sameCache := in.CacheSupported == nil || *in.CacheSupported == u.Current.CacheSupported
	if sch == nil && target == cur && sameCache {
		// 已是目标价：记一条终结结论，同一次变动不再重算（否则卖家之后的手动改价会被这次变动反复改回）
		return entry(actNotified, "当前价已是按上游成本计算的目标价，无需改价"), nil
	}
	if sch != nil && *sch == target {
		return entry(actKeptPending, "目标价已在公示中，"+u.Scheduled.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04")+" 生效"), nil
	}
	increase := anyGT(target, cur)
	decrease := anyGT(cur, target)
	// 全部不升按降价；升降混合时，上游倍率本身下降（follow_due_at 非空）也走降价稳定期；
	// 降到下限以下 → 卖家确认：全部不升时 In 或 Out 低于下限，升降混合时只看下降的那一项（偏差 B2 3.5 方向）。
	if !increase || (decrease && c.FollowDue != nil) {
		due := c.ConfirmedAt.Add(time.Duration(p.stableSec) * time.Second)
		if c.FollowDue != nil {
			due = *c.FollowDue
		}
		if now.Before(due) || x.sameReads < p.stableReads || !x.obsConfirmed() {
			e := entry(actNotified, "降价需上游新倍率连续稳定后提交，最早 "+due.In(clock.Shanghai).Format("01-02 15:04"))
			e.Waiting = true
			return e, nil
		}
	}
	if !increase || decrease {
		fin, fout := int64(u.Bounds.FloorIn), int64(u.Bounds.FloorOut)
		below := target.In < fin || target.Out < fout
		if increase {
			below = (target.In < cur.In && target.In < fin) || (target.Out < cur.Out && target.Out < fout)
		}
		if below {
			note := fmt.Sprintf("%s 降价后低于模型限价下限，未自动调价：建议输入 %s、输出 %s 元 / 百万 token，需要你确认（进入低价观察期，抽检频率提高）",
				u.ModelCode, yuan(target.In), yuan(target.Out))
			if err := needMsg("自动调价待确认："+u.ModelCode, note); err != nil {
				return nil, err
			}
			return entry(actNeedSeller, note), nil
		}
	}
	if sch != nil && upcost.DecidePending(target, cur, sch, true) == upcost.PendingKeep {
		return entry(actKeptPending, "已有待生效的涨价（"+u.Scheduled.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04")+" 生效），新目标价不高于它，保留原涨价"), nil
	}
	basis := map[string]any{"upstream_change_id": ucc, "target": targetMap(target), "cost": cost4Map(u.Cost), "fee_ppm": u.FeePPM,
		"markup_ppm": u.MarkupPPM, "fx_ppm": u.FxPPM, "mult_ppm": u.MultPPM, "peak_ppm": u.PeakPPM, "overhead_ppm": u.OverheadPPM,
		"current": targetMap(cur), "direction": direction(increase, decrease), "capped": u.Target.Capped}
	act := automation.Action{Rule: ruleFollow, ObjectType: "listing", ObjectID: lst, UserID: u.SellerID, RepeatKey: "listing:" + lst,
		Basis: basis, AuditAction: "listing.price_change"}
	rep, err := automation.Repeated(ctx, tx, d.Settings, ruleFollow, act.RepeatKey, now)
	if err != nil {
		return nil, err
	}
	if rep.Over() {
		if err := automation.Escalate(ctx, tx, act, rep, now); err != nil {
			return nil, err
		}
		note := fmt.Sprintf("近 %d 天已按上游成本自动调价 %d 次，本次需你确认：建议输入 %s、输出 %s 元 / 百万 token", rep.WindowDays, rep.Count, yuan(target.In), yuan(target.Out))
		if err := needMsg("自动调价待确认："+u.ModelCode, note); err != nil {
			return nil, err
		}
		return entry(actNeedSeller, note), nil
	}
	left, err := pricing.ChangesLeft(ctx, tx, d.Settings, u.ListingID, now)
	if err != nil {
		return nil, err
	}
	if left <= 0 {
		q, _ := json.Marshal(map[string]any{"change_id": ucc, "in": target.In, "out": target.Out, "cache_read": target.CacheRead,
			"cache_write": target.CacheWrite, "queued_at": now})
		if _, err := tx.Exec(ctx, `UPDATE listings SET cost_follow_pending = $2 WHERE id = $1`, u.ListingID, q); err != nil {
			return nil, err
		}
		return entry(actQueued, "24 小时内的改价次数已用完，已排队，额度恢复后按最新目标价提交"), nil
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT upstream_follow`); err != nil {
		return nil, err
	}
	resp, err := pricing.SubmitChange(ctx, tx, d, u.ListingID, pricing.SubmitBy{Seller: u.SellerID, System: true, UpstreamChangeID: c.ID}, in, now)
	if he := httpx.AsError(err); err != nil && he.Code != httpx.CodeInternal {
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT upstream_follow`); err != nil {
			return nil, err
		}
		note := u.ModelCode + " 自动调价未成功：" + he.Message
		if err := needMsg("自动调价待确认："+u.ModelCode, note); err != nil {
			return nil, err
		}
		return entry(actNeedSeller, note), nil
	} else if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT upstream_follow`); err != nil {
		return nil, err
	}
	act.Before = resp.Current
	act.After = map[string]any{"version": resp.Version, "upstream_change_id": ucc}
	if _, err := automation.Done(ctx, tx, act, now); err != nil {
		return nil, err
	}
	when := "下一个整分钟生效"
	if resp.Version.ChangeKind == "increase" {
		when = resp.Version.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04") + " 生效（涨价先公示）"
	}
	body := fmt.Sprintf("上游倍率变为 %s，系统按你设的加价把 %s 改为输入 %s、输出 %s 元 / 百万 token，%s；今天还剩 %d 次改价。可在平台详情关闭自动跟随，或在成本页签关闭该挂牌的跟随。",
		multText(c.NewMult, c.NewPeak), u.ModelCode, yuan(target.In), yuan(target.Out), when, resp.ChangesLeft)
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: u.SellerID, Kind: notify.KindUpstreamCost, Title: "已按上游成本自动调价：" + u.ModelCode,
		Body: body, Target: costTarget(u.AssetID), DedupeKey: "follow:" + lst + ":" + ucc}); err != nil {
		return nil, err
	}
	if increase && len(u.Target.Capped) > 0 {
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: u.SellerID, Kind: notify.KindUpstreamLoss, Title: "成本已超过模型限价：" + u.ModelCode,
			Body:   u.ModelCode + " 的上游成本按你设的加价算出的价格超过模型限价上限，已按限价提交；成本已超过模型限价，按限价售卖会亏损。可考虑暂停该挂牌或调整上游分组。",
			Target: costTarget(u.AssetID), DedupeKey: "loss:" + lst + ":" + ucc}); err != nil {
			return nil, err
		}
	}
	pid := resp.Version.ID
	e := entry(actRepriced, "已按上游成本自动调价，"+when)
	e.PriceID = &pid
	return e, nil
}

func direction(increase, decrease bool) string {
	switch {
	case increase && decrease:
		return "mixed"
	case increase:
		return "increase"
	}
	return "decrease"
}

func targetMap(p upcost.Price4) map[string]int64 {
	return map[string]int64{"in": p.In, "out": p.Out, "cache_read": p.CacheRead, "cache_write": p.CacheWrite}
}
