package market

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func registerSellerStore(r *app.Router, h *handlers) {
	r.Console("GET /api/console/sell/storefront", httpx.Handle(h.sellerStore))
	r.Seller("PUT /api/console/sell/storefront", httpx.Handle(h.sellerStore))
}

// 仅用于店铺推荐。卖家选品、提交和公开展示共用此条件，p 是查询时生效的价目。
var storePickEligible = fmt.Sprintf(`(
    u.status=%d AND u.can_sell AND sp.status=%d AND m.status=%d
    AND l.status=%d AND l.verify_status=%d AND l.route_tier=%d AND l.engine_state=%d
    AND p.id IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM gateway_blocklist b WHERE b.scope=%d AND b.scope_id=l.id AND b.lifted_at IS NULL)
)`, enum.UserActive, enum.SellerApproved, enum.CatalogEnabled, enum.ListingListed, enum.VerifyVerified,
	enum.TierNormal, enum.EngineActive, enum.BlockListing)

type storeCandidate struct {
	PublicListing
	Kind     enum.ModelKind `json:"kind"`
	In       *int64         `json:"price_in_micros_per_m"`
	Out      *int64         `json:"price_out_micros_per_m"`
	Eligible bool           `json:"eligible"`
}

type sellerStoreView struct {
	SellerRef string           `json:"seller_ref"`
	Visible   bool             `json:"visible"`
	Frozen    bool             `json:"frozen"`
	Codes     []string         `json:"short_codes"`
	Items     []storeCandidate `json:"items"`
}

func (h *handlers) sellerStore(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var out sellerStoreView
	if r.Method == http.MethodPut {
		var req struct {
			Codes []string `json:"short_codes"`
		}
		if err := httpx.ReadJSON(w, r, &req, 1024); err != nil {
			return err
		}
		// 只有显式传入空数组才能清空，避免缺字段或 null 误删。
		if req.Codes == nil || len(req.Codes) > 3 {
			return httpx.BadRequest("请提供最多 3 个推荐挂牌短码")
		}
		for i, code := range req.Codes {
			if !shortCodeOK(code) || slices.Contains(req.Codes[:i], code) {
				return httpx.BadRequest("挂牌短码无效或重复")
			}
		}
		err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
			var err error
			out, err = h.replaceStorePicks(ctx, tx, uid, req.Codes)
			return err
		})
		if err != nil {
			return err
		}
	} else {
		frozen, err := h.demandSeller(ctx, uid)
		if err != nil {
			return err
		}
		out, err = readSellerStore(ctx, h.d.DB, uid, frozen, h.now())
		if err != nil {
			return err
		}
	}
	httpx.OK(w, out)
	return nil
}

// 对同一卖家串行替换整组推荐，不依赖已有推荐行加锁。
func (h *handlers) replaceStorePicks(ctx context.Context, tx pgx.Tx, uid int64, codes []string) (sellerStoreView, error) {
	var out sellerStoreView
	var seller int64
	err := tx.QueryRow(ctx, `SELECT sp.user_id FROM seller_profiles sp JOIN users u ON u.id=sp.user_id
        WHERE u.id=$1 AND u.status=$2 AND u.can_sell AND sp.status=$3 FOR UPDATE OF u,sp`,
		uid, enum.UserActive, enum.SellerApproved).Scan(&seller)
	if db.IsNoRows(err) {
		return out, httpx.E(httpx.CodeForbidden, "当前无法修改店铺推荐")
	}
	if err != nil {
		return out, err
	}
	now := h.now()
	if _, err := tx.Exec(ctx, `DELETE FROM seller_store_picks WHERE seller_id=$1`, uid); err != nil {
		return out, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO seller_store_picks(seller_id,listing_id,position)
        SELECT l.seller_id,l.id,c.ord FROM unnest($3::text[]) WITH ORDINALITY AS c(short,ord)
        JOIN listings l ON l.short_code=c.short AND l.seller_id=$1
        JOIN users u ON u.id=l.seller_id JOIN seller_profiles sp ON sp.user_id=u.id
        JOIN models_catalog m ON m.model_code=l.model_code
        JOIN listing_prices p ON p.listing_id=l.id AND p.canceled_at IS NULL
            AND p.effective_from<=$2 AND (p.effective_to IS NULL OR p.effective_to>$2)
        WHERE `+storePickEligible+` ORDER BY l.id FOR SHARE OF l,m,p`, uid, now, codes)
	if err != nil {
		return out, err
	}
	if tag.RowsAffected() != int64(len(codes)) {
		return out, httpx.Conflict("部分挂牌已无法推荐，请刷新后重选")
	}
	return readSellerStore(ctx, tx, uid, false, now)
}

// 公开店铺只看在售，卖家还需看到已失效的推荐，方便按原顺序维护或移除。
func readSellerStore(ctx context.Context, q db.Querier, uid int64, frozen bool, now time.Time) (sellerStoreView, error) {
	out := sellerStoreView{SellerRef: SellerRef(uid), Frozen: frozen, Codes: []string{}, Items: []storeCandidate{}}
	rows, err := q.Query(ctx, `
        SELECT l.short_code,l.model_code,m.kind,p.price_in,p.price_out,`+storePickEligible+`,
            k.position IS NOT NULL, l.status=$3 AND m.status=$4
        FROM listings l JOIN users u ON u.id=l.seller_id JOIN seller_profiles sp ON sp.user_id=u.id
        JOIN models_catalog m ON m.model_code=l.model_code
        LEFT JOIN listing_prices p ON p.listing_id=l.id AND p.canceled_at IS NULL
            AND p.effective_from<=$2 AND (p.effective_to IS NULL OR p.effective_to>$2)
        LEFT JOIN seller_store_picks k ON k.seller_id=l.seller_id AND k.listing_id=l.id
        WHERE l.seller_id=$1 AND (k.position IS NOT NULL OR (l.status=$3 AND m.status=$4))
        ORDER BY k.position NULLS LAST,l.model_code,l.short_code`, uid, now, enum.ListingListed, enum.CatalogEnabled)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item storeCandidate
		var picked, listed bool
		err := rows.Scan(&item.ShortCode, &item.ModelCode, &item.Kind, &item.In, &item.Out, &item.Eligible, &picked, &listed)
		if err != nil {
			return out, err
		}
		if picked {
			out.Codes = append(out.Codes, item.ShortCode)
		}
		if listed && !frozen {
			out.Visible = true
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}
