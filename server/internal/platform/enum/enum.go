// Package enum 是业务库 SMALLINT 状态与枚举列的取值。
//
// 这些取值被多个模块共用（例如 listing 状态被 asset、review、gateway、market 同时读写），所以集中在这里，
// 与 migrations/archive/0001_init.sql 里各列的注释一一对应。值一旦上线不能改，只能追加；新增取值时同时改 SQL 注释并在 README 记录。
// 状态名以各业务模块的状态机为准。0 一般保留为「未设置」。
//
// 对外（JSON、查询参数）一律用英文码，不暴露数字：每组常量在 codes.go 有同名具名类型（如 ListingStatus）、
// String()/Code()、JSON 与 Text 编解码、Parse<类型名>()。新增取值要同时改 codes.go 的码表。
package enum

// ---- 用户与后台（5.2）----

// UserStatus 是 users.status。
const (
	UserActive   int16 = 1 // 正常
	UserDisabled int16 = 2 // 禁用
	UserClosed   int16 = 3 // 注销
)

// KYCType 是 users.kyc_type（取自最近一次通过的实名记录）。
const (
	KYCNone       int16 = 0 // 未实名
	KYCIndividual int16 = 1 // 个人
	KYCEnterprise int16 = 2 // 企业
)

// StaffRole 是 staff.role。超管可以访问所有角色的接口。
const (
	RoleOperator int16 = 1 // 运营
	RoleFinance  int16 = 2 // 财务
	RoleSuper    int16 = 3 // 超管
)

// StaffStatus 是 staff.status。
const (
	StaffActive   int16 = 1
	StaffDisabled int16 = 2
)

// IdentityKind 是 identity_verifications.kind。
const (
	IdentityIndividual int16 = 1
	IdentityEnterprise int16 = 2
)

// ProviderResult 是 identity_verifications.provider_result。
const (
	ProviderNotCalled int16 = 0
	ProviderPassed    int16 = 1
	ProviderFailed    int16 = 2
)

// KYCStatus 是 identity_verifications.status。
const (
	KYCPending  int16 = 1 // PENDING 审核中
	KYCNeedMore int16 = 2 // NEED_MORE 待补充
	KYCApproved int16 = 3 // APPROVED 已通过
	KYCRejected int16 = 4 // REJECTED 已驳回
	KYCExpired  int16 = 5 // EXPIRED 已失效
)

// SellerStatus 是 seller_profiles.status。
const (
	SellerNone      int16 = 0 // NONE 未申请
	SellerReviewing int16 = 1 // REVIEWING 审核中
	SellerApproved  int16 = 2 // APPROVED 已通过
	SellerRejected  int16 = 3 // REJECTED 已驳回
	SellerFrozen    int16 = 4 // FROZEN 已冻结（含退款处理中等，不是观察期）
	SellerExiting   int16 = 5 // EXITING 退出中
	SellerExited    int16 = 6 // EXITED 已退出
)

// PayoutAccountKind 是 payout_accounts.account_kind。
const (
	AccountCorporate int16 = 1 // 对公
	AccountPersonal  int16 = 2 // 对私
)

// PayoutAccountStatus 是 payout_accounts.status。
const (
	PayoutPending  int16 = 1 // 待验证
	PayoutVerified int16 = 2 // 已验证
	PayoutFailed   int16 = 3 // 验证失败
	PayoutDisabled int16 = 4 // 已停用
)

// AgreementKind 是 agreements.kind。
const (
	AgreementUserService int16 = 1 // 用户服务协议
	AgreementSeller      int16 = 2 // 卖家协议
	AgreementPrivacy     int16 = 3 // 隐私政策
)

// SignalKind 是 identity_signals.kind。
const (
	SignalDevice       int16 = 1 // 设备指纹
	SignalLoginIP      int16 = 2 // 登录 IP
	SignalPayAccount   int16 = 3 // 支付账户哈希
	SignalUpstreamHost int16 = 4 // 上游主机名
	SignalCallIP       int16 = 5 // 调用 IP（提到「登录与调用 IP」，底座补的取值）
	SignalIPPrefix     int16 = 6 // 注册与登录 IP 的网段（IPv4 /24、IPv6 /64）
	SignalUA           int16 = 7 // 浏览器 UA 摘要
	SignalPhone        int16 = 8 // 注册手机号（与员工绑定的手机号比对）
)

// ---- 模型目录（5.3）----

// Origin 是 models_catalog.origin。
const (
	OriginDomestic int16 = 1 // 境内
	OriginOverseas int16 = 2 // 境外
)

// CountMethod 是 models_catalog.count_method、request_meters.count_method、usage_records.count_method。
const (
	CountTokenizer int16 = 1
	CountRatio     int16 = 2
)

// CatalogStatus 是 models_catalog.status。
const (
	CatalogEnabled  int16 = 1
	CatalogDisabled int16 = 2
)

// Protocol 是 official_endpoints.protocol、assets.protocol、listings.protocol。
const (
	ProtocolOpenAI    int16 = 1 // OpenAI 兼容，引擎前缀 openai/
	ProtocolAnthropic int16 = 2 // Anthropic 原生，引擎前缀 anthropic/，只挂 Claude 系列
)

// EndpointStatus 是 official_endpoints.status（运营发起、超管复核）。
const (
	EndpointPendingReview int16 = 1 // 待复核
	EndpointEnabled       int16 = 2 // 启用
	EndpointDisabled      int16 = 3 // 停用
)

// ---- 资产与上架（5.4）----

// AssetType 是 assets.type。
const (
	AssetLLMChannel int16 = 1 // llm_channel，唯一取值
	AssetBizAPI     int16 = 2 // 预留
	AssetMCPServer  int16 = 3 // 预留
)

// SourceTag 是 assets.source_tag、listings.source_tag、usage_records.source_tag。
const (
	SourceOfficial int16 = 1 // official 官方直连
	SourceRelay    int16 = 2 // relay 中转
)

// ListingStatus 是 listings.status（7 态）。
const (
	ListingDraft         int16 = 1 // DRAFT
	ListingVerifying     int16 = 2 // VERIFYING
	ListingPendingReview int16 = 3 // PENDING_REVIEW
	ListingListed        int16 = 4 // LISTED
	ListingRejected      int16 = 5 // REJECTED
	ListingPaused        int16 = 6 // PAUSED
	ListingDelisted      int16 = 7 // DELISTED
)

// PausedBy 是 listings.paused_by。
const (
	PausedBySeller   int16 = 1
	PausedByOperator int16 = 2
	PausedByRisk     int16 = 3
	PausedBySystem   int16 = 4
)

// PauseReason 是 listings.pause_reason（TEXT）。
const (
	PauseSeller          = "seller"
	PauseOperator        = "operator"
	PauseUpstreamAuth    = "upstream_auth"
	PauseUnavailable     = "unavailable"
	PauseLowSuccess      = "low_success"
	PauseMetering        = "metering"
	PauseFingerprint     = "fingerprint"
	PauseAddress         = "address"
	PauseReconcile       = "reconcile"
	PauseIdle            = "idle"
	PauseSellerFrozen    = "seller_frozen"
	PauseAccountDisabled = "account_disabled"
	PausePriceCap        = "price_cap"
	PauseOverhead        = "overhead" // 复测发现附加提示词明显变大，运营复核后解除
)

// OverheadBearer 是 listings.overhead_bearer、request_meters.overhead_bearer、usage_records.overhead_bearer：
// 卖家上游每次固定注入的附加提示词（附加量）由谁承担。
const (
	OverheadSeller int16 = 1 // seller 纯净计费：计费时扣除实测附加量
	OverheadBuyer  int16 = 2 // buyer 附加量计入：照常计费，挂牌公示附加量
)

// ProxyScheme 是 assets.proxy_scheme / pending_proxy_scheme：卖家出站代理类型，与 platform/proxyaddr.Scheme 同值。
const (
	ProxyHTTP   int16 = 1 // http
	ProxyHTTPS  int16 = 2 // https
	ProxySOCKS5 int16 = 3 // socks5（socks5h 归一为它，由代理做远端 DNS）
)

// RouteSlot 是 egress_denied_logs.route_slot：反代模式失败记录的槽位（路径里的 f / p）；CONNECT 模式为 NULL。
const (
	RouteSlotFormal  int16 = 1 // f 正式流量
	RouteSlotPending int16 = 2 // p 待生效变更的验真流量
)

// VerifyStatus 是 listings.verify_status。
const (
	VerifyNone       int16 = 0 // 未验真（草稿）
	VerifyVerified   int16 = 1 // verified 已验真
	VerifyRechecking int16 = 2 // rechecking 复验中
	VerifySuspended  int16 = 3 // suspended 已暂停
)

// EngineState 是 listings.engine_state。
const (
	EngineNotSynced  int16 = 0 // 未同步
	EngineBlocked    int16 = 1 // 已同步屏蔽中
	EngineActive     int16 = 2 // 已生效
	EngineSyncFailed int16 = 3 // 同步失败
)

// RouteTier 是 listings.route_tier（写入 deployment 的 order）。
const (
	TierNormal   int16 = 1
	TierFallback int16 = 2
)

// ReviewType 是 listing_reviews.type。
const (
	ReviewNew           int16 = 1 // 新上架
	ReviewConfigChange  int16 = 2 // 改配置
	ReviewKeyChange     int16 = 3 // 换 Key
	ReviewAddressChange int16 = 4 // 换地址
	ReviewProxyChange   int16 = 5 // 换出站代理（assets.pending_kind 同值）
)

// ReviewStatus 是 listing_reviews.status。
const (
	ReviewAwaitVerify int16 = 1 // 待验真
	ReviewPending     int16 = 2 // 待审核
	ReviewNeedMore    int16 = 3 // 待补充
	ReviewApproved    int16 = 4 // 通过
	ReviewRejected    int16 = 5 // 驳回
	ReviewWithdrawn   int16 = 6 // 撤回
)

// VerifyTrigger 是 verification_reports.trigger。
const (
	TriggerListing int16 = 1 // 上架
	TriggerSample  int16 = 2 // 抽检
	TriggerManual  int16 = 3 // 人工
	TriggerDispute int16 = 4 // 争议
	TriggerChange  int16 = 5 // 换 Key 或换地址
)

// Verdict 是 verification_reports.verdict。
const (
	VerdictPass int16 = 1
	VerdictFail int16 = 2
	VerdictGray int16 = 3 // 灰区，需人工
)

// QuestionKind 是 verification_questions.kind。
const (
	QuestionTokenizer  int16 = 1 // 分词样本
	QuestionCapability int16 = 2 // 能力边界
	QuestionSet        int16 = 3 // 题集
	QuestionMeter      int16 = 4 // 计量样本
)

// TimeWindow 是 listing_metrics.time_window（文档列名 window 是 PostgreSQL 保留字，改名 time_window）。
const (
	Window5m  int16 = 1
	Window1h  int16 = 2
	Window24h int16 = 3
	Window7d  int16 = 4
	Window30d int16 = 5
)

// BlockScope 是 gateway_blocklist.scope。
const (
	BlockListing int16 = 1
	BlockUser    int16 = 2
	BlockKey     int16 = 3
)

// ---- Key、钱包、充值（5.5）----

// RouteSource 是 api_keys.route_source、routing_prefs.route_source。
const (
	RouteAny          int16 = 1 // any 不限（默认）
	RouteOfficialOnly int16 = 2 // official_only
)

// KeyStatus 是 api_keys.status。
const (
	KeyEnabled  int16 = 1
	KeyDisabled int16 = 2
	KeyDeleted  int16 = 3
)

// KeyCreatedVia 是 api_keys.created_via。
const (
	KeyViaManual     int16 = 1 // 手动创建
	KeyViaQuickBuy   int16 = 2 // 快速买入面板一键创建
	KeyViaPlayground int16 = 3 // Playground 专用 Key：明文由平台在服务端派生（playground 模块），从不下发浏览器
)

// WalletLedger 是 wallet_transactions.ledger。
const (
	LedgerCashRefundable  int16 = 1 // 充值余额（可退部分）
	LedgerCashTransferred int16 = 2 // 充值余额（转入部分）
	LedgerGift            int16 = 3 // 赠送余额
	LedgerFrozen          int16 = 4 // 冻结（退款处理中）
)

// WalletTxType 是 wallet_transactions.type。
const (
	WTxRecharge       int16 = 1  // 充值
	WTxConsume        int16 = 2  // 消费
	WTxRefund         int16 = 3  // 退款
	WTxGift           int16 = 4  // 赠送
	WTxIncomeTransfer int16 = 5  // 收入转入
	WTxAdjustUp       int16 = 6  // 调增
	WTxAdjustDown     int16 = 7  // 调减
	WTxFreeze         int16 = 8  // 冻结
	WTxUnfreeze       int16 = 9  // 解冻
	WTxDisputeReturn  int16 = 10 // 争议退回
	WTxVoidReturn     int16 = 11 // 不结算退回（全额冲正退回买家）
)

// RefType 是 wallet_transactions.ref_type、seller_ledgers.ref_type、platform_ledgers.ref_type 共用的单据类型。
const (
	RefUsageBatch        int16 = 1  // 入账批次（消费流水按批次 × 买家 × 子余额一条）
	RefRechargeOrder     int16 = 2  // 充值订单
	RefRechargeRefund    int16 = 3  // 充值退款单
	RefIncomeTransfer    int16 = 4  // 收入转余额
	RefAdjustment        int16 = 5  // 调账单
	RefDispute           int16 = 6  // 争议
	RefSettlementEntry   int16 = 7  // 结算明细（冲正、赔付等）
	RefStatement         int16 = 8  // 对账单
	RefSettlementRequest int16 = 9  // 结算申请
	RefPostBatch         int16 = 10 // 卖出收入汇总过账批次
	RefDeposit           int16 = 11 // 保证金登记
	RefFeeRebate         int16 = 12 // 服务费返还
	RefGiftGrant         int16 = 13 // 赠送发放
	RefDebtWriteoff      int16 = 14 // 欠款核销坏账（platform_ledgers bad_debt，ref_id = 买家用户 ID；settlement 写）
	RefPODeposit         int16 = 15 // 平台采购履约保证金收取 / 退还（seller_ledgers deposit，ref_id = po_payments.id；procurement 写）
	RefPORecovery        int16 = 16 // 平台采购追偿：保证金抵扣（ref_id = po_recovery_ledger.id；procurement 写）
	RefCoupon            int16 = 17 // 兑换码兑换赠送余额（ref_id = coupon_codes.id；promo 写）
	RefReferral          int16 = 18 // 邀请奖励赠送余额（ref_id = referral_rewards.id；promo 写）
)

// TransferMode 是 income_transfers.mode。
const (
	TransferAnytime   int16 = 1 // 随时转
	TransferStatement int16 = 2 // 整单转
)

// TransferStatus 是 income_transfers.status。
const (
	TransferDone     int16 = 1 // 已完成
	TransferReview   int16 = 2 // 待复核
	TransferRejected int16 = 3 // 已驳回
)

// PayChannel 是 recharge_orders.channel。
const (
	ChannelWechat  int16 = 1
	ChannelAlipay  int16 = 2
	ChannelOffline int16 = 3 // 对公转账
)

// RechargeStatus 是 recharge_orders.status（7 态）。
const (
	RechargePending      int16 = 1 // PENDING 待支付
	RechargePaid         int16 = 2 // PAID 已支付
	RechargeClosed       int16 = 3 // CLOSED 已关闭
	RechargeAbnormal     int16 = 4 // ABNORMAL 异常待处理
	RechargeRefunding    int16 = 5 // REFUNDING 退款中
	RechargePartRefunded int16 = 6 // PART_REFUNDED 部分退款
	RechargeRefunded     int16 = 7 // REFUNDED 已退款
)

// RechargeEntry 是 recharge_orders.entry。
const (
	EntryWallet   int16 = 1 // 钱包页
	EntryQuickBuy int16 = 2 // 快速买入面板
)

// RefundStatus 是 recharge_refunds.status。
const (
	RefundSettling   int16 = 1 // SETTLING 等待在途结算
	RefundReviewing  int16 = 2 // REVIEWING 待审核
	RefundProcessing int16 = 3 // PROCESSING 渠道退款中
	RefundDone       int16 = 4 // DONE
	RefundRejected   int16 = 5 // REJECTED
	RefundCanceled   int16 = 6 // CANCELED
)

// AdjustTarget 是 adjustments.target_type。
const (
	AdjustWallet       int16 = 1 // 钱包（ledger 取 WalletLedger）
	AdjustSellerLedger int16 = 2 // 卖出收入台账（ledger 取 SellerAccount）
)

// ApprovalStatus 是 adjustments.status 等「发起 + 复核」类单据的通用三态。
const (
	ApprovalPending  int16 = 1 // 待复核
	ApprovalApproved int16 = 2 // 已通过
	ApprovalRejected int16 = 3 // 已驳回
)

// ---- 用量、结算（5.6）----

// UsageEventSource 是 usage_events_raw.source。
const (
	EventCallback  int16 = 1 // 回调
	EventReconcile int16 = 2 // 对账
	EventDaily     int16 = 3 // 日对账补录
)

// UsageSource 是 usage_records.usage_source。
const (
	UsageUpstream  int16 = 1 // upstream 上游
	UsageEstimated int16 = 2 // estimated 估算
	UsagePlatform  int16 = 3 // platform 平台计数（计量交叉校验改判）
	// platform_estimated 平台估算：网关、回调、SpendLogs 都没有 usage 时按平台计数估算
	UsagePlatformEstimated int16 = 4
)

// MeterState 是 usage_records.meter_state。
const (
	MeterConsistent   int16 = 1 // 一致
	MeterRebilled     int16 = 2 // 偏差已改判
	MeterUnderReport  int16 = 3 // 少报
	MeterUnverifiable int16 = 4 // 无法校验
	MeterDeviationRaw int16 = 5 // 偏差未改判（meter_rebill=false 的模型，底座补的取值）
)

// CallType 是 usage_records.call_type。
const (
	CallChat      int16 = 1 // /v1/chat/completions
	CallMessages  int16 = 2 // /v1/messages
	CallResponses int16 = 5 // /v1/responses（3、4 留给 embeddings、rerank）
)

// BillingState 是 usage_records.billing_state。
const (
	BillingCharged      int16 = 1 // 已计费
	BillingFailed       int16 = 2 // 未计费（失败）
	BillingBlocked      int16 = 3 // 未计费（拦截）
	BillingPlatformPaid int16 = 4 // 平台承担（探针）
)

// UsageRecordSource 是 usage_records.source（网关计量为准，回调与 SpendLogs 核对兜底）。
const (
	RecordFromGateway   int16 = 1 // gateway 网关计量（默认，权威）
	RecordFromCallback  int16 = 2 // callback 回调补录
	RecordFromReconcile int16 = 3 // reconcile 对账补录
)

// EntryType 是 settlement_entries.type。
const (
	EntryDeal         int16 = 1 // deal 成交
	EntryProbe        int16 = 2 // probe 探针
	EntryReversal     int16 = 3 // reversal 冲正
	EntryRebate       int16 = 4 // rebate 服务费返还
	EntryCompensation int16 = 5 // compensation 赔付
	EntryAdjustment   int16 = 6 // adjustment 调整
)

// EntryStatus 是 settlement_entries.status（只有四个）。
const (
	EntryBooked     int16 = 1 // booked 已记
	EntryReconciled int16 = 2 // reconciled 已对平
	EntryReleased   int16 = 3 // released 已过观察期
	EntryReversed   int16 = 4 // reversed 已冲正
)

// HoldFlag 是 settlement_entries.hold_flags 的位。任一位为 1 不进 payable。
const (
	HoldDispute       int16 = 1 << 0
	HoldRelatedParty  int16 = 1 << 1
	HoldConcentration int16 = 1 << 2
	HoldOverdraft     int16 = 1 << 3
	HoldInvestigation int16 = 1 << 4
	HoldMismatch      int16 = 1 << 5
	HoldOrphan        int16 = 1 << 6
	HoldChargeback    int16 = 1 << 7
	HoldPORecovery    int16 = 1 << 8 // 供应商有未结的平台采购追偿应收，按金额暂挂其开放市场收入（方案 9.3；procurement 维护）
)

// HoldFlagByName 用于 /settlement-entries/{id}/hold、/release-hold 请求体里的 flag。
var HoldFlagByName = map[string]int16{
	"dispute": HoldDispute, "related_party": HoldRelatedParty, "concentration": HoldConcentration,
	"overdraft": HoldOverdraft, "investigation": HoldInvestigation, "mismatch": HoldMismatch,
	"orphan": HoldOrphan, "chargeback": HoldChargeback,
	"po_recovery": HoldPORecovery,
}

// ReversalReason 是 settlement_entries.reversal_reason。
const (
	ReverseRelatedParty  int16 = 1 // related_party 关联交易确认（全额）
	ReverseSelfPurchase  int16 = 2 // self_purchase 自买兜底（全额）
	ReverseFinanceVoid   int16 = 3 // finance_void 财务判定不结算（全额）
	ReverseDispute       int16 = 4 // 争议裁决退款
	ReverseChargeback    int16 = 5 // 支付争议
	ReverseOverdraft     int16 = 6 // overdraft_unpaid 指定挂牌超支满 debt_writeoff_days 未补足不结算（全额，平台承担、不退买家）
	ReverseInvestigation int16 = 7 // investigation 认定程序成立（全额，按证据覆盖时段，买家按原来源退回）
	ReverseOther         int16 = 9 // 其他
)

// StatementStatus 是 statements.status。
const (
	StatementPendingConfirm int16 = 1 // PENDING_CONFIRM
	StatementConfirmed      int16 = 2 // CONFIRMED
	StatementDisputed       int16 = 3 // DISPUTED
	StatementLocked         int16 = 4 // LOCKED
	StatementPaid           int16 = 5 // PAID
	StatementVoided         int16 = 6 // 作废（/statements/{id}/regenerate 剔除并重出后的原单，底座补的取值）
)

// PaidVia 是 statements.paid_via。
const (
	PaidViaSettlement int16 = 1 // 结算付款
	PaidViaTransfer   int16 = 2 // 整单转入余额
)

// SettlementStatus 是 settlement_requests.status。
const (
	SettleInvoicePending int16 = 1 // INVOICE_PENDING 待开票
	SettleReviewing      int16 = 2 // REVIEWING 待审核
	SettleApproved       int16 = 3 // APPROVED 待付款
	SettleDone           int16 = 4 // DONE 已付款
	SettleRejected       int16 = 5 // REJECTED 已驳回
	SettleFailed         int16 = 6 // FAILED 付款失败
	SettleCanceled       int16 = 7 // CANCELED 已取消
)

// VoucherType 是 settlement_requests.voucher_type。
const (
	VoucherEnterpriseInvoice int16 = 1 // 企业发票
	VoucherIndividual        int16 = 2 // 个人卖家凭证（做法需税务师确认）
)

// SellerAccount 是 seller_ledgers.account。
const (
	SAPending     int16 = 1 // pending 待结算
	SAPayable     int16 = 2 // payable 可用
	SARequested   int16 = 3 // requested 结算申请中
	SASettled     int16 = 4 // settled 已结
	SATransferred int16 = 5 // transferred 已转入余额
	SADebt        int16 = 6 // debt 欠款
	SADeposit     int16 = 7 // deposit 保证金
)

// SellerLedgerType 是 seller_ledgers.type。
const (
	SLDealPosting    int16 = 1  // 成交汇总
	SLRelease        int16 = 2  // 观察期届满转可用
	SLTransfer       int16 = 3  // 转入余额
	SLRequestHold    int16 = 4  // 结算申请占用
	SLRequestRelease int16 = 5  // 结算申请释放
	SLPayout         int16 = 6  // 结算付款
	SLReversal       int16 = 7  // 冲正
	SLCompensation   int16 = 8  // 赔付
	SLDepositIn      int16 = 9  // 保证金缴纳
	SLDepositOut     int16 = 10 // 保证金退还
	SLAdjustment     int16 = 11 // 调整
)

// PlatformAccount 是 platform_accounts.code。
const (
	PAFeeIncome     = "fee_income"     // 服务费收入
	PAMarketingGift = "marketing_gift" // 营销费用（赠金消耗）
	PAVerifyCost    = "verify_cost"    // 验真成本
	PABadDebt       = "bad_debt"       // 坏账
	PAPrepaid       = "prepaid"        // 预收款
	PASelfOperated  = "self_operated"  // 自营收入
)

// FeeScope 是 service_fee_rules.scope。
const (
	FeeScopePlatform int16 = 1 // 平台默认，scope_id = 0
	FeeScopeSeller   int16 = 2 // 卖家特殊
)

// ---- 争议与风控（5.7）----

// DisputeReason 是 disputes.reason。
const (
	DisputeOvercharge  int16 = 1 // 多扣费
	DisputeAbnormal    int16 = 2 // 响应异常
	DisputeQuality     int16 = 3 // 质量不符
	DisputeAdulterated int16 = 4 // 疑似掺假
)

// DisputeStatus 是 disputes.status。
const (
	DisputeOpen          int16 = 1 // OPEN 待初筛
	DisputeSellerReply   int16 = 2 // SELLER_REPLY 待卖家回应
	DisputeArbitrating   int16 = 3 // ARBITRATING 待裁决
	DisputeRejected      int16 = 4 // REJECTED 已驳回
	DisputePartialRefund int16 = 5 // PARTIAL_REFUND 部分退款
	DisputeFullRefund    int16 = 6 // FULL_REFUND 全额退款
	DisputeWithdrawn     int16 = 7 // WITHDRAWN 已撤回
)

// RiskSubject 是 risk_events.subject_type。
const (
	SubjectUser    int16 = 1
	SubjectAsset   int16 = 2
	SubjectListing int16 = 3
	SubjectKey     int16 = 4
)

// RiskAction 是 risk_events.action。
const (
	RiskRecordOnly      int16 = 1 // 仅记录
	RiskAlert           int16 = 2 // 告警
	RiskPauseListing    int16 = 3 // 暂停 listing
	RiskPauseSettlement int16 = 4 // 暂停结算
	RiskBlockKey        int16 = 5 // 拦截 Key
)

// RiskStatus 是 risk_events.status、related_party_links.status。
const (
	RiskPending   int16 = 1 // 待复核
	RiskConfirmed int16 = 2 // 已确认
	RiskDismissed int16 = 3 // 已解除 / 已排除
)

// RelatedSignal 是 related_party_links.signal。
const (
	RelIdentity     int16 = 1 // 实名主体
	RelLegalPerson  int16 = 2 // 法人
	RelPayoutAcct   int16 = 3 // 收款账户
	RelPayerAcct    int16 = 4 // 付款账户
	RelDevice       int16 = 5 // 设备
	RelIP           int16 = 6 // IP
	RelUpstreamHost int16 = 7 // 上游主机名
	RelAccountGroup int16 = 8 // 同一关联账户组（强信号并组或疑似经人工确认）
)

// ---- 引擎同步、审计（5.8）----

// SyncStatus 是 engine_sync_tasks.status。
const (
	SyncPending   int16 = 0 // 待执行
	SyncRunning   int16 = 1 // 执行中
	SyncSucceeded int16 = 2 // 成功
	SyncFailed    int16 = 3 // 失败（重试次数用完，需人工重试）
	SyncAbandoned int16 = 4 // 放弃（被更新版本取代等）
)

// ReconcileKind 是 reconcile_runs.kind。
const (
	ReconcileIncremental int16 = 1 // 增量
	ReconcileDaily       int16 = 2 // 日对账
)

// ActorType 是 audit_logs.actor_type。
const (
	ActorUser   int16 = 1 // 用户
	ActorStaff  int16 = 2 // 后台账号
	ActorSystem int16 = 3 // 系统（含免审自动放行）
)

// FileOwnerType 是 files.owner_type。
const (
	FileOwnerUser  int16 = 1
	FileOwnerStaff int16 = 2
)

// FilePurpose 是 files.purpose。
const (
	FileKYC          int16 = 1 // 实名材料
	FileInvoice      int16 = 2 // 发票
	FileTransferVchr int16 = 3 // 对公转账凭证
	FilePayoutVchr   int16 = 4 // 打款凭证
	FileEvidence     int16 = 5 // 争议、说明材料证据
	FileAgreement    int16 = 6 // 协议正文
	FileSupplierQual int16 = 7 // 平台供应商资质材料（营业执照等）
	FileCaseEvidence int16 = 8 // 认定程序证据包、复测记录的附件（运营上传，披露后卖家可看）
)

// AnnouncementStatus 是 announcements.status。
const (
	AnnounceDraft     int16 = 1
	AnnouncePublished int16 = 2
	AnnounceWithdrawn int16 = 3
)

// EngineKeyState 是 engine_user_keys.state（买家在引擎里的那把 Key，README「引擎侧用户 Key」）。
const (
	EngineKeyGenerated  int16 = 1 // generated 已生成并加密入库，尚未在引擎注册
	EngineKeyRegistered int16 = 2 // registered 已在引擎注册并回读
)

// ---- 上游平台与分组接入----

// PauseUpstreamCost 是 listings.pause_reason：上游成本高于净收入、卖家开启「亏损时暂停挂牌」时系统暂停。
const PauseUpstreamCost = "upstream_cost"

// PlatformType 是 supplier_platforms.platform_type。
const (
	PlatformSub2API int16 = 1 // sub2api
	PlatformNewAPI  int16 = 2 // newapi
	PlatformGeneric int16 = 3 // generic 通用 OpenAI 兼容
)

// SupplierPlatformStatus 是 supplier_platforms.status。
const (
	SupplierPlatformDraft  int16 = 1 // draft 草稿（还没有提交过分组）
	SupplierPlatformActive int16 = 2 // active 正常
	SupplierPlatformPaused int16 = 3 // paused 整体暂停
)

// SyncMode 是 supplier_platforms.sync_mode（成本同步方式）。
const (
	SyncOff    int16 = 0 // off 关闭
	SyncNotify int16 = 1 // notify 仅提醒
	SyncAuto   int16 = 2 // auto 自动跟随
)

// CostSource 是 assets.cost_source；upstream_cost_changes.source 另有 4 reset（恢复同步值）。
const (
	CostSourceSeller     int16 = 1 // seller 卖家填写
	CostSourcePublished  int16 = 2 // published 导入时公布
	CostSourceBillingAPI int16 = 3 // billing_api 倍率接口
	CostSourceReset      int16 = 4 // reset 恢复同步值（只用于变动记录）
)

// SyncState 是 assets.sync_state（上游倍率读取状态）。
const (
	SyncStatePending      int16 = 0 // pending 未开始
	SyncStateOK           int16 = 1 // ok 正常
	SyncStateNotRead      int16 = 2 // not_read 未读取（出站侧拒绝等）
	SyncStateUnsupported  int16 = 3 // unsupported 上游不支持
	SyncStateShapeChanged int16 = 4 // shape_changed 返回结构变了
)

// CostOutcome 是 upstream_cost_changes.outcome。
const (
	CostOutcomeNotified   int16 = 1 // notified 已提醒
	CostOutcomeRepriced   int16 = 2 // repriced 已改价
	CostOutcomePaused     int16 = 3 // paused 已暂停
	CostOutcomeResumed    int16 = 4 // resumed 已恢复
	CostOutcomeNeedSeller int16 = 5 // need_seller 待卖家确认
	CostOutcomePartial    int16 = 6 // partial 部分处理
)

// PlatformType 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type PlatformType int16

var tPlatformType = newTable("PlatformType", []pair{{PlatformSub2API, "sub2api"}, {PlatformNewAPI, "newapi"}, {PlatformGeneric, "generic"}})

func (v PlatformType) String() string               { return tPlatformType.str(int16(v)) }
func (v PlatformType) Code() string                 { return tPlatformType.code(int16(v)) }
func (v PlatformType) Valid() bool                  { return tPlatformType.valid(int16(v)) }
func (v PlatformType) MarshalJSON() ([]byte, error) { return tPlatformType.marshalJSON(int16(v)) }
func (v *PlatformType) UnmarshalJSON(b []byte) error {
	return tPlatformType.unmarshalJSON(b, (*int16)(v))
}
func (v PlatformType) MarshalText() ([]byte, error) { return tPlatformType.marshalText(int16(v)) }
func (v *PlatformType) UnmarshalText(b []byte) error {
	return tPlatformType.unmarshalText(b, (*int16)(v))
}

// ParsePlatformType 把英文码解析为库里的 int16。
func ParsePlatformType(code string) (int16, error) { return tPlatformType.parse(code) }

// SupplierPlatformStatus 的具名类型。
type SupplierPlatformStatus int16

var tSupplierPlatformStatus = newTable("SupplierPlatformStatus", []pair{{SupplierPlatformDraft, "draft"}, {SupplierPlatformActive, "active"}, {SupplierPlatformPaused, "paused"}})

func (v SupplierPlatformStatus) String() string { return tSupplierPlatformStatus.str(int16(v)) }
func (v SupplierPlatformStatus) Code() string   { return tSupplierPlatformStatus.code(int16(v)) }
func (v SupplierPlatformStatus) Valid() bool    { return tSupplierPlatformStatus.valid(int16(v)) }
func (v SupplierPlatformStatus) MarshalJSON() ([]byte, error) {
	return tSupplierPlatformStatus.marshalJSON(int16(v))
}
func (v *SupplierPlatformStatus) UnmarshalJSON(b []byte) error {
	return tSupplierPlatformStatus.unmarshalJSON(b, (*int16)(v))
}

// SyncMode 的具名类型（0 off 有定义，编码为 "off"）。
type SyncMode int16

var tSyncMode = newTable("SyncMode", []pair{{SyncOff, "off"}, {SyncNotify, "notify"}, {SyncAuto, "auto"}})

func (v SyncMode) String() string                { return tSyncMode.str(int16(v)) }
func (v SyncMode) Code() string                  { return tSyncMode.code(int16(v)) }
func (v SyncMode) Valid() bool                   { return tSyncMode.valid(int16(v)) }
func (v SyncMode) MarshalJSON() ([]byte, error)  { return tSyncMode.marshalJSON(int16(v)) }
func (v *SyncMode) UnmarshalJSON(b []byte) error { return tSyncMode.unmarshalJSON(b, (*int16)(v)) }

// ParseSyncMode 把英文码解析为库里的 int16。
func ParseSyncMode(code string) (int16, error) { return tSyncMode.parse(code) }

// CostSource 的具名类型（含变动记录专用的 4 reset）。
type CostSource int16

var tCostSource = newTable("CostSource", []pair{{CostSourceSeller, "seller"}, {CostSourcePublished, "published"}, {CostSourceBillingAPI, "billing_api"}, {CostSourceReset, "reset"}})

func (v CostSource) String() string                { return tCostSource.str(int16(v)) }
func (v CostSource) Code() string                  { return tCostSource.code(int16(v)) }
func (v CostSource) Valid() bool                   { return tCostSource.valid(int16(v)) }
func (v CostSource) MarshalJSON() ([]byte, error)  { return tCostSource.marshalJSON(int16(v)) }
func (v *CostSource) UnmarshalJSON(b []byte) error { return tCostSource.unmarshalJSON(b, (*int16)(v)) }

// SyncState 的具名类型（0 pending 有定义）。
type SyncState int16

var tSyncState = newTable("SyncState", []pair{{SyncStatePending, "pending"}, {SyncStateOK, "ok"}, {SyncStateNotRead, "not_read"},
	{SyncStateUnsupported, "unsupported"}, {SyncStateShapeChanged, "shape_changed"}})

func (v SyncState) String() string                { return tSyncState.str(int16(v)) }
func (v SyncState) Code() string                  { return tSyncState.code(int16(v)) }
func (v SyncState) Valid() bool                   { return tSyncState.valid(int16(v)) }
func (v SyncState) MarshalJSON() ([]byte, error)  { return tSyncState.marshalJSON(int16(v)) }
func (v *SyncState) UnmarshalJSON(b []byte) error { return tSyncState.unmarshalJSON(b, (*int16)(v)) }

// CostOutcome 的具名类型。
type CostOutcome int16

var tCostOutcome = newTable("CostOutcome", []pair{{CostOutcomeNotified, "notified"}, {CostOutcomeRepriced, "repriced"}, {CostOutcomePaused, "paused"},
	{CostOutcomeResumed, "resumed"}, {CostOutcomeNeedSeller, "need_seller"}, {CostOutcomePartial, "partial"}})

func (v CostOutcome) String() string               { return tCostOutcome.str(int16(v)) }
func (v CostOutcome) Code() string                 { return tCostOutcome.code(int16(v)) }
func (v CostOutcome) Valid() bool                  { return tCostOutcome.valid(int16(v)) }
func (v CostOutcome) MarshalJSON() ([]byte, error) { return tCostOutcome.marshalJSON(int16(v)) }
func (v *CostOutcome) UnmarshalJSON(b []byte) error {
	return tCostOutcome.unmarshalJSON(b, (*int16)(v))
}

func init() {
	tables = append(tables, tPlatformType, tSupplierPlatformStatus, tSyncMode, tCostSource, tSyncState, tCostOutcome)
}
