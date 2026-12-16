package asset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// 用数据库原值比较本轮暂停。资产轮换或暂停原因变化后，原检测不能解除新暂停。
const resumeStampSQL = `jsonb_build_array(extract(epoch FROM l.paused_at),l.pause_reason,l.paused_by,a.current_version_id)`

// enqueueResumeProbe 为资产建一条恢复检测任务；同一资产已有排队中（未领取）的恢复任务时并入它，返回同一个任务 ID。
func enqueueResumeProbe(ctx context.Context, tx db.Querier, assetID, seller int64, listingIDs []int64, now time.Time) (int64, error) {
	var id int64
	var snapshot []byte
	if err := tx.QueryRow(ctx, `SELECT jsonb_object_agg(l.id::text,`+resumeStampSQL+`)
		FROM listings l JOIN assets a ON a.id=l.asset_id
		WHERE l.id=ANY($1) AND l.asset_id=$2 AND l.seller_id=$3 AND l.status=$4`, listingIDs, assetID, seller, enum.ListingPaused).Scan(&snapshot); err != nil {
		return 0, err
	}
	// 双击或网络重发时复用已领取的相同检测，不能扩展运行中任务的挂牌范围。
	err := tx.QueryRow(ctx, `SELECT id FROM asset_probe_tasks WHERE asset_id=$1 AND seller_id=$2
		AND purpose=$3 AND status=$4 AND resume_snapshot @> $5::jsonb AND lease_until>$6
		ORDER BY id DESC LIMIT 1`, assetID, seller, ProbePurposeResume, ProbeRunning, snapshot, now).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !db.IsNoRows(err) {
		return 0, err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM asset_probe_tasks WHERE asset_id = $1 AND purpose = $2 AND status = $3
		AND seller_id=$4 AND NOT EXISTS(SELECT 1 FROM unnest($5::bigint[]) AS j(id)
			WHERE j.id=ANY(listing_ids) AND resume_snapshot->(j.id::text) IS DISTINCT FROM $6::jsonb->(j.id::text))
		ORDER BY created_at DESC LIMIT 1 FOR UPDATE`,
		assetID, ProbePurposeResume, ProbePending, seller, listingIDs, snapshot).Scan(&id)
	switch {
	case err == nil:
		_, err = tx.Exec(ctx, `UPDATE asset_probe_tasks SET listing_ids = ARRAY(SELECT DISTINCT unnest(COALESCE(listing_ids, '{}') || $2::bigint[]) ORDER BY 1),
			resume_snapshot=coalesce(resume_snapshot,'{}'::jsonb)||$3::jsonb
			WHERE id = $1`, id, listingIDs, snapshot)
		return id, err
	case !db.IsNoRows(err):
		return 0, err
	}
	id = ids.New()
	_, err = tx.Exec(ctx, `INSERT INTO asset_probe_tasks (id, asset_id, seller_id, status, purpose, listing_ids, created_at, updated_at,resume_snapshot)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$7,$8)`, id, assetID, seller, ProbePending, ProbePurposeResume, listingIDs, now, snapshot)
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
func applyResume(ctx context.Context, d *app.Deps, taskID, assetID, seller int64, listingIDs []int64, attempt int, res DiscoveryResult, probeErr error) resumeOutcome {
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
		// 迟到的失败报告不得向已经恢复或换过配置的卖家发送过期提示。
		var current bool
		err := d.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM asset_probe_tasks t JOIN assets a ON a.id=t.asset_id
			JOIN listings l ON l.asset_id=a.id AND l.id=ANY(t.listing_ids)
			WHERE t.id=$1 AND t.seller_id=$2 AND t.status=$3 AND t.attempts=$4 AND l.status=$5
			AND t.resume_snapshot->(l.id::text)=`+resumeStampSQL+`)`, taskID, seller, ProbeRunning, attempt, enum.ListingPaused).Scan(&current)
		if err != nil && d.Log != nil {
			d.Log.Warn("asset: 无法确认恢复检测是否仍有效", "err", err)
		}
		if !current {
			return out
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
		name := ""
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
			var valid bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM asset_probe_tasks t JOIN listings l ON l.asset_id=t.asset_id
				JOIN assets a ON a.id=t.asset_id WHERE t.id=$1 AND t.seller_id=$2 AND t.status=$3 AND t.attempts=$4 AND l.id=$5
				  AND t.resume_snapshot->(l.id::text)=`+resumeStampSQL+`
				FOR UPDATE OF t)`, taskID, seller, ProbeRunning, attempt, id).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: "暂停状态、资产版本或检测任务已变化，请重新检测"})
				continue
			}
			if err := Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorUser, ActorID: seller, Now: now, Action: "listing.resume"}); err != nil {
				if he := httpx.AsError(asHTTP(err)); he != nil && he.Code != httpx.CodeInternal {
					out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: he.Message})
					continue
				}
				return err
			}
			if l.Status == enum.ListingListed {
				name = l.ModelCode
				if l.ShortCode != "" {
					name += "@" + l.ShortCode
				}
				out.Resumed = append(out.Resumed, lst)
				models = append(models, l.ModelCode)
			} else {
				// 平台采购挂牌预付用完时 Transition 改挂暂停（不会出现在卖家恢复里，兜底）
				out.Skipped = append(out.Skipped, skipped{ListingID: lst, Reason: "挂牌未能恢复"})
			}
		}
		if n := len(out.Resumed); n > 0 {
			target := "/sell/assets/" + ids.Format(ids.Asset, assetID)
			body := fmt.Sprintf("连通检测通过，%d 条挂牌已恢复接单。", n)
			if n == 1 {
				body = name + " 连通检测通过，已恢复接单。"
				target += "?listing_id=" + out.Resumed[0]
			}
			if len(out.Skipped) > 0 {
				body += fmt.Sprintf("另有 %d 条未恢复，请在资产详情核对。", len(out.Skipped))
			}
			_, err := notify.Send(ctx, tx, notify.Message{UserID: seller, Kind: notify.KindVerifyDone, Title: "连通检测通过，挂牌已恢复", Body: body, Target: target, DedupeKey: "resume:" + ids.Format(ProbeTaskKind, taskID)})
			return err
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
