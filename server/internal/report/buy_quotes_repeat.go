package report

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type repeatOffer struct {
	ID             string              `json:"listing_id"`
	PriceID        string              `json:"price_id"`
	Seller         string              `json:"seller_ref"`
	Source         enum.SourceTag      `json:"source_tag"`
	OriginalSeller bool                `json:"same_seller"`
	Bearer         enum.OverheadBearer `json:"overhead_bearer"`
}

type quoteRepeat struct {
	RepeatVersion  string        `json:"repeat_version,omitempty"`
	ReferencePrice string        `json:"reference_price_id,omitempty"`
	ReferenceTier  string        `json:"reference_quality_tier,omitempty"`
	History        compareUsage  `json:"history"`
	Archived       bool          `json:"archived"`
	Last           quoteCall     `json:"last_paid"`
	Key            string        `json:"last_key_id,omitempty"`
	Call           enum.CallType `json:"call_type"`
	Stream         bool          `json:"stream"`
	Relisted       *time.Time    `json:"relisted_at,omitempty"`
	Offers         []repeatOffer `json:"offers"`
}

// 复购检查和价格变更提醒使用相同的北京日窗口，过往置顶按最近一次付费日向前回溯。
func repeatPeriod(now, last time.Time, days int) (start, end time.Time, archived bool) {
	end = bjDay(now)
	if last.Before(end.AddDate(0, 0, -29)) {
		end, archived = bjDay(last), true
	}
	return end.AddDate(0, 0, 1-days), end, archived
}

// 复购按当前买家、原挂牌、原卖家取数。挂牌改归属时不能把旧账单或 Key 带到新卖家。
// 只在打开复购检查时回查置顶前的账单，避免常用报价列表为每条置顶扫描历史。
func (h *handlers) buyerQuoteRepeat(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	days := 30
	if values, ok := r.URL.Query()["days"]; ok {
		if len(values) != 1 || (values[0] != "7" && values[0] != "30") {
			return httpx.BadRequest("请选择 7 天或 30 天")
		}
		if values[0] == "7" {
			days = 7
		}
	}
	ctx, now := r.Context(), h.now()
	minSamples := market.MinSamples(ctx, h.d.Settings)
	out := quoteRepeat{Offers: []repeatOffer{}}
	err = db.InTxOpts(ctx, h.d.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		args := buyerQuoteArgs(uid, now, id, compareCallLimit+1, 0)
		args["keyEnabled"] = enum.KeyEnabled
		var kind int16
		var sid int64
		var key *int64
		var changed time.Time
		err := tx.QueryRow(ctx, `
		SELECT l.model_code,l.short_code,l.seller_id,l.status_changed_at,m.kind,
			COALESCE(NULLIF(last.base_request_id,''),last.litellm_call_id),last.request_time,last.call_type,last.is_stream,k.id,coalesce(p.repeat_version,'')
		FROM listings l JOIN assets a ON a.id=l.asset_id
		JOIN models_catalog m ON m.model_code=l.model_code AND m.status=@enabled
		LEFT JOIN buyer_quote_pins p ON p.listing_id=l.id AND p.user_id=@uid
		JOIN LATERAL (
			SELECT u.base_request_id,u.litellm_call_id,u.request_time,u.call_type,u.is_stream,u.api_key_id
			FROM usage_records u
			WHERE u.listing_id=l.id AND u.user_id=@uid AND u.seller_id=l.seller_id AND u.model_code=l.model_code
				AND u.request_time<=@now AND (p.listing_id IS NOT NULL OR u.request_time>=@start)
				AND u.billing_state=@charged AND u.buyer_cost>0
				AND NOT EXISTS (SELECT 1 FROM usage_records peer WHERE peer.request_time<=@now AND `+billing.PreferredAttemptSQL+`)
			ORDER BY u.request_time DESC,u.id DESC LIMIT 1
		) last ON true
		LEFT JOIN api_keys k ON k.id=last.api_key_id AND k.user_id=@uid AND k.status=@keyEnabled
		WHERE l.id=@id AND l.seller_id<>@uid AND a.seller_id<>@uid
			AND (p.listing_id IS NULL OR (p.model_code=l.model_code AND p.seller_id=l.seller_id))`, args).
			Scan(&out.History.Model, &out.History.Listing, &sid, &changed, &kind, &out.Last.Request, &out.Last.At, &out.Call, &out.Stream, &key, &out.RepeatVersion)
		if db.IsNoRows(err) {
			return httpx.NotFound("没有可核对的原报价账单，请刷新常用报价")
		}
		if err != nil {
			return err
		}
		if key != nil {
			out.Key = ids.Format(ids.APIKey, *key)
		}
		start, end, archived := repeatPeriod(now, out.Last.At, days)
		out.Archived = archived
		out.History.From, out.History.To = start.Format(time.DateOnly), end.Format(time.DateOnly)
		out.History.Limit, out.History.Kind = compareCallLimit, enum.ModelKind(kind).Code()
		out.History.Cost, out.History.Groups, out.History.Models = "0", []compareGroup{}, []string{out.History.Model}
		args["start"], args["model"], args["sid"] = start, out.History.Model, sid
		if err := repeatUsage(ctx, tx, args, kind, &out.History); err != nil {
			return err
		}

		args["hour"] = enum.Window1h
		rows, err := tx.Query(ctx, `WITH `+buyerSupplySQL+`
			SELECT s.id,s.price_id,s.seller_id,s.overhead_bearer,s.source_tag,l.route_tier,m.success_rate_ppm,coalesce(m.sample_n,0)
			FROM supply s JOIN listings l ON l.id=s.id
			LEFT JOIN listing_metrics m ON m.listing_id=s.id AND m.time_window=@hour
			WHERE s.model_code=@model AND s.reason IS NULL ORDER BY s.id`, args)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var lid, price, seller int64
			var tier int16
			var success *int32
			var samples int32
			var offer repeatOffer
			if err := rows.Scan(&lid, &price, &seller, &offer.Bearer, &offer.Source, &tier, &success, &samples); err != nil {
				return err
			}
			quality := market.QualityTier(tier, success, samples, minSamples)
			if lid == id {
				out.ReferencePrice = ids.Format(ids.ListingPrice, price)
				out.ReferenceTier = quality
			}
			if quality != market.TierNormal {
				continue
			}
			offer.ID, offer.PriceID = ids.Format(ids.Listing, lid), ids.Format(ids.ListingPrice, price)
			offer.Seller, offer.OriginalSeller = market.SellerRef(seller), seller == sid
			out.Offers = append(out.Offers, offer)
			if lid == id && changed.After(out.Last.At) && !changed.After(now) {
				out.Relisted = &changed
			}
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// 同一平台请求按最终归属保留一笔。已全退的调用不能作为复购预算，部分退仍按原成交额比较。
// 退回时间取核对时点，不能漏掉在历史窗口结束后才到账的退款。
func repeatUsage(ctx context.Context, tx pgx.Tx, args pgx.NamedArgs, kind int16, out *compareUsage) error {
	rows, err := tx.Query(ctx, `
		SELECT CASE WHEN `+billing.CompleteResponseSQL+` AND NOT EXISTS (
			SELECT 1 FROM settlement_entries e
			JOIN settlement_entries rev ON rev.reverses_entry_id=e.id AND rev.type=3
			JOIN wallet_transactions t ON t.ref_id=rev.id AND t.ref_type=@ref AND t.user_id=@uid
			WHERE e.buyer_id=@uid AND e.type=1 AND e.usage_record_id=u.id
				AND t.type IN (@void,@dispute) AND t.ledger IN (@cash,@transfer,@gift) AND t.created_at<=@now
			HAVING sum(t.amount)>=u.buyer_cost)
			THEN u.usage_source ELSE 0 END,u.call_type,u.buyer_cost,u.in_tokens,u.out_tokens,u.cache_read_tokens,u.cache_write_tokens,
			coalesce(u.overhead_bearer,0),u.overhead_tokens,p.price_in,p.price_cache_read,p.price_cache_write
		FROM usage_records u LEFT JOIN listing_prices p ON p.id=u.price_id AND p.listing_id=u.listing_id AND u.overhead_tokens>0
		WHERE u.user_id=@uid AND u.listing_id=@id AND u.seller_id=@sid AND u.model_code=@model
			AND u.request_time>=@start AND u.request_time<=@now AND u.billing_state=@charged AND u.buyer_cost>0
			AND NOT EXISTS (SELECT 1 FROM usage_records peer WHERE peer.request_time<=@now AND `+billing.PreferredAttemptSQL+`)
		ORDER BY u.request_time DESC,u.id DESC LIMIT @limit`, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	return out.collect(rows, kind)
}
