/**
 * 总览（买家端）与卖家概览（卖家中心）的读取接口（字段以 server/internal/report/console.go、billing/logs.go、asset/dto.go 为准）。
 * - GET /api/console/hall/overview：摘要卡片与待办（只用 buy 与买入类 todos，只用 sell 与卖出类 todos）
 * - GET /api/console/buy/usage：买入趋势（group_by=day）、模型消费 TOP 5（group_by=model）
 * - GET /api/console/buy/logs?page_size=6：最近调用
 * - GET /api/console/sell/revenue：本月成交与成交趋势（group_by=day）、挂牌表现（group_by=listing）
 * - GET /api/console/sell/listings、/sell/quality：挂牌状态与近 1 小时质量档位
 * 这里只声明总览所需的用量、挂牌和质量报告字段。
 */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, Page, Ppm, SourceTag } from '../types'

/* ---- /hall/overview ---- */

export interface BuyStat {
  req_n: number
  success_n: number
  success_rate_ppm: Ppm | null
  avg_duration_ms: number | null
  avg_ttft_ms: number | null
  in_tokens: number
  out_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  total_tokens: number
  cost_micros: Micro
  estimated_n: number
  platform_billed_n: number
  /**
   * 官方参考价对比：计费成功且模型有官方参考价的调用，按官方参考价估算的成本、这批调用的实付。
   * 省下 = ref_cost − ref_base（可为负 = 多付）；旧接口没有。
   */
  ref_cost_micros?: Micro
  ref_base_micros?: Micro
}

/** 总览「本月」：本月成交、较官方参考价省下、供货来源 */
export interface BuyMonth extends BuyStat {
  /** 本月 1 日（北京时间） */
  from: string
  /** 本月计费成功的调用命中过的卖家数、挂牌数 */
  seller_n: number
  listing_n: number
  /** 按来源的本月实付：official 官方直连、relay 中转、self 平台自营 */
  by_source_cost_micros: { official: Micro; relay: Micro; self: Micro }
}

export interface SellStat {
  req_n: number
  success_n: number
  success_rate_ppm: Ppm | null
  in_tokens: number
  out_tokens: number
  /** 成交额 = 平台服务费 + 卖家应结 */
  gross_micros: Micro
  platform_fee_micros: Micro
  /** 应结 */
  income_micros: Micro
}

export interface SellerBalances {
  pending_micros: Micro
  payable_micros: Micro
  requested_micros: Micro
  settled_micros: Micro
  transferred_micros: Micro
  debt_micros: Micro
  /** 待结算里属于验真补偿的部分（卖家协议 2026-11-24 版生效前的验真、抽检按挂牌价结给卖家，生效后不再产生；展示口径） */
  probe_pending_micros?: Micro
}

/**
 * 待办类型：arrears（欠款，调用被拦）、refund_settling（退款等待在途结算，调用暂停）——这两类 level=danger 排最前；
 * low_balance、keys_expiring、used_listing_unavailable、dispute_decided（争议有结果、还在申诉期）、dispute_seller_replied（卖家已回应、可补充材料）、
 * kyc_cap_near（接近未实名充值上限）、offline_voucher_missing（对公转账订单未传凭证）（买入侧）；
 * listings_rejected、listings_degraded、listings_paused_by_platform、statements_pending_confirm、settlement_returned、
 * settlement_invoice_pending（待上传发票）（卖出侧）；kyc_expiring（实名证件 30 天内到期，两侧都显示）
 */
export interface OverviewTodo {
  type: string
  count: number
  /** 前端路由（可带查询串） */
  target: string
  /** settlement_returned、只有一张的 settlement_invoice_pending 时为结算申请号 */
  ref?: string
  /** 有期限的待办（待开票自动取消、证件到期）：最近的截止时间与剩余天数 */
  due_at?: ISOTime
  days_left?: number
  /** danger：调用已被拦（欠款、退款等待期），标红放最前；warn：卖家待办里有时限要尽快处理的（争议待回应、收款账户核验失败） */
  level?: 'danger' | 'warn'
  /** 欠款金额、未实名还可充多少 */
  amount_micros?: Micro
}

/** 买家上手进度（server/internal/report/console.go Onboarding）：按事实判断，不另存 */
export interface BuyerOnboarding {
  recharged: boolean
  first_recharge_micros: Micro | null
  has_key: boolean
  /** 有过一次计费成功的调用 */
  called: boolean
  /** 建过 Key 且调用成功过 */
  done: boolean
}

export interface HallOverview {
  user_id: ID
  kyc_type: 'none' | 'individual' | 'enterprise'
  can_sell: boolean
  buy: {
    /** 余额 = 充值余额 + 赠送余额 */
    balance_micros: Micro
    cash_balance_micros: Micro
    gift_balance_micros: Micro
    alert_threshold_micros: Micro | null
    low_balance: boolean
    in_arrears: boolean
    today: BuyStat
    yesterday: BuyStat
    /** 昨日同时段（环比口径） */
    yesterday_same_period: BuyStat
    /** 今日消耗较昨日同时段，ppm；昨日为 0 时 null */
    cost_change_ppm: Ppm | null
    /** 总览「快速开始」卡片的进度：done 为真时总览不再显示；旧接口没有 */
    onboarding?: BuyerOnboarding
    /** 本月汇总；旧接口没有 */
    month?: BuyMonth
  }
  /** 未开通卖出能力为 null */
  sell: {
    today: SellStat
    yesterday: SellStat
    yesterday_same_period: SellStat
    gross_change_ppm: Ppm | null
    balances: SellerBalances
    fee_rate_ppm: Ppm | null
    hold_days: number | null
  } | null
  todos: OverviewTodo[]
}

/* ---- /buy/usage ---- */

export interface UsageItem extends BuyStat {
  day?: string
  model_code?: string
  /** group_by=seller：卖家；拦截、未命中挂牌的那一行 seller_id 为空 */
  seller_id?: ID
  seller_name?: string
  self_operated?: boolean
  /** 占区间消费金额的比例 */
  share_ppm: Ppm | null
}

export interface UsageResp {
  from: string
  to: string
  group_by: string
  summary: BuyStat
  items: UsageItem[]
}

/* ---- /buy/logs ---- */

export interface RecentCall {
  request_id: string
  request_time: ISOTime
  model_code: string
  listing_short_code: string | null
  /** 资产名称（卖家展示名） */
  seller_name: string | null
  self_operated: boolean
  source_tag: SourceTag | null
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  cost_micros: Micro
  duration_ms: number | null
  status_code: number | null
  success: boolean
  error_code: string | null
  billing_state: string
  /** 按该模型当前官方参考价估算的同量成本；失败、未计费或没有参考价为 null */
  ref_cost_micros?: Micro | null
}

/* ---- /sell/revenue ---- */

export interface RevenueItem extends SellStat {
  day?: string
  model_code?: string
  listing?: { listing_id: ID; short_code: string; model_code: string; asset_name: string; source_tag: SourceTag }
  /** 当日冲正（负数，按日分组时给出） */
  reversal_micros?: Micro
}

export interface RevenueResp {
  from: string
  to: string
  group_by: string
  summary: SellStat
  /** 区间内的验真补偿（已含在 summary 的成交额与应结里） */
  probe_income_micros?: Micro
  balances: SellerBalances
  fee_rate_ppm: Ppm | null
  items: RevenueItem[]
}

/* ---- /sell/listings、/sell/quality（子集） ---- */

export interface OverviewListing {
  id: ID
  asset_id: ID
  asset_name: string
  model_code: string
  short_code: string | null
  status: string
  pause_reason: string | null
  source_tag: SourceTag
  price: { price_in_micros_per_m: MicroPerMTok; price_out_micros_per_m: MicroPerMTok } | null
  verify_status: string | null
  metrics_1h: { success_rate_ppm: Ppm | null; sample_n: number }
  metrics_24h: { success_rate_ppm: Ppm | null; sample_n: number }
  stats_24h: { requests: number; gross_amount_micros: Micro }
  route_tier: 'normal' | 'fallback'
}

export interface QualityBrief {
  listing_id: ID
  /** normal 正常、degraded 降权、fallback 兜底 */
  quality_tier: 'normal' | 'degraded' | 'fallback' | string
}

export const getHallOverview = (opts?: RequestOptions) => http.get<HallOverview>('/console/hall/overview', opts)
/** from / to 为北京时间日期 YYYY-MM-DD；按天最多 31 天 */
export const getBuyUsage = (q: { from?: string; to?: string; group_by: 'day' | 'model' | 'seller' }, opts?: RequestOptions) =>
  http.get<UsageResp>('/console/buy/usage', { ...opts, query: { ...q } })
export const getRecentCalls = (pageSize = 6, opts?: RequestOptions) =>
  http.get<Page<RecentCall>>('/console/buy/logs', { ...opts, query: { page_size: pageSize } })
/** 总览「成交回报」轮询：light=1 只取最新几条（最多 20），不算总数与汇总（total 为 -1） */
export const getTradeFeed = (pageSize = 8, opts?: RequestOptions) =>
  http.get<Page<RecentCall>>('/console/buy/logs', { ...opts, query: { page_size: pageSize, light: 1 } })
/** 最多 92 天 */
export const getSellRevenue = (q: { from?: string; to?: string; group_by: 'day' | 'listing' }, opts?: RequestOptions) =>
  http.get<RevenueResp>('/console/sell/revenue', { ...opts, query: { ...q } })
export const getOverviewListings = (opts?: RequestOptions) =>
  http.get<Page<OverviewListing>>('/console/sell/listings', { ...opts, query: { page_size: 100 } })
export const getOverviewQuality = (opts?: RequestOptions) =>
  http.get<{ items: QualityBrief[] }>('/console/sell/quality', opts)
