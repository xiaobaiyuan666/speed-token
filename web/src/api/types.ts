/**
 * 接口通用类型与约定
 * - ID：BIGINT 雪花 ID 超过 JS 安全整数，JSON 里一律用字符串。
 * - 金额：BIGINT 微元，JSON 数字（远小于 2^53，安全）。前端只用 Money 组件或 utils/format 展示，不做浮点运算。
 * - 单价：微元 / 百万 token；费率：ppm（百万分比）。
 * - 时间：ISO 8601 字符串（带时区）。
 * - 状态：字符串状态码（与状态机同名，如 "LISTED"）；库里是 SMALLINT，由后端转换。
 * - 列表：请求 page、page_size；响应 Page<T>。
 */
export type {
  ListingStatus,
  PauseReason,
  VerifyStatus,
  RechargeStatus,
  StatementStatus,
  SettlementStatus,
  DisputeStatus,
  KycStatus,
  KycType,
  SellAbilityStatus,
  PayoutAccountStatus,
  IncomeEntryLabel,
  BillingStatus,
} from '@/utils/status'

export type ID = string
/** 微元：1 元 = 1,000,000 */
export type Micro = number
/** 微元 / 百万 token */
export type MicroPerMTok = number
/** 百万分比：5% = 50,000 */
export type Ppm = number
/** ISO 8601 */
export type ISOTime = string

export interface PageQuery {
  page?: number
  page_size?: number
}

export interface Page<T> {
  items: T[]
  total: number
  page: number
  page_size: number
}

/** 来源标签：official 官方直连、relay 中转 */
export type SourceTag = 'official' | 'relay'
/** 上游协议 */
export type Protocol = 'openai' | 'anthropic'
/** 模型产地 */
export type Origin = 'domestic' | 'overseas'
/** 后台角色：运营、财务、超管 */
export type AdminRole = 'ops' | 'finance' | 'super'

/** 四项单价（listing_prices） */
export interface PriceSet {
  price_in: MicroPerMTok
  price_out: MicroPerMTok
  price_cache_read: MicroPerMTok
  price_cache_write: MicroPerMTok
  /** 仅用于显示：false 时报价表缓存两列显示「—」 */
  cache_supported: boolean
}

/** 附加提示词由谁承担：seller 纯净计费（平台扣除卖家上游注入的附加提示词，不计费）；buyer 附加提示词计入买家费用（挂牌公示） */
export type OverheadBearer = 'seller' | 'buyer'

/**
 * 挂牌的附加提示词字段（asset.ListingDTO，卖家与管理端共用）。
 * overhead_tokens 是平台实测的生效上限 max（计费扣减上限、核对、余额预检用），null = 未实测（按 0）；
 * overhead_cost_micros 是每次期望成本（中位数 × 按缓存命中折算的输入价），overhead_cost_max_micros 是全价上限（max × 输入价）；只作展示。
 */
export interface ListingOverhead {
  overhead_bearer: OverheadBearer
  /** 公示中的承担方式变更（seller→buyer 到 overhead_bearer_effective_at 生效） */
  overhead_bearer_pending: OverheadBearer | null
  overhead_bearer_effective_at: ISOTime | null
  overhead_tokens: number | null
  overhead_last_tokens: number | null
  overhead_baseline_tokens: number | null
  overhead_measured_at: ISOTime | null
  /** 分布最小值、中位数（比价用）、是否不固定 */
  overhead_min_tokens: number | null
  overhead_median_tokens: number | null
  overhead_unstable: boolean
  /** 附加部分缓存命中比例（ppm）与来源 */
  overhead_cache_hit_ppm: number | null
  /** verification 验真（第一个样本，冷缓存保守估计）；traffic 买家实际流量；liveness 平台探活 */
  overhead_cache_source: 'verification' | 'traffic' | 'liveness' | null
  overhead_cost_micros: Micro | null
  overhead_cost_max_micros: Micro | null
}

/** 卖家出站代理类型：http / https / socks5（socks5h 由后端归一为 socks5，一律由代理做远端 DNS） */
export type ProxyScheme = 'http' | 'https' | 'socks5'

/**
 * 卖家出站代理的对外形式（asset.ProxyView，卖家与管理端共用）。不含凭证，只说是否配了账号。
 * failures_24h / last_failure_reason / last_failure_at 是 egress 近 24 小时记下的代理链路失败，只在资产详情（含管理端）里有。
 * failures_24h 是拒绝记录条数（同一 host、port、ip、reason 5 秒内只记一行），不是失败请求数。
 */
export interface ProxyView {
  scheme: ProxyScheme
  host: string
  port: number
  auth_configured: boolean
  failures_24h?: number
  /** proxy_forbidden / proxy_unreachable / proxy_auth_failed / proxy_refused / proxy_unavailable / upstream_redirect / upstream_tls_failed */
  last_failure_reason?: string
  last_failure_at?: ISOTime
}

/** 卖家填写的出站代理（请求体）：分栏填写；也可只填 url（scheme://[user:pass@]host:port），二选一 */
export interface ProxyInput {
  url?: string
  scheme?: ProxyScheme
  host?: string
  port?: number
  username?: string
  password?: string
}

/** 通用的「必填原因」请求体 */
export interface ReasonBody {
  reason: string
}

/** 通用的空响应 */
export type Empty = Record<string, never> | undefined

/**
 * 挂牌数据政策（后端 platform/datapolicy，键与采购单 data_terms 相同）。
 * 每一项 null = 该项「未声明」；整个政策为 null = 全部未声明。这是卖家的自我声明，平台无法核实。
 */
export type DataRetention = 'none' | 'temporary' | 'stored'
export type DataRegion = 'domestic' | 'overseas'
export interface DataPolicy {
  retention: DataRetention | null
  retention_days: number | null
  training: boolean | null
  region: DataRegion | null
  /** https 网址；官方直连挂牌通常填厂商的数据政策页 */
  policy_url: string | null
  /** 补充说明（≤ 200 字） */
  note: string | null
}

/** 挂牌数据政策的公示字段（卖家、管理端、公开接口共用；公开接口另有 data_policy_source） */
export interface ListingDataPolicy {
  data_policy?: DataPolicy | null
  /** 公示中的变更（对买家更不利的，到 data_policy_effective_at 生效）；各项都是 null = 届时撤回全部声明 */
  data_policy_pending?: DataPolicy | null
  data_policy_effective_at?: ISOTime | null
  data_policy_updated_at?: ISOTime | null
}

/** 卖家提交的数据政策（请求体）：缺省或 null 的项 = 未声明；未知键后端返回 400 */
export type DataPolicyInput = Partial<DataPolicy>
