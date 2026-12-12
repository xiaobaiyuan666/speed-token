// 本文件最初由脚本生成，之后手工维护。追加枚举时照抄任一段（类型 + 码表 + 方法 + Parse），并把码表加进文件末尾的 tables。

package enum

// 本文件给每个 SMALLINT 枚举一个具名类型和英文码（API 的 JSON 一律用英文码，不暴露数字，README「API 的 JSON 约定」）。
//
//	type listingDTO struct {
//		Status enum.ListingStatus `json:"status"` // 编码为 "listed"
//	}
//	dto.Status = enum.ListingStatus(row.Status)          // 库里读出的 int16 直接转换
//	v, err := enum.ParseListingStatus(r.URL.Query().Get("status")) // 查询参数 → int16，未知码返回 *ParseError
//
// 规则：值为 0 且 0 未定义时编码为 null；其他未定义的值编码报错（不让数字漏到前端）。解码只接受英文码或 null。

// UserStatus 是 users.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type UserStatus int16

var tUserStatus = newTable("UserStatus", []pair{{UserActive, "active"}, {UserDisabled, "disabled"}, {UserClosed, "closed"}})

func (v UserStatus) String() string                { return tUserStatus.str(int16(v)) }
func (v UserStatus) Code() string                  { return tUserStatus.code(int16(v)) }
func (v UserStatus) Valid() bool                   { return tUserStatus.valid(int16(v)) }
func (v UserStatus) MarshalJSON() ([]byte, error)  { return tUserStatus.marshalJSON(int16(v)) }
func (v *UserStatus) UnmarshalJSON(b []byte) error { return tUserStatus.unmarshalJSON(b, (*int16)(v)) }
func (v UserStatus) MarshalText() ([]byte, error)  { return tUserStatus.marshalText(int16(v)) }
func (v *UserStatus) UnmarshalText(b []byte) error { return tUserStatus.unmarshalText(b, (*int16)(v)) }

// ParseUserStatus 把英文码解析为库里的 int16；UserStatusCodes 返回全部英文码（按取值升序）。
func ParseUserStatus(code string) (int16, error) { return tUserStatus.parse(code) }
func UserStatusCodes() []string                  { return tUserStatus.codes() }

// KYCType 是 users.kyc_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type KYCType int16

var tKYCType = newTable("KYCType", []pair{{KYCNone, "none"}, {KYCIndividual, "individual"}, {KYCEnterprise, "enterprise"}})

func (v KYCType) String() string                { return tKYCType.str(int16(v)) }
func (v KYCType) Code() string                  { return tKYCType.code(int16(v)) }
func (v KYCType) Valid() bool                   { return tKYCType.valid(int16(v)) }
func (v KYCType) MarshalJSON() ([]byte, error)  { return tKYCType.marshalJSON(int16(v)) }
func (v *KYCType) UnmarshalJSON(b []byte) error { return tKYCType.unmarshalJSON(b, (*int16)(v)) }
func (v KYCType) MarshalText() ([]byte, error)  { return tKYCType.marshalText(int16(v)) }
func (v *KYCType) UnmarshalText(b []byte) error { return tKYCType.unmarshalText(b, (*int16)(v)) }

// ParseKYCType 把英文码解析为库里的 int16；KYCTypeCodes 返回全部英文码（按取值升序）。
func ParseKYCType(code string) (int16, error) { return tKYCType.parse(code) }
func KYCTypeCodes() []string                  { return tKYCType.codes() }

// StaffRole 是 staff.role（ops 运营、finance 财务、super 超管） 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type StaffRole int16

var tStaffRole = newTable("StaffRole", []pair{{RoleOperator, "ops"}, {RoleFinance, "finance"}, {RoleSuper, "super"}})

func (v StaffRole) String() string                { return tStaffRole.str(int16(v)) }
func (v StaffRole) Code() string                  { return tStaffRole.code(int16(v)) }
func (v StaffRole) Valid() bool                   { return tStaffRole.valid(int16(v)) }
func (v StaffRole) MarshalJSON() ([]byte, error)  { return tStaffRole.marshalJSON(int16(v)) }
func (v *StaffRole) UnmarshalJSON(b []byte) error { return tStaffRole.unmarshalJSON(b, (*int16)(v)) }
func (v StaffRole) MarshalText() ([]byte, error)  { return tStaffRole.marshalText(int16(v)) }
func (v *StaffRole) UnmarshalText(b []byte) error { return tStaffRole.unmarshalText(b, (*int16)(v)) }

// ParseStaffRole 把英文码解析为库里的 int16；StaffRoleCodes 返回全部英文码（按取值升序）。
func ParseStaffRole(code string) (int16, error) { return tStaffRole.parse(code) }
func StaffRoleCodes() []string                  { return tStaffRole.codes() }

// StaffStatus 是 staff.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type StaffStatus int16

var tStaffStatus = newTable("StaffStatus", []pair{{StaffActive, "active"}, {StaffDisabled, "disabled"}})

func (v StaffStatus) String() string               { return tStaffStatus.str(int16(v)) }
func (v StaffStatus) Code() string                 { return tStaffStatus.code(int16(v)) }
func (v StaffStatus) Valid() bool                  { return tStaffStatus.valid(int16(v)) }
func (v StaffStatus) MarshalJSON() ([]byte, error) { return tStaffStatus.marshalJSON(int16(v)) }
func (v *StaffStatus) UnmarshalJSON(b []byte) error {
	return tStaffStatus.unmarshalJSON(b, (*int16)(v))
}
func (v StaffStatus) MarshalText() ([]byte, error) { return tStaffStatus.marshalText(int16(v)) }
func (v *StaffStatus) UnmarshalText(b []byte) error {
	return tStaffStatus.unmarshalText(b, (*int16)(v))
}

// ParseStaffStatus 把英文码解析为库里的 int16；StaffStatusCodes 返回全部英文码（按取值升序）。
func ParseStaffStatus(code string) (int16, error) { return tStaffStatus.parse(code) }
func StaffStatusCodes() []string                  { return tStaffStatus.codes() }

// IdentityKind 是 identity_verifications.kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type IdentityKind int16

var tIdentityKind = newTable("IdentityKind", []pair{{IdentityIndividual, "individual"}, {IdentityEnterprise, "enterprise"}})

func (v IdentityKind) String() string               { return tIdentityKind.str(int16(v)) }
func (v IdentityKind) Code() string                 { return tIdentityKind.code(int16(v)) }
func (v IdentityKind) Valid() bool                  { return tIdentityKind.valid(int16(v)) }
func (v IdentityKind) MarshalJSON() ([]byte, error) { return tIdentityKind.marshalJSON(int16(v)) }
func (v *IdentityKind) UnmarshalJSON(b []byte) error {
	return tIdentityKind.unmarshalJSON(b, (*int16)(v))
}
func (v IdentityKind) MarshalText() ([]byte, error) { return tIdentityKind.marshalText(int16(v)) }
func (v *IdentityKind) UnmarshalText(b []byte) error {
	return tIdentityKind.unmarshalText(b, (*int16)(v))
}

// ParseIdentityKind 把英文码解析为库里的 int16；IdentityKindCodes 返回全部英文码（按取值升序）。
func ParseIdentityKind(code string) (int16, error) { return tIdentityKind.parse(code) }
func IdentityKindCodes() []string                  { return tIdentityKind.codes() }

// ProviderResult 是 identity_verifications.provider_result 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ProviderResult int16

var tProviderResult = newTable("ProviderResult", []pair{{ProviderNotCalled, "not_called"}, {ProviderPassed, "passed"}, {ProviderFailed, "failed"}})

func (v ProviderResult) String() string               { return tProviderResult.str(int16(v)) }
func (v ProviderResult) Code() string                 { return tProviderResult.code(int16(v)) }
func (v ProviderResult) Valid() bool                  { return tProviderResult.valid(int16(v)) }
func (v ProviderResult) MarshalJSON() ([]byte, error) { return tProviderResult.marshalJSON(int16(v)) }
func (v *ProviderResult) UnmarshalJSON(b []byte) error {
	return tProviderResult.unmarshalJSON(b, (*int16)(v))
}
func (v ProviderResult) MarshalText() ([]byte, error) { return tProviderResult.marshalText(int16(v)) }
func (v *ProviderResult) UnmarshalText(b []byte) error {
	return tProviderResult.unmarshalText(b, (*int16)(v))
}

// ParseProviderResult 把英文码解析为库里的 int16；ProviderResultCodes 返回全部英文码（按取值升序）。
func ParseProviderResult(code string) (int16, error) { return tProviderResult.parse(code) }
func ProviderResultCodes() []string                  { return tProviderResult.codes() }

// KYCStatus 是 identity_verifications.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type KYCStatus int16

var tKYCStatus = newTable("KYCStatus", []pair{{KYCPending, "pending"}, {KYCNeedMore, "need_more"}, {KYCApproved, "approved"}, {KYCRejected, "rejected"}, {KYCExpired, "expired"}})

func (v KYCStatus) String() string                { return tKYCStatus.str(int16(v)) }
func (v KYCStatus) Code() string                  { return tKYCStatus.code(int16(v)) }
func (v KYCStatus) Valid() bool                   { return tKYCStatus.valid(int16(v)) }
func (v KYCStatus) MarshalJSON() ([]byte, error)  { return tKYCStatus.marshalJSON(int16(v)) }
func (v *KYCStatus) UnmarshalJSON(b []byte) error { return tKYCStatus.unmarshalJSON(b, (*int16)(v)) }
func (v KYCStatus) MarshalText() ([]byte, error)  { return tKYCStatus.marshalText(int16(v)) }
func (v *KYCStatus) UnmarshalText(b []byte) error { return tKYCStatus.unmarshalText(b, (*int16)(v)) }

// ParseKYCStatus 把英文码解析为库里的 int16；KYCStatusCodes 返回全部英文码（按取值升序）。
func ParseKYCStatus(code string) (int16, error) { return tKYCStatus.parse(code) }
func KYCStatusCodes() []string                  { return tKYCStatus.codes() }

// SellerStatus 是 seller_profiles.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SellerStatus int16

var tSellerStatus = newTable("SellerStatus", []pair{{SellerNone, "none"}, {SellerReviewing, "reviewing"}, {SellerApproved, "approved"}, {SellerRejected, "rejected"}, {SellerFrozen, "frozen"}, {SellerExiting, "exiting"}, {SellerExited, "exited"}})

func (v SellerStatus) String() string               { return tSellerStatus.str(int16(v)) }
func (v SellerStatus) Code() string                 { return tSellerStatus.code(int16(v)) }
func (v SellerStatus) Valid() bool                  { return tSellerStatus.valid(int16(v)) }
func (v SellerStatus) MarshalJSON() ([]byte, error) { return tSellerStatus.marshalJSON(int16(v)) }
func (v *SellerStatus) UnmarshalJSON(b []byte) error {
	return tSellerStatus.unmarshalJSON(b, (*int16)(v))
}
func (v SellerStatus) MarshalText() ([]byte, error) { return tSellerStatus.marshalText(int16(v)) }
func (v *SellerStatus) UnmarshalText(b []byte) error {
	return tSellerStatus.unmarshalText(b, (*int16)(v))
}

// ParseSellerStatus 把英文码解析为库里的 int16；SellerStatusCodes 返回全部英文码（按取值升序）。
func ParseSellerStatus(code string) (int16, error) { return tSellerStatus.parse(code) }
func SellerStatusCodes() []string                  { return tSellerStatus.codes() }

// PayoutAccountKind 是 payout_accounts.account_kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PayoutAccountKind int16

var tPayoutAccountKind = newTable("PayoutAccountKind", []pair{{AccountCorporate, "corporate"}, {AccountPersonal, "personal"}})

func (v PayoutAccountKind) String() string { return tPayoutAccountKind.str(int16(v)) }
func (v PayoutAccountKind) Code() string   { return tPayoutAccountKind.code(int16(v)) }
func (v PayoutAccountKind) Valid() bool    { return tPayoutAccountKind.valid(int16(v)) }
func (v PayoutAccountKind) MarshalJSON() ([]byte, error) {
	return tPayoutAccountKind.marshalJSON(int16(v))
}
func (v *PayoutAccountKind) UnmarshalJSON(b []byte) error {
	return tPayoutAccountKind.unmarshalJSON(b, (*int16)(v))
}
func (v PayoutAccountKind) MarshalText() ([]byte, error) {
	return tPayoutAccountKind.marshalText(int16(v))
}
func (v *PayoutAccountKind) UnmarshalText(b []byte) error {
	return tPayoutAccountKind.unmarshalText(b, (*int16)(v))
}

// ParsePayoutAccountKind 把英文码解析为库里的 int16；PayoutAccountKindCodes 返回全部英文码（按取值升序）。
func ParsePayoutAccountKind(code string) (int16, error) { return tPayoutAccountKind.parse(code) }
func PayoutAccountKindCodes() []string                  { return tPayoutAccountKind.codes() }

// PayoutAccountStatus 是 payout_accounts.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PayoutAccountStatus int16

var tPayoutAccountStatus = newTable("PayoutAccountStatus", []pair{{PayoutPending, "pending"}, {PayoutVerified, "verified"}, {PayoutFailed, "failed"}, {PayoutDisabled, "disabled"}})

func (v PayoutAccountStatus) String() string { return tPayoutAccountStatus.str(int16(v)) }
func (v PayoutAccountStatus) Code() string   { return tPayoutAccountStatus.code(int16(v)) }
func (v PayoutAccountStatus) Valid() bool    { return tPayoutAccountStatus.valid(int16(v)) }
func (v PayoutAccountStatus) MarshalJSON() ([]byte, error) {
	return tPayoutAccountStatus.marshalJSON(int16(v))
}
func (v *PayoutAccountStatus) UnmarshalJSON(b []byte) error {
	return tPayoutAccountStatus.unmarshalJSON(b, (*int16)(v))
}
func (v PayoutAccountStatus) MarshalText() ([]byte, error) {
	return tPayoutAccountStatus.marshalText(int16(v))
}
func (v *PayoutAccountStatus) UnmarshalText(b []byte) error {
	return tPayoutAccountStatus.unmarshalText(b, (*int16)(v))
}

// ParsePayoutAccountStatus 把英文码解析为库里的 int16；PayoutAccountStatusCodes 返回全部英文码（按取值升序）。
func ParsePayoutAccountStatus(code string) (int16, error) { return tPayoutAccountStatus.parse(code) }
func PayoutAccountStatusCodes() []string                  { return tPayoutAccountStatus.codes() }

// AgreementKind 是 agreements.kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type AgreementKind int16

var tAgreementKind = newTable("AgreementKind", []pair{{AgreementUserService, "user_service"}, {AgreementSeller, "seller"}, {AgreementPrivacy, "privacy"}, {AgreementPlatformProcurement, "platform_procurement"}})

func (v AgreementKind) String() string               { return tAgreementKind.str(int16(v)) }
func (v AgreementKind) Code() string                 { return tAgreementKind.code(int16(v)) }
func (v AgreementKind) Valid() bool                  { return tAgreementKind.valid(int16(v)) }
func (v AgreementKind) MarshalJSON() ([]byte, error) { return tAgreementKind.marshalJSON(int16(v)) }
func (v *AgreementKind) UnmarshalJSON(b []byte) error {
	return tAgreementKind.unmarshalJSON(b, (*int16)(v))
}
func (v AgreementKind) MarshalText() ([]byte, error) { return tAgreementKind.marshalText(int16(v)) }
func (v *AgreementKind) UnmarshalText(b []byte) error {
	return tAgreementKind.unmarshalText(b, (*int16)(v))
}

// ParseAgreementKind 把英文码解析为库里的 int16；AgreementKindCodes 返回全部英文码（按取值升序）。
func ParseAgreementKind(code string) (int16, error) { return tAgreementKind.parse(code) }
func AgreementKindCodes() []string                  { return tAgreementKind.codes() }

// SignalKind 是 identity_signals.kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SignalKind int16

var tSignalKind = newTable("SignalKind", []pair{{SignalDevice, "device"}, {SignalLoginIP, "login_ip"}, {SignalPayAccount, "pay_account"}, {SignalUpstreamHost, "upstream_host"}, {SignalCallIP, "call_ip"}, {SignalIPPrefix, "ip_prefix"}, {SignalUA, "user_agent"}, {SignalPhone, "phone"}})

func (v SignalKind) String() string                { return tSignalKind.str(int16(v)) }
func (v SignalKind) Code() string                  { return tSignalKind.code(int16(v)) }
func (v SignalKind) Valid() bool                   { return tSignalKind.valid(int16(v)) }
func (v SignalKind) MarshalJSON() ([]byte, error)  { return tSignalKind.marshalJSON(int16(v)) }
func (v *SignalKind) UnmarshalJSON(b []byte) error { return tSignalKind.unmarshalJSON(b, (*int16)(v)) }
func (v SignalKind) MarshalText() ([]byte, error)  { return tSignalKind.marshalText(int16(v)) }
func (v *SignalKind) UnmarshalText(b []byte) error { return tSignalKind.unmarshalText(b, (*int16)(v)) }

// ParseSignalKind 把英文码解析为库里的 int16；SignalKindCodes 返回全部英文码（按取值升序）。
func ParseSignalKind(code string) (int16, error) { return tSignalKind.parse(code) }
func SignalKindCodes() []string                  { return tSignalKind.codes() }

// Origin 是 models_catalog.origin 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type Origin int16

var tOrigin = newTable("Origin", []pair{{OriginDomestic, "domestic"}, {OriginOverseas, "overseas"}})

func (v Origin) String() string                { return tOrigin.str(int16(v)) }
func (v Origin) Code() string                  { return tOrigin.code(int16(v)) }
func (v Origin) Valid() bool                   { return tOrigin.valid(int16(v)) }
func (v Origin) MarshalJSON() ([]byte, error)  { return tOrigin.marshalJSON(int16(v)) }
func (v *Origin) UnmarshalJSON(b []byte) error { return tOrigin.unmarshalJSON(b, (*int16)(v)) }
func (v Origin) MarshalText() ([]byte, error)  { return tOrigin.marshalText(int16(v)) }
func (v *Origin) UnmarshalText(b []byte) error { return tOrigin.unmarshalText(b, (*int16)(v)) }

// ParseOrigin 把英文码解析为库里的 int16；OriginCodes 返回全部英文码（按取值升序）。
func ParseOrigin(code string) (int16, error) { return tOrigin.parse(code) }
func OriginCodes() []string                  { return tOrigin.codes() }

// CountMethod 是 count_method 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type CountMethod int16

var tCountMethod = newTable("CountMethod", []pair{{CountTokenizer, "tokenizer"}, {CountRatio, "ratio"}})

func (v CountMethod) String() string               { return tCountMethod.str(int16(v)) }
func (v CountMethod) Code() string                 { return tCountMethod.code(int16(v)) }
func (v CountMethod) Valid() bool                  { return tCountMethod.valid(int16(v)) }
func (v CountMethod) MarshalJSON() ([]byte, error) { return tCountMethod.marshalJSON(int16(v)) }
func (v *CountMethod) UnmarshalJSON(b []byte) error {
	return tCountMethod.unmarshalJSON(b, (*int16)(v))
}
func (v CountMethod) MarshalText() ([]byte, error) { return tCountMethod.marshalText(int16(v)) }
func (v *CountMethod) UnmarshalText(b []byte) error {
	return tCountMethod.unmarshalText(b, (*int16)(v))
}

// ParseCountMethod 把英文码解析为库里的 int16；CountMethodCodes 返回全部英文码（按取值升序）。
func ParseCountMethod(code string) (int16, error) { return tCountMethod.parse(code) }
func CountMethodCodes() []string                  { return tCountMethod.codes() }

// CatalogStatus 是 models_catalog.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type CatalogStatus int16

var tCatalogStatus = newTable("CatalogStatus", []pair{{CatalogEnabled, "enabled"}, {CatalogDisabled, "disabled"}})

func (v CatalogStatus) String() string               { return tCatalogStatus.str(int16(v)) }
func (v CatalogStatus) Code() string                 { return tCatalogStatus.code(int16(v)) }
func (v CatalogStatus) Valid() bool                  { return tCatalogStatus.valid(int16(v)) }
func (v CatalogStatus) MarshalJSON() ([]byte, error) { return tCatalogStatus.marshalJSON(int16(v)) }
func (v *CatalogStatus) UnmarshalJSON(b []byte) error {
	return tCatalogStatus.unmarshalJSON(b, (*int16)(v))
}
func (v CatalogStatus) MarshalText() ([]byte, error) { return tCatalogStatus.marshalText(int16(v)) }
func (v *CatalogStatus) UnmarshalText(b []byte) error {
	return tCatalogStatus.unmarshalText(b, (*int16)(v))
}

// ParseCatalogStatus 把英文码解析为库里的 int16；CatalogStatusCodes 返回全部英文码（按取值升序）。
func ParseCatalogStatus(code string) (int16, error) { return tCatalogStatus.parse(code) }
func CatalogStatusCodes() []string                  { return tCatalogStatus.codes() }

// Protocol 是 protocol 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type Protocol int16

var tProtocol = newTable("Protocol", []pair{{ProtocolOpenAI, "openai"}, {ProtocolAnthropic, "anthropic"}})

func (v Protocol) String() string                { return tProtocol.str(int16(v)) }
func (v Protocol) Code() string                  { return tProtocol.code(int16(v)) }
func (v Protocol) Valid() bool                   { return tProtocol.valid(int16(v)) }
func (v Protocol) MarshalJSON() ([]byte, error)  { return tProtocol.marshalJSON(int16(v)) }
func (v *Protocol) UnmarshalJSON(b []byte) error { return tProtocol.unmarshalJSON(b, (*int16)(v)) }
func (v Protocol) MarshalText() ([]byte, error)  { return tProtocol.marshalText(int16(v)) }
func (v *Protocol) UnmarshalText(b []byte) error { return tProtocol.unmarshalText(b, (*int16)(v)) }

// ParseProtocol 把英文码解析为库里的 int16；ProtocolCodes 返回全部英文码（按取值升序）。
func ParseProtocol(code string) (int16, error) { return tProtocol.parse(code) }
func ProtocolCodes() []string                  { return tProtocol.codes() }

// EndpointStatus 是 official_endpoints.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type EndpointStatus int16

var tEndpointStatus = newTable("EndpointStatus", []pair{{EndpointPendingReview, "pending_review"}, {EndpointEnabled, "enabled"}, {EndpointDisabled, "disabled"}})

func (v EndpointStatus) String() string               { return tEndpointStatus.str(int16(v)) }
func (v EndpointStatus) Code() string                 { return tEndpointStatus.code(int16(v)) }
func (v EndpointStatus) Valid() bool                  { return tEndpointStatus.valid(int16(v)) }
func (v EndpointStatus) MarshalJSON() ([]byte, error) { return tEndpointStatus.marshalJSON(int16(v)) }
func (v *EndpointStatus) UnmarshalJSON(b []byte) error {
	return tEndpointStatus.unmarshalJSON(b, (*int16)(v))
}
func (v EndpointStatus) MarshalText() ([]byte, error) { return tEndpointStatus.marshalText(int16(v)) }
func (v *EndpointStatus) UnmarshalText(b []byte) error {
	return tEndpointStatus.unmarshalText(b, (*int16)(v))
}

// ParseEndpointStatus 把英文码解析为库里的 int16；EndpointStatusCodes 返回全部英文码（按取值升序）。
func ParseEndpointStatus(code string) (int16, error) { return tEndpointStatus.parse(code) }
func EndpointStatusCodes() []string                  { return tEndpointStatus.codes() }

// AssetType 是 assets.type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type AssetType int16

var tAssetType = newTable("AssetType", []pair{{AssetLLMChannel, "llm_channel"}, {AssetBizAPI, "biz_api"}, {AssetMCPServer, "mcp_server"}})

func (v AssetType) String() string                { return tAssetType.str(int16(v)) }
func (v AssetType) Code() string                  { return tAssetType.code(int16(v)) }
func (v AssetType) Valid() bool                   { return tAssetType.valid(int16(v)) }
func (v AssetType) MarshalJSON() ([]byte, error)  { return tAssetType.marshalJSON(int16(v)) }
func (v *AssetType) UnmarshalJSON(b []byte) error { return tAssetType.unmarshalJSON(b, (*int16)(v)) }
func (v AssetType) MarshalText() ([]byte, error)  { return tAssetType.marshalText(int16(v)) }
func (v *AssetType) UnmarshalText(b []byte) error { return tAssetType.unmarshalText(b, (*int16)(v)) }

// ParseAssetType 把英文码解析为库里的 int16；AssetTypeCodes 返回全部英文码（按取值升序）。
func ParseAssetType(code string) (int16, error) { return tAssetType.parse(code) }
func AssetTypeCodes() []string                  { return tAssetType.codes() }

// SourceTag 是 source_tag 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SourceTag int16

var tSourceTag = newTable("SourceTag", []pair{{SourceOfficial, "official"}, {SourceRelay, "relay"}})

func (v SourceTag) String() string                { return tSourceTag.str(int16(v)) }
func (v SourceTag) Code() string                  { return tSourceTag.code(int16(v)) }
func (v SourceTag) Valid() bool                   { return tSourceTag.valid(int16(v)) }
func (v SourceTag) MarshalJSON() ([]byte, error)  { return tSourceTag.marshalJSON(int16(v)) }
func (v *SourceTag) UnmarshalJSON(b []byte) error { return tSourceTag.unmarshalJSON(b, (*int16)(v)) }
func (v SourceTag) MarshalText() ([]byte, error)  { return tSourceTag.marshalText(int16(v)) }
func (v *SourceTag) UnmarshalText(b []byte) error { return tSourceTag.unmarshalText(b, (*int16)(v)) }

// ParseSourceTag 把英文码解析为库里的 int16；SourceTagCodes 返回全部英文码（按取值升序）。
func ParseSourceTag(code string) (int16, error) { return tSourceTag.parse(code) }
func SourceTagCodes() []string                  { return tSourceTag.codes() }

// ListingStatus 是 listings.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ListingStatus int16

var tListingStatus = newTable("ListingStatus", []pair{{ListingDraft, "draft"}, {ListingVerifying, "verifying"}, {ListingPendingReview, "pending_review"}, {ListingListed, "listed"}, {ListingRejected, "rejected"}, {ListingPaused, "paused"}, {ListingDelisted, "delisted"}})

func (v ListingStatus) String() string               { return tListingStatus.str(int16(v)) }
func (v ListingStatus) Code() string                 { return tListingStatus.code(int16(v)) }
func (v ListingStatus) Valid() bool                  { return tListingStatus.valid(int16(v)) }
func (v ListingStatus) MarshalJSON() ([]byte, error) { return tListingStatus.marshalJSON(int16(v)) }
func (v *ListingStatus) UnmarshalJSON(b []byte) error {
	return tListingStatus.unmarshalJSON(b, (*int16)(v))
}
func (v ListingStatus) MarshalText() ([]byte, error) { return tListingStatus.marshalText(int16(v)) }
func (v *ListingStatus) UnmarshalText(b []byte) error {
	return tListingStatus.unmarshalText(b, (*int16)(v))
}

// ParseListingStatus 把英文码解析为库里的 int16；ListingStatusCodes 返回全部英文码（按取值升序）。
func ParseListingStatus(code string) (int16, error) { return tListingStatus.parse(code) }
func ListingStatusCodes() []string                  { return tListingStatus.codes() }

// PausedBy 是 listings.paused_by 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PausedBy int16

var tPausedBy = newTable("PausedBy", []pair{{PausedBySeller, "seller"}, {PausedByOperator, "operator"}, {PausedByRisk, "risk"}, {PausedBySystem, "system"}})

func (v PausedBy) String() string                { return tPausedBy.str(int16(v)) }
func (v PausedBy) Code() string                  { return tPausedBy.code(int16(v)) }
func (v PausedBy) Valid() bool                   { return tPausedBy.valid(int16(v)) }
func (v PausedBy) MarshalJSON() ([]byte, error)  { return tPausedBy.marshalJSON(int16(v)) }
func (v *PausedBy) UnmarshalJSON(b []byte) error { return tPausedBy.unmarshalJSON(b, (*int16)(v)) }
func (v PausedBy) MarshalText() ([]byte, error)  { return tPausedBy.marshalText(int16(v)) }
func (v *PausedBy) UnmarshalText(b []byte) error { return tPausedBy.unmarshalText(b, (*int16)(v)) }

// ParsePausedBy 把英文码解析为库里的 int16；PausedByCodes 返回全部英文码（按取值升序）。
func ParsePausedBy(code string) (int16, error) { return tPausedBy.parse(code) }
func PausedByCodes() []string                  { return tPausedBy.codes() }

// VerifyStatus 是 listings.verify_status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type VerifyStatus int16

var tVerifyStatus = newTable("VerifyStatus", []pair{{VerifyNone, "none"}, {VerifyVerified, "verified"}, {VerifyRechecking, "rechecking"}, {VerifySuspended, "suspended"}})

func (v VerifyStatus) String() string               { return tVerifyStatus.str(int16(v)) }
func (v VerifyStatus) Code() string                 { return tVerifyStatus.code(int16(v)) }
func (v VerifyStatus) Valid() bool                  { return tVerifyStatus.valid(int16(v)) }
func (v VerifyStatus) MarshalJSON() ([]byte, error) { return tVerifyStatus.marshalJSON(int16(v)) }
func (v *VerifyStatus) UnmarshalJSON(b []byte) error {
	return tVerifyStatus.unmarshalJSON(b, (*int16)(v))
}
func (v VerifyStatus) MarshalText() ([]byte, error) { return tVerifyStatus.marshalText(int16(v)) }
func (v *VerifyStatus) UnmarshalText(b []byte) error {
	return tVerifyStatus.unmarshalText(b, (*int16)(v))
}

// ParseVerifyStatus 把英文码解析为库里的 int16；VerifyStatusCodes 返回全部英文码（按取值升序）。
func ParseVerifyStatus(code string) (int16, error) { return tVerifyStatus.parse(code) }
func VerifyStatusCodes() []string                  { return tVerifyStatus.codes() }

// EngineState 是 listings.engine_state 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type EngineState int16

var tEngineState = newTable("EngineState", []pair{{EngineNotSynced, "not_synced"}, {EngineBlocked, "blocked"}, {EngineActive, "active"}, {EngineSyncFailed, "sync_failed"}})

func (v EngineState) String() string               { return tEngineState.str(int16(v)) }
func (v EngineState) Code() string                 { return tEngineState.code(int16(v)) }
func (v EngineState) Valid() bool                  { return tEngineState.valid(int16(v)) }
func (v EngineState) MarshalJSON() ([]byte, error) { return tEngineState.marshalJSON(int16(v)) }
func (v *EngineState) UnmarshalJSON(b []byte) error {
	return tEngineState.unmarshalJSON(b, (*int16)(v))
}
func (v EngineState) MarshalText() ([]byte, error) { return tEngineState.marshalText(int16(v)) }
func (v *EngineState) UnmarshalText(b []byte) error {
	return tEngineState.unmarshalText(b, (*int16)(v))
}

// ParseEngineState 把英文码解析为库里的 int16；EngineStateCodes 返回全部英文码（按取值升序）。
func ParseEngineState(code string) (int16, error) { return tEngineState.parse(code) }
func EngineStateCodes() []string                  { return tEngineState.codes() }

// RouteTier 是 listings.route_tier 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RouteTier int16

var tRouteTier = newTable("RouteTier", []pair{{TierNormal, "normal"}, {TierFallback, "fallback"}})

func (v RouteTier) String() string                { return tRouteTier.str(int16(v)) }
func (v RouteTier) Code() string                  { return tRouteTier.code(int16(v)) }
func (v RouteTier) Valid() bool                   { return tRouteTier.valid(int16(v)) }
func (v RouteTier) MarshalJSON() ([]byte, error)  { return tRouteTier.marshalJSON(int16(v)) }
func (v *RouteTier) UnmarshalJSON(b []byte) error { return tRouteTier.unmarshalJSON(b, (*int16)(v)) }
func (v RouteTier) MarshalText() ([]byte, error)  { return tRouteTier.marshalText(int16(v)) }
func (v *RouteTier) UnmarshalText(b []byte) error { return tRouteTier.unmarshalText(b, (*int16)(v)) }

// ParseRouteTier 把英文码解析为库里的 int16；RouteTierCodes 返回全部英文码（按取值升序）。
func ParseRouteTier(code string) (int16, error) { return tRouteTier.parse(code) }
func RouteTierCodes() []string                  { return tRouteTier.codes() }

// ReviewType 是 listing_reviews.type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ReviewType int16

var tReviewType = newTable("ReviewType", []pair{{ReviewNew, "new"}, {ReviewConfigChange, "config_change"}, {ReviewKeyChange, "key_change"}, {ReviewAddressChange, "address_change"}, {ReviewProxyChange, "proxy_change"}})

func (v ReviewType) String() string                { return tReviewType.str(int16(v)) }
func (v ReviewType) Code() string                  { return tReviewType.code(int16(v)) }
func (v ReviewType) Valid() bool                   { return tReviewType.valid(int16(v)) }
func (v ReviewType) MarshalJSON() ([]byte, error)  { return tReviewType.marshalJSON(int16(v)) }
func (v *ReviewType) UnmarshalJSON(b []byte) error { return tReviewType.unmarshalJSON(b, (*int16)(v)) }
func (v ReviewType) MarshalText() ([]byte, error)  { return tReviewType.marshalText(int16(v)) }
func (v *ReviewType) UnmarshalText(b []byte) error { return tReviewType.unmarshalText(b, (*int16)(v)) }

// ParseReviewType 把英文码解析为库里的 int16；ReviewTypeCodes 返回全部英文码（按取值升序）。
func ParseReviewType(code string) (int16, error) { return tReviewType.parse(code) }
func ReviewTypeCodes() []string                  { return tReviewType.codes() }

// ReviewStatus 是 listing_reviews.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ReviewStatus int16

var tReviewStatus = newTable("ReviewStatus", []pair{{ReviewAwaitVerify, "await_verify"}, {ReviewPending, "pending"}, {ReviewNeedMore, "need_more"}, {ReviewApproved, "approved"}, {ReviewRejected, "rejected"}, {ReviewWithdrawn, "withdrawn"}})

func (v ReviewStatus) String() string               { return tReviewStatus.str(int16(v)) }
func (v ReviewStatus) Code() string                 { return tReviewStatus.code(int16(v)) }
func (v ReviewStatus) Valid() bool                  { return tReviewStatus.valid(int16(v)) }
func (v ReviewStatus) MarshalJSON() ([]byte, error) { return tReviewStatus.marshalJSON(int16(v)) }
func (v *ReviewStatus) UnmarshalJSON(b []byte) error {
	return tReviewStatus.unmarshalJSON(b, (*int16)(v))
}
func (v ReviewStatus) MarshalText() ([]byte, error) { return tReviewStatus.marshalText(int16(v)) }
func (v *ReviewStatus) UnmarshalText(b []byte) error {
	return tReviewStatus.unmarshalText(b, (*int16)(v))
}

// ParseReviewStatus 把英文码解析为库里的 int16；ReviewStatusCodes 返回全部英文码（按取值升序）。
func ParseReviewStatus(code string) (int16, error) { return tReviewStatus.parse(code) }
func ReviewStatusCodes() []string                  { return tReviewStatus.codes() }

// VerifyTrigger 是 verification_reports.trigger 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type VerifyTrigger int16

var tVerifyTrigger = newTable("VerifyTrigger", []pair{{TriggerListing, "listing"}, {TriggerSample, "sample"}, {TriggerManual, "manual"}, {TriggerDispute, "dispute"}, {TriggerChange, "change"}})

func (v VerifyTrigger) String() string               { return tVerifyTrigger.str(int16(v)) }
func (v VerifyTrigger) Code() string                 { return tVerifyTrigger.code(int16(v)) }
func (v VerifyTrigger) Valid() bool                  { return tVerifyTrigger.valid(int16(v)) }
func (v VerifyTrigger) MarshalJSON() ([]byte, error) { return tVerifyTrigger.marshalJSON(int16(v)) }
func (v *VerifyTrigger) UnmarshalJSON(b []byte) error {
	return tVerifyTrigger.unmarshalJSON(b, (*int16)(v))
}
func (v VerifyTrigger) MarshalText() ([]byte, error) { return tVerifyTrigger.marshalText(int16(v)) }
func (v *VerifyTrigger) UnmarshalText(b []byte) error {
	return tVerifyTrigger.unmarshalText(b, (*int16)(v))
}

// ParseVerifyTrigger 把英文码解析为库里的 int16；VerifyTriggerCodes 返回全部英文码（按取值升序）。
func ParseVerifyTrigger(code string) (int16, error) { return tVerifyTrigger.parse(code) }
func VerifyTriggerCodes() []string                  { return tVerifyTrigger.codes() }

// Verdict 是 verification_reports.verdict（验真结论） 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type Verdict int16

var tVerdict = newTable("Verdict", []pair{{VerdictPass, "pass"}, {VerdictFail, "fail"}, {VerdictGray, "gray"}})

func (v Verdict) String() string                { return tVerdict.str(int16(v)) }
func (v Verdict) Code() string                  { return tVerdict.code(int16(v)) }
func (v Verdict) Valid() bool                   { return tVerdict.valid(int16(v)) }
func (v Verdict) MarshalJSON() ([]byte, error)  { return tVerdict.marshalJSON(int16(v)) }
func (v *Verdict) UnmarshalJSON(b []byte) error { return tVerdict.unmarshalJSON(b, (*int16)(v)) }
func (v Verdict) MarshalText() ([]byte, error)  { return tVerdict.marshalText(int16(v)) }
func (v *Verdict) UnmarshalText(b []byte) error { return tVerdict.unmarshalText(b, (*int16)(v)) }

// ParseVerdict 把英文码解析为库里的 int16；VerdictCodes 返回全部英文码（按取值升序）。
func ParseVerdict(code string) (int16, error) { return tVerdict.parse(code) }
func VerdictCodes() []string                  { return tVerdict.codes() }

// QuestionKind 是 verification_questions.kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type QuestionKind int16

var tQuestionKind = newTable("QuestionKind", []pair{{QuestionTokenizer, "tokenizer"}, {QuestionCapability, "capability"}, {QuestionSet, "question_set"}, {QuestionMeter, "meter"}})

func (v QuestionKind) String() string               { return tQuestionKind.str(int16(v)) }
func (v QuestionKind) Code() string                 { return tQuestionKind.code(int16(v)) }
func (v QuestionKind) Valid() bool                  { return tQuestionKind.valid(int16(v)) }
func (v QuestionKind) MarshalJSON() ([]byte, error) { return tQuestionKind.marshalJSON(int16(v)) }
func (v *QuestionKind) UnmarshalJSON(b []byte) error {
	return tQuestionKind.unmarshalJSON(b, (*int16)(v))
}
func (v QuestionKind) MarshalText() ([]byte, error) { return tQuestionKind.marshalText(int16(v)) }
func (v *QuestionKind) UnmarshalText(b []byte) error {
	return tQuestionKind.unmarshalText(b, (*int16)(v))
}

// ParseQuestionKind 把英文码解析为库里的 int16；QuestionKindCodes 返回全部英文码（按取值升序）。
func ParseQuestionKind(code string) (int16, error) { return tQuestionKind.parse(code) }
func QuestionKindCodes() []string                  { return tQuestionKind.codes() }

// TimeWindow 是 listing_metrics.time_window 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type TimeWindow int16

var tTimeWindow = newTable("TimeWindow", []pair{{Window5m, "5m"}, {Window1h, "1h"}, {Window24h, "24h"}, {Window7d, "7d"}, {Window30d, "30d"}})

func (v TimeWindow) String() string                { return tTimeWindow.str(int16(v)) }
func (v TimeWindow) Code() string                  { return tTimeWindow.code(int16(v)) }
func (v TimeWindow) Valid() bool                   { return tTimeWindow.valid(int16(v)) }
func (v TimeWindow) MarshalJSON() ([]byte, error)  { return tTimeWindow.marshalJSON(int16(v)) }
func (v *TimeWindow) UnmarshalJSON(b []byte) error { return tTimeWindow.unmarshalJSON(b, (*int16)(v)) }
func (v TimeWindow) MarshalText() ([]byte, error)  { return tTimeWindow.marshalText(int16(v)) }
func (v *TimeWindow) UnmarshalText(b []byte) error { return tTimeWindow.unmarshalText(b, (*int16)(v)) }

// ParseTimeWindow 把英文码解析为库里的 int16；TimeWindowCodes 返回全部英文码（按取值升序）。
func ParseTimeWindow(code string) (int16, error) { return tTimeWindow.parse(code) }
func TimeWindowCodes() []string                  { return tTimeWindow.codes() }

// BlockScope 是 gateway_blocklist.scope 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type BlockScope int16

var tBlockScope = newTable("BlockScope", []pair{{BlockListing, "listing"}, {BlockUser, "user"}, {BlockKey, "key"}})

func (v BlockScope) String() string                { return tBlockScope.str(int16(v)) }
func (v BlockScope) Code() string                  { return tBlockScope.code(int16(v)) }
func (v BlockScope) Valid() bool                   { return tBlockScope.valid(int16(v)) }
func (v BlockScope) MarshalJSON() ([]byte, error)  { return tBlockScope.marshalJSON(int16(v)) }
func (v *BlockScope) UnmarshalJSON(b []byte) error { return tBlockScope.unmarshalJSON(b, (*int16)(v)) }
func (v BlockScope) MarshalText() ([]byte, error)  { return tBlockScope.marshalText(int16(v)) }
func (v *BlockScope) UnmarshalText(b []byte) error { return tBlockScope.unmarshalText(b, (*int16)(v)) }

// ParseBlockScope 把英文码解析为库里的 int16；BlockScopeCodes 返回全部英文码（按取值升序）。
func ParseBlockScope(code string) (int16, error) { return tBlockScope.parse(code) }
func BlockScopeCodes() []string                  { return tBlockScope.codes() }

// RouteSource 是 route_source 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RouteSource int16

var tRouteSource = newTable("RouteSource", []pair{{RouteAny, "any"}, {RouteOfficialOnly, "official_only"}})

func (v RouteSource) String() string               { return tRouteSource.str(int16(v)) }
func (v RouteSource) Code() string                 { return tRouteSource.code(int16(v)) }
func (v RouteSource) Valid() bool                  { return tRouteSource.valid(int16(v)) }
func (v RouteSource) MarshalJSON() ([]byte, error) { return tRouteSource.marshalJSON(int16(v)) }
func (v *RouteSource) UnmarshalJSON(b []byte) error {
	return tRouteSource.unmarshalJSON(b, (*int16)(v))
}
func (v RouteSource) MarshalText() ([]byte, error) { return tRouteSource.marshalText(int16(v)) }
func (v *RouteSource) UnmarshalText(b []byte) error {
	return tRouteSource.unmarshalText(b, (*int16)(v))
}

// ParseRouteSource 把英文码解析为库里的 int16；RouteSourceCodes 返回全部英文码（按取值升序）。
func ParseRouteSource(code string) (int16, error) { return tRouteSource.parse(code) }
func RouteSourceCodes() []string                  { return tRouteSource.codes() }

// KeyStatus 是 api_keys.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type KeyStatus int16

var tKeyStatus = newTable("KeyStatus", []pair{{KeyEnabled, "enabled"}, {KeyDisabled, "disabled"}, {KeyDeleted, "deleted"}})

func (v KeyStatus) String() string                { return tKeyStatus.str(int16(v)) }
func (v KeyStatus) Code() string                  { return tKeyStatus.code(int16(v)) }
func (v KeyStatus) Valid() bool                   { return tKeyStatus.valid(int16(v)) }
func (v KeyStatus) MarshalJSON() ([]byte, error)  { return tKeyStatus.marshalJSON(int16(v)) }
func (v *KeyStatus) UnmarshalJSON(b []byte) error { return tKeyStatus.unmarshalJSON(b, (*int16)(v)) }
func (v KeyStatus) MarshalText() ([]byte, error)  { return tKeyStatus.marshalText(int16(v)) }
func (v *KeyStatus) UnmarshalText(b []byte) error { return tKeyStatus.unmarshalText(b, (*int16)(v)) }

// ParseKeyStatus 把英文码解析为库里的 int16；KeyStatusCodes 返回全部英文码（按取值升序）。
func ParseKeyStatus(code string) (int16, error) { return tKeyStatus.parse(code) }
func KeyStatusCodes() []string                  { return tKeyStatus.codes() }

// KeyCreatedVia 是 api_keys.created_via 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type KeyCreatedVia int16

var tKeyCreatedVia = newTable("KeyCreatedVia", []pair{{KeyViaManual, "manual"}, {KeyViaQuickBuy, "quick_buy"}, {KeyViaPlayground, "playground"}})

func (v KeyCreatedVia) String() string               { return tKeyCreatedVia.str(int16(v)) }
func (v KeyCreatedVia) Code() string                 { return tKeyCreatedVia.code(int16(v)) }
func (v KeyCreatedVia) Valid() bool                  { return tKeyCreatedVia.valid(int16(v)) }
func (v KeyCreatedVia) MarshalJSON() ([]byte, error) { return tKeyCreatedVia.marshalJSON(int16(v)) }
func (v *KeyCreatedVia) UnmarshalJSON(b []byte) error {
	return tKeyCreatedVia.unmarshalJSON(b, (*int16)(v))
}
func (v KeyCreatedVia) MarshalText() ([]byte, error) { return tKeyCreatedVia.marshalText(int16(v)) }
func (v *KeyCreatedVia) UnmarshalText(b []byte) error {
	return tKeyCreatedVia.unmarshalText(b, (*int16)(v))
}

// ParseKeyCreatedVia 把英文码解析为库里的 int16；KeyCreatedViaCodes 返回全部英文码（按取值升序）。
func ParseKeyCreatedVia(code string) (int16, error) { return tKeyCreatedVia.parse(code) }
func KeyCreatedViaCodes() []string                  { return tKeyCreatedVia.codes() }

// WalletLedger 是 wallet_transactions.ledger 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type WalletLedger int16

var tWalletLedger = newTable("WalletLedger", []pair{{LedgerCashRefundable, "cash_refundable"}, {LedgerCashTransferred, "cash_transferred"}, {LedgerGift, "gift"}, {LedgerFrozen, "frozen"}})

func (v WalletLedger) String() string               { return tWalletLedger.str(int16(v)) }
func (v WalletLedger) Code() string                 { return tWalletLedger.code(int16(v)) }
func (v WalletLedger) Valid() bool                  { return tWalletLedger.valid(int16(v)) }
func (v WalletLedger) MarshalJSON() ([]byte, error) { return tWalletLedger.marshalJSON(int16(v)) }
func (v *WalletLedger) UnmarshalJSON(b []byte) error {
	return tWalletLedger.unmarshalJSON(b, (*int16)(v))
}
func (v WalletLedger) MarshalText() ([]byte, error) { return tWalletLedger.marshalText(int16(v)) }
func (v *WalletLedger) UnmarshalText(b []byte) error {
	return tWalletLedger.unmarshalText(b, (*int16)(v))
}

// ParseWalletLedger 把英文码解析为库里的 int16；WalletLedgerCodes 返回全部英文码（按取值升序）。
func ParseWalletLedger(code string) (int16, error) { return tWalletLedger.parse(code) }
func WalletLedgerCodes() []string                  { return tWalletLedger.codes() }

// WalletTxType 是 wallet_transactions.type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type WalletTxType int16

var tWalletTxType = newTable("WalletTxType", []pair{{WTxRecharge, "recharge"}, {WTxConsume, "consume"}, {WTxRefund, "refund"}, {WTxGift, "gift"}, {WTxIncomeTransfer, "income_transfer"}, {WTxAdjustUp, "adjust_up"}, {WTxAdjustDown, "adjust_down"}, {WTxFreeze, "freeze"}, {WTxUnfreeze, "unfreeze"}, {WTxDisputeReturn, "dispute_return"}, {WTxVoidReturn, "void_return"}})

func (v WalletTxType) String() string               { return tWalletTxType.str(int16(v)) }
func (v WalletTxType) Code() string                 { return tWalletTxType.code(int16(v)) }
func (v WalletTxType) Valid() bool                  { return tWalletTxType.valid(int16(v)) }
func (v WalletTxType) MarshalJSON() ([]byte, error) { return tWalletTxType.marshalJSON(int16(v)) }
func (v *WalletTxType) UnmarshalJSON(b []byte) error {
	return tWalletTxType.unmarshalJSON(b, (*int16)(v))
}
func (v WalletTxType) MarshalText() ([]byte, error) { return tWalletTxType.marshalText(int16(v)) }
func (v *WalletTxType) UnmarshalText(b []byte) error {
	return tWalletTxType.unmarshalText(b, (*int16)(v))
}

// ParseWalletTxType 把英文码解析为库里的 int16；WalletTxTypeCodes 返回全部英文码（按取值升序）。
func ParseWalletTxType(code string) (int16, error) { return tWalletTxType.parse(code) }
func WalletTxTypeCodes() []string                  { return tWalletTxType.codes() }

// RefType 是 ref_type（钱包、卖家、平台流水共用） 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RefType int16

var tRefType = newTable("RefType", []pair{{RefUsageBatch, "usage_batch"}, {RefRechargeOrder, "recharge_order"}, {RefRechargeRefund, "recharge_refund"}, {RefIncomeTransfer, "income_transfer"}, {RefAdjustment, "adjustment"}, {RefDispute, "dispute"}, {RefSettlementEntry, "settlement_entry"}, {RefStatement, "statement"}, {RefSettlementRequest, "settlement_request"}, {RefPostBatch, "post_batch"}, {RefDeposit, "deposit"}, {RefFeeRebate, "fee_rebate"}, {RefGiftGrant, "gift_grant"}, {RefDebtWriteoff, "debt_writeoff"}, {RefPODeposit, "po_deposit"}, {RefPORecovery, "po_recovery"}, {RefCoupon, "coupon"}, {RefReferral, "referral"}})

func (v RefType) String() string                { return tRefType.str(int16(v)) }
func (v RefType) Code() string                  { return tRefType.code(int16(v)) }
func (v RefType) Valid() bool                   { return tRefType.valid(int16(v)) }
func (v RefType) MarshalJSON() ([]byte, error)  { return tRefType.marshalJSON(int16(v)) }
func (v *RefType) UnmarshalJSON(b []byte) error { return tRefType.unmarshalJSON(b, (*int16)(v)) }
func (v RefType) MarshalText() ([]byte, error)  { return tRefType.marshalText(int16(v)) }
func (v *RefType) UnmarshalText(b []byte) error { return tRefType.unmarshalText(b, (*int16)(v)) }

// ParseRefType 把英文码解析为库里的 int16；RefTypeCodes 返回全部英文码（按取值升序）。
func ParseRefType(code string) (int16, error) { return tRefType.parse(code) }
func RefTypeCodes() []string                  { return tRefType.codes() }

// TransferMode 是 income_transfers.mode 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type TransferMode int16

var tTransferMode = newTable("TransferMode", []pair{{TransferAnytime, "anytime"}, {TransferStatement, "statement"}})

func (v TransferMode) String() string               { return tTransferMode.str(int16(v)) }
func (v TransferMode) Code() string                 { return tTransferMode.code(int16(v)) }
func (v TransferMode) Valid() bool                  { return tTransferMode.valid(int16(v)) }
func (v TransferMode) MarshalJSON() ([]byte, error) { return tTransferMode.marshalJSON(int16(v)) }
func (v *TransferMode) UnmarshalJSON(b []byte) error {
	return tTransferMode.unmarshalJSON(b, (*int16)(v))
}
func (v TransferMode) MarshalText() ([]byte, error) { return tTransferMode.marshalText(int16(v)) }
func (v *TransferMode) UnmarshalText(b []byte) error {
	return tTransferMode.unmarshalText(b, (*int16)(v))
}

// ParseTransferMode 把英文码解析为库里的 int16；TransferModeCodes 返回全部英文码（按取值升序）。
func ParseTransferMode(code string) (int16, error) { return tTransferMode.parse(code) }
func TransferModeCodes() []string                  { return tTransferMode.codes() }

// TransferStatus 是 income_transfers.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type TransferStatus int16

var tTransferStatus = newTable("TransferStatus", []pair{{TransferDone, "done"}, {TransferReview, "pending_review"}, {TransferRejected, "rejected"}})

func (v TransferStatus) String() string               { return tTransferStatus.str(int16(v)) }
func (v TransferStatus) Code() string                 { return tTransferStatus.code(int16(v)) }
func (v TransferStatus) Valid() bool                  { return tTransferStatus.valid(int16(v)) }
func (v TransferStatus) MarshalJSON() ([]byte, error) { return tTransferStatus.marshalJSON(int16(v)) }
func (v *TransferStatus) UnmarshalJSON(b []byte) error {
	return tTransferStatus.unmarshalJSON(b, (*int16)(v))
}
func (v TransferStatus) MarshalText() ([]byte, error) { return tTransferStatus.marshalText(int16(v)) }
func (v *TransferStatus) UnmarshalText(b []byte) error {
	return tTransferStatus.unmarshalText(b, (*int16)(v))
}

// ParseTransferStatus 把英文码解析为库里的 int16；TransferStatusCodes 返回全部英文码（按取值升序）。
func ParseTransferStatus(code string) (int16, error) { return tTransferStatus.parse(code) }
func TransferStatusCodes() []string                  { return tTransferStatus.codes() }

// PayChannel 是 recharge_orders.channel 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PayChannel int16

var tPayChannel = newTable("PayChannel", []pair{{ChannelWechat, "wechat"}, {ChannelAlipay, "alipay"}, {ChannelOffline, "offline"}})

func (v PayChannel) String() string                { return tPayChannel.str(int16(v)) }
func (v PayChannel) Code() string                  { return tPayChannel.code(int16(v)) }
func (v PayChannel) Valid() bool                   { return tPayChannel.valid(int16(v)) }
func (v PayChannel) MarshalJSON() ([]byte, error)  { return tPayChannel.marshalJSON(int16(v)) }
func (v *PayChannel) UnmarshalJSON(b []byte) error { return tPayChannel.unmarshalJSON(b, (*int16)(v)) }
func (v PayChannel) MarshalText() ([]byte, error)  { return tPayChannel.marshalText(int16(v)) }
func (v *PayChannel) UnmarshalText(b []byte) error { return tPayChannel.unmarshalText(b, (*int16)(v)) }

// ParsePayChannel 把英文码解析为库里的 int16；PayChannelCodes 返回全部英文码（按取值升序）。
func ParsePayChannel(code string) (int16, error) { return tPayChannel.parse(code) }
func PayChannelCodes() []string                  { return tPayChannel.codes() }

// RechargeStatus 是 recharge_orders.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RechargeStatus int16

var tRechargeStatus = newTable("RechargeStatus", []pair{{RechargePending, "pending"}, {RechargePaid, "paid"}, {RechargeClosed, "closed"}, {RechargeAbnormal, "abnormal"}, {RechargeRefunding, "refunding"}, {RechargePartRefunded, "part_refunded"}, {RechargeRefunded, "refunded"}})

func (v RechargeStatus) String() string               { return tRechargeStatus.str(int16(v)) }
func (v RechargeStatus) Code() string                 { return tRechargeStatus.code(int16(v)) }
func (v RechargeStatus) Valid() bool                  { return tRechargeStatus.valid(int16(v)) }
func (v RechargeStatus) MarshalJSON() ([]byte, error) { return tRechargeStatus.marshalJSON(int16(v)) }
func (v *RechargeStatus) UnmarshalJSON(b []byte) error {
	return tRechargeStatus.unmarshalJSON(b, (*int16)(v))
}
func (v RechargeStatus) MarshalText() ([]byte, error) { return tRechargeStatus.marshalText(int16(v)) }
func (v *RechargeStatus) UnmarshalText(b []byte) error {
	return tRechargeStatus.unmarshalText(b, (*int16)(v))
}

// ParseRechargeStatus 把英文码解析为库里的 int16；RechargeStatusCodes 返回全部英文码（按取值升序）。
func ParseRechargeStatus(code string) (int16, error) { return tRechargeStatus.parse(code) }
func RechargeStatusCodes() []string                  { return tRechargeStatus.codes() }

// RechargeEntry 是 recharge_orders.entry 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RechargeEntry int16

var tRechargeEntry = newTable("RechargeEntry", []pair{{EntryWallet, "wallet"}, {EntryQuickBuy, "quick_buy"}})

func (v RechargeEntry) String() string               { return tRechargeEntry.str(int16(v)) }
func (v RechargeEntry) Code() string                 { return tRechargeEntry.code(int16(v)) }
func (v RechargeEntry) Valid() bool                  { return tRechargeEntry.valid(int16(v)) }
func (v RechargeEntry) MarshalJSON() ([]byte, error) { return tRechargeEntry.marshalJSON(int16(v)) }
func (v *RechargeEntry) UnmarshalJSON(b []byte) error {
	return tRechargeEntry.unmarshalJSON(b, (*int16)(v))
}
func (v RechargeEntry) MarshalText() ([]byte, error) { return tRechargeEntry.marshalText(int16(v)) }
func (v *RechargeEntry) UnmarshalText(b []byte) error {
	return tRechargeEntry.unmarshalText(b, (*int16)(v))
}

// ParseRechargeEntry 把英文码解析为库里的 int16；RechargeEntryCodes 返回全部英文码（按取值升序）。
func ParseRechargeEntry(code string) (int16, error) { return tRechargeEntry.parse(code) }
func RechargeEntryCodes() []string                  { return tRechargeEntry.codes() }

// RefundStatus 是 recharge_refunds.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RefundStatus int16

var tRefundStatus = newTable("RefundStatus", []pair{{RefundSettling, "settling"}, {RefundReviewing, "reviewing"}, {RefundProcessing, "processing"}, {RefundDone, "done"}, {RefundRejected, "rejected"}, {RefundCanceled, "canceled"}})

func (v RefundStatus) String() string               { return tRefundStatus.str(int16(v)) }
func (v RefundStatus) Code() string                 { return tRefundStatus.code(int16(v)) }
func (v RefundStatus) Valid() bool                  { return tRefundStatus.valid(int16(v)) }
func (v RefundStatus) MarshalJSON() ([]byte, error) { return tRefundStatus.marshalJSON(int16(v)) }
func (v *RefundStatus) UnmarshalJSON(b []byte) error {
	return tRefundStatus.unmarshalJSON(b, (*int16)(v))
}
func (v RefundStatus) MarshalText() ([]byte, error) { return tRefundStatus.marshalText(int16(v)) }
func (v *RefundStatus) UnmarshalText(b []byte) error {
	return tRefundStatus.unmarshalText(b, (*int16)(v))
}

// ParseRefundStatus 把英文码解析为库里的 int16；RefundStatusCodes 返回全部英文码（按取值升序）。
func ParseRefundStatus(code string) (int16, error) { return tRefundStatus.parse(code) }
func RefundStatusCodes() []string                  { return tRefundStatus.codes() }

// AdjustTarget 是 adjustments.target_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type AdjustTarget int16

var tAdjustTarget = newTable("AdjustTarget", []pair{{AdjustWallet, "wallet"}, {AdjustSellerLedger, "seller_ledger"}})

func (v AdjustTarget) String() string               { return tAdjustTarget.str(int16(v)) }
func (v AdjustTarget) Code() string                 { return tAdjustTarget.code(int16(v)) }
func (v AdjustTarget) Valid() bool                  { return tAdjustTarget.valid(int16(v)) }
func (v AdjustTarget) MarshalJSON() ([]byte, error) { return tAdjustTarget.marshalJSON(int16(v)) }
func (v *AdjustTarget) UnmarshalJSON(b []byte) error {
	return tAdjustTarget.unmarshalJSON(b, (*int16)(v))
}
func (v AdjustTarget) MarshalText() ([]byte, error) { return tAdjustTarget.marshalText(int16(v)) }
func (v *AdjustTarget) UnmarshalText(b []byte) error {
	return tAdjustTarget.unmarshalText(b, (*int16)(v))
}

// ParseAdjustTarget 把英文码解析为库里的 int16；AdjustTargetCodes 返回全部英文码（按取值升序）。
func ParseAdjustTarget(code string) (int16, error) { return tAdjustTarget.parse(code) }
func AdjustTargetCodes() []string                  { return tAdjustTarget.codes() }

// ApprovalStatus 是 发起 + 复核类单据（adjustments.status 等） 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ApprovalStatus int16

var tApprovalStatus = newTable("ApprovalStatus", []pair{{ApprovalPending, "pending"}, {ApprovalApproved, "approved"}, {ApprovalRejected, "rejected"}})

func (v ApprovalStatus) String() string               { return tApprovalStatus.str(int16(v)) }
func (v ApprovalStatus) Code() string                 { return tApprovalStatus.code(int16(v)) }
func (v ApprovalStatus) Valid() bool                  { return tApprovalStatus.valid(int16(v)) }
func (v ApprovalStatus) MarshalJSON() ([]byte, error) { return tApprovalStatus.marshalJSON(int16(v)) }
func (v *ApprovalStatus) UnmarshalJSON(b []byte) error {
	return tApprovalStatus.unmarshalJSON(b, (*int16)(v))
}
func (v ApprovalStatus) MarshalText() ([]byte, error) { return tApprovalStatus.marshalText(int16(v)) }
func (v *ApprovalStatus) UnmarshalText(b []byte) error {
	return tApprovalStatus.unmarshalText(b, (*int16)(v))
}

// ParseApprovalStatus 把英文码解析为库里的 int16；ApprovalStatusCodes 返回全部英文码（按取值升序）。
func ParseApprovalStatus(code string) (int16, error) { return tApprovalStatus.parse(code) }
func ApprovalStatusCodes() []string                  { return tApprovalStatus.codes() }

// UsageEventSource 是 usage_events_raw.source 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type UsageEventSource int16

var tUsageEventSource = newTable("UsageEventSource", []pair{{EventCallback, "callback"}, {EventReconcile, "reconcile"}, {EventDaily, "daily"}})

func (v UsageEventSource) String() string { return tUsageEventSource.str(int16(v)) }
func (v UsageEventSource) Code() string   { return tUsageEventSource.code(int16(v)) }
func (v UsageEventSource) Valid() bool    { return tUsageEventSource.valid(int16(v)) }
func (v UsageEventSource) MarshalJSON() ([]byte, error) {
	return tUsageEventSource.marshalJSON(int16(v))
}
func (v *UsageEventSource) UnmarshalJSON(b []byte) error {
	return tUsageEventSource.unmarshalJSON(b, (*int16)(v))
}
func (v UsageEventSource) MarshalText() ([]byte, error) {
	return tUsageEventSource.marshalText(int16(v))
}
func (v *UsageEventSource) UnmarshalText(b []byte) error {
	return tUsageEventSource.unmarshalText(b, (*int16)(v))
}

// ParseUsageEventSource 把英文码解析为库里的 int16；UsageEventSourceCodes 返回全部英文码（按取值升序）。
func ParseUsageEventSource(code string) (int16, error) { return tUsageEventSource.parse(code) }
func UsageEventSourceCodes() []string                  { return tUsageEventSource.codes() }

// UsageSource 是 usage_records.usage_source 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type UsageSource int16

var tUsageSource = newTable("UsageSource", []pair{{UsageUpstream, "upstream"}, {UsageEstimated, "estimated"}, {UsagePlatform, "platform"}, {UsagePlatformEstimated, "platform_estimated"}})

func (v UsageSource) String() string               { return tUsageSource.str(int16(v)) }
func (v UsageSource) Code() string                 { return tUsageSource.code(int16(v)) }
func (v UsageSource) Valid() bool                  { return tUsageSource.valid(int16(v)) }
func (v UsageSource) MarshalJSON() ([]byte, error) { return tUsageSource.marshalJSON(int16(v)) }
func (v *UsageSource) UnmarshalJSON(b []byte) error {
	return tUsageSource.unmarshalJSON(b, (*int16)(v))
}
func (v UsageSource) MarshalText() ([]byte, error) { return tUsageSource.marshalText(int16(v)) }
func (v *UsageSource) UnmarshalText(b []byte) error {
	return tUsageSource.unmarshalText(b, (*int16)(v))
}

// ParseUsageSource 把英文码解析为库里的 int16；UsageSourceCodes 返回全部英文码（按取值升序）。
func ParseUsageSource(code string) (int16, error) { return tUsageSource.parse(code) }
func UsageSourceCodes() []string                  { return tUsageSource.codes() }

// MeterState 是 usage_records.meter_state 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type MeterState int16

var tMeterState = newTable("MeterState", []pair{{MeterConsistent, "consistent"}, {MeterRebilled, "rebilled"}, {MeterUnderReport, "under_report"}, {MeterUnverifiable, "unverifiable"}, {MeterDeviationRaw, "deviation_raw"}})

func (v MeterState) String() string                { return tMeterState.str(int16(v)) }
func (v MeterState) Code() string                  { return tMeterState.code(int16(v)) }
func (v MeterState) Valid() bool                   { return tMeterState.valid(int16(v)) }
func (v MeterState) MarshalJSON() ([]byte, error)  { return tMeterState.marshalJSON(int16(v)) }
func (v *MeterState) UnmarshalJSON(b []byte) error { return tMeterState.unmarshalJSON(b, (*int16)(v)) }
func (v MeterState) MarshalText() ([]byte, error)  { return tMeterState.marshalText(int16(v)) }
func (v *MeterState) UnmarshalText(b []byte) error { return tMeterState.unmarshalText(b, (*int16)(v)) }

// ParseMeterState 把英文码解析为库里的 int16；MeterStateCodes 返回全部英文码（按取值升序）。
func ParseMeterState(code string) (int16, error) { return tMeterState.parse(code) }
func MeterStateCodes() []string                  { return tMeterState.codes() }

// CallType 是 call_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type CallType int16

var tCallType = newTable("CallType", []pair{{CallChat, "chat"}, {CallMessages, "messages"}, {CallResponses, "responses"}})

func (v CallType) String() string                { return tCallType.str(int16(v)) }
func (v CallType) Code() string                  { return tCallType.code(int16(v)) }
func (v CallType) Valid() bool                   { return tCallType.valid(int16(v)) }
func (v CallType) MarshalJSON() ([]byte, error)  { return tCallType.marshalJSON(int16(v)) }
func (v *CallType) UnmarshalJSON(b []byte) error { return tCallType.unmarshalJSON(b, (*int16)(v)) }
func (v CallType) MarshalText() ([]byte, error)  { return tCallType.marshalText(int16(v)) }
func (v *CallType) UnmarshalText(b []byte) error { return tCallType.unmarshalText(b, (*int16)(v)) }

// ParseCallType 把英文码解析为库里的 int16；CallTypeCodes 返回全部英文码（按取值升序）。
func ParseCallType(code string) (int16, error) { return tCallType.parse(code) }
func CallTypeCodes() []string                  { return tCallType.codes() }

// BillingState 是 usage_records.billing_state 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type BillingState int16

var tBillingState = newTable("BillingState", []pair{{BillingCharged, "charged"}, {BillingFailed, "failed"}, {BillingBlocked, "blocked"}, {BillingPlatformPaid, "platform_paid"}})

func (v BillingState) String() string               { return tBillingState.str(int16(v)) }
func (v BillingState) Code() string                 { return tBillingState.code(int16(v)) }
func (v BillingState) Valid() bool                  { return tBillingState.valid(int16(v)) }
func (v BillingState) MarshalJSON() ([]byte, error) { return tBillingState.marshalJSON(int16(v)) }
func (v *BillingState) UnmarshalJSON(b []byte) error {
	return tBillingState.unmarshalJSON(b, (*int16)(v))
}
func (v BillingState) MarshalText() ([]byte, error) { return tBillingState.marshalText(int16(v)) }
func (v *BillingState) UnmarshalText(b []byte) error {
	return tBillingState.unmarshalText(b, (*int16)(v))
}

// ParseBillingState 把英文码解析为库里的 int16；BillingStateCodes 返回全部英文码（按取值升序）。
func ParseBillingState(code string) (int16, error) { return tBillingState.parse(code) }
func BillingStateCodes() []string                  { return tBillingState.codes() }

// UsageRecordSource 是 usage_records.source 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type UsageRecordSource int16

var tUsageRecordSource = newTable("UsageRecordSource", []pair{{RecordFromGateway, "gateway"}, {RecordFromCallback, "callback"}, {RecordFromReconcile, "reconcile"}})

func (v UsageRecordSource) String() string { return tUsageRecordSource.str(int16(v)) }
func (v UsageRecordSource) Code() string   { return tUsageRecordSource.code(int16(v)) }
func (v UsageRecordSource) Valid() bool    { return tUsageRecordSource.valid(int16(v)) }
func (v UsageRecordSource) MarshalJSON() ([]byte, error) {
	return tUsageRecordSource.marshalJSON(int16(v))
}
func (v *UsageRecordSource) UnmarshalJSON(b []byte) error {
	return tUsageRecordSource.unmarshalJSON(b, (*int16)(v))
}
func (v UsageRecordSource) MarshalText() ([]byte, error) {
	return tUsageRecordSource.marshalText(int16(v))
}
func (v *UsageRecordSource) UnmarshalText(b []byte) error {
	return tUsageRecordSource.unmarshalText(b, (*int16)(v))
}

// ParseUsageRecordSource 把英文码解析为库里的 int16；UsageRecordSourceCodes 返回全部英文码（按取值升序）。
func ParseUsageRecordSource(code string) (int16, error) { return tUsageRecordSource.parse(code) }
func UsageRecordSourceCodes() []string                  { return tUsageRecordSource.codes() }

// EntryType 是 settlement_entries.type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type EntryType int16

var tEntryType = newTable("EntryType", []pair{{EntryDeal, "deal"}, {EntryProbe, "probe"}, {EntryReversal, "reversal"}, {EntryRebate, "rebate"}, {EntryCompensation, "compensation"}, {EntryAdjustment, "adjustment"}})

func (v EntryType) String() string                { return tEntryType.str(int16(v)) }
func (v EntryType) Code() string                  { return tEntryType.code(int16(v)) }
func (v EntryType) Valid() bool                   { return tEntryType.valid(int16(v)) }
func (v EntryType) MarshalJSON() ([]byte, error)  { return tEntryType.marshalJSON(int16(v)) }
func (v *EntryType) UnmarshalJSON(b []byte) error { return tEntryType.unmarshalJSON(b, (*int16)(v)) }
func (v EntryType) MarshalText() ([]byte, error)  { return tEntryType.marshalText(int16(v)) }
func (v *EntryType) UnmarshalText(b []byte) error { return tEntryType.unmarshalText(b, (*int16)(v)) }

// ParseEntryType 把英文码解析为库里的 int16；EntryTypeCodes 返回全部英文码（按取值升序）。
func ParseEntryType(code string) (int16, error) { return tEntryType.parse(code) }
func EntryTypeCodes() []string                  { return tEntryType.codes() }

// EntryStatus 是 settlement_entries.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type EntryStatus int16

var tEntryStatus = newTable("EntryStatus", []pair{{EntryBooked, "booked"}, {EntryReconciled, "reconciled"}, {EntryReleased, "released"}, {EntryReversed, "reversed"}})

func (v EntryStatus) String() string               { return tEntryStatus.str(int16(v)) }
func (v EntryStatus) Code() string                 { return tEntryStatus.code(int16(v)) }
func (v EntryStatus) Valid() bool                  { return tEntryStatus.valid(int16(v)) }
func (v EntryStatus) MarshalJSON() ([]byte, error) { return tEntryStatus.marshalJSON(int16(v)) }
func (v *EntryStatus) UnmarshalJSON(b []byte) error {
	return tEntryStatus.unmarshalJSON(b, (*int16)(v))
}
func (v EntryStatus) MarshalText() ([]byte, error) { return tEntryStatus.marshalText(int16(v)) }
func (v *EntryStatus) UnmarshalText(b []byte) error {
	return tEntryStatus.unmarshalText(b, (*int16)(v))
}

// ParseEntryStatus 把英文码解析为库里的 int16；EntryStatusCodes 返回全部英文码（按取值升序）。
func ParseEntryStatus(code string) (int16, error) { return tEntryStatus.parse(code) }
func EntryStatusCodes() []string                  { return tEntryStatus.codes() }

// ReversalReason 是 settlement_entries.reversal_reason 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ReversalReason int16

var tReversalReason = newTable("ReversalReason", []pair{{ReverseRelatedParty, "related_party"}, {ReverseSelfPurchase, "self_purchase"}, {ReverseFinanceVoid, "finance_void"}, {ReverseDispute, "dispute"}, {ReverseChargeback, "chargeback"}, {ReverseOverdraft, "overdraft_unpaid"}, {ReverseInvestigation, "investigation"}, {ReverseOther, "other"}})

func (v ReversalReason) String() string               { return tReversalReason.str(int16(v)) }
func (v ReversalReason) Code() string                 { return tReversalReason.code(int16(v)) }
func (v ReversalReason) Valid() bool                  { return tReversalReason.valid(int16(v)) }
func (v ReversalReason) MarshalJSON() ([]byte, error) { return tReversalReason.marshalJSON(int16(v)) }
func (v *ReversalReason) UnmarshalJSON(b []byte) error {
	return tReversalReason.unmarshalJSON(b, (*int16)(v))
}
func (v ReversalReason) MarshalText() ([]byte, error) { return tReversalReason.marshalText(int16(v)) }
func (v *ReversalReason) UnmarshalText(b []byte) error {
	return tReversalReason.unmarshalText(b, (*int16)(v))
}

// ParseReversalReason 把英文码解析为库里的 int16；ReversalReasonCodes 返回全部英文码（按取值升序）。
func ParseReversalReason(code string) (int16, error) { return tReversalReason.parse(code) }
func ReversalReasonCodes() []string                  { return tReversalReason.codes() }

// StatementStatus 是 statements.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type StatementStatus int16

var tStatementStatus = newTable("StatementStatus", []pair{{StatementPendingConfirm, "pending_confirm"}, {StatementConfirmed, "confirmed"}, {StatementDisputed, "disputed"}, {StatementLocked, "locked"}, {StatementPaid, "paid"}, {StatementVoided, "voided"}})

func (v StatementStatus) String() string               { return tStatementStatus.str(int16(v)) }
func (v StatementStatus) Code() string                 { return tStatementStatus.code(int16(v)) }
func (v StatementStatus) Valid() bool                  { return tStatementStatus.valid(int16(v)) }
func (v StatementStatus) MarshalJSON() ([]byte, error) { return tStatementStatus.marshalJSON(int16(v)) }
func (v *StatementStatus) UnmarshalJSON(b []byte) error {
	return tStatementStatus.unmarshalJSON(b, (*int16)(v))
}
func (v StatementStatus) MarshalText() ([]byte, error) { return tStatementStatus.marshalText(int16(v)) }
func (v *StatementStatus) UnmarshalText(b []byte) error {
	return tStatementStatus.unmarshalText(b, (*int16)(v))
}

// ParseStatementStatus 把英文码解析为库里的 int16；StatementStatusCodes 返回全部英文码（按取值升序）。
func ParseStatementStatus(code string) (int16, error) { return tStatementStatus.parse(code) }
func StatementStatusCodes() []string                  { return tStatementStatus.codes() }

// PaidVia 是 statements.paid_via 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PaidVia int16

var tPaidVia = newTable("PaidVia", []pair{{PaidViaSettlement, "settlement"}, {PaidViaTransfer, "transfer"}})

func (v PaidVia) String() string                { return tPaidVia.str(int16(v)) }
func (v PaidVia) Code() string                  { return tPaidVia.code(int16(v)) }
func (v PaidVia) Valid() bool                   { return tPaidVia.valid(int16(v)) }
func (v PaidVia) MarshalJSON() ([]byte, error)  { return tPaidVia.marshalJSON(int16(v)) }
func (v *PaidVia) UnmarshalJSON(b []byte) error { return tPaidVia.unmarshalJSON(b, (*int16)(v)) }
func (v PaidVia) MarshalText() ([]byte, error)  { return tPaidVia.marshalText(int16(v)) }
func (v *PaidVia) UnmarshalText(b []byte) error { return tPaidVia.unmarshalText(b, (*int16)(v)) }

// ParsePaidVia 把英文码解析为库里的 int16；PaidViaCodes 返回全部英文码（按取值升序）。
func ParsePaidVia(code string) (int16, error) { return tPaidVia.parse(code) }
func PaidViaCodes() []string                  { return tPaidVia.codes() }

// SettlementStatus 是 settlement_requests.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SettlementStatus int16

var tSettlementStatus = newTable("SettlementStatus", []pair{{SettleInvoicePending, "invoice_pending"}, {SettleReviewing, "reviewing"}, {SettleApproved, "approved"}, {SettleDone, "done"}, {SettleRejected, "rejected"}, {SettleFailed, "failed"}, {SettleCanceled, "canceled"}})

func (v SettlementStatus) String() string { return tSettlementStatus.str(int16(v)) }
func (v SettlementStatus) Code() string   { return tSettlementStatus.code(int16(v)) }
func (v SettlementStatus) Valid() bool    { return tSettlementStatus.valid(int16(v)) }
func (v SettlementStatus) MarshalJSON() ([]byte, error) {
	return tSettlementStatus.marshalJSON(int16(v))
}
func (v *SettlementStatus) UnmarshalJSON(b []byte) error {
	return tSettlementStatus.unmarshalJSON(b, (*int16)(v))
}
func (v SettlementStatus) MarshalText() ([]byte, error) {
	return tSettlementStatus.marshalText(int16(v))
}
func (v *SettlementStatus) UnmarshalText(b []byte) error {
	return tSettlementStatus.unmarshalText(b, (*int16)(v))
}

// ParseSettlementStatus 把英文码解析为库里的 int16；SettlementStatusCodes 返回全部英文码（按取值升序）。
func ParseSettlementStatus(code string) (int16, error) { return tSettlementStatus.parse(code) }
func SettlementStatusCodes() []string                  { return tSettlementStatus.codes() }

// VoucherType 是 settlement_requests.voucher_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type VoucherType int16

var tVoucherType = newTable("VoucherType", []pair{{VoucherEnterpriseInvoice, "enterprise_invoice"}, {VoucherIndividual, "individual"}})

func (v VoucherType) String() string               { return tVoucherType.str(int16(v)) }
func (v VoucherType) Code() string                 { return tVoucherType.code(int16(v)) }
func (v VoucherType) Valid() bool                  { return tVoucherType.valid(int16(v)) }
func (v VoucherType) MarshalJSON() ([]byte, error) { return tVoucherType.marshalJSON(int16(v)) }
func (v *VoucherType) UnmarshalJSON(b []byte) error {
	return tVoucherType.unmarshalJSON(b, (*int16)(v))
}
func (v VoucherType) MarshalText() ([]byte, error) { return tVoucherType.marshalText(int16(v)) }
func (v *VoucherType) UnmarshalText(b []byte) error {
	return tVoucherType.unmarshalText(b, (*int16)(v))
}

// ParseVoucherType 把英文码解析为库里的 int16；VoucherTypeCodes 返回全部英文码（按取值升序）。
func ParseVoucherType(code string) (int16, error) { return tVoucherType.parse(code) }
func VoucherTypeCodes() []string                  { return tVoucherType.codes() }

// SellerAccount 是 seller_ledgers.account 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SellerAccount int16

var tSellerAccount = newTable("SellerAccount", []pair{{SAPending, "pending"}, {SAPayable, "payable"}, {SARequested, "requested"}, {SASettled, "settled"}, {SATransferred, "transferred"}, {SADebt, "debt"}, {SADeposit, "deposit"}})

func (v SellerAccount) String() string               { return tSellerAccount.str(int16(v)) }
func (v SellerAccount) Code() string                 { return tSellerAccount.code(int16(v)) }
func (v SellerAccount) Valid() bool                  { return tSellerAccount.valid(int16(v)) }
func (v SellerAccount) MarshalJSON() ([]byte, error) { return tSellerAccount.marshalJSON(int16(v)) }
func (v *SellerAccount) UnmarshalJSON(b []byte) error {
	return tSellerAccount.unmarshalJSON(b, (*int16)(v))
}
func (v SellerAccount) MarshalText() ([]byte, error) { return tSellerAccount.marshalText(int16(v)) }
func (v *SellerAccount) UnmarshalText(b []byte) error {
	return tSellerAccount.unmarshalText(b, (*int16)(v))
}

// ParseSellerAccount 把英文码解析为库里的 int16；SellerAccountCodes 返回全部英文码（按取值升序）。
func ParseSellerAccount(code string) (int16, error) { return tSellerAccount.parse(code) }
func SellerAccountCodes() []string                  { return tSellerAccount.codes() }

// SellerLedgerType 是 seller_ledgers.type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SellerLedgerType int16

var tSellerLedgerType = newTable("SellerLedgerType", []pair{{SLDealPosting, "deal_posting"}, {SLRelease, "release"}, {SLTransfer, "transfer"}, {SLRequestHold, "request_hold"}, {SLRequestRelease, "request_release"}, {SLPayout, "payout"}, {SLReversal, "reversal"}, {SLCompensation, "compensation"}, {SLDepositIn, "deposit_in"}, {SLDepositOut, "deposit_out"}, {SLAdjustment, "adjustment"}})

func (v SellerLedgerType) String() string { return tSellerLedgerType.str(int16(v)) }
func (v SellerLedgerType) Code() string   { return tSellerLedgerType.code(int16(v)) }
func (v SellerLedgerType) Valid() bool    { return tSellerLedgerType.valid(int16(v)) }
func (v SellerLedgerType) MarshalJSON() ([]byte, error) {
	return tSellerLedgerType.marshalJSON(int16(v))
}
func (v *SellerLedgerType) UnmarshalJSON(b []byte) error {
	return tSellerLedgerType.unmarshalJSON(b, (*int16)(v))
}
func (v SellerLedgerType) MarshalText() ([]byte, error) {
	return tSellerLedgerType.marshalText(int16(v))
}
func (v *SellerLedgerType) UnmarshalText(b []byte) error {
	return tSellerLedgerType.unmarshalText(b, (*int16)(v))
}

// ParseSellerLedgerType 把英文码解析为库里的 int16；SellerLedgerTypeCodes 返回全部英文码（按取值升序）。
func ParseSellerLedgerType(code string) (int16, error) { return tSellerLedgerType.parse(code) }
func SellerLedgerTypeCodes() []string                  { return tSellerLedgerType.codes() }

// FeeScope 是 service_fee_rules.scope 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type FeeScope int16

var tFeeScope = newTable("FeeScope", []pair{{FeeScopePlatform, "platform"}, {FeeScopeSeller, "seller"}})

func (v FeeScope) String() string                { return tFeeScope.str(int16(v)) }
func (v FeeScope) Code() string                  { return tFeeScope.code(int16(v)) }
func (v FeeScope) Valid() bool                   { return tFeeScope.valid(int16(v)) }
func (v FeeScope) MarshalJSON() ([]byte, error)  { return tFeeScope.marshalJSON(int16(v)) }
func (v *FeeScope) UnmarshalJSON(b []byte) error { return tFeeScope.unmarshalJSON(b, (*int16)(v)) }
func (v FeeScope) MarshalText() ([]byte, error)  { return tFeeScope.marshalText(int16(v)) }
func (v *FeeScope) UnmarshalText(b []byte) error { return tFeeScope.unmarshalText(b, (*int16)(v)) }

// ParseFeeScope 把英文码解析为库里的 int16；FeeScopeCodes 返回全部英文码（按取值升序）。
func ParseFeeScope(code string) (int16, error) { return tFeeScope.parse(code) }
func FeeScopeCodes() []string                  { return tFeeScope.codes() }

// DisputeReason 是 disputes.reason 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type DisputeReason int16

var tDisputeReason = newTable("DisputeReason", []pair{{DisputeOvercharge, "overcharge"}, {DisputeAbnormal, "abnormal"}, {DisputeQuality, "quality"}, {DisputeAdulterated, "adulterated"}})

func (v DisputeReason) String() string               { return tDisputeReason.str(int16(v)) }
func (v DisputeReason) Code() string                 { return tDisputeReason.code(int16(v)) }
func (v DisputeReason) Valid() bool                  { return tDisputeReason.valid(int16(v)) }
func (v DisputeReason) MarshalJSON() ([]byte, error) { return tDisputeReason.marshalJSON(int16(v)) }
func (v *DisputeReason) UnmarshalJSON(b []byte) error {
	return tDisputeReason.unmarshalJSON(b, (*int16)(v))
}
func (v DisputeReason) MarshalText() ([]byte, error) { return tDisputeReason.marshalText(int16(v)) }
func (v *DisputeReason) UnmarshalText(b []byte) error {
	return tDisputeReason.unmarshalText(b, (*int16)(v))
}

// ParseDisputeReason 把英文码解析为库里的 int16；DisputeReasonCodes 返回全部英文码（按取值升序）。
func ParseDisputeReason(code string) (int16, error) { return tDisputeReason.parse(code) }
func DisputeReasonCodes() []string                  { return tDisputeReason.codes() }

// DisputeStatus 是 disputes.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type DisputeStatus int16

var tDisputeStatus = newTable("DisputeStatus", []pair{{DisputeOpen, "open"}, {DisputeSellerReply, "seller_reply"}, {DisputeArbitrating, "arbitrating"}, {DisputeRejected, "rejected"}, {DisputePartialRefund, "partial_refund"}, {DisputeFullRefund, "full_refund"}, {DisputeWithdrawn, "withdrawn"}})

func (v DisputeStatus) String() string               { return tDisputeStatus.str(int16(v)) }
func (v DisputeStatus) Code() string                 { return tDisputeStatus.code(int16(v)) }
func (v DisputeStatus) Valid() bool                  { return tDisputeStatus.valid(int16(v)) }
func (v DisputeStatus) MarshalJSON() ([]byte, error) { return tDisputeStatus.marshalJSON(int16(v)) }
func (v *DisputeStatus) UnmarshalJSON(b []byte) error {
	return tDisputeStatus.unmarshalJSON(b, (*int16)(v))
}
func (v DisputeStatus) MarshalText() ([]byte, error) { return tDisputeStatus.marshalText(int16(v)) }
func (v *DisputeStatus) UnmarshalText(b []byte) error {
	return tDisputeStatus.unmarshalText(b, (*int16)(v))
}

// ParseDisputeStatus 把英文码解析为库里的 int16；DisputeStatusCodes 返回全部英文码（按取值升序）。
func ParseDisputeStatus(code string) (int16, error) { return tDisputeStatus.parse(code) }
func DisputeStatusCodes() []string                  { return tDisputeStatus.codes() }

// RiskSubject 是 risk_events.subject_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RiskSubject int16

var tRiskSubject = newTable("RiskSubject", []pair{{SubjectUser, "user"}, {SubjectAsset, "asset"}, {SubjectListing, "listing"}, {SubjectKey, "key"}})

func (v RiskSubject) String() string               { return tRiskSubject.str(int16(v)) }
func (v RiskSubject) Code() string                 { return tRiskSubject.code(int16(v)) }
func (v RiskSubject) Valid() bool                  { return tRiskSubject.valid(int16(v)) }
func (v RiskSubject) MarshalJSON() ([]byte, error) { return tRiskSubject.marshalJSON(int16(v)) }
func (v *RiskSubject) UnmarshalJSON(b []byte) error {
	return tRiskSubject.unmarshalJSON(b, (*int16)(v))
}
func (v RiskSubject) MarshalText() ([]byte, error) { return tRiskSubject.marshalText(int16(v)) }
func (v *RiskSubject) UnmarshalText(b []byte) error {
	return tRiskSubject.unmarshalText(b, (*int16)(v))
}

// ParseRiskSubject 把英文码解析为库里的 int16；RiskSubjectCodes 返回全部英文码（按取值升序）。
func ParseRiskSubject(code string) (int16, error) { return tRiskSubject.parse(code) }
func RiskSubjectCodes() []string                  { return tRiskSubject.codes() }

// RiskAction 是 risk_events.action 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RiskAction int16

var tRiskAction = newTable("RiskAction", []pair{{RiskRecordOnly, "record_only"}, {RiskAlert, "alert"}, {RiskPauseListing, "pause_listing"}, {RiskPauseSettlement, "pause_settlement"}, {RiskBlockKey, "block_key"}})

func (v RiskAction) String() string                { return tRiskAction.str(int16(v)) }
func (v RiskAction) Code() string                  { return tRiskAction.code(int16(v)) }
func (v RiskAction) Valid() bool                   { return tRiskAction.valid(int16(v)) }
func (v RiskAction) MarshalJSON() ([]byte, error)  { return tRiskAction.marshalJSON(int16(v)) }
func (v *RiskAction) UnmarshalJSON(b []byte) error { return tRiskAction.unmarshalJSON(b, (*int16)(v)) }
func (v RiskAction) MarshalText() ([]byte, error)  { return tRiskAction.marshalText(int16(v)) }
func (v *RiskAction) UnmarshalText(b []byte) error { return tRiskAction.unmarshalText(b, (*int16)(v)) }

// ParseRiskAction 把英文码解析为库里的 int16；RiskActionCodes 返回全部英文码（按取值升序）。
func ParseRiskAction(code string) (int16, error) { return tRiskAction.parse(code) }
func RiskActionCodes() []string                  { return tRiskAction.codes() }

// RiskStatus 是 risk_events.status、related_party_links.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RiskStatus int16

var tRiskStatus = newTable("RiskStatus", []pair{{RiskPending, "pending"}, {RiskConfirmed, "confirmed"}, {RiskDismissed, "dismissed"}})

func (v RiskStatus) String() string                { return tRiskStatus.str(int16(v)) }
func (v RiskStatus) Code() string                  { return tRiskStatus.code(int16(v)) }
func (v RiskStatus) Valid() bool                   { return tRiskStatus.valid(int16(v)) }
func (v RiskStatus) MarshalJSON() ([]byte, error)  { return tRiskStatus.marshalJSON(int16(v)) }
func (v *RiskStatus) UnmarshalJSON(b []byte) error { return tRiskStatus.unmarshalJSON(b, (*int16)(v)) }
func (v RiskStatus) MarshalText() ([]byte, error)  { return tRiskStatus.marshalText(int16(v)) }
func (v *RiskStatus) UnmarshalText(b []byte) error { return tRiskStatus.unmarshalText(b, (*int16)(v)) }

// ParseRiskStatus 把英文码解析为库里的 int16；RiskStatusCodes 返回全部英文码（按取值升序）。
func ParseRiskStatus(code string) (int16, error) { return tRiskStatus.parse(code) }
func RiskStatusCodes() []string                  { return tRiskStatus.codes() }

// RelatedSignal 是 related_party_links.signal 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type RelatedSignal int16

var tRelatedSignal = newTable("RelatedSignal", []pair{{RelIdentity, "identity"}, {RelLegalPerson, "legal_person"}, {RelPayoutAcct, "payout_account"}, {RelPayerAcct, "payer_account"}, {RelDevice, "device"}, {RelIP, "ip"}, {RelUpstreamHost, "upstream_host"}, {RelAccountGroup, "account_group"}})

func (v RelatedSignal) String() string               { return tRelatedSignal.str(int16(v)) }
func (v RelatedSignal) Code() string                 { return tRelatedSignal.code(int16(v)) }
func (v RelatedSignal) Valid() bool                  { return tRelatedSignal.valid(int16(v)) }
func (v RelatedSignal) MarshalJSON() ([]byte, error) { return tRelatedSignal.marshalJSON(int16(v)) }
func (v *RelatedSignal) UnmarshalJSON(b []byte) error {
	return tRelatedSignal.unmarshalJSON(b, (*int16)(v))
}
func (v RelatedSignal) MarshalText() ([]byte, error) { return tRelatedSignal.marshalText(int16(v)) }
func (v *RelatedSignal) UnmarshalText(b []byte) error {
	return tRelatedSignal.unmarshalText(b, (*int16)(v))
}

// ParseRelatedSignal 把英文码解析为库里的 int16；RelatedSignalCodes 返回全部英文码（按取值升序）。
func ParseRelatedSignal(code string) (int16, error) { return tRelatedSignal.parse(code) }
func RelatedSignalCodes() []string                  { return tRelatedSignal.codes() }

// SyncStatus 是 engine_sync_tasks.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type SyncStatus int16

var tSyncStatus = newTable("SyncStatus", []pair{{SyncPending, "pending"}, {SyncRunning, "running"}, {SyncSucceeded, "succeeded"}, {SyncFailed, "failed"}, {SyncAbandoned, "abandoned"}})

func (v SyncStatus) String() string                { return tSyncStatus.str(int16(v)) }
func (v SyncStatus) Code() string                  { return tSyncStatus.code(int16(v)) }
func (v SyncStatus) Valid() bool                   { return tSyncStatus.valid(int16(v)) }
func (v SyncStatus) MarshalJSON() ([]byte, error)  { return tSyncStatus.marshalJSON(int16(v)) }
func (v *SyncStatus) UnmarshalJSON(b []byte) error { return tSyncStatus.unmarshalJSON(b, (*int16)(v)) }
func (v SyncStatus) MarshalText() ([]byte, error)  { return tSyncStatus.marshalText(int16(v)) }
func (v *SyncStatus) UnmarshalText(b []byte) error { return tSyncStatus.unmarshalText(b, (*int16)(v)) }

// ParseSyncStatus 把英文码解析为库里的 int16；SyncStatusCodes 返回全部英文码（按取值升序）。
func ParseSyncStatus(code string) (int16, error) { return tSyncStatus.parse(code) }
func SyncStatusCodes() []string                  { return tSyncStatus.codes() }

// ReconcileKind 是 reconcile_runs.kind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ReconcileKind int16

var tReconcileKind = newTable("ReconcileKind", []pair{{ReconcileIncremental, "incremental"}, {ReconcileDaily, "daily"}})

func (v ReconcileKind) String() string               { return tReconcileKind.str(int16(v)) }
func (v ReconcileKind) Code() string                 { return tReconcileKind.code(int16(v)) }
func (v ReconcileKind) Valid() bool                  { return tReconcileKind.valid(int16(v)) }
func (v ReconcileKind) MarshalJSON() ([]byte, error) { return tReconcileKind.marshalJSON(int16(v)) }
func (v *ReconcileKind) UnmarshalJSON(b []byte) error {
	return tReconcileKind.unmarshalJSON(b, (*int16)(v))
}
func (v ReconcileKind) MarshalText() ([]byte, error) { return tReconcileKind.marshalText(int16(v)) }
func (v *ReconcileKind) UnmarshalText(b []byte) error {
	return tReconcileKind.unmarshalText(b, (*int16)(v))
}

// ParseReconcileKind 把英文码解析为库里的 int16；ReconcileKindCodes 返回全部英文码（按取值升序）。
func ParseReconcileKind(code string) (int16, error) { return tReconcileKind.parse(code) }
func ReconcileKindCodes() []string                  { return tReconcileKind.codes() }

// ActorType 是 audit_logs.actor_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ActorType int16

var tActorType = newTable("ActorType", []pair{{ActorUser, "user"}, {ActorStaff, "staff"}, {ActorSystem, "system"}})

func (v ActorType) String() string                { return tActorType.str(int16(v)) }
func (v ActorType) Code() string                  { return tActorType.code(int16(v)) }
func (v ActorType) Valid() bool                   { return tActorType.valid(int16(v)) }
func (v ActorType) MarshalJSON() ([]byte, error)  { return tActorType.marshalJSON(int16(v)) }
func (v *ActorType) UnmarshalJSON(b []byte) error { return tActorType.unmarshalJSON(b, (*int16)(v)) }
func (v ActorType) MarshalText() ([]byte, error)  { return tActorType.marshalText(int16(v)) }
func (v *ActorType) UnmarshalText(b []byte) error { return tActorType.unmarshalText(b, (*int16)(v)) }

// ParseActorType 把英文码解析为库里的 int16；ActorTypeCodes 返回全部英文码（按取值升序）。
func ParseActorType(code string) (int16, error) { return tActorType.parse(code) }
func ActorTypeCodes() []string                  { return tActorType.codes() }

// FileOwnerType 是 files.owner_type 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type FileOwnerType int16

var tFileOwnerType = newTable("FileOwnerType", []pair{{FileOwnerUser, "user"}, {FileOwnerStaff, "staff"}})

func (v FileOwnerType) String() string               { return tFileOwnerType.str(int16(v)) }
func (v FileOwnerType) Code() string                 { return tFileOwnerType.code(int16(v)) }
func (v FileOwnerType) Valid() bool                  { return tFileOwnerType.valid(int16(v)) }
func (v FileOwnerType) MarshalJSON() ([]byte, error) { return tFileOwnerType.marshalJSON(int16(v)) }
func (v *FileOwnerType) UnmarshalJSON(b []byte) error {
	return tFileOwnerType.unmarshalJSON(b, (*int16)(v))
}
func (v FileOwnerType) MarshalText() ([]byte, error) { return tFileOwnerType.marshalText(int16(v)) }
func (v *FileOwnerType) UnmarshalText(b []byte) error {
	return tFileOwnerType.unmarshalText(b, (*int16)(v))
}

// ParseFileOwnerType 把英文码解析为库里的 int16；FileOwnerTypeCodes 返回全部英文码（按取值升序）。
func ParseFileOwnerType(code string) (int16, error) { return tFileOwnerType.parse(code) }
func FileOwnerTypeCodes() []string                  { return tFileOwnerType.codes() }

// FilePurpose 是 files.purpose 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type FilePurpose int16

var tFilePurpose = newTable("FilePurpose", []pair{{FileKYC, "kyc"}, {FileInvoice, "invoice"}, {FileTransferVchr, "transfer_voucher"}, {FilePayoutVchr, "payout_voucher"}, {FileEvidence, "evidence"}, {FileAgreement, "agreement"}, {FileSupplierQual, "supplier_qual"}, {FileCaseEvidence, "case_evidence"}})

func (v FilePurpose) String() string               { return tFilePurpose.str(int16(v)) }
func (v FilePurpose) Code() string                 { return tFilePurpose.code(int16(v)) }
func (v FilePurpose) Valid() bool                  { return tFilePurpose.valid(int16(v)) }
func (v FilePurpose) MarshalJSON() ([]byte, error) { return tFilePurpose.marshalJSON(int16(v)) }
func (v *FilePurpose) UnmarshalJSON(b []byte) error {
	return tFilePurpose.unmarshalJSON(b, (*int16)(v))
}
func (v FilePurpose) MarshalText() ([]byte, error) { return tFilePurpose.marshalText(int16(v)) }
func (v *FilePurpose) UnmarshalText(b []byte) error {
	return tFilePurpose.unmarshalText(b, (*int16)(v))
}

// ParseFilePurpose 把英文码解析为库里的 int16；FilePurposeCodes 返回全部英文码（按取值升序）。
func ParseFilePurpose(code string) (int16, error) { return tFilePurpose.parse(code) }
func FilePurposeCodes() []string                  { return tFilePurpose.codes() }

// AnnouncementStatus 是 announcements.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type AnnouncementStatus int16

var tAnnouncementStatus = newTable("AnnouncementStatus", []pair{{AnnounceDraft, "draft"}, {AnnouncePublished, "published"}, {AnnounceWithdrawn, "withdrawn"}})

func (v AnnouncementStatus) String() string { return tAnnouncementStatus.str(int16(v)) }
func (v AnnouncementStatus) Code() string   { return tAnnouncementStatus.code(int16(v)) }
func (v AnnouncementStatus) Valid() bool    { return tAnnouncementStatus.valid(int16(v)) }
func (v AnnouncementStatus) MarshalJSON() ([]byte, error) {
	return tAnnouncementStatus.marshalJSON(int16(v))
}
func (v *AnnouncementStatus) UnmarshalJSON(b []byte) error {
	return tAnnouncementStatus.unmarshalJSON(b, (*int16)(v))
}
func (v AnnouncementStatus) MarshalText() ([]byte, error) {
	return tAnnouncementStatus.marshalText(int16(v))
}
func (v *AnnouncementStatus) UnmarshalText(b []byte) error {
	return tAnnouncementStatus.unmarshalText(b, (*int16)(v))
}

// ParseAnnouncementStatus 把英文码解析为库里的 int16；AnnouncementStatusCodes 返回全部英文码（按取值升序）。
func ParseAnnouncementStatus(code string) (int16, error) { return tAnnouncementStatus.parse(code) }
func AnnouncementStatusCodes() []string                  { return tAnnouncementStatus.codes() }

// EngineKeyState 是 engine_user_keys.state 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type EngineKeyState int16

var tEngineKeyState = newTable("EngineKeyState", []pair{{EngineKeyGenerated, "generated"}, {EngineKeyRegistered, "registered"}})

func (v EngineKeyState) String() string               { return tEngineKeyState.str(int16(v)) }
func (v EngineKeyState) Code() string                 { return tEngineKeyState.code(int16(v)) }
func (v EngineKeyState) Valid() bool                  { return tEngineKeyState.valid(int16(v)) }
func (v EngineKeyState) MarshalJSON() ([]byte, error) { return tEngineKeyState.marshalJSON(int16(v)) }
func (v *EngineKeyState) UnmarshalJSON(b []byte) error {
	return tEngineKeyState.unmarshalJSON(b, (*int16)(v))
}
func (v EngineKeyState) MarshalText() ([]byte, error) { return tEngineKeyState.marshalText(int16(v)) }
func (v *EngineKeyState) UnmarshalText(b []byte) error {
	return tEngineKeyState.unmarshalText(b, (*int16)(v))
}

// ParseEngineKeyState 把英文码解析为库里的 int16；EngineKeyStateCodes 返回全部英文码（按取值升序）。
func ParseEngineKeyState(code string) (int16, error) { return tEngineKeyState.parse(code) }
func EngineKeyStateCodes() []string                  { return tEngineKeyState.codes() }

// OverheadBearer 是 overhead_bearer 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type OverheadBearer int16

var tOverheadBearer = newTable("OverheadBearer", []pair{{OverheadSeller, "seller"}, {OverheadBuyer, "buyer"}})

func (v OverheadBearer) String() string { return tOverheadBearer.str(int16(v)) }
func (v OverheadBearer) Code() string   { return tOverheadBearer.code(int16(v)) }
func (v OverheadBearer) Valid() bool    { return tOverheadBearer.valid(int16(v)) }
func (v OverheadBearer) MarshalJSON() ([]byte, error) {
	return tOverheadBearer.marshalJSON(int16(v))
}
func (v *OverheadBearer) UnmarshalJSON(b []byte) error {
	return tOverheadBearer.unmarshalJSON(b, (*int16)(v))
}
func (v OverheadBearer) MarshalText() ([]byte, error) {
	return tOverheadBearer.marshalText(int16(v))
}
func (v *OverheadBearer) UnmarshalText(b []byte) error {
	return tOverheadBearer.unmarshalText(b, (*int16)(v))
}

// ParseOverheadBearer 把英文码解析为库里的 int16；OverheadBearerCodes 返回全部英文码（按取值升序）。
func ParseOverheadBearer(code string) (int16, error) { return tOverheadBearer.parse(code) }
func OverheadBearerCodes() []string                  { return tOverheadBearer.codes() }

// ProxyScheme 是 assets.proxy_scheme 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ProxyScheme int16

var tProxyScheme = newTable("ProxyScheme", []pair{{ProxyHTTP, "http"}, {ProxyHTTPS, "https"}, {ProxySOCKS5, "socks5"}})

func (v ProxyScheme) String() string               { return tProxyScheme.str(int16(v)) }
func (v ProxyScheme) Code() string                 { return tProxyScheme.code(int16(v)) }
func (v ProxyScheme) Valid() bool                  { return tProxyScheme.valid(int16(v)) }
func (v ProxyScheme) MarshalJSON() ([]byte, error) { return tProxyScheme.marshalJSON(int16(v)) }
func (v *ProxyScheme) UnmarshalJSON(b []byte) error {
	return tProxyScheme.unmarshalJSON(b, (*int16)(v))
}
func (v ProxyScheme) MarshalText() ([]byte, error) { return tProxyScheme.marshalText(int16(v)) }
func (v *ProxyScheme) UnmarshalText(b []byte) error {
	return tProxyScheme.unmarshalText(b, (*int16)(v))
}

// ParseProxyScheme 把英文码解析为库里的 int16；ProxySchemeCodes 返回全部英文码（按取值升序）。
func ParseProxyScheme(code string) (int16, error) { return tProxyScheme.parse(code) }
func ProxySchemeCodes() []string                  { return tProxyScheme.codes() }

// tables 登记全部码表，供 Catalog 与测试遍历。
var tables = []*table{tUserStatus, tKYCType, tStaffRole, tStaffStatus, tIdentityKind, tProviderResult, tKYCStatus, tSellerStatus, tPayoutAccountKind, tPayoutAccountStatus, tAgreementKind, tSignalKind, tOrigin, tCountMethod, tCatalogStatus, tProtocol, tEndpointStatus, tAssetType, tSourceTag, tListingStatus, tPausedBy, tVerifyStatus, tEngineState, tRouteTier, tReviewType, tReviewStatus, tVerifyTrigger, tVerdict, tQuestionKind, tTimeWindow, tBlockScope, tRouteSource, tKeyStatus, tKeyCreatedVia, tWalletLedger, tWalletTxType, tRefType, tTransferMode, tTransferStatus, tPayChannel, tRechargeStatus, tRechargeEntry, tRefundStatus, tAdjustTarget, tApprovalStatus, tUsageEventSource, tUsageSource, tMeterState, tCallType, tBillingState, tUsageRecordSource, tEntryType, tEntryStatus, tReversalReason, tStatementStatus, tPaidVia, tSettlementStatus, tVoucherType, tSellerAccount, tSellerLedgerType, tFeeScope, tDisputeReason, tDisputeStatus, tRiskSubject, tRiskAction, tRiskStatus, tRelatedSignal, tSyncStatus, tReconcileKind, tActorType, tFileOwnerType, tFilePurpose, tAnnouncementStatus, tEngineKeyState, tOverheadBearer, tProxyScheme,
	tPOStatus, tPOSource, tSupplierType, tPOPaymentTerms, tPOUnusedPolicy, tPOPaymentKind, tPOPaymentStatus, tPOLedgerKind,
	tPODeductionRule, tPODeductionStatus, tPORecoveryKind, tPOStatementStatus,
	tSupplierAppKind, tSupplierAppStatus, tPOInvoiceStatus, tPOInvoiceVerify,
	tCaseStatus, tCaseKind, tCaseResult}
