/**
 * 交易大厅、模型详情（公开接口 /api/market/*，游客可访问）。
 * 字段以后端 server/internal/market/public.go 为准：
 * 单价 *_micros_per_m（微元 / 百万 token）、成功率 *_ppm（百万分比，990000 = 99%）、样本不足为 null（显示「—」）。
 */
import { http, requestRaw, p, type RequestOptions } from './http'
import type { ModelKind } from '@/utils/model-kind'
import type { CapsPromise, CapsView } from '@/utils/caps'
import type { GradeBadge, SellerRecord } from './trust'
import type { DataPolicy, ID, ISOTime, ListingDataPolicy, Micro, MicroPerMTok, Origin, OverheadBearer, Protocol, SourceTag, VerifyStatus } from './types'

/** 综合单价权重：综合单价 = (in × 输入价 + out × 输出价) ÷ (in + out)（配置项 composite_price_weights） */
export interface CompositeWeights {
  in: number
  out: number
}

/** 实名类型（报价表「卖家」列图标） */
export type SellerKycType = 'none' | 'individual' | 'enterprise'

/** 质量档位（近 1 小时窗口）：正常 / 降权 / 兜底 */
export type QualityTier = 'normal' | 'degraded' | 'fallback'

/** 行情表一行（一个模型） */
export interface TickerRow {
  model_code: string
  display_name: string
  /** 厂商名（模型目录里的写法，如 OpenAI、Anthropic） */
  vendor: string
  origin: Origin
  /** 综合单价最低那个挂牌的输入价、输出价；没有验真正常的在售挂牌时为 null */
  min_price_in_micros_per_m: MicroPerMTok | null
  min_price_out_micros_per_m: MicroPerMTok | null
  /** 最低价挂牌的短码 */
  min_price_listing: string | null
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  listing_count: number
  seller_count?: number
  official_count: number
  relay_count: number
  /** 样本不足为 null */
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  /** 近 24 小时验真探测的成功率 / 流式首字延迟 / 探测次数；买家样本不足时前台用它补位并标「验真探测」（utils/quality.ts） */
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  probe_n_24h?: number
  /** 近 24 小时成交 token 总数（输入 + 输出），不含验真与抽检 */
  volume_24h_tokens: number
  /** 近 24 小时样本（请求）数 */
  /** 24h 买家请求数（含失败；不含验真抽检、被拦截的请求，剔除关联交易冲正；与成功率分母同口径） */
  sample_n_24h: number
  /** 上下文长度（token；目录未填为 null）：模型列表简洁视图显示 */
  context_length?: number | null
  /** 有在售的平台自营挂牌：赠送余额 / 新用户体验额度只能用于自营（「可用体验额度」小标） */
  self_operated?: boolean
  /** 有在售挂牌原生支持 /v1/responses（Codex 等 Responses 客户端带自定义工具时只能用这类挂牌） */
  responses_native?: boolean
  /** 较官方价省（ppm，向下取整；470000 = 省 47%）：最低价那一对价格的综合单价对比参考价综合单价；null 不显示（无参考价、不便宜或省不到 1%） */
  save_vs_ref_ppm?: number | null
  /** 「X 折」（单位 0.1 折，32 = 3.2 折，向上取整）：同一对价格对比参考价；null 不显示（无参考价或不低于官方价）。旧缓存缺省时用 save_vs_ref_ppm 换算（utils/discount.ts） */
  discount_tenths?: number | null
  /** 市场视图「缓存价」：最低价挂牌的缓存读取价（不支持缓存为 null）；官方缓存读取价（没有为 0） */
  min_price_cache_read_micros_per_m?: MicroPerMTok | null
  ref_price_cache_read_micros_per_m?: MicroPerMTok
  /** 「输出速度」：近 24 小时全部在售挂牌合计的输出吞吐 token/s × 1000（口径同报价表）；样本不足为 null */
  out_tps_24h_milli?: number | null
  tput_n_24h?: number
  /** 模型类型：向量 / 重排模型没有输出价，输出价列显示「—」；旧接口没有时按对话 */
  kind?: ModelKind
  /** 近 7 天每日最低综合单价（7 个北京时间自然日，旧 → 新，微元 / 百万 token；那天没有在售为 null）。简洁视图画走势小图 */
  min_price_7d?: (MicroPerMTok | null)[] | null
  /** 划线参考价的来源、采集日期、汇率口径（取不到的不显示划线价），备案号 / 上线编号 */
  ref_currency?: string
  ref_fx_rate?: string | null
  ref_source?: string | null
  ref_date?: string | null
  filing_no?: string | null
}

export interface TickerSummary {
  model_count: number
  listing_count: number
  official_count: number
  volume_24h_tokens: number
  /** 24h 买家请求数（含失败；不含验真抽检、被拦截的请求，剔除关联交易冲正；与成功率分母同口径） */
  sample_n_24h: number
  success_rate_24h_ppm: number | null
}

export interface Ticker {
  computed_at: ISOTime
  /** 前端轮询间隔（秒） */
  refresh_seconds: number
  min_samples: number
  composite_weights: CompositeWeights
  summary: TickerSummary
  items: TickerRow[]
}

export type MarketCatalogRow = Pick<TickerRow, 'model_code' | 'display_name' | 'vendor' | 'origin'>

export interface MarketFilters {
  /** 已开放详情的模型，含暂无在售行情的模型。 */
  catalog?: MarketCatalogRow[]
  vendors: { vendor: string; model_count: number }[]
  source_tags: SourceTag[]
  origins: Origin[]
  quality: { code: string; min_success_rate_ppm?: number; max_ttft_ms?: number }[]
}

export interface ModelStats {
  min_price_in_micros_per_m: MicroPerMTok | null
  min_price_out_micros_per_m: MicroPerMTok | null
  min_price_listing: string | null
  listing_count: number
  official_count: number
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  /** 近 24 小时验真探测的成功率 / 流式首字延迟 / 探测次数；买家样本不足时前台用它补位并标「验真探测」（utils/quality.ts） */
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  probe_n_24h?: number
  volume_24h_tokens: number
  /** 24h 买家请求数（含失败；不含验真抽检、被拦截的请求，剔除关联交易冲正；与成功率分母同口径） */
  sample_n_24h: number
  computed_at: ISOTime | null
  /** 同 TickerRow.save_vs_ref_ppm */
  save_vs_ref_ppm?: number | null
  /** 同 TickerRow.discount_tenths */
  discount_tenths?: number | null
}

export interface ModelDetail {
  model_code: string
  display_name: string
  vendor: string
  origin: Origin
  /** 备案号 / 上线编号（没有的页面标「未公示备案号」） */
  filing_no: string | null
  aliases: string[] | null
  context_length: number | null
  max_output_tokens: number | null
  /** 能力：tools、vision、stream、cache、messages_native… → 是否支持 */
  capabilities: Record<string, boolean> | null
  interfaces: {
    chat_completions: boolean
    messages: boolean
    /** Anthropic 原生协议的在售挂牌数；为 0 时 /v1/messages 经格式转换 */
    messages_native_listings: number
    /** 原生支持 /v1/responses 的在售挂牌数；为 0 时经网关转换，Codex 的自定义工具（apply_patch 等）用不了。旧接口缺省 */
    responses_native_listings?: number
    /** 向量模型只接 /v1/embeddings，重排模型只接 /v1/rerank */
    embeddings?: boolean
    rerank?: boolean
  }
  /** chat 对话 / embedding 向量 / rerank 重排（旧后端没有时按 chat） */
  kind?: ModelKind
  /** 计数方法（ratio 等） */
  count_method: string
  /** 上游 usage 偏差超容差时按平台计数改判 */
  meter_rebill: boolean
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  ref_price_cache_read_micros_per_m: MicroPerMTok
  ref_price_cache_write_micros_per_m: MicroPerMTok
  ref_currency: string
  /** 外币标价的折算汇率（NUMERIC 文本，如 7.200000）；境内为 null */
  ref_fx_rate?: string | null
  ref_source: string | null
  ref_date: string | null
  price_cap_in_micros_per_m: MicroPerMTok
  price_cap_out_micros_per_m: MicroPerMTok
  stats: ModelStats
}

/** 挂牌报价表一行（不含卖家实名信息和接口地址） */
/**
 * 挂牌的附加提示词公示（market.QuoteOverhead，报价表行、挂牌详情、快速买入指定挂牌共用）。
 * overhead_in_tokens：平台实测的每次附加输入 token 上限 max（null = 未实测；是多提示词分布的上限）；
 * per_request_overhead_micros 是期望值（中位数 × 按缓存命中折算的输入价），per_request_overhead_max_micros 是全价上限；只有 buyer 挂牌非 0，只作展示。
 */
export interface QuoteOverhead {
  overhead_bearer: OverheadBearer
  overhead_in_tokens: number | null
  /** 分布的最小值与中位数（未实测为 null）；旧缓存可能缺省 */
  overhead_min_tokens?: number | null
  overhead_median_tokens?: number | null
  /** 附加量不固定（max − min ≥ max(1000, 10% × max)） */
  overhead_unstable?: boolean
  /** 附加部分缓存命中比例（ppm）与来源；未知为 null */
  overhead_cache_hit_ppm?: number | null
  overhead_cache_source?: 'verification' | 'traffic' | 'liveness' | null
  per_request_overhead_micros: Micro
  /** 全价上限 = max × 输入价（余额预检口径）；旧缓存可能缺省 */
  per_request_overhead_max_micros?: Micro
  /** buyer 挂牌比价用的有效综合单价（单价 + 每次固定成本摊到参考请求规模）；seller 为 null */
  effective_composite_micros_per_m: MicroPerMTok | null
  /** 公示中的承担方式变更 */
  overhead_bearer_pending: OverheadBearer | null
  overhead_bearer_effective_at: ISOTime | null
  /** 可用上下文 ≈ 声明上下文 − 附加量；模型没登记上下文长度为 null */
  available_context_tokens: number | null
}

/** 附加提示词字段见 QuoteOverhead（旧缓存可能缺省，按 seller 处理） */
export interface QuoteRow extends Partial<QuoteOverhead>, QuoteDataPolicy {
  /** 生效价版本。指定报价时可交给网关复核。 */
  price_id?: ID
  listing_id: ID
  short_code: string
  /** 指定挂牌时 model 的写法：模型名@短码 */
  model_param: string
  /** 资产名 */
  asset_name: string
  /** 公开店铺标识，旧缓存可能缺省。 */
  seller_ref?: string
  /** 卖家展示名（基本资料的展示名，未设置时为资产名）；旧缓存可能缺省 */
  seller_display_name?: string
  /** 「卖家 · 分组」的卖家名：卖家昵称 → 上游平台名 → 资产名；旧缓存可能缺省 */
  seller_name?: string
  /** 上游平台分组名；非平台挂牌为 null */
  group_name?: string | null
  /** 同一卖家相同（不暴露卖家 ID），报价表据此把同一卖家的行放在一起、可折叠 */
  seller_fold_key?: string
  seller_kyc_type: SellerKycType
  self_operated: boolean
  source_tag: SourceTag
  /** 中转挂牌为 relay_privacy */
  privacy_notice_code: string | null
  protocol: Protocol
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  /** 不支持缓存为 null（显示「—」） */
  price_cache_read_micros_per_m: MicroPerMTok | null
  price_cache_write_micros_per_m: MicroPerMTok | null
  cache_supported: boolean
  composite_micros_per_m: MicroPerMTok
  /** 最低价（只在验真正常、纯净计费的挂牌里取） */
  is_lowest: boolean
  quality_tier: QualityTier
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  /** 24h 买家请求数（含失败；不含验真抽检、被拦截的请求，剔除关联交易冲正；与成功率分母同口径） */
  sample_n_24h: number
  success_rate_7d_ppm: number | null
  ttft_p50_7d_ms: number | null
  sample_n_7d: number
  /** 计量偏差（近 24 小时） */
  meter_dev_ratio_24h_ppm: number | null
  verify_status: VerifyStatus | 'none'
  last_verified_at: ISOTime | null
  /** 官方直连挂牌免指纹检测 */
  fingerprint_exempt: boolean
  /** 本人挂牌（登录后由后端判定） */
  mine: boolean
  can_buy: boolean
  /** 集中采购来的自营挂牌、且供货方同意展示时为 {name, type}，其他为 null；旧缓存可能缺省 */
  supplier?: QuoteSupplier | null
  /** 较官方价省（ppm）：本挂牌的比价单价（买家承担附加提示词的挂牌含每次附加成本，与「每次约 ¥x」同口径）对比参考价；null 不显示 */
  save_vs_ref_ppm?: number | null
  /** 「X 折」（0.1 折）：比价单价同上；null 不显示 */
  discount_tenths?: number | null
  /** 输出吞吐 token/s × 1000（流式、成功、买家未断开、可见输出 ≥ 20 token 的请求：Σ 平台计数的可见输出 ÷ Σ（结束 − 首个内容分片），单条 > 5000 token/s 的伪流式不计）；样本不足为 null */
  out_tps_24h_milli?: number | null
  out_tps_7d_milli?: number | null
  /** 近 7 天工具调用正确率（ppm；工具调用数不足为 null）、工具调用数、是否达到「工具调用稳定」线 */
  tool_ok_rate_7d_ppm?: number | null
  tool_calls_n_7d?: number
  tool_stable?: boolean
  /** 近 7 天结构化输出正确率（要求 JSON 输出的请求里正文是合法 JSON 对象的比例；请求数不足为 null）与计入的请求数 */
  json_ok_rate_7d_ppm?: number | null
  json_n_7d?: number
  /** 近 7 天缓存命中率（缓存读取 token ÷ 输入 token 总量；样本不足或不支持缓存为 null）与请求数 */
  cache_hit_rate_7d_ppm?: number | null
  cache_req_n_7d?: number
  /** 平台探测的成功率 / 流式首字延迟中位数 / 次数（近 24 小时与近 7 天）；买家样本不足时前台用它并标「探测」 */
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  probe_n_24h?: number
  probe_success_rate_7d_ppm?: number | null
  probe_ttft_p50_7d_ms?: number | null
  probe_n_7d?: number
  probe_ttft_n_7d?: number
  tput_n_24h?: number
  tput_n_7d?: number
  /** 近 24 小时可用性色条：24 格（1 小时一格，时间升序，最后一格是当前小时） */
  uptime_24h?: UptimeSlot[]
  /** 卖家等级：没算过等级的卖家为 normal + is_new；旧缓存可能缺省（按同样口径显示） */
  seller_grade?: GradeBadge
  /** 能力标记与「承诺 vs 实测」；旧缓存缺省 */
  capabilities?: CapsView
  promise?: CapsPromise
}

/** 数据政策公示（报价表行、挂牌详情）。source：seller 卖家自报 / procurement 平台采购条款 / null 未声明 */
export interface QuoteDataPolicy extends ListingDataPolicy {
  data_policy_source?: 'seller' | 'procurement' | null
}
export type { DataPolicy }

/** 可用性色条一格：ok ≥ 95%、degraded 80%～95%、down < 80%、limited 有请求但全是 429、none 没有请求（灰色） */
export interface UptimeSlot {
  t: ISOTime
  /** 请求数（含 429） */
  sample_n: number
  /** 其中 429（被限流）次数；成功率的分母 = sample_n − err_429_n */
  err_429_n?: number
  success_rate_ppm: number | null
  level: 'ok' | 'degraded' | 'down' | 'limited' | 'none'
  /** 这一格的平台探测次数；source = 'probe' 表示这一格的成功率与档位来自平台探测（买家请求少于探测次数） */
  probe_n?: number
  source?: 'probe'
}

/** 自营挂牌的供货方展示（报价表「SpeedToken 自营」下方灰色小字「供货：XX · 类型」；信用等级第二步才有） */
export interface QuoteSupplier {
  name: string
  type: 'vendor' | 'cloud' | 'service_provider'
}

export const SUPPLIER_TYPE_TEXT: Record<QuoteSupplier['type'], string> = { vendor: '原厂', cloud: '云厂商', service_provider: '服务商' }

/** 「供货：XX · 原厂」；没有供货方展示为空串 */
export const supplierLine = (s: QuoteSupplier | null | undefined) => (s ? `供货：${s.name} · ${SUPPLIER_TYPE_TEXT[s.type] ?? s.type}` : '')

export interface PriceRange {
  in_min_micros_per_m: MicroPerMTok
  in_max_micros_per_m: MicroPerMTok
  out_min_micros_per_m: MicroPerMTok
  out_max_micros_per_m: MicroPerMTok
  listings: number
}

export interface Quotes {
  model_code: string
  composite_weights: CompositeWeights
  min_samples: number
  computed_at: ISOTime
  /** 智能路由可命中价格区间（排除本人挂牌）；没有可命中挂牌为 null */
  smart_range: PriceRange | null
  items: QuoteRow[]
}

export interface QuotesQuery {
  source?: SourceTag
  hide_degraded?: boolean
  official_only?: boolean
  /** clean：只看纯净计费（seller）挂牌 */
  overhead?: 'clean'
  /** smart_range 是否含附加提示词由买家承担的挂牌（与买家的「允许附加提示词的挂牌」对应） */
  allow_overhead?: boolean  /** 只看这些卖家等级的挂牌（后端在缓存行上过滤）；报价表页内筛选用前端过滤，不走这个参数 */
  seller_grade?: ('preferred' | 'normal' | 'watch' | 'suspended')[]
}

export interface MetricPoint {
  t: ISOTime
  sample_n: number
  success_rate_ppm: number | null
  ttft_p50_ms: number | null
  rate_429_ppm: number | null
  /** 这个桶的输出吞吐 token/s × 1000；没有样本为 null；旧缓存可能缺省 */
  out_tps_milli?: number | null
  tput_n?: number
  /** 这个桶的平台探测次数；source = 'probe' 表示成功率与首字延迟来自平台探测 */
  probe_n?: number
  source?: 'probe'
}

/** GET /api/market/models/{code}/trend：模型全部在售挂牌合计（7d 为 28 个 6 小时点，24h 为 24 个 1 小时点） */
export interface ModelTrend {
  model_code: string
  range: '24h' | '7d'
  step_seconds: number
  from: ISOTime
  to: ISOTime
  listing_count: number
  min_samples: number
  points: MetricPoint[]
}

export interface MetricSeries {
  listing_id: ID
  short_code: string
  asset_name: string
  source_tag: SourceTag
  points: MetricPoint[]
}

export type VerifyTrigger = 'listing' | 'sample' | 'manual' | 'dispute' | 'change'
export type Verdict = 'pass' | 'fail' | 'gray'

export interface VerifyRecord {
  short_code: string
  asset_name: string
  trigger: VerifyTrigger
  /** null 表示进行中 */
  verdict: Verdict | null
  started_at: ISOTime
  finished_at: ISOTime | null
}

export interface ModelMetrics {
  model_code: string
  range: '24h' | '7d'
  step_seconds: number
  from: ISOTime
  to: ISOTime
  series: MetricSeries[]
  verifications: VerifyRecord[]
}

export interface ListingMetricsQuery {
  range?: '24h' | '7d'
  /** 挂牌短码，最多 20 个 */
  listings?: string[]
}

/** 挂牌历史按最近 30 个北京日统计，只返回有买家请求的日期。 */
export interface OfferHistory {
  from: string
  as_of: ISOTime
  min_samples: number
  days: { day: string; requests: number; limited: number; success_rate_ppm: number | null }[]
  prices: { covered_seconds: number; complete: boolean; up: number; down: number; mixed: number; cache_changes: number }
}

export interface PublicListingDetail extends Partial<QuoteOverhead>, QuoteDataPolicy {
  history?: OfferHistory
  listing_id: ID
  short_code: string
  model_code: string
  model_param: string
  asset_name: string
  status: string
  pause_reason: string | null
  /** 「卖家 · 分组」：同报价表 */
  seller_ref?: string
  seller_display_name?: string
  seller_name?: string
  group_name?: string | null
  seller_fold_key?: string
  /** 分组说明（前台标「卖家自述」）；非平台挂牌或未填写为 null */
  group_note?: string | null
  source_tag: SourceTag
  protocol: Protocol
  seller_kyc_type: SellerKycType
  self_operated: boolean
  /** 同报价表 QuoteRow.supplier */
  supplier?: QuoteSupplier | null
  verify_status: VerifyStatus | 'none'
  last_verified_at: ISOTime | null
  fingerprint_exempt: boolean
  quality_tier: QualityTier
  privacy_notice_code: string | null
  mine: boolean
  can_buy: boolean
  prices: {
    price_in_micros_per_m: MicroPerMTok
    price_out_micros_per_m: MicroPerMTok
    price_cache_read_micros_per_m: MicroPerMTok | null
    price_cache_write_micros_per_m: MicroPerMTok | null
    effective_from: ISOTime
    effective_to: ISOTime | null
    current: boolean
    scheduled: boolean
  }[]
  metrics: {
    window: string
    success_rate_ppm: number | null
    ttft_p50_ms: number | null
    rate_429_ppm: number | null
    estimated_usage_ratio_ppm: number | null
    meter_dev_ratio_ppm: number | null
    volume_tokens: number
    sample_n: number
    computed_at: ISOTime | null
    out_tps_milli?: number | null
    tput_n?: number
  }[]
  quality_7d: MetricPoint[]
  /** 最近一次已完成验真；没有为 null。groups：检测组 → 结论（pass / gray / fail…） */
  verification: { trigger: VerifyTrigger; verdict: Verdict; finished_at: ISOTime; groups: Record<string, string> } | null
  /** 同报价表 */
  save_vs_ref_ppm?: number | null
  /** 同报价表 */
  discount_tenths?: number | null
  uptime_24h?: UptimeSlot[]
  /** 卖家等级；trust_report_url 是报告接口地址，前端页面用 /trust/{short_code} */
  seller_grade?: GradeBadge
  seller_record?: SellerRecord | null
  trust_report_url?: string
}

export interface MarketNotice {
  code: string
  version: string
  content: string
  effective_from: ISOTime
}

const pub = { skipAuthRedirect: true } as const

/** 行情表：带 ETag，按 refresh_seconds 轮询。notModified 为 true 时不重绘。 */
export const getTicker = (etag?: string, opts?: RequestOptions) =>
  requestRaw<Ticker>('GET', '/market/ticker', { ...opts, etag, ...pub })
export const getFilters = (opts?: RequestOptions) => http.get<MarketFilters>('/market/filters', { ...opts, ...pub })
export const getModel = (code: string, opts?: RequestOptions) => http.get<ModelDetail>(p`/market/models/${code}`, { ...opts, ...pub })
export const getQuotes = (code: string, q?: QuotesQuery, opts?: RequestOptions) =>
  http.get<Quotes>(p`/market/models/${code}/quotes`, {
    ...opts,
    ...pub,
    query: {
      source: q?.source,
      hide_degraded: q?.hide_degraded || undefined,
      official_only: q?.official_only || undefined,
      overhead: q?.overhead,
      allow_overhead: q?.allow_overhead || undefined,
      seller_grade: q?.seller_grade?.length ? q.seller_grade.join(',') : undefined,
    },
  })
export const getModelMetrics = (code: string, q?: ListingMetricsQuery, opts?: RequestOptions) =>
  http.get<ModelMetrics>(p`/market/models/${code}/metrics`, {
    ...opts,
    ...pub,
    query: { range: q?.range, listings: q?.listings?.length ? q.listings.join(',') : undefined },
  })
/** 模型详情「7 天趋势」：全部在售挂牌合计的成功率、首字延迟、输出吞吐 */
export const getModelTrend = (code: string, range: '24h' | '7d' = '7d', opts?: RequestOptions) =>
  http.get<ModelTrend>(p`/market/models/${code}/trend`, { ...opts, ...pub, query: { range } })
/* ---------------- 实时价格（/pricing） ---------------- */

/** 折扣走势的一个小时（北京时间整点）：这一小时出现过的在售最低综合单价、官方参考综合价、折扣（0.1 折，null 不显示） */
export interface PricePoint {
  hour: ISOTime
  min_composite: MicroPerMTok
  ref_composite: MicroPerMTok | null
  discount_tenths: number | null
}

/** GET /api/market/models/{code}/price-history?range=48h|7d */
export interface PriceHistory {
  model_code: string
  range: '48h' | '7d'
  from: ISOTime
  to: ISOTime
  /** 只含有数据的小时，按时间升序 */
  points: PricePoint[]
  /** current 实时折扣；avg / min 为区间内有参考价的小时；单位 0.1 折，null 不显示 */
  summary: { current: number | null; avg: number | null; min: number | null; hours: number }
}

/** 实时价格页的一张模型卡（GET /api/market/pricing） */
export interface PricingCard {
  model_code: string
  display_name: string
  vendor: string
  context_length: number | null
  kind: ModelKind | null
  /** 运营在模型目录标的精选 */
  featured: boolean
  discount_tenths: number | null
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  min_price_in_micros_per_m: MicroPerMTok
  min_price_out_micros_per_m: MicroPerMTok
  volume_24h_tokens: number
  ref_currency: string
  ref_fx_rate: string | null
  ref_source: string | null
  ref_date: string | null
}

export interface Pricing {
  computed_at: ISOTime
  composite_weights: CompositeWeights
  items: PricingCard[]
}

export const getPricing = (opts?: RequestOptions) => http.get<Pricing>('/market/pricing', { ...opts, ...pub })
export const getPriceHistory = (code: string, range: '48h' | '7d' = '48h', opts?: RequestOptions) =>
  http.get<PriceHistory>(p`/market/models/${code}/price-history`, { ...opts, ...pub, query: { range } })

export const getPublicListing = (shortCode: string, opts?: RequestOptions) =>
  http.get<PublicListingDetail>(p`/market/listings/${shortCode}`, { ...opts, ...pub })
export const getNotices = (code?: string, opts?: RequestOptions) =>
  http.get<{ items: MarketNotice[] }>('/market/notices', { ...opts, ...pub, query: { code } })

/** 中转挂牌的隐私披露代码 */
export const PRIVACY_NOTICE_RELAY = 'relay_privacy'

/* ---- 全站状态页、事故公告（字段以 server/internal/market/status.go、incidents.go 为准） ---- */

export type StatusLevel = 'ok' | 'degraded' | 'poor' | 'unknown'
export type IncidentImpact = 'minor' | 'major' | 'outage'

export interface IncidentUpdate {
  id: ID
  body: string
  created_at: ISOTime
}

export interface Incident {
  id: ID
  title: string
  impact: IncidentImpact
  /** 受影响模型；空 = 全站 */
  models: string[]
  body: string
  started_at: ISOTime
  resolved_at: ISOTime | null
  /** 进行中（未恢复且未撤下） */
  active: boolean
  /** 已撤下（只在管理端列表出现） */
  hidden?: boolean
  updated_at: ISOTime
  /** 进展更新，新的在前 */
  updates: IncidentUpdate[]
}

export interface StatusDay {
  day: string
  availability_ppm: number | null
  sample_n: number
  err_429_n: number
  level: StatusLevel
  /** 当天平台探测次数；source = 'probe' 表示当天可用率来自平台探测 */
  probe_n?: number
  source?: 'probe'
}

export interface StatusListing {
  short_code: string
  asset_name: string
  source_tag: SourceTag
  availability_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  sample_n_24h: number
  availability_7d_ppm: number | null
  ttft_p50_7d_ms: number | null
  sample_n_7d: number
  level: StatusLevel
  /** 对应窗口的可用率与首字延迟来自平台探测时为 'probe'；probe_n_* 是探测次数 */
  probe_n_24h?: number
  probe_n_7d?: number
  source_24h?: 'probe'
  source_7d?: 'probe'
}

export interface StatusModel {
  model_code: string
  display_name: string
  vendor: string
  /** 可用率 = 成功率（不含 429）；样本不足为 null */
  availability_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  sample_n_24h: number
  err_429_n_24h: number
  availability_7d_ppm: number | null
  ttft_p50_7d_ms: number | null
  sample_n_7d: number
  level: StatusLevel
  /** 对应窗口的可用率与首字延迟来自平台探测时为 'probe'；probe_n_* 是探测次数 */
  probe_n_24h?: number
  probe_n_7d?: number
  source_24h?: 'probe'
  source_7d?: 'probe'
  /** 近 7 个北京时间自然日，旧 → 新 */
  daily: StatusDay[]
  listings: StatusListing[]
  /** 影响本模型的进行中事故 */
  incident_ids: ID[]
}

export interface StatusPage {
  computed_at: ISOTime
  min_samples: number
  level: StatusLevel
  models: StatusModel[]
  /** 进行中与近 14 天恢复的事故 */
  incidents: Incident[]
}

export const getStatusPage = (opts?: RequestOptions) => http.get<StatusPage>('/market/status', { ...opts, ...pub })
export const getIncidents = (activeOnly = false, opts?: RequestOptions) =>
  http.get<{ items: Incident[] }>('/market/incidents', { ...opts, ...pub, query: { active: activeOnly ? '1' : undefined } })
