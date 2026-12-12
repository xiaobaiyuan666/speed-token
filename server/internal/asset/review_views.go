package asset

import (
	"context"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
)

// 审核队列（管理端 /admin/reviews）一页的批量视图：原来每行调 ListingView / AdminAssetView / SellerBrief，
// 现在按本页挂牌 ID、资产 ID、卖家 ID 各批量组装一次；结果与单条函数逐条一致（review 包 list_batch_test.go 对比）。

// ListingViews 是 ListingView 的批量版：返回挂牌行与对外形式，按挂牌 ID 索引；不存在的 ID 不出现在结果里。
func ListingViews(ctx context.Context, d *app.Deps, listingIDs []int64) (map[int64]*Listing, map[int64]ListingDTO, error) {
	ls, dtos := map[int64]*Listing{}, map[int64]ListingDTO{}
	if len(listingIDs) == 0 {
		return ls, dtos, nil
	}
	rows, err := d.DB.Query(ctx, `SELECT `+ListingCols+`, a.name FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = ANY ($1) ORDER BY l.id`, listingIDs)
	if err != nil {
		return nil, nil, err
	}
	var got []*Listing
	var names []string
	for rows.Next() {
		var l Listing
		var name string
		if err := rows.Scan(append(listingDest(&l), &name)...); err != nil {
			rows.Close()
			return nil, nil, err
		}
		got, names = append(got, &l), append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	out, err := buildListingDTOs(ctx, d, got, names)
	if err != nil {
		return nil, nil, err
	}
	for i, l := range got {
		ls[l.ID], dtos[l.ID] = l, out[i]
	}
	return ls, dtos, nil
}

// AdminAssetViews 是 AdminAssetView 的批量版；已删除或不存在的资产不出现在结果里（单条函数返回 ErrNotFound）。
// 代理失败次数只有配了代理的资产才查（与单条一致，逐个查）。
func AdminAssetViews(ctx context.Context, d *app.Deps, assetIDs []int64) (map[int64]AssetDTO, error) {
	out := map[int64]AssetDTO{}
	if len(assetIDs) == 0 {
		return out, nil
	}
	rows, err := d.DB.Query(ctx, `SELECT `+AssetCols+` FROM assets a WHERE a.id = ANY ($1) AND a.deleted_at IS NULL ORDER BY a.id`, assetIDs)
	if err != nil {
		return nil, err
	}
	var as []*Asset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		as = append(as, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	dtos, err := buildAssetDTOs(ctx, d, as, true)
	if err != nil {
		return nil, err
	}
	now := nowOf(d)
	for i, a := range as {
		o := dtos[i]
		fillProxyFailures(ctx, d.DB, &o, a.ID, now)
		out[a.ID] = o
	}
	return out, nil
}

// SellerBriefs 是 SellerBrief 的批量版（按卖家 ID 索引）。
func SellerBriefs(ctx context.Context, q db.Querier, sellerIDs []int64) map[int64]sellerBrief {
	return sellerBriefs(ctx, q, sellerIDs)
}
