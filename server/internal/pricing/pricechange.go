package pricing

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// VersionDTO 是价格版本的对外形式。
type VersionDTO struct {
	ID             string     `json:"id"`
	In             int64      `json:"price_in_micros_per_m"`
	Out            int64      `json:"price_out_micros_per_m"`
	CacheRead      int64      `json:"price_cache_read_micros_per_m"`
	CacheWrite     int64      `json:"price_cache_write_micros_per_m"`
	CacheSupported bool       `json:"cache_supported"`
	EffectiveFrom  time.Time  `json:"effective_from"`
	EffectiveTo    *time.Time `json:"effective_to"`
	ChangeKind     string     `json:"change_kind"` // draft / decrease / increase
	Canceled       bool       `json:"canceled"`
	CreatedAt      time.Time  `json:"created_at"`
}

// ToDTO 转成对外形式。
func (v *Version) ToDTO() VersionDTO {
	k := "draft"
	switch v.ChangeKind {
	case ChangeDecrease:
		k = "decrease"
	case ChangeIncrease:
		k = "increase"
	}
	return VersionDTO{ID: ids.Format(ids.ListingPrice, v.ID), In: int64(v.Prices.In), Out: int64(v.Prices.Out),
		CacheRead: int64(v.Prices.CacheRead), CacheWrite: int64(v.Prices.CacheWrite), CacheSupported: v.CacheSupported,
		EffectiveFrom: v.EffectiveFrom, EffectiveTo: v.EffectiveTo, ChangeKind: k, Canceled: v.CanceledAt != nil, CreatedAt: v.CreatedAt}
}

// ChangesLeft 返回 listing 近 24 小时还能改价几次（price_change_daily_max − 已提交的改价数，含已作废的）。
func ChangesLeft(ctx context.Context, q db.Querier, s *settings.Store, listingID int64, now time.Time) (int64, error) {
	max := settingInt(ctx, s, settings.PriceChangeDailyMax, 3)
	var n int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0 AND created_at > $2`,
		listingID, now.Add(-24*time.Hour)).Scan(&n); err != nil {
		return 0, err
	}
	if n >= max {
		return 0, nil
	}
	return max - n, nil
}

// ChangesBySystem 返回 listing 近 24 小时里由系统代提交的改价数（自动调价规则、跟随上游成本；价格版本 created_by 为空），
// 含已作废的，与 ChangesLeft 同一口径。只用于向卖家说明剩余次数里有几次是系统用掉的，不改变计数规则：
// 系统代调照旧占每 24 小时改价次数，次数用完时排队，公示期不变。
func ChangesBySystem(ctx context.Context, q db.Querier, listingID int64, now time.Time) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0 AND created_by IS NULL AND created_at > $2`,
		listingID, now.Add(-24*time.Hour)).Scan(&n)
	return n, err
}

// ChangesBySystemMany 是 ChangesBySystem 的批量版（列表批量查询），未出现的挂牌为 0。
func ChangesBySystemMany(ctx context.Context, q db.Querier, listingIDs []int64, now time.Time) (map[int64]int64, error) {
	out := make(map[int64]int64, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT listing_id, count(*) FROM listing_prices WHERE listing_id = ANY($1) AND change_kind > 0 AND created_by IS NULL AND created_at > $2
		GROUP BY listing_id`, listingIDs, now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

type priceChangeResp struct {
	ListingID   string     `json:"listing_id"`
	Version     VersionDTO `json:"version"`
	Current     VersionDTO `json:"current"`
	ChangesLeft int64      `json:"changes_left"`
	BelowFloor  bool       `json:"below_floor"` // 低于限价下限：进入低价观察期（抽检加密）
}

// nextMinute 返回 t 之后的下一个整分钟。
func nextMinute(t time.Time) time.Time { return t.Truncate(time.Minute).Add(time.Minute) }

// POST /api/console/sell/listings/{id}/price-changes
//   - 只对已上架、已暂停的挂牌（草稿、被驳回的在第二步直接改）；
//   - 降价下一个整分钟生效；涨价（任一项上涨）price_raise_notice_hours 后生效；每 24 小时最多 price_change_daily_max 次；
//   - 新价按当时的限价上限校验；尚未生效的旧改价作废（只写 canceled_at）；
//   - 生效时刻由 pricing.apply_scheduled 更新 current_price_id 并入队 deployment.upsert。
func priceChange(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var in PriceInput
		if err := httpx.ReadJSON(w, r, &in, 0); err != nil {
			return err
		}
		uid, _ := auth.UserID(r.Context())
		now := nowOf(d)
		var resp priceChangeResp
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			var err error
			resp, err = submitChange(r.Context(), tx, d, lid, changeBy{seller: uid}, in, now)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// changeBy 是一次改价的发起方：seller 是挂牌所属卖家（核对归属）；system = 系统按卖家的自动调价规则代提交：
// 价格版本 created_by 留空、不写 listing.price_change 审计（由 automation.Done 写系统 + 规则 + 依据）。
type changeBy struct {
	seller int64
	system bool
	// upstreamChange 是触发这次改价的上游成本变动记录（非 0 时卖家提交的审计 After 带 upstream_change_id）
	upstreamChange int64
}

// submitChange 是卖家改价的同一套规则，卖家手动改价、批量改价、降到上限与系统代调共用：
// 只对已上架、已暂停的挂牌；降价下一个整分钟生效、涨价 price_raise_notice_hours 后生效；每 24 小时最多 price_change_daily_max 次；
// 新价按当时的限价上限校验；尚未生效的旧改价作废；低于限价下限的进入低价观察期（抽检加密）。
func submitChange(ctx context.Context, tx pgx.Tx, d *app.Deps, lid int64, by changeBy, in PriceInput, now time.Time) (priceChangeResp, error) {
	var resp priceChangeResp
	var seller int64
	var status int16
	var code string
	var curID *int64
	// 平台采购挂牌（po_item_id 非空）的售价走管理端「发起 → 复核」，卖家中心改价当作不存在
	err := tx.QueryRow(ctx, `SELECT seller_id, status, model_code, current_price_id FROM listings WHERE id = $1 AND po_item_id IS NULL FOR UPDATE`, lid).
		Scan(&seller, &status, &code, &curID)
	if db.IsNoRows(err) || (err == nil && seller != by.seller) {
		return resp, httpx.NotFound("挂牌不存在")
	}
	if err != nil {
		return resp, err
	}
	if status != enum.ListingListed && status != enum.ListingPaused {
		return resp, httpx.Conflict("只有已上架或已暂停的挂牌可以改价；未上架的在「模型与定价」里直接修改")
	}
	left, err := ChangesLeft(ctx, tx, d.Settings, lid, now)
	if err != nil {
		return resp, err
	}
	if left <= 0 {
		return resp, httpx.E(httpx.CodeTooManyRequests, "该挂牌 24 小时内的改价次数已用完")
	}
	m, err := LoadModel(ctx, tx, code)
	if err != nil {
		return resp, err
	}
	c, err := Validate(m, in)
	if err != nil {
		return resp, err
	}
	cur, err := PriceAt(ctx, tx, lid, now)
	if err != nil {
		return resp, err
	}
	if cur.Prices == c.Prices && cur.CacheSupported == c.CacheSupported {
		if sch, _ := Scheduled(ctx, tx, lid, now); sch == nil {
			return resp, httpx.BadRequest("新价格与当前价格相同")
		}
	}
	kind := ChangeDecrease
	if c.Prices.In > cur.Prices.In || c.Prices.Out > cur.Prices.Out || c.Prices.CacheRead > cur.Prices.CacheRead || c.Prices.CacheWrite > cur.Prices.CacheWrite {
		kind = ChangeIncrease
	}
	from := nextMinute(now)
	if kind == ChangeIncrease {
		from = now.Add(time.Duration(settingInt(ctx, d.Settings, settings.PriceRaiseNoticeHours, 72)) * time.Hour)
	}
	// 作废尚未生效的改价
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET canceled_at = $2 WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2`, lid, now); err != nil {
		return resp, err
	}
	// 当前版本截止到新版本生效
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET effective_to = $3 WHERE id = $1 AND listing_id = $2`, cur.ID, lid, from); err != nil {
		return resp, err
	}
	createdBy := by.seller
	if by.system {
		createdBy = 0
	}
	nid, err := insertVersion(ctx, tx, lid, c, from, nil, kind, createdBy)
	if err != nil {
		return resp, err
	}
	nv, err := GetVersion(ctx, tx, nid)
	if err != nil {
		return resp, err
	}
	if kind == ChangeIncrease {
		// 涨价公示期内通知近 7 天调用过该挂牌的买家
		if err := notifyRaiseBuyers(ctx, tx, lid, cur, c.Prices, c.CacheSupported, nid, from, now); err != nil {
			return resp, err
		}
	}
	cur.EffectiveTo = &from
	if c.BelowFloor {
		watch := settingInt(ctx, d.Settings, "low_price_watch_days", 14)
		if _, err := tx.Exec(ctx, `UPDATE listings SET low_price_watch_until = GREATEST(COALESCE(low_price_watch_until, $2), $2) WHERE id = $1`,
			lid, from.Add(time.Duration(watch)*24*time.Hour)); err != nil {
			return resp, err
		}
	}
	resp = priceChangeResp{ListingID: ids.Format(ids.Listing, lid), Version: nv.ToDTO(), Current: cur.ToDTO(), ChangesLeft: left - 1, BelowFloor: c.BelowFloor}
	if by.system {
		return resp, nil
	}
	var after any = nv.ToDTO()
	if by.upstreamChange != 0 {
		after = map[string]any{"version": nv.ToDTO(), "upstream_change_id": ids.Format(ids.UpstreamCostChange, by.upstreamChange)}
	}
	return resp, audit.Write(ctx, tx, audit.Entry{Action: "listing.price_change", ObjectType: "listing", ObjectID: resp.ListingID,
		Before: cur.ToDTO(), After: after})
}

// RunApplyScheduled 是 pricing.apply_scheduled：到点生效的价格版本更新 listings.current_price_id，
// 在售、暂停中的挂牌入队 deployment.upsert（价格写 litellm_params 并回读，6.3）；重算低余额阈值。
// 同一轮里另把公示期满的附加提示词承担方式（overhead_bearer_pending，seller→buyer 沿用涨价公示期）切换过去：
// 只改 listings，不同步引擎（网关快照 2 秒内读到，计费按请求时快照），之后 RefreshMarket。
func RunApplyScheduled(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	rows, err := d.DB.Query(ctx, `
		SELECT l.id, p.id FROM listings l
		  JOIN listing_prices p ON p.listing_id = l.id AND p.canceled_at IS NULL AND p.effective_from <= $1
		                       AND (p.effective_to IS NULL OR p.effective_to > $1)
		 WHERE l.current_price_id IS DISTINCT FROM p.id
		 LIMIT 500`, now)
	if err != nil {
		return err
	}
	type pair struct{ lid, pid int64 }
	var todo []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.lid, &p.pid); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	models := map[string]bool{}
	for _, p := range todo {
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var status int16
			var code string
			var cur *int64
			if err := tx.QueryRow(ctx, `SELECT status, model_code, current_price_id FROM listings WHERE id = $1 FOR UPDATE`, p.lid).Scan(&status, &code, &cur); err != nil {
				return err
			}
			// 锁后再确认一次（并发的改价可能刚作废了它）
			v, err := PriceAt(ctx, tx, p.lid, now)
			if err != nil || v.ID != p.pid || (cur != nil && *cur == p.pid) {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listings SET current_price_id = $2 WHERE id = $1`, p.lid, p.pid); err != nil {
				return err
			}
			if status == enum.ListingListed || status == enum.ListingPaused {
				if _, err := listingsync.Enqueue(ctx, tx, p.lid, outbox.KindDeploymentUpsert, "price_apply"); err != nil {
					return err
				}
			}
			models[code] = true
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.price_apply", ObjectType: "listing",
				ObjectID: ids.Format(ids.Listing, p.lid), After: map[string]any{"price_id": ids.Format(ids.ListingPrice, p.pid)}})
		})
		if err != nil {
			d.Log.Error("pricing: apply scheduled price failed", "listing", ids.Format(ids.Listing, p.lid), "err", err)
		}
	}
	var codes []string
	for code := range models {
		if err := RecomputeLowBalance(ctx, d.DB, code, now); err != nil {
			return err
		}
		codes = append(codes, code)
	}
	bearerCodes, err := applyScheduledBearer(ctx, d, now)
	if err != nil {
		d.Log.Error("pricing: apply scheduled overhead bearer failed", "err", err)
	}
	for _, code := range bearerCodes {
		if !models[code] {
			codes = append(codes, code)
		}
	}
	listingsync.RefreshMarket(ctx, d, codes...)
	return nil
}

// applyScheduledBearer 切换到点的附加提示词承担方式（overhead_bearer_effective_at ≤ now），每行写审计；返回涉及的模型。
// 一轮最多 500 行，SKIP LOCKED 不与正在改挂牌的事务抢锁（下一轮再切）。
func applyScheduledBearer(ctx context.Context, d *app.Deps, now time.Time) ([]string, error) {
	var codes []string
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		codes = codes[:0]
		rows, err := tx.Query(ctx, `
			WITH due AS (
			  SELECT id, overhead_bearer AS before FROM listings
			   WHERE overhead_bearer_effective_at IS NOT NULL AND overhead_bearer_effective_at <= $1
			   ORDER BY overhead_bearer_effective_at, id LIMIT 500 FOR UPDATE SKIP LOCKED)
			UPDATE listings l SET overhead_bearer = l.overhead_bearer_pending, overhead_bearer_pending = NULL, overhead_bearer_effective_at = NULL
			  FROM due WHERE l.id = due.id
			RETURNING l.id, l.model_code, due.before, l.overhead_bearer`, now)
		if err != nil {
			return err
		}
		type sw struct {
			id            int64
			code          string
			before, after int16
		}
		var done []sw
		for rows.Next() {
			var x sw
			if err := rows.Scan(&x.id, &x.code, &x.before, &x.after); err != nil {
				rows.Close()
				return err
			}
			done = append(done, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, x := range done {
			if !seen[x.code] {
				seen[x.code] = true
				codes = append(codes, x.code)
			}
			if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.overhead_bearer_apply", ObjectType: "listing",
				ObjectID: ids.Format(ids.Listing, x.id), Before: map[string]any{"overhead_bearer": enum.OverheadBearer(x.before)},
				After: map[string]any{"overhead_bearer": enum.OverheadBearer(x.after)}}); err != nil {
				return err
			}
		}
		return nil
	})
	return codes, err
}

// ScheduleChange 给已上架或已暂停的挂牌排一次改价（与卖家改价同一规则）：降价下一个整分钟生效，
// 任一项上涨按 price_raise_notice_hours 公示后生效；尚未生效的旧改价作废；当前版本截止到新版本生效时刻。
// 不计每日改价次数（平台采购挂牌的自营售价由运营发起、财务复核）。tx 必须已锁住 listing 行。
// 生效时刻由 pricing.apply_scheduled 更新 current_price_id 并入队 deployment.upsert。
func ScheduleChange(ctx context.Context, tx db.Querier, st *settings.Store, listingID int64, c Checked, now time.Time, createdBy int64) (int64, time.Time, error) {
	cur, err := PriceAt(ctx, tx, listingID, now)
	if err != nil {
		return 0, time.Time{}, err
	}
	kind := ChangeDecrease
	if c.Prices.In > cur.Prices.In || c.Prices.Out > cur.Prices.Out || c.Prices.CacheRead > cur.Prices.CacheRead || c.Prices.CacheWrite > cur.Prices.CacheWrite {
		kind = ChangeIncrease
	}
	from := nextMinute(now)
	if kind == ChangeIncrease {
		from = now.Add(time.Duration(settingInt(ctx, st, settings.PriceRaiseNoticeHours, 72)) * time.Hour)
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET canceled_at = $2 WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2`, listingID, now); err != nil {
		return 0, time.Time{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET effective_to = $3 WHERE id = $1 AND listing_id = $2`, cur.ID, listingID, from); err != nil {
		return 0, time.Time{}, err
	}
	id, err := insertVersion(ctx, tx, listingID, c, from, nil, kind, createdBy)
	if err == nil && kind == ChangeIncrease {
		// 自营售价涨价同样通知近 7 天调用过的买家
		err = notifyRaiseBuyers(ctx, tx, listingID, cur, c.Prices, c.CacheSupported, id, from, now)
	}
	return id, from, err
}
