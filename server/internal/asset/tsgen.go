package asset

import (
	"speedtoken/server/internal/platform/tsgen"
	"speedtoken/server/internal/pricing"
)

// TSReviewTypes 是管理端挂牌管理用到的挂牌、资产 DTO，并入 web/src/api/generated/review.ts（server/cmd/tsgen）。
func TSReviewTypes() []tsgen.Type {
	return []tsgen.Type{
		tsgen.Of[ListingDTO]("ListingDTO"),
		tsgen.Of[adminListingDTO]("AdminListing"),
		tsgen.Of[lastSampleDTO]("AdminLastSample"),
		tsgen.Of[AssetDTO]("AssetDTO"),
		tsgen.Of[adminAssetDTO]("AdminAsset"),
		tsgen.Of[sellerBrief]("SellerBrief"),
		tsgen.Of[metricsDTO]("WindowMetrics"),
		tsgen.Of[reviewBrief]("ReviewBrief"),
		tsgen.Of[ProxyView]("ProxyView"),
		tsgen.Of[pricing.VersionDTO]("ListingPrice"),
	}
}
