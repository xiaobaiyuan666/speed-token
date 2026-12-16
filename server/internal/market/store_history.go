package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
)

// 店铺统计以当前在售挂牌为范围。覆盖完整和发生调价分别统计，刚上架的挂牌也可能调过价。
type storeHistory struct {
	From            string    `json:"from"`
	AsOf            time.Time `json:"as_of"`
	MinSamples      int64     `json:"min_samples"`
	Requests        int64     `json:"requests"`
	Limited         int64     `json:"limited"`
	Success         *int64    `json:"success_rate_ppm"`
	CoveredListings int       `json:"covered_listings"`
	ChangedListings int       `json:"changed_listings"`
	Up              int       `json:"up"`
	Down            int       `json:"down"`
	Mixed           int       `json:"mixed"`
	CacheChanges    int       `json:"cache_changes"`
}

// listingIDs 由店铺查询提供，传入全部在售挂牌，不能只传推荐或当前页。
func loadStoreHistory(ctx context.Context, q db.Querier, listingIDs []int64, minSamples int64, now time.Time) (storeHistory, map[int64]priceActivity, error) {
	from, now := offerHistoryRange(now)
	h := storeHistory{From: bjDay(from), AsOf: now, MinSamples: minSamples}
	if len(listingIDs) == 0 {
		return h, map[int64]priceActivity{}, nil
	}

	// 先合计再判断样本门槛。价目版本单独批量读取，避免一份挂牌多次调价后重复计算请求。
	var succeeded int64
	err := q.QueryRow(ctx, `SELECT `+historyCounts+`
		FROM listing_stats_5m WHERE listing_id=ANY($1) AND bucket_start BETWEEN $2 AND $3`,
		listingIDs, from, now).Scan(&h.Requests, &succeeded, &h.Limited)
	if err != nil {
		return h, nil, err
	}
	h.Success = historySuccess(h.Requests, succeeded, h.Limited, minSamples)
	activities, err := loadPriceActivities(ctx, q, listingIDs, from, now)
	if err != nil {
		return h, nil, err
	}
	for _, a := range activities {
		if a.Complete {
			h.CoveredListings++
		}
		if a.Up+a.Down+a.Mixed+a.CacheChanges != 0 {
			h.ChangedListings++
		}
		h.Up += a.Up
		h.Down += a.Down
		h.Mixed += a.Mixed
		h.CacheChanges += a.CacheChanges
	}
	return h, activities, nil
}
