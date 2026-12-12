package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 分组成本（资产）接口（实施细则 4.3、4.4）：倍率与来源、手动设倍率 / 恢复同步值、降幅异常确认、挂牌成本与建议价、
// 按建议价改价、跟随开关、成本变动记录；超管带理由读取。成本、倍率、利润只给卖家本人与超管看。

// price4DTO 是四项单价的对外形式。
type price4DTO struct {
	In         int64 `json:"price_in_micros_per_m"`
	Out        int64 `json:"price_out_micros_per_m"`
	CacheRead  int64 `json:"price_cache_read_micros_per_m"`
	CacheWrite int64 `json:"price_cache_write_micros_per_m"`
}

func price4Ptr(p upcost.Price4) *price4DTO {
	return &price4DTO{In: p.In, Out: p.Out, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}
}

// cost4DTO 是四项成本（未知为 null）。
type cost4DTO struct {
	In         *int64 `json:"in"`
	Out        *int64 `json:"out"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
}

func cost4Of(c upcost.Cost4) cost4DTO {
	return cost4DTO{In: c.In, Out: c.Out, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite}
}

type pendingIncrease struct {
	Prices        price4DTO `json:"prices"`
	EffectiveFrom time.Time `json:"effective_from"`
}

// pendingIncreaseOf 返回待生效的涨价（不是涨价的待生效版本不算）。
func pendingIncreaseOf(v *pricing.Version) *pendingIncrease {
	if v == nil || v.ChangeKind != pricing.ChangeIncrease {
		return nil
	}
	return &pendingIncrease{Prices: *price4Ptr(pricing.Price4Of(v.Prices)), EffectiveFrom: v.EffectiveFrom}
}

// multView 是分组倍率的对外形式。
type multView struct {
	Mult         *string          `json:"mult"`
	MultPPM      *int64           `json:"mult_ppm"`
	PeakPPM      int64            `json:"peak_ppm"`
	EffectivePPM *int64           `json:"effective_ppm"`
	Source       *enum.CostSource `json:"source"`
	Manual       bool             `json:"manual"`
	SyncedPPM    *int64           `json:"synced_mult_ppm"`
	CheckedAt    *time.Time       `json:"checked_at"`
	SyncState    enum.SyncState   `json:"sync_state"`
}

func loadMultView(ctx context.Context, q db.Querier, aid int64) (multView, error) {
	var v multView
	var src *int16
	var state int16
	err := q.QueryRow(ctx, `SELECT cost_mult_ppm, cost_peak_ppm, cost_source, cost_manual, sync_obs_mult_ppm, sync_obs_at, sync_state FROM assets WHERE id = $1`, aid).
		Scan(&v.MultPPM, &v.PeakPPM, &src, &v.Manual, &v.SyncedPPM, &v.CheckedAt, &state)
	if err != nil {
		return v, err
	}
	if v.MultPPM != nil {
		s := upcost.FormatDecimal(*v.MultPPM, upcost.Unit)
		e := upcost.EffectiveMultPPM(*v.MultPPM, v.PeakPPM)
		v.Mult, v.EffectivePPM = &s, &e
	}
	if src != nil {
		cs := enum.CostSource(*src)
		v.Source = &cs
	}
	v.SyncState = enum.SyncState(state)
	return v, nil
}

type lossDTO struct {
	Alert   bool `json:"alert"`
	InLoss  bool `json:"in_loss"`
	OutLoss bool `json:"out_loss"`
}

type followPendingDTO struct {
	ChangeID *string   `json:"change_id"`
	Prices   price4DTO `json:"prices"`
	QueuedAt time.Time `json:"queued_at"`
}

type costListingDTO struct {
	ListingID       string             `json:"listing_id"`
	ShortCode       *string            `json:"short_code"`
	ModelCode       string             `json:"model_code"`
	Status          enum.ListingStatus `json:"status"`
	Follow          bool               `json:"follow"`
	RuleEnabled     bool               `json:"price_rule_enabled"`
	CacheSupported  bool               `json:"cache_supported"`
	Current         *price4DTO         `json:"current"`
	Cost            *cost4DTO          `json:"cost"`
	Suggest         *price4DTO         `json:"suggest"`
	Capped          []string           `json:"capped"`
	BelowFloor      bool               `json:"below_floor"`
	MarginPPM       *int64             `json:"margin_ppm"`
	Loss            *lossDTO           `json:"loss"`
	PendingIncrease *pendingIncrease   `json:"pending_increase"`
	FollowPending   *followPendingDTO  `json:"follow_pending"`
	ChangesLeft     int64              `json:"changes_left"`
	Realized7d      *realizedDTO       `json:"realized_7d,omitempty"` // 近 7 天实际经营（只在管理端「上游平台」页给）
}

type assetCostResp struct {
	AssetID         string           `json:"asset_id"`
	PlatformID      string           `json:"platform_id"`
	GroupName       string           `json:"group_name"`
	Mult            multView         `json:"mult"`
	MarkupPPM       int64            `json:"markup_ppm"`       // 本分组生效的加价比例
	GroupMarkupPPM  *int64           `json:"group_markup_ppm"` // 分组单独设的加价；null = 用平台的
	AnomalyChangeID *string          `json:"anomaly_change_id"`
	Listings        []costListingDTO `json:"listings"`
	History         *[]costChangeDTO `json:"history,omitempty"` // 只有超管读取带
}

var errNotPlatformAsset = httpx.NotFound("该资产不属于上游平台")

// platformAssetOf 校验资产属于该卖家（sellerID = 0 不校验）且属于上游平台，返回平台 ID。
func platformAssetOf(ctx context.Context, q db.Querier, aid, sellerID int64, forUpdate bool) (*Asset, int64, error) {
	a, err := GetAsset(ctx, q, aid, forUpdate)
	if err != nil || (sellerID != 0 && a.SellerID != sellerID) {
		return nil, 0, notFoundAsset
	}
	var pid *int64
	if err := q.QueryRow(ctx, `SELECT platform_id FROM assets WHERE id = $1`, aid).Scan(&pid); err != nil {
		return nil, 0, err
	}
	if pid == nil {
		return nil, 0, errNotPlatformAsset
	}
	return a, *pid, nil
}

// loadAssetCost 组装分组成本页（4.3 GET）。
func loadAssetCost(ctx context.Context, d *app.Deps, q db.Querier, aid, sellerID int64) (*assetCostResp, error) {
	_, pid, err := platformAssetOf(ctx, q, aid, sellerID, false)
	if err != nil {
		return nil, err
	}
	now := nowOf(d)
	out := &assetCostResp{AssetID: ids.Format(ids.Asset, aid), PlatformID: ids.Format(ids.SupplierPlatform, pid), Listings: []costListingDTO{}}
	var gname *string
	var anomaly *int64
	if err := q.QueryRow(ctx, `SELECT a.group_name, CASE WHEN c.anomaly_ack_at IS NULL THEN a.cost_anomaly_change_id END, a.cost_markup_ppm,
		COALESCE(a.cost_markup_ppm, p.markup_ppm, 0)
		FROM assets a LEFT JOIN upstream_cost_changes c ON c.id = a.cost_anomaly_change_id LEFT JOIN supplier_platforms p ON p.id = a.platform_id
		WHERE a.id = $1`, aid).Scan(&gname, &anomaly, &out.GroupMarkupPPM, &out.MarkupPPM); err != nil {
		return nil, err
	}
	if gname != nil {
		out.GroupName = *gname
	}
	out.AnomalyChangeID = fmtIDPtr(ids.UpstreamCostChange, anomaly)
	if out.Mult, err = loadMultView(ctx, q, aid); err != nil {
		return nil, err
	}
	us, err := pricing.LoadUpstreamCostsByAsset(ctx, q, aid, now)
	if err != nil {
		return nil, err
	}
	w := pricing.CompositeWeights(ctx, d.Settings)
	alertPPM := settingInt(ctx, d.Settings, "upstream_loss_alert_margin_ppm", 20_000)
	pausePPM := settingInt(ctx, d.Settings, "upstream_loss_pause_ratio_ppm", 950_000)
	resumePPM := settingInt(ctx, d.Settings, "upstream_resume_ratio_ppm", 1_020_000)
	for _, u := range us {
		if u.POItem {
			continue // 平台采购挂牌（主体是平台）不在卖家视图里
		}
		row := costListingDTO{ListingID: ids.Format(ids.Listing, u.ListingID), ModelCode: u.ModelCode, Status: enum.ListingStatus(u.Status),
			Follow: u.Follow, RuleEnabled: u.RuleEnabled, CacheSupported: u.CacheSupported, Capped: []string{}, BelowFloor: u.BelowFloor,
			PendingIncrease: pendingIncreaseOf(u.Scheduled)}
		var sc *string
		var fp []byte
		if err := q.QueryRow(ctx, `SELECT CASE WHEN status = $2 THEN NULL ELSE short_code END, cost_follow_pending FROM listings WHERE id = $1`,
			u.ListingID, enum.ListingDraft).Scan(&sc, &fp); err != nil {
			return nil, err
		}
		row.ShortCode = sc
		row.FollowPending = parseFollowPending(fp)
		if u.Cost.Known() || u.Cost.CacheKnown() {
			c := cost4Of(u.Cost)
			row.Cost = &c
		}
		if in, ok := pricing.SuggestedInput(u); ok {
			if tp, ok := checkedPrices(ctx, q, u.ModelCode, in); ok {
				row.Suggest, row.Capped = price4Ptr(tp), u.Target.Capped
			}
		}
		if u.Current != nil {
			cur := pricing.Price4Of(u.Current.Prices)
			row.Current = price4Ptr(cur)
			mix, err := listingMix(ctx, q, u.ListingID, now.Add(-24*time.Hour))
			if err != nil {
				return nil, err
			}
			if l := upcost.CheckLoss(cur, u.Cost, u.FeePPM, mix, w.In, w.Out, u.CacheSupported, alertPPM, pausePPM, resumePPM); l.Known {
				m := l.MarginPPM
				row.MarginPPM = &m
				row.Loss = &lossDTO{Alert: l.Alert, InLoss: l.InLoss, OutLoss: l.OutLoss}
			}
		}
		if row.ChangesLeft, err = pricing.ChangesLeft(ctx, q, d.Settings, u.ListingID, now); err != nil {
			return nil, err
		}
		out.Listings = append(out.Listings, row)
	}
	return out, nil
}

// parseFollowPending 解析 listings.cost_follow_pending（B2 写：{"change_id","in","out","cache_read","cache_write","queued_at"}）。
func parseFollowPending(raw []byte) *followPendingDTO {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v struct {
		ChangeID   json.RawMessage `json:"change_id"`
		In         int64           `json:"in"`
		Out        int64           `json:"out"`
		CacheRead  int64           `json:"cache_read"`
		CacheWrite int64           `json:"cache_write"`
		QueuedAt   time.Time       `json:"queued_at"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	out := &followPendingDTO{Prices: price4DTO{In: v.In, Out: v.Out, CacheRead: v.CacheRead, CacheWrite: v.CacheWrite}, QueuedAt: v.QueuedAt}
	// change_id 可能写成对外 ID 字符串或数字
	var s string
	var n int64
	switch {
	case json.Unmarshal(v.ChangeID, &s) == nil && s != "":
		out.ChangeID = &s
	case json.Unmarshal(v.ChangeID, &n) == nil && n != 0:
		f := ids.Format(ids.UpstreamCostChange, n)
		out.ChangeID = &f
	}
	return out
}

// GET /api/console/sell/assets/{id}/cost
func assetCost(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		out, err := loadAssetCost(ctx, d, d.DB, aid, uidOf(ctx))
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// ---- 成本变动记录 ----

type costChangeDTO struct {
	ID           string           `json:"id"`
	Source       enum.CostSource  `json:"source"`
	OldMultPPM   *int64           `json:"old_mult_ppm"`
	NewMultPPM   int64            `json:"new_mult_ppm"`
	OldPeakPPM   *int64           `json:"old_peak_ppm"`
	NewPeakPPM   int64            `json:"new_peak_ppm"`
	Anomaly      bool             `json:"anomaly"`
	AnomalyAckAt *time.Time       `json:"anomaly_ack_at"`
	Outcome      enum.CostOutcome `json:"outcome"`
	Results      json.RawMessage  `json:"results"`
	Suggestions  json.RawMessage  `json:"suggestions"`
	ConfirmedAt  time.Time        `json:"confirmed_at"`
}

func listCostChanges(ctx context.Context, q db.Querier, aid int64, limit, offset int) ([]costChangeDTO, int64, error) {
	var total int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM upstream_cost_changes WHERE asset_id = $1`, aid).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, `SELECT id, source, old_mult_ppm, new_mult_ppm, old_peak_ppm, new_peak_ppm, anomaly, anomaly_ack_at, outcome, results, suggestions, confirmed_at
		FROM upstream_cost_changes WHERE asset_id = $1 ORDER BY confirmed_at DESC, id DESC LIMIT $2 OFFSET $3`, aid, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []costChangeDTO{}
	for rows.Next() {
		var c costChangeDTO
		var id int64
		var src, outcome int16
		if err := rows.Scan(&id, &src, &c.OldMultPPM, &c.NewMultPPM, &c.OldPeakPPM, &c.NewPeakPPM, &c.Anomaly, &c.AnomalyAckAt, &outcome,
			&c.Results, &c.Suggestions, &c.ConfirmedAt); err != nil {
			return nil, 0, err
		}
		c.ID, c.Source, c.Outcome = ids.Format(ids.UpstreamCostChange, id), enum.CostSource(src), enum.CostOutcome(outcome)
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// GET /api/console/sell/assets/{id}/cost-history?page=&page_size=
func assetCostHistory(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		page, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		if _, _, err := platformAssetOf(ctx, d.DB, aid, uidOf(ctx), false); err != nil {
			return err
		}
		items, total, err := listCostChanges(ctx, d.DB, aid, page.PageSize, page.Offset())
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"total": total, "items": items})
		return nil
	})
}

// insertCostChange 写一条成本变动记录（卖家手动、导入公布、恢复同步值；倍率接口那条由 B2 写）。
func insertCostChange(ctx context.Context, q db.Querier, aid, platformID, sellerID int64, source int16, oldMult, oldPeak *int64, newMult, newPeak int64, now time.Time) (int64, error) {
	id := ids.New()
	_, err := q.Exec(ctx, `INSERT INTO upstream_cost_changes (id, asset_id, platform_id, seller_id, source, old_mult_ppm, old_peak_ppm, new_mult_ppm, new_peak_ppm,
		outcome, detected_at, confirmed_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11,$11)`,
		id, aid, platformID, sellerID, source, oldMult, oldPeak, newMult, newPeak, enum.CostOutcomeNotified, now)
	return id, err
}

// ---- 手动设倍率 / 恢复同步值 ----

type setCostReq struct {
	Mult  *string `json:"mult"`
	Peak  *string `json:"peak"`
	Reset bool    `json:"reset"`
}

// PUT /api/console/sell/assets/{id}/cost：{"mult","peak"} 手动设（cost_manual = true、来源卖家填写、写变动记录 source 1）；
// {"reset": true} 恢复：有观测值取观测值（来源倍率接口），否则取导入时公布值，写变动记录 source 4。
func setAssetCost(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req setCostReq
		if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
			return err
		}
		uid, now := uidOf(ctx), nowOf(d)
		var mult, peak int64 = 0, upcost.Unit
		if !req.Reset {
			if req.Mult == nil {
				return httpx.BadRequest("请填写倍率，或传 reset 恢复同步值")
			}
			if mult, err = upcost.ParseDecimal(*req.Mult, upcost.Unit); err != nil || !upcost.ValidMult(mult) {
				return httpx.BadRequest("倍率须大于 0、不超过 100，最多 6 位小数")
			}
			if req.Peak != nil {
				if peak, err = upcost.ParseDecimal(*req.Peak, upcost.Unit); err != nil || peak < upcost.Unit || peak > 100*upcost.Unit {
					return httpx.BadRequest("峰时倍率取 1～100，最多 6 位小数")
				}
			}
		} else if req.Mult != nil || req.Peak != nil {
			return httpx.BadRequest("恢复同步值时不填倍率")
		}
		var out *assetCostResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			_, pid, err := platformAssetOf(ctx, tx, aid, uid, true)
			if err != nil {
				return err
			}
			var oldMult, obsMult, obsPeak *int64
			var oldPeak int64
			if err := tx.QueryRow(ctx, `SELECT cost_mult_ppm, cost_peak_ppm, sync_obs_mult_ppm, sync_obs_peak_ppm FROM assets WHERE id = $1`, aid).
				Scan(&oldMult, &oldPeak, &obsMult, &obsPeak); err != nil {
				return err
			}
			action, source, manual, costSource := "upstream_cost.manual_set", enum.CostSourceSeller, true, enum.CostSourceSeller
			if req.Reset {
				action, source, manual = "upstream_cost.reset", enum.CostSourceReset, false
				switch {
				case obsMult != nil && upcost.ValidMult(*obsMult):
					mult, costSource = *obsMult, enum.CostSourceBillingAPI
					if obsPeak != nil && *obsPeak >= upcost.Unit {
						peak = *obsPeak
					}
				default:
					// 没有观测值：取导入时公布的倍率（最早一条 source 2 的变动记录）
					err := tx.QueryRow(ctx, `SELECT new_mult_ppm, new_peak_ppm FROM upstream_cost_changes WHERE asset_id = $1 AND source = $2
						ORDER BY confirmed_at, id LIMIT 1`, aid, enum.CostSourcePublished).Scan(&mult, &peak)
					if db.IsNoRows(err) {
						return httpx.Conflict("该分组还没有读到上游倍率，也没有导入时公布的倍率，无法恢复；请手动填写倍率")
					}
					if err != nil {
						return err
					}
					costSource = enum.CostSourcePublished
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET cost_mult_ppm = $2, cost_peak_ppm = $3, cost_source = $4, cost_manual = $5, updated_at = $6 WHERE id = $1`,
				aid, mult, peak, costSource, manual, now); err != nil {
				return err
			}
			op := oldPeak
			cid, err := insertCostChange(ctx, tx, aid, pid, uid, source, oldMult, &op, mult, peak, now)
			if err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "asset", ObjectID: ids.Format(ids.Asset, aid),
				After: map[string]any{"change_id": ids.Format(ids.UpstreamCostChange, cid), "mult": upcost.FormatDecimal(mult, upcost.Unit),
					"peak": upcost.FormatDecimal(peak, upcost.Unit)}}); err != nil {
				return err
			}
			out, err = loadAssetCost(ctx, d, tx, aid, uid)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// POST /api/console/sell/assets/{id}/cost/ack-anomaly {"change_id"}：确认降幅异常。
func ackCostAnomaly(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req struct {
			ChangeID string `json:"change_id"`
		}
		if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
			return err
		}
		cid, err := ids.Parse(ids.UpstreamCostChange, req.ChangeID)
		if err != nil {
			return httpx.BadRequest("change_id 格式不对")
		}
		uid, now := uidOf(ctx), nowOf(d)
		var out *assetCostResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			if _, _, err := platformAssetOf(ctx, tx, aid, uid, true); err != nil {
				return err
			}
			var mult, peak int64
			var acked *time.Time
			var anomaly bool
			err := tx.QueryRow(ctx, `SELECT new_mult_ppm, new_peak_ppm, anomaly, anomaly_ack_at FROM upstream_cost_changes WHERE id = $1 AND asset_id = $2 FOR UPDATE`,
				cid, aid).Scan(&mult, &peak, &anomaly, &acked)
			if db.IsNoRows(err) {
				return httpx.NotFound("成本变动记录不存在")
			}
			if err != nil {
				return err
			}
			if !anomaly {
				return httpx.Conflict("该变动不是降幅异常，无需确认")
			}
			if acked == nil {
				if _, err := tx.Exec(ctx, `UPDATE upstream_cost_changes SET anomaly_ack_at = $2, updated_at = $2 WHERE id = $1`, cid, now); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET cost_anomaly_change_id = NULL, updated_at = $3 WHERE id = $1 AND cost_anomaly_change_id = $2`, aid, cid, now); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "upstream_cost.anomaly_ack", ObjectType: "asset", ObjectID: ids.Format(ids.Asset, aid),
				After: map[string]any{"change_id": req.ChangeID, "mult": upcost.FormatDecimal(mult, upcost.Unit), "peak": upcost.FormatDecimal(peak, upcost.Unit)}}); err != nil {
				return err
			}
			out, err = loadAssetCost(ctx, d, tx, aid, uid)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// ---- 按建议价改价（分组）与平台批量改价共用 ----

type applyResult struct {
	ListingID   string              `json:"listing_id"`
	Action      string              `json:"action"` // submitted / kept_pending / skipped
	Kind        *string             `json:"kind"`   // decrease / increase
	Version     *pricing.VersionDTO `json:"version"`
	ChangesLeft int64               `json:"changes_left"`
	Reason      *string             `json:"reason"` // cost_unknown / same_price / no_quota / not_live / po_listing / invalid_price
	Message     *string             `json:"message,omitempty"`
}

func strp(s string) *string { return &s }

// applyOne 按建议价给一个挂牌改价（4.3）：三种情况按 upcost.DecidePending(auto=false)；force 时 Keep 改为 Replace。
// 单个挂牌的业务错误用保存点回滚，记成 skipped（reason invalid_price，message 给原文案），不影响其他挂牌。
func applyOne(ctx context.Context, tx pgx.Tx, d *app.Deps, lid, sellerID, changeID int64, force bool, now time.Time) (applyResult, error) {
	res := applyResult{ListingID: ids.Format(ids.Listing, lid), Action: "skipped"}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM listings WHERE id = $1 FOR UPDATE`, lid); err != nil {
		return res, err
	}
	u, err := pricing.LoadUpstreamCost(ctx, tx, lid, now)
	if errors.Is(err, pricing.ErrNotUpstream) || db.IsNoRows(err) {
		return res, httpx.NotFound("挂牌不存在")
	}
	if err != nil {
		return res, err
	}
	if u.SellerID != sellerID {
		return res, httpx.NotFound("挂牌不存在")
	}
	if res.ChangesLeft, err = pricing.ChangesLeft(ctx, tx, d.Settings, lid, now); err != nil {
		return res, err
	}
	switch {
	case u.POItem:
		res.Reason = strp("po_listing")
		return res, nil
	case u.Status != enum.ListingListed && u.Status != enum.ListingPaused || u.Current == nil:
		res.Reason = strp("not_live")
		return res, nil
	}
	in, ok := pricing.SuggestedInput(u)
	if !ok {
		res.Reason = strp("cost_unknown")
		return res, nil
	}
	target, ok := checkedPrices(ctx, tx, u.ModelCode, in)
	if !ok {
		res.Reason = strp("invalid_price")
		return res, nil
	}
	cur := pricing.Price4Of(u.Current.Prices)
	if target == cur && u.Scheduled == nil && *in.CacheSupported == u.Current.CacheSupported {
		res.Reason = strp("same_price")
		return res, nil
	}
	if res.ChangesLeft <= 0 {
		res.Reason = strp("no_quota")
		return res, nil
	}
	kind := priceKind(target, cur)
	if kind == "same" {
		kind = "decrease"
	}
	res.Kind = &kind
	var pend *upcost.Price4
	if u.Scheduled != nil {
		p := pricing.Price4Of(u.Scheduled.Prices)
		pend = &p
	}
	act := upcost.DecidePending(target, cur, pend, false)
	if act == upcost.PendingKeep && force {
		act = upcost.PendingReplace
	}
	if act == upcost.PendingKeep {
		res.Action = "kept_pending"
		return res, nil
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return res, err
	}
	cr, err := pricing.SubmitChange(ctx, sp, d, lid, pricing.SubmitBy{Seller: sellerID, UpstreamChangeID: changeID}, in, now)
	if err != nil {
		_ = sp.Rollback(ctx)
		if he := httpx.AsError(err); he.Code != httpx.CodeInternal {
			res.Reason, res.Message = strp("invalid_price"), strp(he.Message)
			return res, nil
		}
		return res, err
	}
	if err := sp.Commit(ctx); err != nil {
		return res, err
	}
	v := cr.Version
	res.Action, res.Version, res.ChangesLeft = "submitted", &v, cr.ChangesLeft
	return res, nil
}

type applyReq struct {
	ListingIDs    []string `json:"listing_ids"`
	ForceResubmit bool     `json:"force_resubmit"`
	ChangeID      string   `json:"change_id"`
}

// POST /api/console/sell/assets/{id}/cost/apply-suggestion
func applySuggestion(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req applyReq
		if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
			return err
		}
		if len(req.ListingIDs) > 200 {
			return httpx.BadRequest("一次最多 200 个挂牌")
		}
		uid, now := uidOf(ctx), nowOf(d)
		var results []applyResult
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			results = []applyResult{}
			if _, _, err := platformAssetOf(ctx, tx, aid, uid, true); err != nil {
				return err
			}
			var cid int64
			if req.ChangeID != "" {
				if cid, err = ids.Parse(ids.UpstreamCostChange, req.ChangeID); err != nil {
					return httpx.BadRequest("change_id 格式不对")
				}
				var okc bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM upstream_cost_changes WHERE id = $1 AND asset_id = $2)`, cid, aid).Scan(&okc); err != nil {
					return err
				}
				if !okc {
					return httpx.NotFound("成本变动记录不存在")
				}
			} else {
				err := tx.QueryRow(ctx, `SELECT id FROM upstream_cost_changes WHERE asset_id = $1 ORDER BY confirmed_at DESC, id DESC LIMIT 1`, aid).Scan(&cid)
				if err != nil && !db.IsNoRows(err) {
					return err
				}
			}
			var lids []int64
			if len(req.ListingIDs) == 0 {
				rows, err := tx.Query(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND po_item_id IS NULL AND status IN ($2, $3) ORDER BY model_code, id`,
					aid, enum.ListingListed, enum.ListingPaused)
				if err != nil {
					return err
				}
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
			} else {
				for _, s := range req.ListingIDs {
					id, err := ids.Parse(ids.Listing, s)
					if err != nil {
						return httpx.BadRequest("listing_ids 格式不对")
					}
					var own bool
					if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listings WHERE id = $1 AND asset_id = $2)`, id, aid).Scan(&own); err != nil {
						return err
					}
					if !own {
						return httpx.NotFound("挂牌不存在")
					}
					lids = append(lids, id)
				}
			}
			for _, lid := range lids {
				res, err := applyOne(ctx, tx, d, lid, uid, cid, req.ForceResubmit, now)
				if err != nil {
					return err
				}
				results = append(results, res)
			}
			return nil
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"results": results})
		return nil
	})
}

// PUT /api/console/sell/listings/{id}/follow-upstream {"enabled"}：挂牌是否跟随上游成本（非平台挂牌 409）。
func setFollowUpstream(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := httpx.ReadJSON(w, r, &req, 1<<10); err != nil {
			return err
		}
		if req.Enabled == nil {
			return httpx.BadRequest("请填写 enabled")
		}
		var lidStr string
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := sellerListing(ctx, tx, r)
			if err != nil {
				return err
			}
			lidStr = ids.Format(ids.Listing, l.ID)
			var isPlatform bool
			if err := tx.QueryRow(ctx, `SELECT a.platform_id IS NOT NULL FROM assets a WHERE a.id = $1`, l.AssetID).Scan(&isPlatform); err != nil {
				return err
			}
			if !isPlatform || l.POItemID != nil {
				return httpx.Conflict("该挂牌不属于上游平台的分组")
			}
			var before bool
			if err := tx.QueryRow(ctx, `SELECT follow_upstream_cost FROM listings WHERE id = $1`, l.ID).Scan(&before); err != nil {
				return err
			}
			if before == *req.Enabled {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE listings SET follow_upstream_cost = $2, updated_at = $3 WHERE id = $1`, l.ID, *req.Enabled, nowOf(d)); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "listing.follow_upstream", ObjectType: "listing", ObjectID: lidStr,
				Before: map[string]any{"enabled": before}, After: map[string]any{"enabled": *req.Enabled}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"listing_id": lidStr, "follow_upstream_cost": *req.Enabled})
		return nil
	})
}

// GET /api/admin/assets/{id}/upstream-cost?reason=…（仅超管；reason 5～200 字必填）：4.3 GET 的内容 + 最近 50 条变动记录；写审计。
func adminUpstreamCost(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		reason := r.URL.Query().Get("reason")
		if n := utf8.RuneCountInString(reason); n < 5 || n > 200 {
			return httpx.BadRequest("请填写查看理由（5～200 字）")
		}
		out, err := loadAssetCost(ctx, d, d.DB, aid, 0)
		if err != nil {
			return err
		}
		hist, _, err := listCostChanges(ctx, d.DB, aid, 50, 0)
		if err != nil {
			return err
		}
		out.History = &hist
		if err := audit.Write(ctx, d.DB, audit.Entry{Action: "upstream_cost.admin_view", ObjectType: "asset", ObjectID: out.AssetID,
			After: map[string]any{"reason": reason}}); err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// PUT /api/console/sell/assets/{id}/cost-markup {"markup_percent": "30" | null}（2026-11-24）：分组级加价比例。
// null = 用平台的。之后的自动跟随与建议价按它算；要立即按新加价改价，再调 apply-suggestion（照常走改价规则，涨价公示）。
func setCostMarkup(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req struct {
			MarkupPercent *string `json:"markup_percent"`
		}
		if err := httpx.ReadJSON(w, r, &req, 1<<10); err != nil {
			return err
		}
		var ppm *int64
		if req.MarkupPercent != nil && strings.TrimSpace(*req.MarkupPercent) != "" {
			v, err := parseMarkup(strings.TrimSpace(*req.MarkupPercent))
			if err != nil {
				return err
			}
			ppm = &v
		}
		ctx := r.Context()
		uid := uidOf(ctx)
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			if _, _, err := platformAssetOf(ctx, tx, aid, uid, true); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET cost_markup_ppm = $2, updated_at = now() WHERE id = $1`, aid, ppm); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "asset.cost_markup", ObjectType: "asset",
				ObjectID: ids.Format(ids.Asset, aid), After: map[string]any{"markup_ppm": ppm}})
		})
		if err != nil {
			return err
		}
		out, err := loadAssetCost(ctx, d, d.DB, aid, uid)
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}
