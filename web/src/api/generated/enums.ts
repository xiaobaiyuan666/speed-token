// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。
// 后端 internal/platform/enum 的英文码（按库里取值升序）。

export type ActorType = 'user' | 'staff' | 'system'

export type ApprovalStatus = 'pending' | 'approved' | 'rejected'

export type AssetType = 'llm_channel' | 'biz_api' | 'mcp_server'

export type EngineState = 'not_synced' | 'blocked' | 'active' | 'sync_failed'

export type EntryStatus = 'booked' | 'reconciled' | 'released' | 'reversed'

export type EntryType = 'deal' | 'probe' | 'reversal' | 'rebate' | 'compensation' | 'adjustment'

export type HoldFlag = 'dispute' | 'related_party' | 'concentration' | 'overdraft' | 'investigation' | 'mismatch' | 'orphan' | 'chargeback' | 'po_recovery'

export type IdentityKind = 'individual' | 'enterprise'

export type KYCStatus = 'pending' | 'need_more' | 'approved' | 'rejected' | 'expired'

export type KYCType = 'none' | 'individual' | 'enterprise'

export type ListingStatus = 'draft' | 'verifying' | 'pending_review' | 'listed' | 'rejected' | 'paused' | 'delisted'

export type ModelKind = 'chat' | 'embedding' | 'rerank'

export type OverheadBearer = 'seller' | 'buyer'

export type PaidVia = 'settlement' | 'transfer'

export type PausedBy = 'seller' | 'operator' | 'risk' | 'system'

export type PayChannel = 'wechat' | 'alipay' | 'offline'

export type PayoutAccountKind = 'corporate' | 'personal'

export type PayoutAccountStatus = 'pending' | 'verified' | 'failed' | 'disabled'

export type Protocol = 'openai' | 'anthropic'

export type ProviderResult = 'not_called' | 'passed' | 'failed'

export type ProxyScheme = 'http' | 'https' | 'socks5'

export type RechargeEntry = 'wallet' | 'quick_buy'

export type RechargeStatus = 'pending' | 'paid' | 'closed' | 'abnormal' | 'refunding' | 'part_refunded' | 'refunded'

export type RefundStatus = 'settling' | 'reviewing' | 'processing' | 'done' | 'rejected' | 'canceled'

export type ReversalReason = 'related_party' | 'self_purchase' | 'finance_void' | 'dispute' | 'chargeback' | 'overdraft_unpaid' | 'investigation' | 'other'

export type ReviewStatus = 'await_verify' | 'pending' | 'need_more' | 'approved' | 'rejected' | 'withdrawn'

export type ReviewType = 'new' | 'config_change' | 'key_change' | 'address_change' | 'proxy_change'

export type RouteTier = 'normal' | 'fallback'

export type SellerStatus = 'none' | 'reviewing' | 'approved' | 'rejected' | 'frozen' | 'exiting' | 'exited'

export type SettlementStatus = 'invoice_pending' | 'reviewing' | 'approved' | 'done' | 'rejected' | 'failed' | 'canceled'

export type SignalKind = 'device' | 'login_ip' | 'pay_account' | 'upstream_host' | 'call_ip' | 'ip_prefix' | 'user_agent' | 'phone'

export type SourceTag = 'official' | 'relay'

export type StatementStatus = 'pending_confirm' | 'confirmed' | 'disputed' | 'locked' | 'paid' | 'voided'

export type Verdict = 'pass' | 'fail' | 'gray'

export type VerifyStatus = 'none' | 'verified' | 'rechecking' | 'suspended'

export type VoucherType = 'enterprise_invoice' | 'individual'
