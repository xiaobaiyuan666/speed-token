/**
 * 交易大厅里需要登录的部分（/api/console/hall/*）
 * 使用页面：快速买入面板、总览、上架向导第 2 步定价提示。
 */
import { http, type RequestOptions } from '../http'
import type { ModelKind } from '@/utils/model-kind'
import type { ID, ISOTime, Micro, MicroPerMTok } from '../types'
import type { QuoteOverhead } from '../market'

/* ---- 快速买入面板（字段以 server/internal/market/quickbuy.go、apikey/module.go 为准） ---- */

export interface QuickBuyQuery {
  model: string
  /** 指定挂牌短码；不传为智能路由 */
  listing?: string
  /** 指定挂牌失败时改走智能路由一次（调用示例多一行 X-ST-Fallback: smart） */
  fallback?: 'smart'
  expected_price_id?: ID
}

export interface QuickBuyPriceRange {
  in_min_micros_per_m: MicroPerMTok
  in_max_micros_per_m: MicroPerMTok
  out_min_micros_per_m: MicroPerMTok
  out_max_micros_per_m: MicroPerMTok
  listings: number
}

/** 可用 Key 摘要（启用、未过期、模型范围覆盖该模型；按最近使用排序，第一个 default = true） */
export interface QuickBuyKey {
  id: ID
  name: string
  prefix: string
  tail: string
  /** Key 级来源偏好；official_only 时面板「只用官方直连挂牌」勾选置灰 */
  route_source: 'any' | 'official_only'
  quota_limit_micros: Micro | null
  quota_used_micros: Micro
  expires_at: ISOTime | null
  last_used_at: ISOTime | null
  default: boolean
}

/** 调用示例的键：curl_openai、python_openai、typescript_openai、curl_anthropic、python_anthropic、typescript_anthropic、claude_code */
export type QuickBuyExampleKey =
  | 'curl_openai'
  | 'python_openai'
  | 'typescript_openai'
  | 'curl_anthropic'
  | 'python_anthropic'
  | 'typescript_anthropic'
  | 'claude_code'
  /** /v1/responses 的 curl、Codex CLI 的 config.toml 写法 */
  | 'curl_responses'
  | 'codex'
  /** 向量模型（/v1/embeddings）、重排模型（/v1/rerank）的示例；这两类模型的 examples 只有这几项 */
  | 'curl_embeddings'
  | 'python_embeddings'
  | 'typescript_embeddings'
  | 'curl_rerank'
  | 'python_rerank'
  | 'typescript_rerank'

export interface QuickBuyPanel {
  model_code: string
  /** chat / embedding / rerank（旧后端没有时按 chat） */
  kind?: ModelKind
  mode: 'smart' | 'pinned'
  /** 请求里 model 的写法：智能路由为模型名，指定挂牌为「模型@短码」 */
  model_param: string
  /** OpenAI 格式接入地址（…/v1） */
  base_url: string
  /** Anthropic 格式接入地址（不带 /v1） */
  anthropic_base_url: string
  listing: {
    listing_id: ID
    short_code: string
    asset_name: string
    source_tag: 'official' | 'relay'
    self_operated: boolean
    price_in_micros_per_m: MicroPerMTok
    price_out_micros_per_m: MicroPerMTok
    privacy_notice_code: string | null
    fallback_header: string
  } & Partial<QuoteOverhead> | null
  /** 账号级「只用官方直连挂牌」 */
  official_only: boolean
  /** 该模型在售官方直连挂牌数（排除本人） */
  official_listings: number
  /** 开了只用官方直连但没有官方挂牌：请求会 503 */
  no_official_warning: boolean
  /** 账号级「允许附加提示词的挂牌」；smart_range 按它算 */
  allow_overhead?: boolean
  /** 没开 allow_overhead，而可命中的挂牌都是附加提示词由买家承担：智能路由会 503 no_clean_listing */
  no_clean_warning?: boolean
  smart_range: QuickBuyPriceRange | null
  smart_range_any: QuickBuyPriceRange | null
  smart_range_official: QuickBuyPriceRange | null
  /** 智能路由且未开只用官方直连（或指定了中转挂牌）：relay_privacy */
  privacy_notice_code: string | null
  /** 有 Anthropic 原生协议的可命中挂牌 */
  messages_native: boolean
  has_key: boolean
  keys: QuickBuyKey[]
  /** 充值余额（可退 + 转入） */
  cash_balance_micros: Micro
  gift_balance_micros: Micro
  low_balance_threshold_micros: Micro
  min_balance_micros: Micro
  balance_enough: boolean
  /** 只剩赠送余额而可能命中第三方挂牌（赠送余额仅限自营） */
  gift_only_warning: boolean
  /** buy_requires_kyc 打开且未实名 */
  kyc_required: boolean
  /** Key 位置是占位符 {{SPEEDTOKEN_API_KEY}}，前端替换 */
  examples: Partial<Record<QuickBuyExampleKey, string>>
  response_headers: string[]
}

/** 调用示例里 Key 的占位符（后端 market.KeyPlaceholder） */
export const QUICK_BUY_KEY_PLACEHOLDER = '{{SPEEDTOKEN_API_KEY}}'

/** 一键创建的响应（与控制台创建 Key 的响应结构相同：Key 摘要 + 只出现这一次的明文 secret） */
export interface QuickBuyKeyResp {
  id: ID
  name: string
  key_prefix: string
  key_tail: string
  key_masked: string
  /** 明文只在本次响应返回；同一幂等键重放时为 null */
  secret: string | null
  /** 买家的引擎侧用户是否就绪；false 时调用会暂时返回 503 */
  engine_ready: boolean
}

/* 总览：GET /api/console/hall/overview 的类型与读取函数在 ./overview.ts（所有），这里转出保持原导入路径可用 */
export { getHallOverview, type HallOverview, type OverviewTodo } from './overview'

/** 定价提示（server/internal/pricing/hint.go 的 Hint；第 2 步、挂牌和资产详情页改价） */
export interface SellHintPair {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
}
export interface SellHint {
  model_code: string
  display_name: string
  vendor: string
  origin: string
  /** 模型启用且已登记验真基线（没有基线的模型不能上架） */
  listable: boolean
  /** 对话模型还没有验真基线：上架走「首个上架采集」，验真后转人工审核 */
  baseline_pending?: boolean
  /** 官方参考价（四项） */
  ref: SellHintPair & { price_cache_read_micros_per_m: MicroPerMTok; price_cache_write_micros_per_m: MicroPerMTok }
  /** 限价上限、下限 */
  cap: SellHintPair
  floor: SellHintPair
  /** 排除本人挂牌后综合单价最低的那一对价格；没有在售挂牌为 null */
  market_min: SellHintPair | null
  market_min_composite_micros_per_m: MicroPerMTok | null
  /** 平台指导价；成交样本不足为 null */
  guide: SellHintPair | null
  /** 综合单价权重：(in × 输入价 + out × 输出价) ÷ (in + out) */
  composite_weights: { in: number; out: number }
  suspicious_discount_ppm: number
  /** 该卖家当前生效的服务费率（收入试算） */
  fee_rate_ppm: number | null
  default_rpm: number
  default_tpm: number
  price_raise_notice_hours: number
  price_change_daily_max: number
  /** 模型类型；embedding / rerank 只填输入价（输出价提交 0） */
  kind?: ModelKind
  computed_at: string
}

/** API Key 创建 / 重置弹窗的调用示例：与快速买入同一生成函数，Key 为占位符 */
export interface KeyExamples {
  model: string
  /** param 按传入的模型 / recent 近 30 天用得最多 / popular 在售挂牌最多 / none 没有可用模型 */
  model_source: 'param' | 'recent' | 'popular' | 'none'
  /** 传了 Key 限定的模型但都已下架或停用，示例退回了别的模型 */
  scope_unavailable?: boolean
  base_url: string
  anthropic_base_url: string
  examples: Partial<Record<QuickBuyExampleKey, string>>
  /** 示例模型的类型 */
  kind?: ModelKind
}
/** models：Key 限定的模型范围，后端取第一个仍在启用的；都不在了退回近 30 天 / 在售最多的模型 */
export const getKeyExamples = (models?: string[], opts?: RequestOptions) =>
  http.get<KeyExamples>('/console/hall/examples', { ...opts, query: { model: models?.length ? models.join(',') : undefined } })

export const getQuickBuy = (q: QuickBuyQuery, opts?: RequestOptions) =>
  http.get<QuickBuyPanel>('/console/hall/quick-buy', { ...opts, query: { ...q } })
/** 默认设置一键创建（名称「默认 Key」、不限额、全部模型、永不过期）。首次创建须 disclosure_ack: true，否则 400 next=disclosure_ack */
/** official_only：注册时勾了「只用官方直连挂牌」，快速开始页建的 Key 来源偏好设为只用官方直连 */
export const createQuickBuyKey = (body: { disclosure_ack?: boolean; official_only?: boolean } = {}, opts?: RequestOptions) =>
  http.post<QuickBuyKeyResp>('/console/hall/quick-buy/key', body, { idempotencyKey: true, ...opts })
export const getSellHint = (model: string, opts?: RequestOptions) => http.get<SellHint>('/console/hall/sell-hint', { ...opts, query: { model } })

/** 快速开始页的默认模型：在售自营 / 官方直连挂牌里近 7 天成交最多的模型；selfOnly 只在自营里挑（只有体验额度时用）；model_code 为空 = 没有 */
export interface RecommendedModel {
  model_code: string
  source: 'volume' | 'listed' | 'none'
}
export const getRecommendedModel = (opts?: RequestOptions & { selfOnly?: boolean }) =>
  http.get<RecommendedModel>('/console/hall/recommended', { ...opts, query: { self_only: opts?.selfOnly ? '1' : undefined } })

/* ---- 自选存到账号（server/internal/market/watchlist.go） ---- */

export interface Watchlist {
  model_codes: string[]
  updated_at: ISOTime | null
}

export const getWatchlist = (opts?: RequestOptions) => http.get<Watchlist>('/console/hall/watchlist', opts)
/** merge 为 true 时只增补 model_codes，明确取消的模型放在 remove_codes 中。 */
export const putWatchlist = (model_codes: string[], merge = false, opts?: RequestOptions, remove_codes: string[] = []) =>
  http.put<Watchlist>('/console/hall/watchlist', { model_codes, merge, ...(remove_codes.length ? { remove_codes } : {}) }, opts)

/** 账号内所有自选模型共用的站内信提醒。降幅为整数百分比。 */
export interface WatchAlertSettings {
  supply_enabled: boolean
  drop_enabled: boolean
  drop_percent: number
}

export const getWatchAlerts = (opts?: RequestOptions) =>
  http.get<WatchAlertSettings>('/console/hall/watch-alerts', opts)

export const putWatchAlerts = (settings: WatchAlertSettings, opts?: RequestOptions) =>
  http.put<WatchAlertSettings>('/console/hall/watch-alerts', settings, opts)
