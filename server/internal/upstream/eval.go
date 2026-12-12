package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// upstream.cost_eval（worker；实施细则 3.4～3.7）。每轮依次：
//  1. 改价判定：sync_obs_at 新于 cost_checked_at 的资产，生效倍率变化 ≥ 0.5% 写成本变动记录（source 3），更新资产成本，发消息 37；
//  2. 实测扣费与公布倍率不一致（增量比值连续 2 个窗口偏离 ≥ 2%）只发消息 37；
//  3. 自动跟随（sync_mode = 2）：按最新变动记录逐个挂牌代改价（涨价立即、降价稳定期满、额度用完排队）；
//  4. 亏损提醒、可选暂停与滞回恢复、暂停满 1 小时通知买家；开销系数每小时刷新；
//  5. 余额与额度提醒。
// 每个资产 / 挂牌各自一个事务，单个失败只写日志，不影响其他。

const evalBatch = 500

// RunCostEval 是 upstream.cost_eval。
func RunCostEval(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	p := loadParams(ctx, d.Settings)
	logErr := func(what string, id int64, kind ids.Kind, err error) {
		if err != nil && d.Log != nil {
			d.Log.Error("upstream: cost eval "+what+" failed", "object", ids.Format(kind, id), "err", err)
		}
	}
	due, err := queryIDs(ctx, d.DB, `SELECT a.id FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.deleted_at IS NULL AND p.deleted_at IS NULL AND p.sync_mode <> $1 AND a.sync_obs_at IS NOT NULL
		  AND a.sync_obs_at > COALESCE(a.cost_checked_at, '-infinity'::timestamptz) ORDER BY a.sync_obs_at LIMIT $2`, enum.SyncOff, evalBatch)
	if err != nil {
		return err
	}
	for _, aid := range due {
		logErr("detect", aid, ids.Asset, db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return detectAsset(ctx, tx, d, aid, p, now) }))
	}
	logErr("ratio", 0, ids.Asset, ratioAlerts(ctx, d, now))
	logErr("anomaly ack", 0, ids.Asset, autoAckAnomalies(ctx, d, p, now))

	follow, err := queryIDs(ctx, d.DB, `SELECT a.id FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.deleted_at IS NULL AND p.deleted_at IS NULL AND p.sync_mode = $1 AND p.sync_consent_at IS NOT NULL
		  AND NOT a.cost_manual AND a.cost_source = $2
		  AND (EXISTS (SELECT 1 FROM upstream_cost_changes c WHERE c.asset_id = a.id AND c.confirmed_at > $3)
		       OR EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.cost_follow_pending IS NOT NULL))
		ORDER BY a.id LIMIT $4`, enum.SyncAuto, enum.CostSourceBillingAPI, now.Add(-30*24*time.Hour), evalBatch)
	if err != nil {
		return err
	}
	for _, aid := range follow {
		logErr("follow", aid, ids.Asset, db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return followAsset(ctx, tx, d, aid, p, now) }))
	}

	live, err := queryIDs(ctx, d.DB, `SELECT l.id FROM listings l JOIN assets a ON a.id = l.asset_id JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.deleted_at IS NULL AND p.deleted_at IS NULL AND p.sync_mode <> $1 AND l.po_item_id IS NULL
		  AND (l.status = $2 OR (l.status = $3 AND l.pause_reason = $4)) ORDER BY l.id LIMIT 5000`,
		enum.SyncOff, enum.ListingListed, enum.ListingPaused, enum.PauseUpstreamCost)
	if err != nil {
		return err
	}
	for _, lid := range live {
		logErr("loss", lid, ids.Listing, db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return lossListing(ctx, tx, d, lid, p, now) }))
	}
	logErr("pause notice", 0, ids.Listing, pausedBuyerNotices(ctx, d, now))
	logErr("overhead", 0, ids.Listing, refreshOverhead(ctx, d, now))
	logErr("balance", 0, ids.SupplierPlatform, balanceAlerts(ctx, d, now))
	return nil
}

func queryIDs(ctx context.Context, q db.Querier, sql string, args ...any) ([]int64, error) {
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

// ---- 成本变动记录的 results / suggestions ----

// resultEntry 是 upstream_cost_changes.results 的一项（实施细则 3.4 的 action 取值）。
// 同一挂牌最多两项：一项跟随结论（notified / repriced / queued / need_seller / kept_pending / skipped_*），一项亏损处置（paused / resumed）。
type resultEntry struct {
	ListingID string  `json:"listing_id"`
	Action    string  `json:"action"`
	PriceID   *string `json:"price_id,omitempty"`
	Note      string  `json:"note,omitempty"`
	Waiting   bool    `json:"waiting,omitempty"` // 降价等稳定期满（之后每轮重做）
}

const (
	actNotified     = "notified"
	actRepriced     = "repriced"
	actQueued       = "queued"
	actNeedSeller   = "need_seller"
	actKeptPending  = "kept_pending"
	actSkippedRule  = "skipped_rule"
	actSkippedCache = "skipped_cache_unknown"
	actSkippedAnom  = "skipped_anomaly"
	actPaused       = "paused"
	actResumed      = "resumed"
)

func isLossAction(a string) bool { return a == actPaused || a == actResumed }

// retryable 表示下一轮还要重做的跟随结论：排队中、等降价稳定期、等卖家确认降幅异常。
func (e resultEntry) retryable() bool {
	return e.Action == actQueued || e.Action == actSkippedAnom || (e.Action == actNotified && e.Waiting)
}

type results []resultEntry

func (r results) follow(lst string) (resultEntry, bool) {
	for _, e := range r {
		if e.ListingID == lst && !isLossAction(e.Action) {
			return e, true
		}
	}
	return resultEntry{}, false
}

// set 替换同一挂牌同一类（跟随 / 亏损）的项；返回是否有变化。
func (r *results) set(e resultEntry) bool {
	for i, x := range *r {
		if x.ListingID == e.ListingID && isLossAction(x.Action) == isLossAction(e.Action) {
			if x.Action == e.Action && x.Note == e.Note && x.Waiting == e.Waiting && ptrEq(x.PriceID, e.PriceID) {
				return false
			}
			(*r)[i] = e
			return true
		}
	}
	*r = append(*r, e)
	return true
}

func ptrEq(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// outcome 由 results 推出变动记录的处理结果（enum.CostOutcome*）。
func (r results) outcome() int16 {
	var repriced, need, paused, resumed bool
	for _, e := range r {
		switch e.Action {
		case actRepriced:
			repriced = true
		case actNeedSeller, actQueued:
			need = true
		case actPaused:
			paused = true
		case actResumed:
			resumed = true
		}
	}
	switch {
	case repriced && need:
		return enum.CostOutcomePartial
	case repriced:
		return enum.CostOutcomeRepriced
	case need:
		return enum.CostOutcomeNeedSeller
	case paused:
		return enum.CostOutcomePaused
	case resumed:
		return enum.CostOutcomeResumed
	}
	return enum.CostOutcomeNotified
}

// change 是一条成本变动记录。
type change struct {
	ID, AssetID, SellerID int64
	Source                int16
	OldMult, OldPeak      *int64
	NewMult, NewPeak      int64
	Anomaly               bool
	FollowDue             *time.Time
	ConfirmedAt           time.Time
	Results               results
}

// latestChange 读资产最新一条变动记录（lock 时加行锁）；没有返回 nil。
func latestChange(ctx context.Context, q db.Querier, aid int64, lock bool) (*change, error) {
	sql := `SELECT id, asset_id, seller_id, source, old_mult_ppm, old_peak_ppm, new_mult_ppm, new_peak_ppm, anomaly, follow_due_at, confirmed_at, results
		FROM upstream_cost_changes WHERE asset_id = $1 ORDER BY confirmed_at DESC, id DESC LIMIT 1`
	if lock {
		sql += ` FOR UPDATE`
	}
	var c change
	var raw []byte
	err := q.QueryRow(ctx, sql, aid).Scan(&c.ID, &c.AssetID, &c.SellerID, &c.Source, &c.OldMult, &c.OldPeak, &c.NewMult, &c.NewPeak, &c.Anomaly,
		&c.FollowDue, &c.ConfirmedAt, &raw)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &c.Results)
	}
	return &c, nil
}

func saveResults(ctx context.Context, q db.Querier, c *change, now time.Time) error {
	if c.Results == nil {
		c.Results = results{}
	}
	b, err := json.Marshal(c.Results)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE upstream_cost_changes SET results = $2, outcome = $3, updated_at = $4 WHERE id = $1`, c.ID, b, c.Results.outcome(), now)
	return err
}

// ---- 1. 改价判定 ----

type assetCost struct {
	sellerID, platformID int64
	groupName            string
	manual               bool
	costMult             *int64
	costPeak             int64
	costSource           int16
	obsMult, obsPeak     *int64
	obsAt, checkedAt     *time.Time
	sameReads            int64
	mode                 int16
}

func loadAssetCost(ctx context.Context, q db.Querier, aid int64, lock bool) (*assetCost, error) {
	sql := `SELECT a.seller_id, a.platform_id, COALESCE(a.group_name, ''), a.cost_manual, a.cost_mult_ppm, a.cost_peak_ppm, COALESCE(a.cost_source, 0),
		a.sync_obs_mult_ppm, a.sync_obs_peak_ppm, a.sync_obs_at, a.cost_checked_at, a.sync_obs_same_reads, p.sync_mode
		FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id WHERE a.id = $1`
	if lock {
		sql += ` FOR UPDATE OF a`
	}
	var x assetCost
	err := q.QueryRow(ctx, sql, aid).Scan(&x.sellerID, &x.platformID, &x.groupName, &x.manual, &x.costMult, &x.costPeak, &x.costSource,
		&x.obsMult, &x.obsPeak, &x.obsAt, &x.checkedAt, &x.sameReads, &x.mode)
	return &x, err
}

// obsConfirmed 表示最近一次读到的值仍等于确认值（降价稳定条件之一）。
func (x *assetCost) obsConfirmed() bool {
	return x.obsMult != nil && x.costMult != nil && *x.obsMult == *x.costMult && x.obsPeak != nil && *x.obsPeak == x.costPeak
}

func multText(mult, peak int64) string {
	s := upcost.FormatDecimal(mult, upcost.Unit)
	if peak > upcost.Unit {
		s += "（峰时 ×" + upcost.FormatDecimal(peak, upcost.Unit) + "）"
	}
	return s
}

func yuan(v int64) string { return money.FormatUnitPrice(money.UnitPrice(v)) }

func pctText(ppm int64) string { return upcost.FormatDecimal(ppm/100, 100) + "%" }

func detectAsset(ctx context.Context, tx pgx.Tx, d *app.Deps, aid int64, p params, now time.Time) error {
	x, err := loadAssetCost(ctx, tx, aid, true)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if x.obsAt == nil || (x.checkedAt != nil && !x.obsAt.After(*x.checkedAt)) {
		return nil
	}
	advance := func(setSource bool) error {
		sql := `UPDATE assets SET cost_checked_at = $2 WHERE id = $1`
		if setSource {
			sql = `UPDATE assets SET cost_checked_at = $2, cost_source = 3 WHERE id = $1`
		}
		_, err := tx.Exec(ctx, sql, aid, *x.obsAt)
		return err
	}
	// 卖家手动设了倍率：只推进处理进度，不覆盖
	if x.manual || x.obsMult == nil || !upcost.ValidMult(*x.obsMult) {
		return advance(false)
	}
	obsPeak := int64(upcost.Unit)
	if x.obsPeak != nil && *x.obsPeak >= upcost.Unit {
		obsPeak = *x.obsPeak
	}
	newEff := upcost.EffectiveMultPPM(*x.obsMult, obsPeak)
	var oldEff int64
	if x.costMult != nil {
		oldEff = upcost.EffectiveMultPPM(*x.costMult, x.costPeak)
	}
	if x.costMult != nil && !upcost.Changed(oldEff, newEff) {
		// 抖动：不动成本；倍率接口读到的值与记录一致，成本来源记为倍率接口（之后才能自动跟随）
		return advance(true)
	}
	anomaly := x.costMult != nil && upcost.Anomalous(oldEff, newEff)
	c := &change{ID: ids.New(), AssetID: aid, SellerID: x.sellerID, Source: enum.CostSourceBillingAPI, NewMult: *x.obsMult, NewPeak: obsPeak,
		Anomaly: anomaly, ConfirmedAt: now, Results: results{}}
	if x.costMult != nil {
		om, op := *x.costMult, x.costPeak
		c.OldMult, c.OldPeak = &om, &op
	}
	if x.costMult != nil && newEff < oldEff {
		due := now.Add(time.Duration(p.stableSec) * time.Second)
		c.FollowDue = &due
	}
	if _, err := tx.Exec(ctx, `UPDATE assets SET cost_mult_ppm = $2, cost_peak_ppm = $3, cost_source = 3, cost_checked_at = $4,
		cost_anomaly_change_id = CASE WHEN $5 THEN $6 ELSE cost_anomaly_change_id END, updated_at = $7 WHERE id = $1`,
		aid, *x.obsMult, obsPeak, *x.obsAt, anomaly, c.ID, now); err != nil {
		return err
	}
	us, err := pricing.LoadUpstreamCostsByAsset(ctx, tx, aid, now)
	if err != nil && !errors.Is(err, pricing.ErrNotUpstream) {
		return err
	}
	w := pricing.CompositeWeights(ctx, d.Settings)
	var sugs []map[string]any
	var lines []string
	for _, u := range us {
		if u.POItem {
			continue
		}
		s := map[string]any{"listing_id": ids.Format(ids.Listing, u.ListingID), "model_code": u.ModelCode,
			"cost": cost4Map(u.Cost), "target": nil, "margin_ppm": nil, "below_floor": u.BelowFloor, "capped": u.Target.Capped}
		if u.Target.Capped == nil {
			s["capped"] = []string{}
		}
		line := ""
		if in, ok := pricing.SuggestedInput(u); ok {
			s["target"] = map[string]any{"in": in.In, "out": in.Out, "cache_read": *in.CacheRead, "cache_write": *in.CacheWrite}
			line = fmt.Sprintf("%s 建议价输入 %s、输出 %s 元 / 百万 token", u.ModelCode, yuan(in.In), yuan(in.Out))
		}
		if u.Current != nil {
			mix, err := mix24(ctx, tx, u.ListingID, now)
			if err != nil {
				return err
			}
			l := upcost.CheckLoss(pricing.Price4Of(u.Current.Prices), u.Cost, u.FeePPM, mix, w.In, w.Out, u.CacheSupported, p.alertPPM, p.pausePPM, p.resumePPM)
			if l.Known {
				s["margin_ppm"] = l.MarginPPM
				if line != "" {
					line += fmt.Sprintf("（按当前价净利润率 %s）", pctText(l.MarginPPM))
				}
			}
		}
		if line != "" {
			lines = append(lines, line)
		}
		sugs = append(sugs, s)
	}
	if sugs == nil {
		sugs = []map[string]any{}
	}
	sb, err := json.Marshal(sugs)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO upstream_cost_changes (id, asset_id, platform_id, seller_id, source, old_mult_ppm, old_peak_ppm, new_mult_ppm, new_peak_ppm,
		anomaly, suggestions, results, outcome, follow_due_at, detected_at, confirmed_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'[]',$12,$13,$14,$15,$15)`,
		c.ID, aid, x.platformID, x.sellerID, c.Source, c.OldMult, c.OldPeak, c.NewMult, c.NewPeak, anomaly, sb, enum.CostOutcomeNotified,
		c.FollowDue, *x.obsAt, now); err != nil {
		return err
	}
	var oldView any
	if c.OldMult != nil {
		oldView = map[string]string{"mult": upcost.FormatDecimal(*c.OldMult, upcost.Unit), "peak": upcost.FormatDecimal(*c.OldPeak, upcost.Unit)}
	}
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "upstream_cost.change", ObjectType: "asset", ObjectID: ids.Format(ids.Asset, aid),
		After: map[string]any{"change_id": ids.Format(ids.UpstreamCostChange, c.ID), "old": oldView,
			"new":    map[string]string{"mult": upcost.FormatDecimal(c.NewMult, upcost.Unit), "peak": upcost.FormatDecimal(c.NewPeak, upcost.Unit)},
			"source": "billing_api", "anomaly": anomaly}}); err != nil {
		return err
	}

	// 处理：自动跟随逐个挂牌代改价；仅提醒只记录
	x.costMult, x.costPeak, x.costSource = x.obsMult, obsPeak, enum.CostSourceBillingAPI
	if x.mode == enum.SyncAuto {
		if err := followChange(ctx, tx, d, x, c, us, p, now); err != nil {
			return err
		}
	} else {
		for _, u := range us {
			if u.POItem || (u.Status != enum.ListingListed && u.Status != enum.ListingPaused) {
				continue
			}
			c.Results.set(resultEntry{ListingID: ids.Format(ids.Listing, u.ListingID), Action: actNotified, Note: "仅提醒：未自动改价"})
		}
	}
	if err := saveResults(ctx, tx, c, now); err != nil {
		return err
	}

	// 消息 37：上游成本变动
	oldText := "未知"
	if c.OldMult != nil {
		oldText = multText(*c.OldMult, *c.OldPeak)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "分组「%s」的上游倍率由 %s 变为 %s（来源：倍率接口）。", x.groupName, oldText, multText(c.NewMult, c.NewPeak))
	if anomaly {
		body.WriteString("降幅超过 50%，已标记为降幅异常，请在成本页签核对并确认；确认前不会自动改价，也不按该值暂停或恢复挂牌。")
	}
	if x.mode == enum.SyncAuto {
		body.WriteString("已开启自动跟随：涨价立即提交（照常公示后生效），降价在新倍率连续稳定后提交；低于模型限价下限的降价需你确认。")
	} else {
		body.WriteString("当前为仅提醒，系统不会自动改价，可在成本页签按建议价改价。")
	}
	if len(lines) > 0 {
		body.WriteString(strings.Join(lines, "；") + "。")
	}
	for _, e := range c.Results {
		if e.Action == actSkippedRule || e.Action == actSkippedCache {
			body.WriteString(e.Note + "。")
			break
		}
	}
	_, err = notify.Send(ctx, tx, notify.Message{UserID: x.sellerID, Kind: notify.KindUpstreamCost, Title: "上游成本变动：" + x.groupName,
		Body: body.String(), Target: costTarget(aid), DedupeKey: "cost:" + ids.Format(ids.Asset, aid) + ":" + ids.Format(ids.UpstreamCostChange, c.ID)})
	return err
}

func cost4Map(c upcost.Cost4) map[string]*int64 {
	return map[string]*int64{"in": c.In, "out": c.Out, "cache_read": c.CacheRead, "cache_write": c.CacheWrite}
}

// mix24 是挂牌近 24 小时我方四类 token 数（usage_hourly）。
func mix24(ctx context.Context, q db.Querier, lid int64, now time.Time) (upcost.Mix, error) {
	var m upcost.Mix
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(in_tokens), 0), COALESCE(sum(out_tokens), 0), COALESCE(sum(cache_read_tokens), 0), COALESCE(sum(cache_write_tokens), 0)
		FROM usage_hourly WHERE listing_id = $1 AND bucket_start >= $2`, lid, now.Add(-24*time.Hour)).Scan(&m.In, &m.Out, &m.CacheRead, &m.CacheWrite)
	return m, err
}

// ---- 2. 实测扣费与公布倍率不一致 ----

func ratioAlerts(ctx context.Context, d *app.Deps, now time.Time) error {
	rows, err := d.DB.Query(ctx, `SELECT a.id, a.seller_id, COALESCE(a.group_name, ''), a.sync_today_day FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.deleted_at IS NULL AND p.deleted_at IS NULL AND p.sync_mode <> $1 AND a.sync_ratio_dev_windows >= 2 AND a.sync_today_day IS NOT NULL LIMIT $2`,
		enum.SyncOff, evalBatch)
	if err != nil {
		return err
	}
	type item struct {
		aid, seller int64
		group       string
		day         time.Time
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.aid, &it.seller, &it.group, &it.day); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range items {
		if _, err := notify.Send(ctx, d.DB, notify.Message{UserID: it.seller, Kind: notify.KindUpstreamCost, Title: "实测扣费与公布倍率不一致：" + it.group,
			Body: "分组「" + it.group + "」近两个读取窗口里，上游实际扣费与按当前倍率计算的费用相差 2% 以上。该分组的上游没有提供倍率接口，系统不会据此改动成本；" +
				"请核对上游是否改价，必要时在成本页签手动填写倍率。",
			Target: costTarget(it.aid), DedupeKey: "ratio:" + ids.Format(ids.Asset, it.aid) + ":" + it.day.Format(time.DateOnly)}); err != nil {
			return err
		}
	}
	return nil
}

// beijingDay 是北京日期（去重键用）。
func beijingDay(t time.Time) string { return t.In(clock.Shanghai).Format(time.DateOnly) }
