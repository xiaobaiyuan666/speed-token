package report

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

type publicDeliveryReport struct {
	deliveryRange
	Items []publicDelivery `json:"items"`
}

// 公开数据与卖家、运营数据分开投影。没有样本或样本不足时，仅展示总请求数。
type publicDelivery struct {
	Listing   string `json:"listing_id"`
	Short     string `json:"short_code"`
	Requests  int64  `json:"requests"`
	Delivered *int64 `json:"delivered"`
	Limited   *int64 `json:"limited"`
	Stream    *int64 `json:"stream_errors"`
	Rate      *int64 `json:"delivery_rate_ppm"`
}

type deliveryOffer struct {
	ID    int64
	Short string
}

func (h *handlers) quoteDelivery(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	model := r.PathValue("code")
	if err := h.enabledDeliveryModel(ctx, model); err != nil {
		return err
	}
	now := h.now()
	span := h.deliveryRange(ctx, model, now, 7*24*time.Hour)
	// 每次先复核在售范围。暂停、调价断档或恢复供应均不能沿用旧挂牌集合。
	rows, err := h.d.DB.Query(ctx, `SELECT l.id,l.short_code FROM listings l
	  WHERE l.model_code=$1 AND l.status=$2 AND EXISTS (
	    SELECT 1 FROM listing_prices p WHERE p.listing_id=l.id AND p.canceled_at IS NULL
	      AND p.effective_from<=$3 AND (p.effective_to IS NULL OR p.effective_to>$3))
	  ORDER BY l.id`, model, enum.ListingListed, now)
	if err != nil {
		return err
	}
	var offers []deliveryOffer
	for rows.Next() {
		var o deliveryOffer
		if err = rows.Scan(&o.ID, &o.Short); err != nil {
			rows.Close()
			return err
		}
		offers = append(offers, o)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	if len(offers) == 0 {
		httpx.OK(w, publicDeliveryReport{span, []publicDelivery{}})
		return nil
	}
	// 缓存只保存最终公开字段。阈值变化后不能继续返回旧统计。
	const ttl = time.Minute
	key := redisx.Key("market", "delivery", "v1", fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(model, ":", span.MinSamples, ":", offers)))))
	if db := h.d.Redis; db != nil {
		if raw, e := db.Get(ctx, key).Bytes(); e == nil {
			var cached publicDeliveryReport
			if json.Unmarshal(raw, &cached) == nil && cached.Model == model && cached.MinSamples == span.MinSamples &&
				!cached.AsOf.After(now) && now.Sub(cached.AsOf) < ttl && len(cached.Items) == len(offers) {
				httpx.OK(w, cached)
				return nil
			}
		}
	}
	// 并发打开同一模型只做一次明细汇总。某个访问者取消不应让其他人也失败。
	job := h.delivery.DoChan(key, func() (any, error) {
		queryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		report, err := h.publicDeliveries(queryCtx, span, offers)
		if err == nil && h.d.Redis != nil {
			if b, e := json.Marshal(report); e == nil {
				h.d.Redis.Set(queryCtx, key, b, ttl)
			}
		}
		return report, err
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-job:
		if res.Err != nil {
			return res.Err
		}
		httpx.OK(w, res.Val)
		return nil
	}
}

func (h *handlers) publicDeliveries(ctx context.Context, span deliveryRange, offers []deliveryOffer) (publicDeliveryReport, error) {
	out := publicDeliveryReport{span, make([]publicDelivery, len(offers))}
	listings := make([]int64, len(offers))
	byID := make(map[string]*publicDelivery, len(offers))
	for i, o := range offers {
		listings[i] = o.ID
		item := &out.Items[i]
		item.Listing, item.Short = ids.Format(ids.Listing, o.ID), o.Short
		byID[item.Listing] = item
	}
	rows, err := h.listingResults(ctx, span, listings)
	if err != nil {
		return out, err
	}
	for _, v := range rows {
		item := byID[*v.Listing]
		item.Requests = v.Requests
		if v.Requests >= span.MinSamples && v.Requests > 0 {
			item.Delivered, item.Limited, item.Stream, item.Rate = &v.Delivered, &v.Limited, &v.Stream, v.Rate
		}
	}
	return out, nil
}
