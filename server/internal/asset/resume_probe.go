package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 恢复上架前自动检测连通性，失败时保持暂停。
//
// 卖家点「恢复」时 api 只校验能否恢复、把要恢复的挂牌放进一条检测任务（asset_probe_tasks.purpose = 2）；
// api 不解密卖家 Key，检测由 probe 进程解密执行（与上架检测同一个 Discover）。
// 连通通过：probe 进程在事务里再校验一次能否恢复，PAUSED → LISTED；未通过：挂牌保持暂停，结果写进任务（outcome.reason），并发站内信。
// 页面用 GET /api/console/sell/quick/probe/{task_id} 轮询结果。

// 检测任务用途（asset_probe_tasks.purpose）。
const (
	ProbePurposeListing int16 = 1 // 上架检测
	ProbePurposeResume  int16 = 2 // 恢复上架前连通检测
)

var probePurposeCode = map[int16]string{ProbePurposeListing: "listing", ProbePurposeResume: "resume"}

// resumeOutcome 是恢复检测任务的处理结果（asset_probe_tasks.outcome）。
type resumeOutcome struct {
	Resumed []string  `json:"resumed"`
	Skipped []skipped `json:"skipped"`
	// Reason 是连通未通过（或检测本身失败）时的说明；通过时为空
	Reason string `json:"reason,omitempty"`
}

// resumeCheck 校验卖家能否恢复这个挂牌（规则见 sellerResume）。不做迁移。
func resumeCheck(ctx context.Context, tx db.Querier, l *Listing) error {
	if l.Status != enum.ListingPaused || l.PauseReason == nil {
		return httpx.Conflict("只有已暂停的挂牌可以恢复")
	}
	switch *l.PauseReason {
	case enum.PauseSeller:
	case enum.PauseUpstreamCost:
		// 上游成本暂停，卖家调价后可自己恢复（实施细则第 0 节第 14 条；恢复后仍亏损会再暂停并计次）
	case enum.PauseSellerFrozen, enum.PauseAccountDisabled:
		ok, err := sellerRestored(ctx, tx, l.SellerID)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.Conflict(resumeHint(*l.PauseReason))
		}
	case enum.PausePriceCap:
		ok, err := withinCap(ctx, tx, l)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.Conflict(resumeHint(enum.PausePriceCap))
		}
	default:
		return httpx.Conflict(resumeHint(*l.PauseReason))
	}
	return nil
}

// enqueueResumeProbe 为资产建一条恢复检测任务；同一资产已有排队中（未领取）的恢复任务时并入它，返回同一个任务 ID。
func enqueueResumeProbe(ctx context.Context, tx db.Querier, assetID, seller int64, listingIDs []int64, now time.Time) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT id FROM asset_probe_tasks WHERE asset_id = $1 AND purpose = $2 AND status = $3 ORDER BY created_at DESC LIMIT 1 FOR UPDATE`,
		assetID, ProbePurposeResume, ProbePending).Scan(&id)
	switch {
	case err == nil:
		_, err = tx.Exec(ctx, `UPDATE asset_probe_tasks SET listing_ids = ARRAY(SELECT DISTINCT unnest(COALESCE(listing_ids, '{}') || $2::bigint[]) ORDER BY 1)
			WHERE id = $1`, id, listingIDs)
		return id, err
	case !db.IsNoRows(err):
		return 0, err
	}
	id = ids.New()
	_, err = tx.Exec(ctx, `INSERT INTO asset_probe_tasks (id, asset_id, seller_id, status, purpose, listing_ids, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$7)`, id, assetID, seller, ProbePending, ProbePurposeResume, listingIDs, now)
	return id, err
}

// resumeAssetReady 检查资产还能不能跑检测（Key 已销毁时没法测连通）。
func resumeAssetReady(ctx context.Context, tx db.Querier, assetID int64) error {
	a, err := GetAsset(ctx, tx, assetID, false)
	if err != nil {
		return err
	}
	if a.KeyDestroyedAt != nil {
		return httpx.Conflict("该资产的 Key 已按保留期销毁，请先更换 Key")
	}
	return nil
}

type resumeResp struct {
	actionResp
	// ProbeTaskID 是恢复前连通检测任务；挂牌此时仍是 paused，检测通过后由 probe 进程恢复
	ProbeTaskID string `json:"probe_task_id"`
}

// POST /api/console/sell/listings/{id}/resume：校验能否恢复，建恢复检测任务。
func listingResume(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var resp resumeResp
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := sellerListing(ctx, tx, r)
			if err != nil {
				return err
			}
			if err := resumeCheck(ctx, tx, l); err != nil {
				return asHTTP(err)
			}
			if err := resumeAssetReady(ctx, tx, l.AssetID); err != nil {
				return err
			}
			tid, err := enqueueResumeProbe(ctx, tx, l.AssetID, l.SellerID, []int64{l.ID}, nowOf(d))
			if err != nil {
				return err
			}
			resp = resumeResp{actionResp: actionResp{ListingID: ids.Format(ids.Listing, l.ID), Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason},
				ProbeTaskID: ids.Format(ProbeTaskKind, tid)}
			return nil
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

type bulkResumeResp struct {
	bulkResp
	ProbeTaskID string `json:"probe_task_id"`
}

// POST /api/console/sell/assets/{id}/resume：资产下全部可由卖家恢复的暂停挂牌放进同一个恢复检测任务。
// affected 是排队检测的挂牌（此时仍为 paused），不能恢复的列在 skipped。
func assetResume(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var resp bulkResumeResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			resp.bulkResp = bulkResp{AssetID: ids.Format(ids.Asset, aid), Affected: []actionResp{}, Skipped: []skipped{}}
			a, err := GetAsset(ctx, tx, aid, true)
			if err != nil || a.SellerID != uidOf(ctx) {
				return httpx.NotFound("资产不存在")
			}
			// 平台采购挂牌（主体是平台）不在卖家的资产级操作范围里
			rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.po_item_id IS NULL AND l.status = $2 ORDER BY l.id FOR UPDATE`,
				aid, enum.ListingPaused)
			if err != nil {
				return err
			}
			var ls []*Listing
			for rows.Next() {
				l, err := scanListing(rows)
				if err != nil {
					rows.Close()
					return err
				}
				ls = append(ls, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			var lids []int64
			for _, l := range ls {
				if err := resumeCheck(ctx, tx, l); err != nil {
					if he := httpx.AsError(asHTTP(err)); he != nil && he.Code != httpx.CodeInternal {
						resp.Skipped = append(resp.Skipped, skipped{ListingID: ids.Format(ids.Listing, l.ID), Reason: he.Message})
						continue
					}
					return err
				}
				lids = append(lids, l.ID)
				resp.Affected = append(resp.Affected, actionResp{ListingID: ids.Format(ids.Listing, l.ID), Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason})
			}
			if len(lids) == 0 {
				return httpx.Conflict("该资产下没有可以执行此操作的挂牌")
			}
			if a.KeyDestroyedAt != nil {
				return httpx.Conflict("该资产的 Key 已按保留期销毁，请先更换 Key")
			}
			tid, err := enqueueResumeProbe(ctx, tx, aid, a.SellerID, lids, nowOf(d))
			if err != nil {
				return err
			}
			resp.ProbeTaskID = ids.Format(ProbeTaskKind, tid)
			return nil
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// resumePlatformErrMsg 是恢复检测本身出错（平台侧故障）时给卖家的说明：不说 Key 有问题，也不算卖家责任。
const resumePlatformErrMsg = "平台检测出错，请稍后再试"

// applyResume 在 probe 进程里处理恢复检测的结果：连通通过则逐个再校验后恢复，否则保持暂停并通知卖家。
// probeErr 是检测本身失败：ErrKeyDestroyed 是卖家 Key 的问题，其余（解密、审计写入、出站反代等）是平台侧故障，
// 只说明「平台检测出错，请稍后再试」，不归咎 Key、不算卖家责任。
// 站内信按任务去重（DedupeKey "resume:<task>"）：租约过期后任务被重新领取再跑一遍，不重复发信。
func applyResume(ctx context.Context, d *app.Deps, taskID, assetID, seller int64, listingIDs []int64, res DiscoveryResult, probeErr error) resumeOutcome {
	out := resumeOutcome{Resumed: []string{}, Skipped: []skipped{}}
	platformErr := probeErr != nil && !errors.Is(probeErr, ErrKeyDestroyed)
	if probeErr != nil || res.Address != "pass" || res.Connectivity != "pass" {
		title := "恢复未成功：上游连通检测未通过"
		switch {
		case platformErr:
			title = "恢复未成功：平台检测出错"
			out.Reason = resumePlatformErrMsg + "。挂牌保持暂停，与你的 Key 和上游无关，稍后再点「恢复」即可"
		case probeErr != nil:
			out.Reason = "连通检测未通过：该资产的 Key 已按保留期销毁，请先更换 Key。挂牌保持暂停"
		default:
			msg := res.ErrorMessage
			if msg == "" {
				msg = "上游没有正常应答"
			}
			out.Reason = "连通检测未通过：" + msg + "。挂牌保持暂停，请修复上游后重新恢复"
		}
		for _, id := range listingIDs {
			out.Skipped = append(out.Skipped, skipped{ListingID: ids.Format(ids.Listing, id), Reason: out.Reason})
		}
		if _, err := notify.Send(ctx, d.DB, notify.Message{UserID: seller, Kind: notify.KindListingPaused, Title: title,
			Body: out.Reason, Target: "/sell/assets/" + ids.Format(ids.Asset, assetID),
			DedupeKey: "resume:" + ids.Format(ProbeTaskKind, taskID)}); err != nil && d.Log != nil {
			d.Log.Warn("asset: 恢复检测未通过的站内信发送失败", "asset", ids.Format(ids.Asset, assetID), "err", err)
		}
		return out
	}
	var models []string
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		out.Resumed, out.Skipped, models = out.Resumed[:0], out.Skipped[:0], models[:0]
		now := nowOf(d)
		for _, id := range listingIDs {
			lst := ids.Format(ids.Listing, id)
			l, err := GetListing(ctx, tx, id, true)
			if err != nil || l.SellerID != seller || l.AssetID != assetID {
				out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: "挂牌不存在"})
				continue
			}
			if l.Status == enum.ListingListed {
				out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: "挂牌已在售"})
				continue
			}
			// 排队期间状态可能变了（运营暂停、卖出能力冻结、改价超上限）：再校验一次
			if err := resumeCheck(ctx, tx, l); err != nil {
				if he := httpx.AsError(asHTTP(err)); he != nil && he.Code != httpx.CodeInternal {
					out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: he.Message})
					continue
				}
				return err
			}
			if err := Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorUser, ActorID: seller, Now: now, Action: "listing.resume"}); err != nil {
				if he := httpx.AsError(asHTTP(err)); he != nil && he.Code != httpx.CodeInternal {
					out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: he.Message})
					continue
				}
				return err
			}
			if l.Status == enum.ListingListed {
				out.Resumed = append(out.Resumed, lst)
				models = append(models, l.ModelCode)
			} else {
				// 平台采购挂牌预付用完时 Transition 改挂暂停（不会出现在卖家恢复里，兜底）
				out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: "挂牌未能恢复"})
			}
		}
		return nil
	})
	if err != nil {
		if d.Log != nil {
			d.Log.Error("asset: 恢复检测通过后恢复挂牌失败", "asset", ids.Format(ids.Asset, assetID), "err", err)
		}
		out = resumeOutcome{Resumed: []string{}, Skipped: []skipped{}, Reason: "连通检测已通过，但恢复时出错，请稍后再点「恢复」"}
		for _, id := range listingIDs {
			out.Skipped = append(out.Skipped, skipped{ListingID: ids.Format(ids.Listing, id), Reason: out.Reason})
		}
		return out
	}
	listingsync.RefreshMarket(ctx, d, models...)
	return out
}

func marshalOutcome(o resumeOutcome) []byte {
	b, _ := json.Marshal(o)
	return b
}
