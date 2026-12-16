package report

import (
	"net/http"
	"regexp"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/httpx"
)

var listingShortCode = regexp.MustCompile(`^[a-z0-9]{6}$`)

type unavailableListing struct {
	Model    string    `json:"model_code"`
	Short    string    `json:"short_code"`
	Seller   string    `json:"seller_fold_key"`
	Reason   string    `json:"reason"`
	Calls    int64     `json:"calls"`
	LastUsed time.Time `json:"last_used"`
}

type unavailableListings struct {
	Items     []unavailableListing `json:"items"`
	Truncated bool                 `json:"truncated"`
	Eligible  []string             `json:"eligible,omitempty"`
}

// 近七个北京日同一挂牌至少两次正扣费。按实际成交归属，不猜测买家是否手动指定过它。
// 只返回当前账号使用过的挂牌短码，不返回买家 Key、请求号或卖家账号。
func (h *handlers) buyAlternatives(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	short := q.Get("listing")
	if q.Has("listing") && !listingShortCode.MatchString(short) {
		return httpx.BadRequest("请指定有效的挂牌短码")
	}
	ctx := r.Context()
	now := h.now()
	const limit = 100
	w.Header().Set("Cache-Control", "private, no-store")
	// 在同一快照中复核原挂牌和候选，排除本人及本人供货的代售。只在点进具体挂牌时查找替代。
	args := buyerSupplyArgs(uid, now)
	args["start"], args["short"], args["limit"] = bjDay(now).AddDate(0, 0, -6), short, limit+1
	rows, err := h.d.DB.Query(ctx, `
        WITH recent AS (
          SELECT listing_id,model_code,count(*) AS calls,max(request_time) AS last_used
          FROM usage_records
          WHERE user_id=@uid AND request_time>=@start AND request_time<=@now AND billing_state=@charged AND buyer_cost>0
            AND (@short='' OR listing_id=(SELECT id FROM listings WHERE short_code=@short))
          GROUP BY listing_id,model_code HAVING count(*)>=2
        ), `+buyerSupplySQL+`
        SELECT l.model_code,l.short_code,l.seller_id,r.calls,r.last_used,l.reason,
          ARRAY(SELECT s.short_code FROM supply s
                WHERE @short<>'' AND s.model_code=l.model_code AND s.id<>l.id AND s.reason IS NULL
                ORDER BY s.short_code)
        FROM recent r JOIN supply l ON l.id=r.listing_id AND l.model_code=r.model_code
        JOIN models_catalog m ON m.model_code=l.model_code AND m.status=@enabled
        WHERE l.reason IS NOT NULL
        ORDER BY r.last_used DESC,r.calls DESC,l.short_code LIMIT @limit`, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := unavailableListings{Items: []unavailableListing{}}
	for rows.Next() {
		var item unavailableListing
		var sid int64
		if err := rows.Scan(&item.Model, &item.Short, &sid, &item.Calls, &item.LastUsed, &item.Reason, &out.Eligible); err != nil {
			return err
		}
		item.Seller = market.SellerFoldKey(h.d.Hasher, sid)
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.Truncated = true
	}
	httpx.OK(w, out)
	return nil
}
