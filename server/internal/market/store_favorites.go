package market

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func registerStoreFavorites(r *app.Router, h *handlers) {
	r.Console("GET /api/console/buy/stores", httpx.Handle(h.storeFavorites))
	r.Console("PUT /api/console/buy/stores/{seller_ref}", httpx.Handle(h.storeFavorites))
}

const maxStoreFavorites = 200

type storeFavorite struct {
	Ref          string `json:"seller_ref"`
	Name         string `json:"display_name"`
	Visible      bool   `json:"visible"`
	ListingCount int    `json:"listing_count"`
}

// 只按登录账号读取。店铺关闭后保留移除入口，不再显示卖家信息。
func readStoreFavorites(ctx context.Context, q db.Querier, uid int64) ([]storeFavorite, error) {
	rows, err := q.Query(ctx, `
		SELECT `+storeRefSQL+`,coalesce(shop.name,''),shop.n IS NOT NULL,coalesce(shop.n,0)
		FROM user_store_favorites f JOIN seller_profiles sp ON sp.user_id=f.seller_id
		JOIN users u ON u.id=f.seller_id
		LEFT JOIN LATERAL (
			SELECT count(*) OVER () AS n,coalesce(nullif(u.nickname,''),`+poAssetName+`) AS name
			FROM listings l JOIN models_catalog m ON m.model_code=l.model_code JOIN assets a ON a.id=l.asset_id
			WHERE l.seller_id=f.seller_id AND u.status=$2 AND u.can_sell AND sp.status=$3
				AND l.status=$4 AND m.status=$5
			ORDER BY l.model_code,l.id LIMIT 1
		) shop ON true
		WHERE f.user_id=$1 ORDER BY f.created_at DESC,f.seller_id DESC`,
		uid, enum.UserActive, enum.SellerApproved, enum.ListingListed, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[storeFavorite])
}

func (h *handlers) storeFavorites(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var items []storeFavorite
	var err error
	if r.Method == http.MethodPut {
		ref := r.PathValue("seller_ref")
		var req struct {
			Saved *bool `json:"saved"`
		}
		if err := httpx.ReadJSON(w, r, &req, 1024); err != nil {
			return err
		}
		if !storeRefPattern.MatchString(ref) || req.Saved == nil {
			return httpx.BadRequest("请指定店铺和收藏状态")
		}
		err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
			if err := h.setStoreFavorite(ctx, tx, uid, ref, *req.Saved); err != nil {
				return err
			}
			var readErr error
			items, readErr = readStoreFavorites(ctx, tx, uid)
			return readErr
		})
	} else {
		items, err = readStoreFavorites(ctx, h.d.DB, uid)
	}
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

func (h *handlers) setStoreFavorite(ctx context.Context, tx pgx.Tx, uid int64, ref string, saved bool) error {
	// 同一买家的多设备写入串行化，重复收藏不会刷新位置，也不会占用第二个名额。
	var active bool
	if err := tx.QueryRow(ctx, `SELECT status=$2 FROM users WHERE id=$1 FOR NO KEY UPDATE`, uid, enum.UserActive).Scan(&active); err != nil {
		return err
	}
	if !active {
		return httpx.E(httpx.CodeForbidden, "账号当前无法修改收藏")
	}
	if !saved {
		_, err := tx.Exec(ctx, `DELETE FROM user_store_favorites f USING seller_profiles sp
			WHERE f.user_id=$1 AND sp.user_id=f.seller_id AND `+storeRefSQL+`=$2`, uid, ref)
		return err
	}
	if ref == SellerRef(uid) {
		return httpx.BadRequest("不能收藏自己的店铺")
	}
	var n int
	var exists bool
	err := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE `+storeRefSQL+`=$2)>0
		FROM user_store_favorites f JOIN seller_profiles sp ON sp.user_id=f.seller_id
		WHERE f.user_id=$1`, uid, ref).Scan(&n, &exists)
	if err != nil || exists {
		return err
	}
	if n >= maxStoreFavorites {
		return httpx.Conflict("最多收藏 200 家店铺，请先移除不需要的收藏")
	}
	// 与公开店铺查找一致。只接受唯一匹配的活跃卖家，且仍有启用模型的在售挂牌。
	tag, err := tx.Exec(ctx, `
		INSERT INTO user_store_favorites (user_id,seller_id,created_at)
		SELECT $1,s.id,$3 FROM (
			SELECT min(sp.user_id) AS id FROM seller_profiles sp JOIN users u ON u.id=sp.user_id
			WHERE `+storeRefSQL+`=$2 AND u.status=$4 AND u.can_sell AND sp.status=$5
			HAVING count(*)=1
		) s WHERE s.id<>$1 AND EXISTS (
			SELECT 1 FROM listings l JOIN models_catalog m ON m.model_code=l.model_code
			WHERE l.seller_id=s.id AND l.status=$6 AND m.status=$7
		)`, uid, ref, h.now(), enum.UserActive, enum.SellerApproved, enum.ListingListed, enum.CatalogEnabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return httpx.NotFound("店铺暂无在售报价")
	}
	return nil
}
