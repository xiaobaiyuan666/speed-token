package kyc

import (
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/tsgen"
)

// TSTypes 是实名审核的响应 DTO，生成 web/src/api/generated/kyc.ts（server/cmd/tsgen）。
func TSTypes() tsgen.File {
	return tsgen.File{
		Name: "kyc",
		Doc:  "实名审核：server/internal/kyc（admin.go、console.go、related.go、auto.go）",
		Types: []tsgen.Type{
			tsgen.Of[adminItemDTO]("AdminKycItem"),
			tsgen.Of[adminDetailDTO]("AdminKycDetail"),
			tsgen.Of[adminList]("KycPage"),
			tsgen.Of[materialDTO]("KycMaterial"),
			tsgen.Of[RelatedHit]("RelatedHit"),
			tsgen.Of[ReferenceSignal]("ReferenceSignal"),
			tsgen.Of[providerDetail]("KycVerifyDetail"),
			tsgen.Of[operatorCheck]("KycOperatorCheck"),
			tsgen.Of[kycprovider.Check]("KycCheck"),
		},
	}
}
