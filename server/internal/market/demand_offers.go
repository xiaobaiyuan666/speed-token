package market

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

type offerPrice struct {
	Short string `json:"short_code"`
	In    int64  `json:"price_in_micros_per_m"`
	Out   int64  `json:"price_out_micros_per_m"`
}
type demandOffer struct {
	offerPrice
	ID             string    `json:"id"`
	Name           string    `json:"seller_name"`
	SellerRef      string    `json:"seller_ref"`
	Created        time.Time `json:"created_at"`
	Active         bool      `json:"active"`
	InactiveReason string    `json:"inactive_reason,omitempty"`
}
type demandListing struct {
	offerPrice
	Asset          string `json:"asset_name"`
	PriceID        string `json:"price_id"`
	listing, price int64
	name           string
}

// 选报价、卖家提交前复核、买家回看使用同一条件，按实际生效区间找价，不能依赖行情缓存。
// 只接受纯净计费。需求只约束输入与输出单价，不替买家推断缓存命中或锁定总价。
const demandOpen = `d.closed_at IS NULL AND d.created_at<=@now AND d.expires_at>@now`
const demandPriceCurrent = `p.canceled_at IS NULL AND p.effective_from<=@now AND (p.effective_to IS NULL OR p.effective_to>@now)`
const qualifiedDemandListing = demandOpen + `
    AND m.status=@enabled AND m.kind=d.kind AND b.status=@normal
    AND l.model_code=d.model_code AND l.status=@listed AND l.verify_status=@verified
    AND u.status=@normal AND u.can_sell AND sp.status=@approved
    AND l.seller_id<>d.buyer_id AND a.seller_id<>d.buyer_id
    AND l.engine_state=@engine AND l.route_tier=@tier AND l.overhead_bearer=@clean
    AND (lm.success_rate_ppm IS NULL OR lm.sample_n<@minimum OR lm.success_rate_ppm>=950000)
    AND NOT EXISTS (SELECT 1 FROM gateway_blocklist g WHERE g.scope=@blocked AND g.scope_id=l.id AND g.lifted_at IS NULL)
    AND ` + demandPriceCurrent

const withinDemandBudget = `p.price_in<=d.max_in AND (d.kind<>@chat OR p.price_out<=d.max_out)`
const validDemandListing = qualifiedDemandListing + " AND " + withinDemandBudget
const unusedDemandPrice = `NOT EXISTS (SELECT 1 FROM market_demand_offers prev
            WHERE prev.demand_id=d.id AND prev.seller_id=l.seller_id AND prev.price_id=p.id AND prev.superseded_at IS NOT NULL)`

const demandJoins = `
    JOIN models_catalog m ON m.model_code=d.model_code
    JOIN users b ON b.id=d.buyer_id
    JOIN users u ON u.id=l.seller_id
    JOIN seller_profiles sp ON sp.user_id=l.seller_id
    JOIN assets a ON a.id=l.asset_id
    LEFT JOIN listing_metrics lm ON lm.listing_id=l.id AND lm.time_window=@hour` + platformJoin

const demandSupplyFrom = ` FROM market_demands d
    JOIN listings l ON l.model_code=d.model_code
    JOIN listing_prices p ON p.listing_id=l.id` + demandJoins

// ValidDemandOfferSQL 复用 DemandSupplySQL 的供给表与参数，另需关联 market_demand_offers o。
// 同一挂牌换了价格版本，即使单价相同也必须重新回应。
func ValidDemandOfferSQL() string {
	return validDemandListing + `
    AND o.demand_id=d.id AND o.listing_id=l.id AND o.price_id=p.id AND o.superseded_at IS NULL
    AND o.seller_id=l.seller_id AND o.price_in=p.price_in AND o.price_out=p.price_out`
}

// DemandSupplySQL 供市场与运营共用。运营区分没有合格供给与超预算，实际选价必须同时满足两项。
func DemandSupplySQL(ctx context.Context, st *settings.Store, now time.Time) (fromSQL, eligibleSQL, priceSQL string, args pgx.NamedArgs) {
	return demandSupplyFrom, qualifiedDemandListing + " AND " + unusedDemandPrice, withinDemandBudget, supplyArgs(ctx, st, now)
}

func (h *handlers) demandArgs(ctx context.Context, now time.Time, seller int64) pgx.NamedArgs {
	args := supplyArgs(ctx, h.d.Settings, now)
	args["seller"] = seller
	return args
}

func supplyArgs(ctx context.Context, st *settings.Store, now time.Time) pgx.NamedArgs {
	return pgx.NamedArgs{"now": now, "enabled": enum.CatalogEnabled, "normal": enum.UserActive,
		"listed": enum.ListingListed, "verified": enum.VerifyVerified, "approved": enum.SellerApproved,
		"engine": enum.EngineActive, "tier": enum.TierNormal, "clean": enum.OverheadSeller, "blocked": enum.BlockListing,
		"hour": enum.Window1h, "minimum": max(1, MinSamples(ctx, st)), "chat": enum.ModelChat}
}

// seller 为零时只在买家已校验过归属的需求集合中调用。每位卖家返回最新一次回应。
func (h *handlers) readDemandOffers(ctx context.Context, q db.Querier, keys []int64, seller int64, now time.Time) (map[int64][]demandOffer, error) {
	result := make(map[int64][]demandOffer, len(keys))
	if len(keys) == 0 {
		return result, nil
	}
	for _, id := range keys {
		result[id] = []demandOffer{}
	}
	args := h.demandArgs(ctx, now, seller)
	args["keys"] = keys
	rows, err := q.Query(ctx, `SELECT o.demand_id,o.id,o.seller_id,o.created_at,l.short_code,`+sellerNameCol+`,o.price_in,o.price_out,
           (`+ValidDemandOfferSQL()+`) AS active,
           CASE WHEN NOT (`+demandOpen+`) THEN 'ended'
                WHEN l.status<>@listed THEN 'paused'
                WHEN NOT (`+demandPriceCurrent+`) OR p.price_in<>o.price_in OR p.price_out<>o.price_out THEN 'price_changed'
                ELSE 'unavailable' END
        FROM market_demand_offers o
        JOIN market_demands d ON d.id=o.demand_id
        JOIN listings l ON l.id=o.listing_id
        JOIN listing_prices p ON p.id=o.price_id AND p.listing_id=l.id`+demandJoins+`
        WHERE o.demand_id=ANY(@keys) AND (@seller::bigint=0 OR o.seller_id=@seller) AND o.superseded_at IS NULL
        ORDER BY active DESC,o.created_at DESC,o.id DESC`, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, key, sid int64
		var o demandOffer
		if err := rows.Scan(&key, &id, &sid, &o.Created, &o.Short, &o.Name, &o.In, &o.Out, &o.Active, &o.InactiveReason); err != nil {
			return nil, err
		}
		if o.Active {
			o.InactiveReason = ""
		}
		o.ID = ids.Format(offerID, id)
		o.SellerRef = SellerRef(sid)
		result[key] = append(result[key], o)
	}
	return result, rows.Err()
}

func (h *handlers) matchingListings(ctx context.Context, q db.Querier, key, seller int64, now time.Time, price int64) ([]demandListing, error) {
	args := h.demandArgs(ctx, now, seller)
	args["key"], args["maxrows"] = key, demandLimit+1
	query := `SELECT l.id,p.id,l.short_code,` + poAssetName + `,` + sellerNameCol + `,p.price_in,p.price_out` + demandSupplyFrom + `
        WHERE d.id=@key AND l.seller_id=@seller AND ` + validDemandListing + " AND " + unusedDemandPrice
	if price != 0 {
		args["price"] = price
		query += ` AND p.id=@price FOR SHARE OF l,p,u,sp,a,m,b`
	} else {
		query += ` ORDER BY p.price_in,p.price_out,l.short_code LIMIT @maxrows`
	}
	rows, err := q.Query(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (demandListing, error) {
		var l demandListing
		err := row.Scan(&l.listing, &l.price, &l.Short, &l.Asset, &l.name, &l.In, &l.Out)
		l.PriceID = ids.Format(ids.ListingPrice, l.price)
		return l, err
	})
}

func (h *handlers) demandListings(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	id, err := demandKey(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if _, err := h.demandSeller(ctx, uid); err != nil {
		return err
	}
	now := h.now().UTC()
	var found bool
	err = h.d.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM market_demands d
        JOIN users u ON u.id=d.buyer_id AND u.status=$4
        JOIN models_catalog m ON m.model_code=d.model_code AND m.status=$5 AND m.kind=d.kind
        WHERE d.id=$1 AND d.buyer_id<>$2 AND d.closed_at IS NULL AND d.created_at<=$3 AND d.expires_at>$3)`,
		id, uid, now, enum.UserActive, enum.CatalogEnabled).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return httpx.NotFound("需求不存在或已结束")
	}
	items, err := h.matchingListings(ctx, h.d.DB, id, uid, now, 0)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"as_of": now, "items": items[:min(len(items), demandLimit)], "truncated": len(items) > demandLimit})
	return nil
}

// 与关闭需求共用同一行锁。提交时重新核验挂牌与生效版本，回应和站内信一起提交。
func (h *handlers) answerDemand(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	id, err := demandKey(r)
	if err != nil {
		return err
	}
	var req struct {
		Short   string `json:"short_code"`
		PriceID string `json:"price_id"`
	}
	if err := httpx.ReadJSON(w, r, &req, 1024); err != nil {
		return err
	}
	price, err := ids.Parse(ids.ListingPrice, req.PriceID)
	if err != nil || price <= 0 || req.Short == "" {
		return httpx.BadRequest("请指定挂牌和价格版本")
	}
	ctx := r.Context()
	var out demandOffer
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var buyer int64
		var model string
		var expires time.Time
		// 仍与关闭和其他回应互斥，允许提醒任务写入去重记录时校验需求外键。
		// 此处若用 FOR UPDATE，会与先锁订阅再校验需求外键的任务反向等待。
		err := tx.QueryRow(ctx, `SELECT buyer_id,model_code,expires_at FROM market_demands
            WHERE id=$1 AND buyer_id<>$2 AND closed_at IS NULL FOR NO KEY UPDATE`, id, uid).Scan(&buyer, &model, &expires)
		if db.IsNoRows(err) {
			return httpx.NotFound("需求不存在或已结束")
		}
		if err != nil {
			return err
		}
		now := h.now().UTC().Truncate(time.Microsecond)
		if !now.Before(expires) {
			return httpx.Conflict("需求已到期")
		}
		items, err := h.matchingListings(ctx, tx, id, uid, now, price)
		if err != nil {
			return err
		}
		if len(items) != 1 || items[0].Short != req.Short {
			return httpx.Conflict("需求、挂牌或价格已变化，请刷新后重选")
		}
		l := items[0]
		existing, err := h.readDemandOffers(ctx, tx, []int64{id}, uid, now)
		if err != nil {
			return err
		}
		if old := existing[id]; len(old) > 0 {
			if old[0].Active {
				if old[0].Short != l.Short {
					return httpx.Conflict("已有有效回应，请勿重复报价")
				}
				out = old[0]
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE market_demand_offers SET superseded_at=$3
                 WHERE demand_id=$1 AND seller_id=$2 AND superseded_at IS NULL`, id, uid, now); err != nil {
				return err
			}
		}
		key := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO market_demand_offers(id,demand_id,seller_id,listing_id,price_id,price_in,price_out,created_at)
              VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, key, id, uid, l.listing, price, l.In, l.Out, now)
		if err != nil {
			return err
		}
		// 与提醒任务按相同顺序锁订阅再清除旧标记。只有真正提交了新回应才开启下一轮提醒，
		// 仍受原有每小时上限约束，重复提交、上下架和切换订阅均不会重置去重。
		if _, err := tx.Exec(ctx, `SELECT seller_id FROM market_demand_alerts WHERE seller_id=$1 FOR UPDATE`, uid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM market_demand_notified WHERE seller_id=$1 AND demand_id=$2`, uid, id); err != nil {
			return err
		}
		out = demandOffer{offerPrice: l.offerPrice, ID: ids.Format(offerID, key), Name: l.name, SellerRef: SellerRef(uid), Created: now, Active: true}
		_, err = notify.Send(ctx, tx, notify.Message{UserID: buyer, Kind: notify.KindDemandOffer,
			Title: "求购收到报价 · " + model, Body: model + " 有卖家按你的单价上限回应。请在需求详情核对当前报价和履约记录。",
			Target: "/hall/" + url.PathEscape(model) + "?demand=" + ids.Format(demandID, id), DedupeKey: "demand:" + out.ID})
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
