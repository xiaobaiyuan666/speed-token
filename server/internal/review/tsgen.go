package review

import (
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/tsgen"
)

// TSTypes 是挂牌管理 / 上架审核的响应 DTO，生成 web/src/api/generated/review.ts（server/cmd/tsgen）。
func TSTypes() tsgen.File {
	return tsgen.File{
		Name: "review",
		Doc:  "挂牌管理与上架审核：server/internal/review（handlers.go、audits.go、auto_approve.go）、asset（dto.go、admin.go）",
		Types: append([]tsgen.Type{
			tsgen.Of[ReviewDTO]("ReviewItem"),
			tsgen.Of[priceRow]("ReviewPriceRow"),
			tsgen.Of[AutoRoute]("AutoRoute"),
			tsgen.Of[AuditDTO]("ListingAudit"),
			tsgen.Of[AutoSummary]("ReviewAutoSummary"),
			tsgen.Of[PausedReviewDTO]("PausedReview"),
		}, asset.TSReviewTypes()...),
	}
}
