package asset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 在售挂牌可变更密钥、限速或上游地址。
//   - 换 Key、改限速、只改路径：新配置存 pending 列，生成新 asset_version 与审核单（改配置 / 换 Key / 换地址，「待验真」），
//     走快速验真（verification 用验真 deployment 按新配置跑），全部通过后原子切换；失败保留旧版本；
//   - 改上游模型名：同上，verification 另加模型身份组，有灰区不切换、转人工；
//   - 主机名变了：视为换了上游，完整验真 + 人工审核，通过前旧版本继续服务，来源标签按新地址重新判定；
//   - 资产下没有在审、在售挂牌（草稿）时直接改，并重新做第一步检测。

func liveCounts(ctx context.Context, q db.Querier, assetID int64) (live, reviewing int, err error) {
	err = q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ($2, $3)), count(*) FILTER (WHERE status IN ($4, $5))
		FROM listings WHERE asset_id = $1`, assetID, enum.ListingListed, enum.ListingPaused, enum.ListingVerifying, enum.ListingPendingReview).Scan(&live, &reviewing)
	return
}

type changeResp struct {
	AssetID        string   `json:"asset_id"`
	Mode           string   `json:"mode"` // direct：草稿资产直接生效并重新检测；pending：验真通过后切换
	TaskID         *string  `json:"task_id"`
	AssetVersionID *string  `json:"asset_version_id"`
	ReviewIDs      []string `json:"review_ids"`
	FullReview     bool     `json:"full_review"` // 主机名变了：完整验真 + 人工审核
	KeyMasked      string   `json:"key_masked"`
	BaseHost       string   `json:"base_host"`
}

// startPending 给资产下全部在售、暂停的挂牌建变更审核单，并在 verification 建变更验真（trigger=change）。
func startPending(ctx context.Context, tx db.Querier, assetID, vid, uid int64, typ int16, full bool, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.status IN ($2, $3) ORDER BY l.id FOR UPDATE`,
		assetID, enum.ListingListed, enum.ListingPaused)
	if err != nil {
		return nil, err
	}
	var ls []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ls = append(ls, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []string{}
	for _, l := range ls {
		rid, err := reviewdb.Create(ctx, tx, reviewdb.New{ListingID: l.ID, AssetVersionID: vid, Type: typ, Status: enum.ReviewAwaitVerify, ApplicantID: uid, Now: now})
		if errors.Is(err, reviewdb.ErrActiveExists) {
			return nil, httpx.Conflict(l.ModelCode + " 已有进行中的审核单，请等它结束")
		}
		if err != nil {
			return nil, err
		}
		if err := startChangeVerification(ctx, tx, l.ID, vid, uid, changeKindFor(typ, full, false)); err != nil {
			return nil, err
		}
		out = append(out, ids.Format(ids.ListingReview, rid))
	}
	return out, nil
}

type rotateReq struct {
	APIKey string `json:"api_key"`
}

// POST /api/console/sell/assets/{id}/rotate-key
func rotateKey(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req rotateReq
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
		req.APIKey = strings.TrimSpace(req.APIKey)
		if err := checkAPIKey(req.APIKey); err != nil {
			return err
		}
		uid, now := uidOf(ctx), nowOf(d)
		fp := crypto.Fingerprint(req.APIKey)
		resp := changeResp{AssetID: ids.Format(ids.Asset, aid), ReviewIDs: []string{}, KeyMasked: maskKey(fp)}
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			a, err := GetAsset(ctx, tx, aid, true)
			if err != nil || a.SellerID != uid {
				return httpx.NotFound("资产不存在")
			}
			resp.BaseHost = a.BaseHost
			if a.PendingKind != nil {
				return httpx.Conflict("该资产已有待生效的变更，等它验真结束后再操作")
			}
			if fp == a.KeyFingerprint && a.KeyDestroyedAt == nil {
				return httpx.BadRequest("新 Key 与当前 Key 相同")
			}
			var dupSeller int64
			err = tx.QueryRow(ctx, `SELECT seller_id FROM assets WHERE id <> $1 AND deleted_at IS NULL AND base_host = $2
				AND (api_key_fingerprint = $3 OR pending_key_fingerprint = $3) LIMIT 1`, aid, a.BaseHost, fp).Scan(&dupSeller)
			if err == nil {
				if dupSeller != uid {
					return httpx.Conflict("同一个接口域名加同一个 Key 已挂在其他账号名下，不能重复上架")
				}
				return httpx.Conflict("这个接口地址和 Key 已登记为你的另一个资产")
			} else if !db.IsNoRows(err) {
				return err
			}
			live, reviewing, err := liveCounts(ctx, tx, aid)
			if err != nil {
				return err
			}
			if reviewing > 0 {
				return httpx.Conflict("资产下有审核中的挂牌，请先撤回或等审核结束")
			}
			sealed, err := d.Encrypter.SealFor(ctx, crypto.PurposeUpstreamKey, []byte(req.APIKey), KeyAAD(aid))
			if err != nil {
				return err
			}
			if live == 0 {
				// 草稿资产：直接替换并重新检测（旧密文立即覆盖销毁）
				if _, err := tx.Exec(ctx, `UPDATE assets SET api_key_cipher = $2, dek_wrapped = $3, kek_version = $4, api_key_fingerprint = $5,
					key_destroyed_at = NULL, updated_at = $6 WHERE id = $1`, aid, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion, fp, now); err != nil {
					return err
				}
				tid, err := enqueueProbe(ctx, tx, aid, uid, now)
				if err != nil {
					return err
				}
				s := ids.Format(ProbeTaskKind, tid)
				resp.Mode, resp.TaskID = "direct", &s
			} else {
				a.KeyFingerprint = fp
				snap, err := snapshotFor(ctx, tx, a, "key_change")
				if err != nil {
					return err
				}
				vid, err := newVersion(ctx, tx, aid, uid, snap, now)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE assets SET pending_kind = $2, pending_full = false, pending_version_id = $3, pending_key_cipher = $4,
					pending_dek_wrapped = $5, pending_kek_version = $6, pending_key_fingerprint = $7, pending_requested_at = $8 WHERE id = $1`,
					aid, enum.ReviewKeyChange, vid, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion, fp, now); err != nil {
					return err
				}
				rids, err := startPending(ctx, tx, aid, vid, uid, enum.ReviewKeyChange, false, now)
				if err != nil {
					return err
				}
				s := ids.Format(ids.AssetVersion, vid)
				resp.Mode, resp.AssetVersionID, resp.ReviewIDs = "pending", &s, rids
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "asset.rotate_key", ObjectType: "asset", ObjectID: resp.AssetID,
				Before: map[string]any{"key": maskKey(a.KeyFingerprint)}, After: map[string]any{"key": maskKey(fp), "mode": resp.Mode}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

type changeURLReq struct {
	BaseURL string `json:"base_url"`
}

// POST /api/console/sell/assets/{id}/change-base-url
func changeBaseURL(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req changeURLReq
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
		uid, now := uidOf(ctx), nowOf(d)
		ep, err := checkerFor(ctx, d).Check(ctx, req.BaseURL)
		if err != nil {
			return addrHTTP(ctx, d, uid, err)
		}
		var resp changeResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var err error
			resp, err = changeBaseURLTx(ctx, tx, d, aid, uid, ep, now)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// changeBaseURLTx 是换地址的事务体（POST /assets/{id}/change-base-url 与上游平台「修改地址或代理」共用）：
// 草稿资产直接改并重新检测；有在售、暂停挂牌的写待生效列、走变更验真（主机名变了为完整验真 + 人工审核）。
func changeBaseURLTx(ctx context.Context, tx pgx.Tx, d *app.Deps, aid, uid int64, ep *Endpoint, now time.Time) (changeResp, error) {
	resp := changeResp{AssetID: ids.Format(ids.Asset, aid), ReviewIDs: []string{}, BaseHost: ep.Host}
	a, err := GetAsset(ctx, tx, aid, true)
	if err != nil || a.SellerID != uid {
		return resp, httpx.NotFound("资产不存在")
	}
	resp.KeyMasked = maskKey(a.KeyFingerprint)
	if a.PendingKind != nil {
		return resp, httpx.Conflict("该资产已有待生效的变更，等它验真结束后再操作")
	}
	if ep.BaseURL == a.BaseURL {
		return resp, httpx.BadRequest("新地址与当前地址相同")
	}
	var dupSeller int64
	err = tx.QueryRow(ctx, `SELECT seller_id FROM assets WHERE id <> $1 AND deleted_at IS NULL AND api_key_fingerprint = $3
		AND (base_host = $2 OR pending_base_host = $2) LIMIT 1`, aid, ep.Host, a.KeyFingerprint).Scan(&dupSeller)
	if err == nil {
		if dupSeller != uid {
			return resp, httpx.Conflict("同一个接口域名加同一个 Key 已挂在其他账号名下，不能重复上架")
		}
		return resp, httpx.Conflict("这个接口地址和 Key 已登记为你的另一个资产")
	} else if !db.IsNoRows(err) {
		return resp, err
	}
	if err := signals.Record(ctx, tx, d.Hasher, uid, enum.SignalUpstreamHost, ep.Host, now); err != nil {
		return resp, err
	}
	om, err := matchOfficial(ctx, tx, ep.Host, a.Protocol)
	if err != nil {
		return resp, err
	}
	source := enum.SourceRelay
	var endpointID *int64
	if om != nil {
		source, endpointID = enum.SourceOfficial, &om.ID
	}
	live, reviewing, err := liveCounts(ctx, tx, aid)
	if err != nil {
		return resp, err
	}
	if reviewing > 0 {
		return resp, httpx.Conflict("资产下有审核中的挂牌，请先撤回或等审核结束")
	}
	if live == 0 {
		proto := a.Protocol
		if om != nil {
			proto = om.Protocol
		}
		// 配了代理的草稿换地址：f 路由的 origin 变了，proxy_rev 加一（反代地址的版本号跟着变，egress 不会用缓存里的旧 origin）
		if _, err := tx.Exec(ctx, `UPDATE assets SET base_url = $2, base_host = $3, base_port = $4, resolved_ips = $5::inet[], source_tag = $6,
			endpoint_id = $7, protocol = $8, updated_at = $9,
			proxy_rev = proxy_rev + CASE WHEN proxy_sealed IS NOT NULL AND (base_url, base_host, base_port) IS DISTINCT FROM ($2, $3, $4) THEN 1 ELSE 0 END
			WHERE id = $1`, aid, ep.BaseURL, ep.Host, ep.Port, ep.ResolvedIPs, source, endpointID, proto, now); err != nil {
			return resp, err
		}
		if _, err := tx.Exec(ctx, `UPDATE listings SET source_tag = $2, protocol = $3 WHERE asset_id = $1`, aid, source, proto); err != nil {
			return resp, err
		}
		tid, err := enqueueProbe(ctx, tx, aid, uid, now)
		if err != nil {
			return resp, err
		}
		s := ids.Format(ProbeTaskKind, tid)
		resp.Mode, resp.TaskID = "direct", &s
	} else {
		full := ep.Host != a.BaseHost // 主机名变了：视为换了上游
		resp.FullReview = full
		na := *a
		na.BaseURL, na.BaseHost = ep.BaseURL, ep.Host
		snap, err := snapshotFor(ctx, tx, &na, "address_change")
		if err != nil {
			return resp, err
		}
		vid, err := newVersion(ctx, tx, aid, uid, snap, now)
		if err != nil {
			return resp, err
		}
		if _, err := tx.Exec(ctx, `UPDATE assets SET pending_kind = $2, pending_full = $3, pending_version_id = $4, pending_base_url = $5,
			pending_base_host = $6, pending_base_port = $7, pending_resolved_ips = $8::inet[], pending_source_tag = $9, pending_endpoint_id = $10,
			pending_requested_at = $11 WHERE id = $1`,
			aid, enum.ReviewAddressChange, full, vid, ep.BaseURL, ep.Host, ep.Port, ep.ResolvedIPs, source, endpointID, now); err != nil {
			return resp, err
		}
		rids, err := startPending(ctx, tx, aid, vid, uid, enum.ReviewAddressChange, full, now)
		if err != nil {
			return resp, err
		}
		s := ids.Format(ids.AssetVersion, vid)
		resp.Mode, resp.AssetVersionID, resp.ReviewIDs = "pending", &s, rids
	}
	return resp, audit.Write(ctx, tx, audit.Entry{Action: "asset.change_base_url", ObjectType: "asset", ObjectID: resp.AssetID,
		Before: map[string]any{"base_url": a.BaseURL}, After: map[string]any{"base_url": ep.BaseURL, "mode": resp.Mode, "full_review": resp.FullReview}})
}

type patchListingReq struct {
	RPMLimit       *int    `json:"rpm_limit"`
	TPMLimit       *int    `json:"tpm_limit"`
	UpstreamModel  *string `json:"upstream_model"`
	OverheadBearer *string `json:"overhead_bearer"` // seller / buyer
	// DataPolicy 是数据政策：不带 = 不改；null 或 {} = 撤回全部声明；规则见 changeDataPolicy
	DataPolicy json.RawMessage `json:"data_policy"`
}

// PATCH /api/console/sell/listings/{id}：改 rpm_limit、tpm_limit、upstream_model、overhead_bearer。
// 在售、暂停的生成新 asset_version 走快速验真（改上游模型名另加模型身份组），通过后切换；草稿、已驳回的直接改。
// 承担方式不触发验真（实测值与承担方式无关），规则见 changeBearer。
func patchListing(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req patchListingReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if req.RPMLimit == nil && req.TPMLimit == nil && req.UpstreamModel == nil && req.OverheadBearer == nil && req.DataPolicy == nil {
			return httpx.BadRequest("没有要修改的字段")
		}
		wantPolicy, policySet, err := parseDataPolicyField(req.DataPolicy)
		if err != nil {
			return err
		}
		var bearer int16
		if req.OverheadBearer != nil {
			if strings.TrimSpace(*req.OverheadBearer) == "" {
				return httpx.BadRequest("overhead_bearer 只能是 seller（纯净计费）或 buyer（附加提示词由买家承担）")
			}
			if bearer, err = parseBearer(*req.OverheadBearer); err != nil {
				return err
			}
		}
		if (req.RPMLimit != nil && (*req.RPMLimit < 1 || *req.RPMLimit > 1_000_000)) || (req.TPMLimit != nil && (*req.TPMLimit < 1 || *req.TPMLimit > 1_000_000_000)) {
			return httpx.BadRequest("RPM、TPM 必须是正整数")
		}
		if req.UpstreamModel != nil {
			s := strings.TrimSpace(*req.UpstreamModel)
			if err := checkUpstreamModel(s); err != nil {
				return err
			}
			req.UpstreamModel = &s
		}
		uid, now := uidOf(ctx), nowOf(d)
		noticeH := settingInt(ctx, d.Settings, settings.PriceRaiseNoticeHours, 72)
		var out map[string]any
		var refresh string
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			refresh = ""
			l, err := GetListing(ctx, tx, lid, true)
			if err != nil || l.SellerID != uid {
				return httpx.NotFound("挂牌不存在")
			}
			if l.POItemID != nil {
				return httpx.Conflict("平台采购挂牌由采购单管理，请在管理端「平台采购」操作")
			}
			a, err := GetAsset(ctx, tx, l.AssetID, true)
			if err != nil {
				return err
			}
			rpm, tpm, um := l.RPM, l.TPM, l.UpstreamModel
			if req.RPMLimit != nil {
				rpm = *req.RPMLimit
			}
			if req.TPMLimit != nil {
				tpm = *req.TPMLimit
			}
			if req.UpstreamModel != nil {
				um = *req.UpstreamModel
			}
			configChanged := rpm != l.RPM || tpm != l.TPM || um != l.UpstreamModel
			bearerChanged := req.OverheadBearer != nil && bearerDiffers(l, bearer)
			policyChanged := false
			if policySet {
				cur, pending, _ := effectiveDataPolicy(l, now)
				policyChanged = !datapolicy.Equal(cur, wantPolicy) || pending != nil
			}
			if !configChanged && !bearerChanged && !policyChanged {
				return httpx.BadRequest("配置没有变化")
			}
			out = map[string]any{"listing_id": ids.Format(ids.Listing, lid)}
			if policyChanged {
				res, err := changeDataPolicy(ctx, tx, l, wantPolicy, now, time.Duration(noticeH)*time.Hour)
				if err != nil {
					return err
				}
				out["data_policy_mode"], out["data_policy_effective_at"] = res.mode, res.effectiveAt
				if !configChanged && !bearerChanged {
					out["mode"] = res.mode
				}
				if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
					refresh = l.ModelCode
				}
			}
			if bearerChanged {
				res, err := changeBearer(ctx, tx, l, bearer, now, time.Duration(noticeH)*time.Hour)
				if err != nil {
					return err
				}
				out["overhead_bearer_mode"], out["overhead_bearer_effective_at"] = res.mode, res.effectiveAt
				if !configChanged && out["mode"] == nil {
					out["mode"] = res.mode
				}
				if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
					refresh = l.ModelCode
				}
			}
			if !configChanged {
				return nil
			}
			switch l.Status {
			case enum.ListingDraft, enum.ListingRejected:
				if l.Status == enum.ListingRejected {
					if err := Transition(ctx, tx, l, Move{To: enum.ListingDraft, Now: now, Action: "listing.edit"}); err != nil {
						return asHTTP(err)
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE listings SET rpm_limit = $2, tpm_limit = $3, upstream_model = $4 WHERE id = $1`, lid, rpm, tpm, um); err != nil {
					return err
				}
				out["mode"] = "direct"
			case enum.ListingListed, enum.ListingPaused:
				if l.PendingVersionID != nil || a.PendingKind != nil {
					return httpx.Conflict("该挂牌或资产已有待生效的变更，等它验真结束后再操作")
				}
				if _, err := tx.Exec(ctx, `UPDATE listings SET pending_rpm_limit = $2, pending_tpm_limit = $3, pending_upstream_model = $4 WHERE id = $1`,
					lid, rpm, tpm, um); err != nil {
					return err
				}
				snap, err := snapshotFor(ctx, tx, a, "config_change")
				if err != nil {
					return err
				}
				vid, err := newVersion(ctx, tx, a.ID, uid, snap, now)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE listings SET pending_version_id = $2 WHERE id = $1`, lid, vid); err != nil {
					return err
				}
				rid, err := reviewdb.Create(ctx, tx, reviewdb.New{ListingID: lid, AssetVersionID: vid, Type: enum.ReviewConfigChange, Status: enum.ReviewAwaitVerify, ApplicantID: uid, Now: now})
				if errors.Is(err, reviewdb.ErrActiveExists) {
					return httpx.Conflict("该挂牌已有进行中的审核单")
				}
				if err != nil {
					return err
				}
				if err := startChangeVerification(ctx, tx, lid, vid, uid, changeKindFor(enum.ReviewConfigChange, false, um != l.UpstreamModel)); err != nil {
					return err
				}
				out["mode"], out["asset_version_id"], out["review_id"] = "pending", ids.Format(ids.AssetVersion, vid), ids.Format(ids.ListingReview, rid)
				out["model_identity_check"] = um != l.UpstreamModel
			default:
				return httpx.Conflict("审核中或已下架的挂牌不能修改配置")
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "listing.config_change", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				Before: map[string]any{"rpm_limit": l.RPM, "tpm_limit": l.TPM, "upstream_model": l.UpstreamModel},
				After:  map[string]any{"rpm_limit": rpm, "tpm_limit": tpm, "upstream_model": um, "mode": out["mode"]}})
		})
		if err != nil {
			return err
		}
		if refresh != "" {
			listingsync.RefreshMarket(ctx, d, refresh)
		}
		httpx.OK(w, out)
		return nil
	})
}

// bearerDiffers：请求的承担方式和挂牌现状不同（含「撤销公示中的切换」：目标 = 当前且有待生效值）。
// 目标就是公示中的待生效值时视为没有变化（重复提交不重置公示期）。
func bearerDiffers(l *Listing, want int16) bool {
	if l.OverheadBearerPending != nil {
		return want != *l.OverheadBearerPending
	}
	return want != l.OverheadBearer
}

type bearerResult struct {
	mode        string     // direct（立即生效）/ scheduled（公示期后生效）/ cancelled（撤销公示中的切换）
	effectiveAt *time.Time // scheduled 时的生效时间
}

// changeBearer 改承担方式。调用方已锁行、确认有变化。
//   - 草稿、已驳回：直接改（上架验真会实测；buyer 实测为 0 时由验真改回 seller）；
//   - 在售、暂停：buyer→seller 对买家有利，立即生效；seller→buyer 要求已有实测值 > 0（否则 409 overhead_not_measured），
//     写 overhead_bearer_pending 与生效时间 = now + price_raise_notice_hours（沿用涨价公示期），到期由 pricing.apply_scheduled 切换，
//     公示期内报价表与挂牌详情显示「x 时起附加提示词计入」；目标等于当前方式时撤销公示中的切换；
//   - 验真中、待审核：只能改为 seller，或在已实测出附加量 > 0 时改为 buyer（尚未上架，没有买家受影响，直接改）；
//   - 已下架：409（重新编辑走第 2 步）。
//
// 不建审核单、不触发验真、不同步引擎（承担方式只影响业务层计费与选路，网关快照 2 秒内生效）。
func changeBearer(ctx context.Context, tx db.Querier, l *Listing, want int16, now time.Time, notice time.Duration) (bearerResult, error) {
	measured := l.OverheadIn != nil && *l.OverheadIn > 0
	notMeasured := httpx.E(httpx.CodeOverheadNotMeasured, "平台还没有实测出该挂牌的附加提示词（或实测为 0），不能改为「附加提示词由买家承担」；保持纯净计费即可")
	var res bearerResult
	direct := func() error {
		_, err := tx.Exec(ctx, `UPDATE listings SET overhead_bearer = $2, overhead_bearer_pending = NULL, overhead_bearer_effective_at = NULL WHERE id = $1`, l.ID, want)
		return err
	}
	switch l.Status {
	case enum.ListingDraft, enum.ListingRejected:
		res.mode = "direct"
		if err := direct(); err != nil {
			return res, err
		}
	case enum.ListingVerifying, enum.ListingPendingReview:
		if want == enum.OverheadBuyer && !measured {
			return res, notMeasured
		}
		res.mode = "direct"
		if err := direct(); err != nil {
			return res, err
		}
	case enum.ListingListed, enum.ListingPaused:
		switch {
		case want == l.OverheadBearer: // 撤销公示中的切换
			res.mode = "cancelled"
			if err := direct(); err != nil {
				return res, err
			}
		case want == enum.OverheadSeller:
			res.mode = "direct"
			if err := direct(); err != nil {
				return res, err
			}
		default:
			if !measured {
				return res, notMeasured
			}
			at := now.Add(notice)
			res.mode, res.effectiveAt = "scheduled", &at
			if _, err := tx.Exec(ctx, `UPDATE listings SET overhead_bearer_pending = $2, overhead_bearer_effective_at = $3 WHERE id = $1`, l.ID, want, at); err != nil {
				return res, err
			}
			// 区间 min～max；每次约 ¥期望（中位数 × 按缓存命中折算的输入价），最高 ¥全价（max × 输入价）
			d := overheadDist(l)
			span := fmt.Sprintf("%d", d.Max)
			if d.Min < d.Max {
				span = fmt.Sprintf("%d～%d", d.Min, d.Max)
			}
			cost := ""
			if l.CurrentPriceID != nil {
				var in, cr int64
				if err := tx.QueryRow(ctx, `SELECT price_in, price_cache_read FROM listing_prices WHERE id = $1`, *l.CurrentPriceID).Scan(&in, &cr); err == nil {
					cost = "，每次约 " + money.FormatYuan(money.Micros(overhead.ExpectedMicros(d.Median, cachePPMOr(l.OverheadCachePPM), in, cr)), 4) +
						" 元（最高约 " + money.FormatYuan(money.Micros(overhead.PerRequestMicros(d.Max, in)), 4) + " 元）"
				}
			}
			body := fmt.Sprintf("挂牌 %s（%s）的附加提示词将于 %s（北京时间）起改为由买家承担：每次请求约 %s 输入 token 计入买家费用%s。"+
				"公示期内报价表会提示买家；生效后，未打开「允许附加提示词的挂牌」的买家的智能路由不再选中该挂牌（指定挂牌不受影响）。生效前可在修改配置里改回纯净计费撤销。",
				l.ModelCode, l.ShortCode, at.In(clock.Shanghai).Format("2006-01-02 15:04"), span, cost)
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindPriceEffective, Title: "附加提示词承担方式变更已登记",
				Body: body, Target: "/sell/assets/" + ids.Format(ids.Asset, l.AssetID)}); err != nil {
				return res, err
			}
		}
	default:
		return res, httpx.Conflict("已下架的挂牌不能修改承担方式，请重新编辑后提交")
	}
	before := map[string]any{"overhead_bearer": enum.OverheadBearer(l.OverheadBearer)}
	if l.OverheadBearerPending != nil {
		before["overhead_bearer_pending"] = enum.OverheadBearer(*l.OverheadBearerPending)
	}
	after := map[string]any{"overhead_bearer": enum.OverheadBearer(want), "mode": res.mode}
	if res.effectiveAt != nil {
		after["overhead_bearer"], after["overhead_bearer_pending"], after["effective_at"] = enum.OverheadBearer(l.OverheadBearer), enum.OverheadBearer(want), *res.effectiveAt
	}
	return res, audit.Write(ctx, tx, audit.Entry{Action: "listing.overhead_bearer_change", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, l.ID),
		Before: before, After: after})
}

// clearPendingCols 清空资产级待生效列（含待生效代理）。
const clearPendingCols = `pending_kind = NULL, pending_full = false, pending_version_id = NULL, pending_key_cipher = NULL, pending_dek_wrapped = NULL,
	pending_kek_version = NULL, pending_key_fingerprint = NULL, pending_base_url = NULL, pending_base_host = NULL, pending_base_port = NULL,
	pending_resolved_ips = NULL, pending_source_tag = NULL, pending_endpoint_id = NULL, pending_requested_at = NULL,
	pending_proxy_scheme = NULL, pending_proxy_host = NULL, pending_proxy_port = NULL, pending_proxy_user_set = false,
	pending_proxy_sealed = NULL, pending_proxy_clear = false`

// PendingChange 描述一个资产版本对应的待生效变更。
type PendingChange struct {
	AssetVersionID int64
	AssetID        int64
	Kind           int16 // enum.ReviewKeyChange / ReviewAddressChange / ReviewProxyChange / ReviewConfigChange
	Full           bool  // 主机名变了：需要人工审核
	ListingIDs     []int64
}

// PendingByVersion 读一个资产版本对应的待生效变更；没有返回 ErrNotFound。
func PendingByVersion(ctx context.Context, q db.Querier, versionID int64) (*PendingChange, error) {
	var pc PendingChange
	var kind *int16
	err := q.QueryRow(ctx, `SELECT id, pending_kind, pending_full FROM assets WHERE pending_version_id = $1`, versionID).Scan(&pc.AssetID, &kind, &pc.Full)
	switch {
	case err == nil && kind != nil:
		pc.Kind = *kind
	case db.IsNoRows(err):
		err = q.QueryRow(ctx, `SELECT asset_id FROM listings WHERE pending_version_id = $1 LIMIT 1`, versionID).Scan(&pc.AssetID)
		if db.IsNoRows(err) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		pc.Kind = enum.ReviewConfigChange
	default:
		return nil, err
	}
	pc.AssetVersionID = versionID
	rows, err := q.Query(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND (pending_version_id = $2 OR $3) ORDER BY id`, pc.AssetID, versionID, pc.Kind != enum.ReviewConfigChange)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		pc.ListingIDs = append(pc.ListingIDs, id)
	}
	return &pc, rows.Err()
}

// ApplyPendingChange 原子切换到新配置（快速验真全部通过，或主机名变了的完整验真 + 人工审核通过后由 review 调用）。
// 资产级：pending 列搬到正式列（Key 密文搬列、不解密，旧密文随之覆盖销毁），current_version_id 指向新版本，来源标签按新地址；
// 换代理（kind 5）：待生效代理列（含「去掉代理」）搬到正式列、proxy_rev + 1（密文 AAD 只绑资产、不区分槽位，搬列不用重新封装）；
// 配了代理的资产换地址（kind 4）同样 proxy_rev + 1（f 路由的 origin 变了，反代地址的版本号跟着变）；切换前的 f 路由留作过渡期路由
// （retireFormalRoute），LiteLLM 切到新 api_base 之前的正式流量照旧走旧代理 / 旧 origin；
// 挂牌级：pending 的上游模型名、RPM、TPM 生效。受影响的挂牌全部入队 deployment.upsert（新 Key、新地址写引擎并回读）。
// 附加提示词（F5）：变更验真实测的附加量随版本切换写成生效值（基线为空时一并初始化）。
func ApplyPendingChange(ctx context.Context, tx db.Querier, versionID int64, now time.Time) error {
	pc, err := PendingByVersion(ctx, tx, versionID)
	if err != nil {
		return err
	}
	if pc.Kind != enum.ReviewConfigChange {
		if err := retireFormalRoute(ctx, tx, pc.AssetID, versionID, now); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE assets SET
			api_key_cipher = COALESCE(pending_key_cipher, api_key_cipher), dek_wrapped = COALESCE(pending_dek_wrapped, dek_wrapped),
			kek_version = COALESCE(pending_kek_version, kek_version), api_key_fingerprint = COALESCE(pending_key_fingerprint, api_key_fingerprint),
			key_destroyed_at = CASE WHEN pending_key_cipher IS NOT NULL THEN NULL ELSE key_destroyed_at END,
			base_url = COALESCE(pending_base_url, base_url), base_host = COALESCE(pending_base_host, base_host),
			base_port = COALESCE(pending_base_port, base_port), resolved_ips = COALESCE(pending_resolved_ips, resolved_ips),
			source_tag = COALESCE(pending_source_tag, source_tag),
			endpoint_id = CASE WHEN pending_source_tag IS NOT NULL THEN pending_endpoint_id ELSE endpoint_id END,
			current_version_id = pending_version_id, updated_at = $2,
			proxy_scheme = CASE WHEN pending_kind = $4 THEN pending_proxy_scheme ELSE proxy_scheme END,
			proxy_host = CASE WHEN pending_kind = $4 THEN pending_proxy_host ELSE proxy_host END,
			proxy_port = CASE WHEN pending_kind = $4 THEN pending_proxy_port ELSE proxy_port END,
			proxy_user_set = CASE WHEN pending_kind = $4 THEN pending_proxy_user_set ELSE proxy_user_set END,
			proxy_sealed = CASE WHEN pending_kind = $4 THEN pending_proxy_sealed ELSE proxy_sealed END,
			proxy_rev = CASE WHEN pending_kind = $4 OR (pending_base_url IS NOT NULL AND proxy_sealed IS NOT NULL) THEN proxy_rev + 1 ELSE proxy_rev END,
			`+clearPendingCols+`
			WHERE id = $1 AND pending_version_id = $3`, pc.AssetID, now, versionID, enum.ReviewProxyChange)
		if db.IsUniqueViolation(err, "assets_endpoint_key_uq") {
			return errors.New("asset: 新的「主机名 + Key」已被其他资产占用，不能切换")
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `UPDATE listings l SET source_tag = a.source_tag FROM assets a WHERE a.id = l.asset_id AND l.asset_id = $1`, pc.AssetID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE listings SET upstream_model = COALESCE(pending_upstream_model, upstream_model),
			rpm_limit = COALESCE(pending_rpm_limit, rpm_limit), tpm_limit = COALESCE(pending_tpm_limit, tpm_limit),
			pending_upstream_model = NULL, pending_rpm_limit = NULL, pending_tpm_limit = NULL, pending_version_id = NULL
			WHERE pending_version_id = $1`, versionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE assets SET current_version_id = $2, updated_at = $3 WHERE id = $1`, pc.AssetID, versionID, now); err != nil {
			return err
		}
	}
	for _, lid := range pc.ListingIDs {
		if err := applyChangeOverhead(ctx, tx, lid, versionID); err != nil {
			return err
		}
		if _, err := listingsync.Enqueue(ctx, tx, lid, outbox.KindDeploymentUpsert, "change_applied"); err != nil {
			return err
		}
	}
	if pc.Kind == enum.ReviewKeyChange || pc.Kind == enum.ReviewAddressChange {
		// 因 upstream_auth（Key 失效、欠费）被系统暂停的挂牌不自动重测，换 Key（或换地址）生效后由系统自动发起重验，通过即恢复
		if _, err := verification.StartAutoRetest(ctx, tx, pc.AssetID); err != nil {
			return err
		}
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "asset.change_applied", ObjectType: "asset",
		ObjectID: ids.Format(ids.Asset, pc.AssetID), After: map[string]any{"asset_version_id": ids.Format(ids.AssetVersion, versionID),
			"kind": enum.ReviewType(pc.Kind).Code()}})
}

// retireFormalRoute 在正式 f 路由将要变化时（kind 5 换代理 / 去掉代理，或配了代理的资产 kind 4 换地址），把切换前的路由
// （版本号 = 当前 proxy_rev、当前地址与代理密文）写进 egress_retired_routes，保留到 now + retiredRouteGrace（引擎同步没追上时
// 由路由表查询顺延，最长 retiredRouteMax）；顺手清掉该资产已过最长保留期的旧行。没配代理或 f 路由不变时什么也不做。
func retireFormalRoute(ctx context.Context, tx db.Querier, assetID, versionID int64, now time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM egress_retired_routes WHERE asset_id = $1 AND retired_at <= $2`, assetID, now.Add(-retiredRouteMax)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO egress_retired_routes (asset_id, rev, base_url, base_host, base_port, sealed, retired_at, expires_at)
		SELECT id, proxy_rev, base_url, base_host, base_port, proxy_sealed, $3, $4 FROM assets
		 WHERE id = $1 AND pending_version_id = $2 AND proxy_sealed IS NOT NULL AND (pending_kind = $5 OR pending_base_url IS NOT NULL)
		ON CONFLICT (asset_id, rev) DO UPDATE SET base_url = EXCLUDED.base_url, base_host = EXCLUDED.base_host, base_port = EXCLUDED.base_port,
		  sealed = EXCLUDED.sealed, retired_at = EXCLUDED.retired_at, expires_at = EXCLUDED.expires_at`,
		assetID, versionID, now, now.Add(retiredRouteGrace), enum.ReviewProxyChange)
	return err
}

// DiscardPendingChange 放弃待生效变更（验真失败、驳回、撤回）：清空 pending 列，旧配置继续服务；删除验真通道。
func DiscardPendingChange(ctx context.Context, tx db.Querier, versionID int64, reason string) error {
	pc, err := PendingByVersion(ctx, tx, versionID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE assets SET `+clearPendingCols+` WHERE pending_version_id = $1`, versionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listings SET pending_upstream_model = NULL, pending_rpm_limit = NULL, pending_tpm_limit = NULL, pending_version_id = NULL
		WHERE pending_version_id = $1`, versionID); err != nil {
		return err
	}
	for _, lid := range pc.ListingIDs {
		if _, err := listingsync.Enqueue(ctx, tx, lid, outbox.KindDeploymentDelete, "change_discarded"); err != nil {
			return err
		}
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "asset.change_discarded", ObjectType: "asset",
		ObjectID: ids.Format(ids.Asset, pc.AssetID), After: map[string]any{"asset_version_id": ids.Format(ids.AssetVersion, versionID), "reason": reason}})
}
