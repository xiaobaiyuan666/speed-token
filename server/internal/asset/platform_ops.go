package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
)

// 平台级操作（实施细则 3.2）：整体暂停 / 恢复（逐个分组调现有资产暂停 / 恢复逻辑，恢复走恢复检测）、
// 改地址或代理（逐个分组调现有换地址 / 换代理流程，全部重新验真）、批量改价（逐个挂牌 pricing.SubmitChange）。
// 每个分组各自一个事务，失败的分组在结果里列出，不影响其他分组。

// POST /api/console/sell/platforms/{id}/reprice {"listing_ids", "force_resubmit"}：按平台当前汇率、加价逐个挂牌按建议价改价。
func repricePlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var req struct {
			ListingIDs    []string `json:"listing_ids"`
			ForceResubmit bool     `json:"force_resubmit"`
		}
		if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
			return err
		}
		if len(req.ListingIDs) == 0 || len(req.ListingIDs) > 200 {
			return httpx.BadRequest("请选择 1～200 个挂牌")
		}
		uid, now := uidOf(ctx), nowOf(d)
		var results []applyResult
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			results = []applyResult{}
			p, err := platformFromPath(ctx, tx, r.PathValue("id"), uid, true)
			if err != nil {
				return err
			}
			for _, s := range req.ListingIDs {
				lid, err := ids.Parse(ids.Listing, s)
				if err != nil {
					return httpx.BadRequest("listing_ids 格式不对")
				}
				var own bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1 AND a.platform_id = $2)`,
					lid, p.ID).Scan(&own); err != nil {
					return err
				}
				if !own {
					return httpx.NotFound("挂牌不存在")
				}
				// 调汇率或加价不是上游成本变动：UpstreamChangeID = 0（实施细则 3.2）
				res, err := applyOne(ctx, tx, d, lid, uid, 0, req.ForceResubmit, now)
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

// platformOp 对平台下每个分组各开一个事务执行 fn，收集结果；最后在单独的事务里改平台状态、写审计。
func platformOp(ctx context.Context, d *app.Deps, r *http.Request, fn func(tx pgx.Tx, p *Platform, aid int64) ([]string, error),
	after func(tx pgx.Tx, p *Platform, okN int) error) (*platformOpResp, error) {
	uid := uidOf(ctx)
	p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uid, false)
	if err != nil {
		return nil, err
	}
	aids, err := platformAssets(ctx, d.DB, p.ID)
	if err != nil {
		return nil, err
	}
	if len(aids) == 0 {
		return nil, httpx.Conflict("平台下还没有分组")
	}
	out := &platformOpResp{Groups: []groupOpResult{}}
	var models []string
	okN := 0
	for _, aid := range aids {
		res := groupOpResult{AssetID: ids.Format(ids.Asset, aid)}
		var ms []string
		var soft *softErr
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var err error
			soft = nil
			ms, err = fn(tx, p, aid)
			if errors.As(err, &soft) {
				return nil // 部分完成：已做的部分提交，结果里报未做的那一项
			}
			return err
		})
		if err == nil && soft != nil {
			res.Error = rowErr(soft.err)
			okN++ // 该分组已有变更生效（如换地址），平台级字段照常更新
			models = append(models, ms...)
		} else if err != nil {
			if he := httpx.AsError(err); he.Code == httpx.CodeInternal {
				return nil, err
			}
			res.Error = rowErr(err)
		} else {
			res.OK = true
			okN++
			models = append(models, ms...)
		}
		out.Groups = append(out.Groups, res)
	}
	err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		lp, err := getPlatform(ctx, tx, p.ID, uid, true)
		if err != nil {
			return err
		}
		if err := after(tx, lp, okN); err != nil {
			return err
		}
		fresh, err := getPlatform(ctx, tx, p.ID, uid, false)
		if err != nil {
			return err
		}
		out.Platform, err = buildPlatformDTO(ctx, d, tx, fresh)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(models) > 0 {
		listingsync.RefreshMarket(ctx, d, models...)
	}
	return out, nil
}

// softErr 表示分组操作部分完成：事务照常提交，结果里 ok = false 并给出未完成那一项的原因。
type softErr struct{ err error }

func (e *softErr) Error() string { return e.err.Error() }

// lockAssetListings 锁住资产与其非平台采购挂牌（按 ID 排序）。
func lockAssetListings(ctx context.Context, tx pgx.Tx, aid, uid int64, statuses ...int16) (*Asset, []*Listing, error) {
	a, err := GetAsset(ctx, tx, aid, true)
	if err != nil || a.SellerID != uid {
		return nil, nil, notFoundAsset
	}
	rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.po_item_id IS NULL AND l.status = ANY($2) ORDER BY l.id FOR UPDATE`,
		aid, statuses)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ls []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, nil, err
		}
		ls = append(ls, l)
	}
	return a, ls, rows.Err()
}

var errNoEligible = httpx.Conflict("该分组下没有可以执行此操作的挂牌")

// POST /api/console/sell/platforms/{id}/pause：每个分组下在售挂牌卖家暂停（与资产「暂停」同一逻辑），平台状态改为整体暂停。
func pausePlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid, now := uidOf(ctx), nowOf(d)
		out, err := platformOp(ctx, d, r, func(tx pgx.Tx, p *Platform, aid int64) ([]string, error) {
			_, ls, err := lockAssetListings(ctx, tx, aid, uid, enum.ListingListed)
			if err != nil {
				return nil, err
			}
			if len(ls) == 0 {
				return nil, errNoEligible
			}
			var ms []string
			for _, l := range ls {
				if err := sellerPause(ctx, tx, l, now); err != nil {
					return nil, asHTTP(err)
				}
				ms = append(ms, l.ModelCode)
			}
			return ms, nil
		}, func(tx pgx.Tx, p *Platform, okN int) error {
			if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET status = $2, updated_at = $3 WHERE id = $1`, p.ID, enum.SupplierPlatformPaused, now); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.pause", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, p.ID),
				After: map[string]any{"groups_ok": okN}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// POST /api/console/sell/platforms/{id}/resume：每个分组下可由卖家恢复的暂停挂牌放进该分组的恢复检测任务（与资产「恢复」同一逻辑，
// 检测通过后由 probe 进程恢复），平台状态改回正常。
func resumePlatform(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid, now := uidOf(ctx), nowOf(d)
		out, err := platformOp(ctx, d, r, func(tx pgx.Tx, p *Platform, aid int64) ([]string, error) {
			a, ls, err := lockAssetListings(ctx, tx, aid, uid, enum.ListingPaused)
			if err != nil {
				return nil, err
			}
			var lids []int64
			for _, l := range ls {
				if err := resumeCheck(ctx, tx, l); err != nil {
					if he := httpx.AsError(asHTTP(err)); he.Code != httpx.CodeInternal {
						continue
					}
					return nil, err
				}
				lids = append(lids, l.ID)
			}
			if len(lids) == 0 {
				return nil, errNoEligible
			}
			if a.KeyDestroyedAt != nil {
				return nil, httpx.Conflict("该分组的 Key 已按保留期销毁，请先更换 Key")
			}
			_, err = enqueueResumeProbe(ctx, tx, aid, a.SellerID, lids, now)
			return nil, err
		}, func(tx pgx.Tx, p *Platform, okN int) error {
			if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET status = $2, updated_at = $3 WHERE id = $1 AND status = $4`,
				p.ID, enum.SupplierPlatformActive, now, enum.SupplierPlatformPaused); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.resume", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, p.ID),
				After: map[string]any{"groups_ok": okN}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

type changeBaseReq struct {
	BaseURL *string         `json:"base_url"`
	Proxy   json.RawMessage `json:"proxy"`
}

// PUT /api/console/sell/platforms/{id}/base {"base_url"?, "proxy"?: ProxyInput | null}：改地址或代理，全部分组重新验真。
// 代理明文当场提交，按每个分组资产各封一份（第 0 节第 3 条）；平台只存新地址与代理展示字段。
// 同一分组既改地址又改代理、且分组有在售挂牌时，只能先走一项（资产同一时间只有一个待生效变更）：先换地址，代理在该分组结果里报错，验真结束后再改。
func changePlatformBase(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var req changeBaseReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		uid, now := uidOf(ctx), nowOf(d)
		pop, pin, err := decodeProxyField(req.Proxy)
		if err != nil {
			return err
		}
		if req.BaseURL == nil && pop == proxyKeep {
			return httpx.BadRequest("请填写新的接口地址或出站代理")
		}
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uid, false)
		if err != nil {
			return err
		}
		var ep *Endpoint
		if req.BaseURL != nil {
			if ep, err = checkerFor(ctx, d).Check(ctx, strings.TrimSpace(*req.BaseURL)); err != nil {
				return addrHTTP(ctx, d, uid, err)
			}
			if ep.BaseURL == p.BaseURL {
				ep = nil // 地址没变：只改代理
				if pop == proxyKeep {
					return httpx.BadRequest("新地址与当前地址相同")
				}
			} else {
				var dup int64
				err := d.DB.QueryRow(ctx, `SELECT id FROM supplier_platforms WHERE seller_id = $1 AND base_host = $2 AND base_port = $3 AND deleted_at IS NULL AND id <> $4`,
					uid, ep.Host, ep.Port, p.ID).Scan(&dup)
				if err == nil {
					writePlatformExists(w, r, dup)
					return nil
				}
				if !db.IsNoRows(err) {
					return err
				}
			}
		}
		if pop == proxyClear && !p.HasProxy() {
			return httpx.BadRequest("当前没有配置出站代理")
		}
		var addr proxyaddr.Addr
		if pop == proxySet {
			if addr, err = resolveProxy(ctx, d, uid, pin); err != nil {
				return err
			}
			if _, err := sealProxy(d, p.ID, addr); err != nil {
				return err // 没配封装公钥时 503，在动任何分组之前返回
			}
		}
		proxyPartial := false // 有分组没改成代理：平台代理展示保持原样（与这些分组一致）
		out, err := platformOp(ctx, d, r, func(tx pgx.Tx, p *Platform, aid int64) ([]string, error) {
			directURL := false
			if ep != nil {
				resp, err := changeBaseURLTx(ctx, tx, d, aid, uid, ep, now)
				if err != nil {
					return nil, err
				}
				directURL = resp.Mode == "direct"
			}
			if pop != proxyKeep {
				if ep != nil && !directURL {
					// 资产同一时间只有一个待生效变更：地址变更已提交（照常生效），代理这一项不做
					proxyPartial = true
					return nil, &softErr{err: httpx.Conflict("接口地址已提交变更验真；出站代理请在该分组验真结束后再修改")}
				}
				var sp *sealedProxy
				if pop == proxySet {
					var err error
					if sp, err = newSealedProxy(d, aid, addr); err != nil {
						return nil, err
					}
				}
				if _, _, err := changeProxyTx(ctx, tx, aid, uid, pop, sp, now); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}, func(tx pgx.Tx, lp *Platform, okN int) error {
			after := map[string]any{"groups_ok": okN}
			if okN == 0 {
				return nil // 没有一个分组改成功：平台地址与代理展示保持原样
			}
			if ep != nil {
				if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET base_url = $2, base_host = $3, base_port = $4, updated_at = $5 WHERE id = $1`,
					lp.ID, ep.BaseURL, ep.Host, ep.Port, now); err != nil {
					if db.IsUniqueViolation(err, "supplier_platforms_seller_host_uq") {
						return httpx.Conflict("该地址已导入为另一个上游平台")
					}
					return err
				}
				after["base_url"] = ep.BaseURL
			}
			if proxyPartial {
				after["proxy_partial"] = true
			}
			switch {
			case proxyPartial:
			case pop == proxySet:
				if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET proxy_scheme = $2, proxy_host = $3, proxy_port = $4, proxy_user_set = $5, updated_at = $6 WHERE id = $1`,
					lp.ID, int16(addr.Scheme), addr.Host, addr.Port, addr.HasAuth(), now); err != nil {
					return err
				}
				after["proxy"] = addr.String() // 脱敏形式
			case pop == proxyClear:
				if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET proxy_scheme = NULL, proxy_host = NULL, proxy_port = NULL, proxy_user_set = false, updated_at = $2 WHERE id = $1`,
					lp.ID, now); err != nil {
					return err
				}
				after["proxy"] = nil
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.change_base", ObjectType: "supplier_platform", ObjectID: ids.Format(ids.SupplierPlatform, lp.ID),
				Before: map[string]any{"base_url": lp.BaseURL, "proxy": platformProxyDisplay(lp)}, After: after})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// platformProxyDisplay 返回平台代理的脱敏展示；没配为 nil。
func platformProxyDisplay(p *Platform) any {
	if !p.HasProxy() || p.ProxyHost == nil || p.ProxyPort == nil {
		return nil
	}
	return displayOf(*p.ProxyScheme, *p.ProxyHost, *p.ProxyPort, p.ProxyUserSet)
}
