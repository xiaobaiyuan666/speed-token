/**
 * 模型目录：模型目录、官方端点表、验真基线、服务费规则、服务费返还。
 * 财务只能进「服务费率」页签（service-fee-rules、fee-rebates）。
 *
 * 字段以后端为准：server/internal/catalog/admin_models.go（ModelDTO、PATCH 字段级可空）、admin_endpoints.go（发起 → 超管复核）、
 * verification/http_baselines.go（基线）、pricing/fees.go（服务费规则）、settlement/http.go + accounts.go（服务费返还）。
 * 权限：models / endpoints / baselines 仅运营（超管恒可）；endpoints 复核仅超管；service-fee-rules GET 运营、财务，POST 仅财务，复核仅超管；
 * fee-rebates 发起仅财务、复核仅超管。
 */
import { http, p, type RequestOptions } from '../http'
import type { ReturnDays, ReturnReport } from '../market-returns'
import type { ID, ISOTime, Micro, MicroPerMTok, Origin, Page, PageQuery, Ppm, Protocol } from '../types'
import type { BaselineBody } from '@/views/admin/Models/baseline-import'
import type { ModelKind } from '@/utils/model-kind'

export interface CatalogModel {
  model_code: string
  aliases: string[]
  display_name: string
  vendor: string
  origin: Origin
  /** 备案号（选填） */
  filing_no: string | null
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  ref_price_cache_read_micros_per_m: MicroPerMTok
  ref_price_cache_write_micros_per_m: MicroPerMTok
  /** 三位币种代码 CNY / USD… */
  ref_currency: string
  /** 外币标价的折算汇率（字符串小数）；人民币为 null */
  ref_fx_rate: string | null
  /** 对外来源（短标签，例如「DeepSeek 官网」；公开接口下发） */
  ref_source: string | null
  /** 参考价内部备注（取价页地址、取价方式、待核对事项；仅管理端可见） */
  ref_note: string | null
  /** YYYY-MM-DD */
  ref_date: string | null
  /** 平台指导价：系统按近 7 天成交量加权均价每日计算，本页只读 */
  guide_price_in_micros_per_m: MicroPerMTok
  guide_price_out_micros_per_m: MicroPerMTok
  guide_price_is_default: boolean
  cap_ratio_ppm: Ppm
  floor_ratio_ppm: Ppm
  price_cap_in_micros_per_m: MicroPerMTok
  price_cap_out_micros_per_m: MicroPerMTok
  price_floor_in_micros_per_m: MicroPerMTok
  price_floor_out_micros_per_m: MicroPerMTok
  context_length: number | null
  max_output_tokens: number | null
  /** 能力声明：tools、vision、json_mode、stream、messages_native… */
  capabilities: Record<string, boolean>
  count_method: 'tokenizer' | 'ratio'
  tokenizer: string | null
  /** 计量改判：新建时只能关 */
  meter_rebill: boolean
  low_balance_threshold_micros: Micro
  baseline_version: string | null
  /** 启用且已登记基线，才能上架 */
  listable: boolean
  status: 'enabled' | 'disabled'
  /** chat 对话 / embedding 向量 / rerank 重排；有未下架挂牌时不可改 */
  kind: ModelKind
  /** 实时价格页精选（运营勾选，排在按成交量选出的模型之前）；旧后端缺省 */
  featured?: boolean
  /**
   * 上游中转成本基准价（微美元 / 百万 tokens，整数；null = 未填，成本显示「未知」）。
   * Claude、GPT 填官方美元价；人民币定价模型填 Sub2API 默认价格表的美元价。填了任一项时来源、日期必填。
   */
  cost_basis_usd_in_micros?: number | null
  cost_basis_usd_out_micros?: number | null
  cost_basis_usd_cache_read_micros?: number | null
  cost_basis_usd_cache_write_micros?: number | null
  cost_basis_source?: string | null
  /** YYYY-MM-DD */
  cost_basis_date?: string | null
  listed_count: number
  created_at: ISOTime
  updated_at: ISOTime
}

/** 新建 / 修改的字段（PATCH 只传要改的字段；可空字段传 null 清空）。reason 只进审计 */
export type ModelInput = Partial<
  Pick<
    CatalogModel,
    | 'aliases'
    | 'display_name'
    | 'vendor'
    | 'origin'
    | 'filing_no'
    | 'ref_price_in_micros_per_m'
    | 'ref_price_out_micros_per_m'
    | 'ref_price_cache_read_micros_per_m'
    | 'ref_price_cache_write_micros_per_m'
    | 'ref_currency'
    | 'ref_source'
    | 'ref_note'
    | 'ref_date'
    | 'cap_ratio_ppm'
    | 'floor_ratio_ppm'
    | 'context_length'
    | 'max_output_tokens'
    | 'capabilities'
    | 'count_method'
    | 'tokenizer'
    | 'meter_rebill'
    | 'baseline_version'
    | 'status'
    | 'kind'
    | 'featured'
    | 'cost_basis_usd_in_micros'
    | 'cost_basis_usd_out_micros'
    | 'cost_basis_usd_cache_read_micros'
    | 'cost_basis_usd_cache_write_micros'
    | 'cost_basis_source'
    | 'cost_basis_date'
  >
> & { model_code?: string; ref_fx_rate?: string | number | null; reason?: string }

export interface ModelQuery extends PageQuery {
  status?: CatalogModel['status']
  origin?: Origin
  vendor?: string
  /** 模型名 / 别名 / 展示名 */
  q?: string
}

export const listModels = (q?: ModelQuery, opts?: RequestOptions) => http.get<Page<CatalogModel>>('/admin/models', { ...opts, query: { ...q } })
export interface ModelSupply {
  model_code: string
  display_name: string
  sellers: number
  quotes: number
  verified_sellers: number
  verified_quotes: number
  rechecking: number
  unpriced: number
  paused: number
  pending: number
  watchers: number
  buyers: number
}
export interface SupplyReport {
  as_of: ISOTime
  from: string
  to: string
  items: ModelSupply[]
}
export const getMarketSupply = (opts?: RequestOptions) => http.get<SupplyReport>('/admin/market-supply', opts)

export type DeliveryWindow = '1h' | '24h' | '7d'
export interface ModelDelivery {
  charge_review?: import('../listing-delivery').DeliveryCharges
  model_code: string
  display_name: string
  delivered: number
  limited: number
  service_errors: number
  stream_errors: number
  disconnected: number
  other: number
  blocked: number
  no_channel: number
  route_mismatch: number
  admission_limit: number
  affected_buyers: number
  retried: number
  recovered: number
  sellers: number
  unknown_seller: number
}
export interface DeliveryReport {
  from: ISOTime
  as_of: ISOTime
  items: ModelDelivery[]
}
export type RecoveryStage = 'cooling' | 'trial' | 'due' | 'probation'
export interface RecoveryLine {
  listing_id: ID
  model_code: string
  short_code: string
  call_type: 'chat' | 'messages' | 'responses' | 'embeddings' | 'rerank'
  stream: boolean
  stage: RecoveryStage
  until?: ISOTime
}
export type RecoveryEvent = 'open' | 'limited' | 'trial' | 'trial_success' | 'trial_failed' | 'trial_released' | 'recovered' | 'reopen' | 'relapse'
export interface RecoveryReport {
  as_of: ISOTime
  from: ISOTime
  events: Partial<Record<RecoveryEvent, number>>
  items: RecoveryLine[]
}
export const getRecoveryReport = (opts?: RequestOptions) =>
  http.get<RecoveryReport>('/admin/market-supply/recovery', opts)

export const getMarketDelivery = (window: DeliveryWindow, opts?: RequestOptions) =>
  http.get<DeliveryReport>('/admin/market-supply/delivery', { ...opts, query: { window } })

export const getMarketReturns = (days: ReturnDays, opts?: RequestOptions) =>
  http.get<ReturnReport>('/admin/market-supply/returns', { ...opts, query: { days } })

export interface WatchOutcome {
  observing: boolean
  kind: 'all' | 'watch_supply' | 'watch_price_drop'
  model_code: string
  messages: number
  recipients: number
  buyers: number
}
export interface WatchOutcomeReport {
  from: ISOTime
  cutoff: ISOTime
  as_of: ISOTime
  items: WatchOutcome[]
}
export const getWatchOutcomes = (opts?: RequestOptions) => http.get<WatchOutcomeReport>('/admin/market-supply/watch-outcomes', opts)

export interface WaitingCoverage {
  no_price: number
  ineligible: number
  over_budget: number
  ready: number
}
export interface DemandMatch {
  model_code: string
  published: number
  waiting: number
  responded: number
  charged: number
  waiting_coverage?: WaitingCoverage
  quoted?: number
  requote?: number
  requote_coverage?: WaitingCoverage
}
export interface DemandMatchReport {
  from: ISOTime
  as_of: ISOTime
  items: DemandMatch[]
}
export const getDemandMatches = (opts?: RequestOptions) => http.get<DemandMatchReport>('/admin/market-supply/demands', opts)

export const createModel = (body: ModelInput & { model_code: string }) => http.post<CatalogModel>('/admin/models', body)
export const patchModel = (code: string, body: ModelInput) => http.patch<CatalogModel>(p`/admin/models/${code}`, body)

export type EndpointStatus = 'pending_review' | 'enabled' | 'disabled'

export interface EndpointState {
  vendor: string
  host: string
  protocol: Protocol
  api_base: string
  provider_prefix: string
  model_codes: string[]
  status: EndpointStatus
}

export interface OfficialEndpoint extends EndpointState {
  id: ID
  /** 待超管复核的变更（新增或修改）；同一端点同时只有一个 */
  pending: {
    action: 'create' | 'update' | string
    payload: EndpointState
    changes: string[]
    requested_by: ID
    /** 发起人显示名（display_name，未设时 username） */
    requested_by_name?: string | null
    requested_at: ISOTime
  } | null
  created_by: ID | null
  reviewed_by: ID | null
  /** 后台账号显示名（display_name，未设时 username） */
  created_by_name?: string | null
  reviewed_by_name?: string | null
  reviewed_at: ISOTime | null
  review_note: string | null
  created_at: ISOTime
  updated_at: ISOTime
}

export type EndpointInput = Partial<Omit<EndpointState, 'status'>> & { status?: 'enabled' | 'disabled'; reason?: string }

export const listEndpoints = (q?: PageQuery & { status?: EndpointStatus; pending?: boolean; q?: string }, opts?: RequestOptions) =>
  http.get<Page<OfficialEndpoint>>('/admin/endpoints', { ...opts, query: { ...q } })
/** 运营发起新增：vendor、host、protocol、api_base 必填；复核通过后自动启用 */
export const createEndpoint = (body: EndpointInput) => http.post<OfficialEndpoint>('/admin/endpoints', body)
/** 运营发起修改（含启用 / 停用），写入待复核 */
export const patchEndpoint = (id: ID, body: EndpointInput) => http.patch<OfficialEndpoint>(p`/admin/endpoints/${id}`, body)
/** 超管复核；复核人不能是发起人；驳回必填 note */
export const reviewEndpoint = (id: ID, body: { decision: 'approve' | 'reject'; note?: string }) =>
  http.post<OfficialEndpoint>(p`/admin/endpoints/${id}/review`, body)

/** 平台计数系数拟合结果：只有数字和题目 ref，不含题目原文 */
export interface CounterFit {
  /** 整体结论（判罚看它）：pending 等拟合；ok 选中了真实分词器（旧版允许字符估算误差在容差内）；
   *  degraded 没有合格的真实分词器（字符估算只作兜底，交叉校验只记录）；insufficient 样本不足（同 degraded）；
   *  error 拟合任务出错（note 是原因；没有选中分词器时只记录，修好后点重新拟合）。
   *  没选中真实分词器时，除 ok 之外的任何状态都只记录（字符估算不判罚） */
  status: 'pending' | 'ok' | 'degraded' | 'insufficient' | 'error'
  /** 判罚用的计数：tokenizer:<名字> | estimate；空 = 之前的拟合 */
  counter?: string
  /** 上线自动重拟合出错的原因：原结论保留、只记录，修好后点重新拟合 */
  refit_error?: string
  /** 字符估算拟合自己的结论（下面的误差、残差都是字符估算的） */
  estimate_status?: CounterFit['status']
  samples?: number
  evaluated?: number
  fitted?: string[]
  unfitted?: string[]
  support?: Record<string, number>
  dropped?: Record<string, string>
  /** 判定用误差：参与判定样本的最大留一相对误差（ppm） */
  err_ppm?: number
  err_method?: 'loo' | 'loo_partial' | 'in_sample'
  in_sample_max_ppm?: number
  mean_err_ppm?: number
  tolerance_ppm?: number
  share_limit_ppm?: number
  covered?: Record<string, number>
  residuals?: {
    ref: string
    actual: number
    predicted: number
    err_ppm: number
    loo_predicted?: number
    loo_err_ppm?: number
    uncalibrated_ppm: number
    evaluated: boolean
  }[]
  missing_refs?: string[]
  note?: string
  fitted_at?: ISOTime
}

/** 真实分词器的选择结果：每个候选分词器 + 两个整数格式常数，按留一误差选 */
export interface TokenizerCandidate {
  name: string
  per_message: number
  base: number
  err_ppm: number
  in_sample_max_ppm: number
  mean_err_ppm: number
  evaluated: number
  ok: boolean
  note?: string
}
export interface TokenizerFit {
  /** 选中的分词器；空串 = 没有合格的（字符估算兜底，只记录） */
  name: string
  per_message: number
  base: number
  /** false：样本消息条数都一样，每条消息开销取分词器默认值，差额归入每请求开销 */
  per_message_fitted: boolean
  err_ppm: number
  in_sample_max_ppm: number
  mean_err_ppm: number
  samples: number
  evaluated: number
  tolerance_ppm: number
  candidates: TokenizerCandidate[]
  residuals?: { ref: string; actual: number; text: number; predicted: number; err_ppm: number; loo_predicted?: number; loo_err_ppm?: number; evaluated: boolean }[]
  note?: string
}
export interface TokenizerSource {
  name: string
  family: string
  source: string
  license: string
  sha256: string
}

/** 基线里的平台计数系数；没拟合的分量为 null（按默认值或旧口径计） */
export interface BaselineCounter {
  cjk: number | null
  word: number | null
  other: number | null
  digit: number | null
  symbol: number | null
  usymbol: number | null
  base: number | null
  per_message: number | null
  tool_base: number | null
  per_tool: number | null
  /** null = 旧基线、没有拟合信息（照旧口径计数并照常核对） */
  fit: CounterFit | null
  /** null = 之前拟合的基线（点「重新拟合」后才有） */
  tokenizer?: TokenizerFit | null
  tokenizer_source?: TokenizerSource | null
}

export interface Baseline {
  id: ID
  model_code: string
  version: string
  /** 等于目录里的 baseline_version */
  active: boolean
  tokenizer_sample_count: number
  tokenizer_samples: Record<string, { in: number }>
  meter_coef: Record<string, unknown>
  counter?: BaselineCounter
  answer_profile: Record<string, unknown>
  perf_range: Record<string, unknown>
  collected_at: ISOTime
  collected_by: ID | null
}

export const listBaselines = (q?: PageQuery & { model_code?: string }, opts?: RequestOptions) =>
  http.get<Page<Baseline>>('/admin/baselines', { ...opts, query: { type: 'baseline', ...q } })
/**
 * 登记验真基线（上新向导「登记基线」）：body 由 views/admin/Models/baseline-import.ts 校验产出。
 * activate 传 false 时只登记，选用另走 patchModel（目录变更记录里留「选用验真基线」）。重名版本 409
 */
export const createBaseline = (body: BaselineBody) =>
  http.post<Baseline>('/admin/baselines', body)
/**
 * 沿用同族基线：把来源模型的当前基线复制给目标模型（分词样本、计量容差、协议形态；不含得分与速度区间），
 * 版本名 family-<来源>-<日期>，目标设为当前基线、计数系数约 30 秒内重新校准
 */
export const copyBaseline = (from_model_code: string, model_codes: string[]) =>
  http.post<{ version: string; items: Baseline[] }>('/admin/baselines', { type: 'baseline_copy', from_model_code, model_codes })
/** 重新拟合计数系数：标为等拟合，probe 约 30 秒内拟合完 */
export const refitBaseline = (model_code: string, version: string) =>
  http.post<Baseline>('/admin/baselines', { type: 'baseline_refit', model_code, version })

export type FeeScope = 'platform' | 'seller'
export type ApprovalStatus = 'pending' | 'approved' | 'rejected'

export interface ServiceFeeRule {
  id: ID
  /** platform 平台默认费率；seller 卖家特殊费率（优先） */
  scope: FeeScope
  seller_id: ID | null
  /** 卖家特殊费率的卖家名称 */
  seller_name?: string | null
  rate_ppm: Ppm
  /** 最低服务费率（只在平台默认费率上） */
  min_rate_ppm: Ppm
  effective_from: ISOTime
  effective_to: ISOTime | null
  status: ApprovalStatus
  /** 已生效且当前时刻在区间内 */
  in_effect: boolean
  note: string | null
  created_by: ID | null
  reviewed_by: ID | null
  /** 后台账号显示名（display_name，未设时 username） */
  created_by_name?: string | null
  reviewed_by_name?: string | null
  review_opinion: string | null
  reviewed_at: ISOTime | null
  created_at: ISOTime
}

export interface CreateFeeRuleBody {
  scope: FeeScope
  seller_id?: ID
  rate_ppm: Ppm
  /** 平台默认费率必填 */
  min_rate_ppm?: Ppm
  /** 不早于现在；不传为立即 */
  effective_from?: ISOTime
  note?: string
}

export const listServiceFeeRules = (q?: PageQuery & { scope?: FeeScope; status?: ApprovalStatus; seller_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<ServiceFeeRule>>('/admin/service-fee-rules', { ...opts, query: { ...q } })
/** 财务提交 */
export const createServiceFeeRule = (body: CreateFeeRuleBody) => http.post<ServiceFeeRule>('/admin/service-fee-rules', body)
/** 超管复核；驳回必填意见 */
export const reviewServiceFeeRule = (id: ID, body: { approve: boolean; opinion?: string }) =>
  http.post<ServiceFeeRule>(p`/admin/service-fee-rules/${id}/review`, body)

export interface FeeRebate {
  id: ID
  seller_id: ID
  /** 卖家名称 */
  seller_name?: string | null
  /** YYYY-MM */
  period: string
  base_amount_micros: Micro
  rebate_amount_micros: Micro
  rule_note: string | null
  detail: Record<string, unknown> | null
  entry_id: ID | null
  status: ApprovalStatus
  created_by: ID | null
  reviewed_by: ID | null
  /** 后台账号显示名 */
  created_by_name?: string | null
  reviewed_by_name?: string | null
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
}

/** 服务费返还列表（GET /api/admin/fee-rebates，财务、超管）：status = pending / approved / rejected，可按卖家、周期筛选 */
export const listFeeRebates = (q?: PageQuery & { status?: ApprovalStatus; seller_id?: ID; period?: string }, opts?: RequestOptions) =>
  http.get<Page<FeeRebate>>('/admin/fee-rebates', { ...opts, query: { ...q } })

/** 财务发起服务费返还：period 为 YYYY-MM；rebate_amount_micros 为 0 时按规则计算，非 0 不能超过计算值 */
export const createFeeRebate = (body: { seller_id: ID; period: string; rebate_amount_micros?: Micro; rule_note?: string }) =>
  http.post<FeeRebate>('/admin/fee-rebates', body, { idempotencyKey: true })
/** 超管复核服务费返还（同一路径，带 rebate_id + decision） */
export const reviewFeeRebate = (body: { rebate_id: ID; decision: 'approve' | 'reject'; note?: string }) =>
  http.post<FeeRebate>('/admin/fee-rebates', body)

/* ---------------- 初始化导入 ----------------
 * 发起只能在服务器上执行 `speedtoken import-init`（没有 HTTP 发起接口）；这里查看与超管复核。
 * 后端：server/internal/admin/initimports.go、admin/initimport。列表与详情运营、超管可看，复核仅超管，复核人不能是发起人。
 */
export interface InitImportSummary {
  models: number
  endpoints: number
  platform_fee: boolean
  agreements: number
  disclosures: number
}
/** 导入文件内容（价格是「元 / 百万 token」字符串，费率是百分数字符串） */
export interface InitImportPayload {
  price_unit: string
  note?: string
  example?: boolean
  models?: Array<{
    model_code: string
    aliases?: string[]
    display_name: string
    vendor: string
    origin: string
    ref_price_in: string
    ref_price_out: string
    ref_price_cache_read?: string
    ref_price_cache_write?: string
    ref_currency?: string
    ref_fx_rate?: string
    /** 出处全文（地址、取价方式），导入后进内部备注 */
    ref_source: string
    /** 对外来源短标签（可选） */
    ref_label?: string
    ref_date: string
    count_method: string
    tokenizer?: string
  }>
  endpoints?: Array<{ vendor: string; host: string; protocol: string; api_base: string; model_codes?: string[] }>
  platform_fee?: { rate_percent: string; min_rate_percent: string; effective_from?: string; note?: string }
  agreements?: Array<{ kind: string; version: string; content: string; effective_from?: string }>
  disclosures?: Array<{ code: string; version: string; content: string; effective_from?: string }>
}
export interface InitImport {
  id: ID
  source_name: string
  /** 导入文件原文的 SHA-256，复核时与发起人在服务器上看到的核对 */
  digest: string
  summary: InitImportSummary
  note: string | null
  status: ApprovalStatus
  requested_by: ID
  requested_by_name: string | null
  requested_at: ISOTime
  reviewed_by: ID | null
  reviewed_by_name: string | null
  reviewed_at: ISOTime | null
  review_opinion: string | null
  result: Record<string, unknown> | null
  payload?: InitImportPayload
}
export const listInitImports = (q?: PageQuery & { status?: ApprovalStatus }, opts?: RequestOptions) =>
  http.get<Page<InitImport>>('/admin/init-imports', { ...opts, query: { ...q } })
export const getInitImport = (id: ID) => http.get<InitImport>(p`/admin/init-imports/${id}`)
/** 超管复核：通过时整批写入（一个事务）；有冲突返回 409，单子保持待复核 */
export const reviewInitImport = (id: ID, body: { approve: boolean; opinion?: string }) =>
  http.post<InitImport>(p`/admin/init-imports/${id}/review`, body)

/* ---- 引擎价格表（admin/engine_prices.go） ---- */
export interface EnginePriceRow {
  model_code: string
  display_name: string
  vendor: string
  origin: 'domestic' | 'overseas'
  aliases: string[]
  /** 美元 / 百万 token 的十进制字符串；空串 = 价格表没写 */
  usd_in: string
  usd_out: string
  usd_cache_read: string
  usd_cache_write: string
  context_length: number | null
  max_output_tokens: number | null
  capabilities: Record<string, boolean>
  responses_only: boolean
  source_key: string
}
export interface EnginePriceDiff {
  model_code: string
  /** 输入、输出、缓存读、缓存写（微美元 / 百万 token），null = 没填 */
  catalog_usd_micros: (number | null)[]
  engine_usd_micros: (number | null)[]
  source_key: string
}
export interface EnginePrices {
  engine_version: string
  fresh: EnginePriceRow[]
  alias_adds: { model_code: string; aliases: string[] }[]
  price_diff: EnginePriceDiff[]
  skipped: { key: string; reason: string }[]
}
export const getEnginePrices = () => http.get<EnginePrices>('/admin/engine-prices')
/** 仅超管：按收录规则生成数据导入单；单管理员模式开着时当场生效（status = approved），否则留待另一位超管复核（pending） */
export const importEnginePrices = (model_codes: string[]) =>
  http.post<{ import_id: string; status: 'approved' | 'pending'; models: number }>('/admin/engine-prices/import', { model_codes })
