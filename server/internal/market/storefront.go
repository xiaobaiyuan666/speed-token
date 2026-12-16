package market

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 店铺只返回卖家公开信息。评定按卖家全量统计，在售价格和履约单独统计。
type storefrontSeller struct {
	Ref          string        `json:"seller_ref"`
	Name         string        `json:"display_name"`
	KYCType      enum.KYCType  `json:"kyc_type"`
	SelfOperated bool          `json:"self_operated"`
	Grade        GradeBadge    `json:"grade"`
	Record       *SellerRecord `json:"seller_record,omitempty"`
	ListingCount int           `json:"listing_count"`
}

type storefrontOffer struct {
	PublicListing
	Kind     enum.ModelKind      `json:"kind"`
	In       *int64              `json:"price_in_micros_per_m"`
	Out      *int64              `json:"price_out_micros_per_m"`
	Overhead enum.OverheadBearer `json:"overhead_bearer"`
	Verify   enum.VerifyStatus   `json:"verify_status"`
	Source   enum.SourceTag      `json:"source_tag"`
	Mine     bool                `json:"mine"`
	CanBuy   bool                `json:"can_buy"`
	Featured bool                `json:"featured"`
	Prices   priceActivity       `json:"prices"`
}

type storefrontView struct {
	Seller  storefrontSeller  `json:"seller"`
	Mine    bool              `json:"mine"`
	History storeHistory      `json:"history"`
	Items   []storefrontOffer `json:"items"`
}

var storeRefPattern = regexp.MustCompile("^sl_[0-9a-f]{12}$")

func (h *handlers) storefront(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	ref := r.PathValue("seller_ref")
	if !storeRefPattern.MatchString(ref) {
		return httpx.NotFound("店铺暂无在售报价")
	}
	ctx := r.Context()
	minimum := MinSamples(ctx, h.d.Settings)
	var result storefrontView
	// 同一快照读取生效报价、推荐资格和历史，避免恰逢调价或下架时出现两种结果。
	err := db.InTxOpts(ctx, h.d.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		result, err = loadStorefront(ctx, tx, ref, viewer(r), minimum, h.now().Truncate(time.Microsecond))
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, result)
	return nil
}

// 与 SellerRef 及 seller_profiles_public_ref_idx 保持一致。摘要冲突时不合并店铺。
const storeRefSQL = `'sl_'||left(encode(sha256(('st-seller:'||sp.user_id::text)::bytea),'hex'),12)`

const storeProfileSQL = `SELECT sp.user_id,COALESCE(NULLIF(u.nickname,''),''),u.kyc_type,sp.is_self_operated,
    ` + gradeBadgeCols + `,g.metrics
    FROM seller_profiles sp JOIN users u ON u.id=sp.user_id
    LEFT JOIN seller_grades g ON g.seller_id=sp.user_id
    WHERE ` + storeRefSQL + `=$1
    AND u.status=$2 AND u.can_sell AND sp.status=$3 LIMIT 2`

func loadStorefront(ctx context.Context, q db.Querier, ref string, me, minimum int64, now time.Time) (storefrontView, error) {
	var out storefrontView
	seller := &out.Seller
	var grade *int16
	var fresh *bool
	var at *time.Time
	var manual bool
	var raw []byte
	profiles, err := q.Query(ctx, storeProfileSQL, ref, enum.UserActive, enum.SellerApproved)
	if err != nil {
		return out, err
	}
	sid, err := pgx.CollectExactlyOneRow(profiles, func(row pgx.CollectableRow) (int64, error) {
		var id int64
		err := row.Scan(&id, &seller.Name, &seller.KYCType, &seller.SelfOperated, &grade, &fresh, &at, &manual, &raw)
		return id, err
	})
	if db.IsNoRows(err) || err == pgx.ErrTooManyRows {
		return out, httpx.NotFound("店铺暂无在售报价")
	}
	if err != nil {
		return out, err
	}
	seller.Ref = ref
	seller.Grade = gradeBadge(grade, fresh, at, manual)
	seller.Record = publicRecord(raw, minimum)
	out.Mine = me == sid
	// 展示名沿用卖家列表的第一份在售挂牌，推荐顺序不改变店名。
	rows, err := q.Query(ctx, `SELECT l.id,l.model_code,l.short_code,m.kind,p.price_in,p.price_out,
        l.overhead_bearer,l.verify_status,l.source_tag,COALESCE(a.seller_id,l.seller_id),
        CASE WHEN `+storePickEligible+` THEN k.position END AS featured,
        CASE WHEN $5 THEN first_value(`+poAssetName+`) OVER (ORDER BY l.model_code,l.id) ELSE '' END
        FROM listings l JOIN users u ON u.id=l.seller_id JOIN seller_profiles sp ON sp.user_id=l.seller_id
        JOIN assets a ON a.id=l.asset_id JOIN models_catalog m ON m.model_code=l.model_code
        LEFT JOIN listing_prices p ON p.listing_id=l.id AND p.canceled_at IS NULL
            AND p.effective_from<=$2 AND (p.effective_to IS NULL OR p.effective_to>$2)
        LEFT JOIN seller_store_picks k ON k.listing_id=l.id AND k.seller_id=l.seller_id
        WHERE l.seller_id=$1 AND l.status=$3 AND m.status=$4
        ORDER BY featured NULLS LAST,l.model_code,l.short_code`, sid, now, enum.ListingListed, enum.CatalogEnabled, seller.Name == "")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id, owner int64
		var pick *int16
		var fallback string
		var offer storefrontOffer
		if err := rows.Scan(&id, &offer.ModelCode, &offer.ShortCode, &offer.Kind, &offer.In, &offer.Out,
			&offer.Overhead, &offer.Verify, &offer.Source, &owner, &pick, &fallback); err != nil {
			return out, err
		}
		if seller.Name == "" {
			seller.Name = fallback
		}
		offer.Featured = pick != nil
		offer.Mine = ownsListing(me, sid, owner)
		offer.CanBuy = !offer.Mine && offer.In != nil
		out.Items = append(out.Items, offer)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(ids) == 0 {
		return out, httpx.NotFound("店铺暂无在售报价")
	}
	seller.ListingCount = len(ids)
	history, prices, err := loadStoreHistory(ctx, q, ids, minimum, now)
	if err != nil {
		return out, err
	}
	out.History = history
	for i, id := range ids {
		out.Items[i].Prices = prices[id]
	}
	return out, nil
}
