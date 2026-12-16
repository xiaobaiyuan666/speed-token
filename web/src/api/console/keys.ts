/**
 * API Key 管理（/api/console/buy/keys*）。
 * 字段以后端 server/internal/apikey/module.go 的 KeyDTO / CreatedDTO 为准。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

export type KeyStatus = 'enabled' | 'disabled'
/** any 不限；official_only 只用官方直连挂牌 */
export type RouteSource = 'any' | 'official_only'

export interface ApiKey {
  id: ID
  name: string
  remark: string | null
  key_prefix: string
  key_tail: string
  /** 脱敏显示：sk-st-****…a8F3 */
  key_masked: string
  status: KeyStatus
  /** 已过期（status 仍为 enabled） */
  expired: boolean
  /** 额度上限（微元）；null 不限 */
  quota_limit_micros: Micro | null
  /** 已用额度（业务库账本，微元） */
  quota_used_micros: Micro
  /** 模型范围；null 为全部模型 */
  model_scope: string[] | null
  /** Key 级来源偏好 */
  route_source: RouteSource
  /** 账号级与 Key 级任一 official_only 即生效 */
  effective_route_source: RouteSource
  account_route_source: RouteSource
  /** playground：Playground 专用 Key（明文只在服务端派生使用，不能重置） */
  created_via: 'manual' | 'quick_buy' | 'playground'
  /** IP 白名单（后端规范形式：主机位清零，单个地址不带 /32、/128，IPv4 映射的 IPv6 折回 IPv4）；null = 不限 */
  ip_allowlist?: string[] | null
  /** 单 Key 并发上限 1–1000；null = 不单独限制（与账号级余额并发同时生效，取更严） */
  max_concurrency?: number | null
  /** 配置了自定义路由的模型；空数组 = 全部走平台智能路由 */
  custom_route_models?: string[]
  /** 账号级偏好 + Key 级偏好 + 自定义路由叠加后实际生效的路由 */
  route_summary?: RouteSummary
  /** 额度周期（北京时间；周从周一起）；none 不设 */
  quota_period?: QuotaPeriod
  /** 每周期花费上限（微元）；null 不限 */
  period_limit_micros?: Micro | null
  /** 每分钟请求数 / token 数上限；null 不单独限制 */
  rpm_limit?: number | null
  tpm_limit?: number | null
  /** 预警阈值（ppm，80% = 800000，升序）；空数组 = 不预警 */
  alert_thresholds_ppm?: number[]
  /** 本周期用量；没设周期为 null */
  period_usage?: PeriodUsage | null
  /** 所属项目（prj_…）；null = 默认 / 未分组。移动用 setKeyProject（api/console/projects.ts） */
  project_id?: ID | null
  /** 被平台停用（内容安全处置），不能自行重新启用，要通过「联系平台」申请人工复核 */
  platform_locked?: boolean
  expires_at: ISOTime | null
  last_used_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
}

export type QuotaPeriod = 'none' | 'day' | 'week' | 'month'

/** Key 本周期用量（已入账的调用费用） */
export interface PeriodUsage {
  used_micros: Micro
  limit_micros: Micro | null
  period_start: ISOTime
  /** 下次重置时间（北京时间零点） */
  reset_at: ISOTime
}

/** Key 列表「生效路由」摘要（「模型名@短码」是每次请求自己带的，不在摘要里） */
export interface RouteSummary {
  source: RouteSource
  /** official_only 来自哪里：account 账号设置 / key 这把 Key / both 两处都开了；不限来源为 none */
  source_from: 'account' | 'key' | 'both' | 'none'
  /** 账号级「只用自营挂牌」 */
  self_only: boolean
  /** 账号级「允许附加提示词的挂牌」 */
  allow_overhead: boolean
  /** 配了自定义路由的模型数 */
  custom_models: number
  /** 这把 Key 单独设了路由偏好（排除卖家、价格上限、排序等）；旧接口缺省 */
  key_prefs?: boolean
  /** 一行中文摘要 */
  text: string
}

export interface ApiKeyList extends Page<ApiKey> {
  /** 每账号上限（20，示例） */
  key_limit: number
  /** 当前未删除的 Key 数（不受筛选影响） */
  key_count: number
  /** 平台单 Key 默认每分钟请求上限（0 = 不限）；Key 自定义 RPM 不能高于它 */
  platform_rpm?: number
}

export interface ApiKeyCreated extends ApiKey {
  /** 明文，只在创建 / 重置的响应里返回一次；幂等重放时为 null */
  secret: string | null
  /** 买家引擎侧用户 Key 是否就绪；false 时调用会暂时返回 503 */
  engine_ready: boolean
}

export interface KeyListQuery extends PageQuery {
  name?: string
  status?: KeyStatus
}

export interface ApiKeyInput {
  name: string
  remark?: string | null
  quota_limit_micros?: Micro | null
  model_scope?: string[] | null
  expires_at?: ISOTime | null
  route_source?: RouteSource
  /** IP / CIDR 字符串数组，最多 50 条，不接受 /0；null 或空数组 = 不限 */
  ip_allowlist?: string[] | null
  /** 1–1000；null = 不单独限制 */
  max_concurrency?: number | null
  /** 周期额度（选了周期必须填 period_limit_micros）、RPM / TPM、预警阈值（ppm，最多 5 个整百分点） */
  quota_period?: QuotaPeriod
  period_limit_micros?: Micro | null
  rpm_limit?: number | null
  tpm_limit?: number | null
  alert_thresholds_ppm?: number[] | null
  /** 首次创建 Key 必须为 true（隐私披露确认）；否则 400 next=disclosure_ack */
  disclosure_ack?: boolean
}

/** PATCH：出现的字段才修改；remark / quota_limit_micros / model_scope / expires_at / ip_allowlist / max_concurrency 传 null 表示清空（不限） */
export type ApiKeyPatch = Partial<Omit<ApiKeyInput, 'disclosure_ack'>>

export const listKeys = (q?: KeyListQuery, opts?: RequestOptions) =>
  http.get<ApiKeyList>('/console/buy/keys', { ...opts, query: { ...q } })
export const createKey = (body: ApiKeyInput, opts?: RequestOptions) =>
  http.post<ApiKeyCreated>('/console/buy/keys', body, { idempotencyKey: true, timeoutMs: 20_000, ...opts })
export const updateKey = (id: ID, body: ApiKeyPatch, opts?: RequestOptions) => http.patch<ApiKey>(p`/console/buy/keys/${id}`, body, opts)
export const disableKey = (id: ID, opts?: RequestOptions) => http.post<ApiKey>(p`/console/buy/keys/${id}/disable`, undefined, opts)
export const enableKey = (id: ID, opts?: RequestOptions) => http.post<ApiKey>(p`/console/buy/keys/${id}/enable`, undefined, opts)
export const rotateKey = (id: ID, opts?: RequestOptions) =>
  http.post<ApiKeyCreated>(p`/console/buy/keys/${id}/rotate`, undefined, { idempotencyKey: true, timeoutMs: 20_000, ...opts })
export const deleteKey = (id: ID, opts?: RequestOptions) => http.del<void>(p`/console/buy/keys/${id}`, opts)

/* ---------------- 高级：自定义路由 ---------------- */

/** smart：选的挂牌都不可用 / 都失败时回落平台智能路由（默认）；none：不回落（503 / 返回最后一次错误） */
export type RouteFallback = 'smart' | 'none'
export type SellerGradeCode = 'preferred' | 'normal' | 'watch' | 'suspended'
/** usable=false 的原因：已下架 / 已暂停 / 拦截名单等暂不可用 / 与「只用官方直连」冲突 / 与「只用自营」冲突 / 已不存在 */
export type RouteUnusableReason = 'delisted' | 'paused' | 'blocked' | 'official_only' | 'self_only' | 'gone'

export interface RouteTargetView {
  /** lst_… */
  listing_id: ID
  short_code: string
  /** 1–10，小的先用 */
  priority: number
  /** 1–100，同优先级内按权重分流 */
  weight: number
  status: string
  source_tag: 'official' | 'relay'
  self_operated: boolean
  /** 附加提示词计入买家费用的挂牌（自定义路由视同明确指定，不受「允许附加提示词的挂牌」开关限制） */
  overhead_buyer: boolean
  seller_grade: SellerGradeCode | null
  /** 单价（微元 / 百万 token）；挂牌已不存在时为 null */
  price_in_micros: Micro | null
  price_out_micros: Micro | null
  usable: boolean
  reason?: RouteUnusableReason
}

export interface RouteModelView {
  model_code: string
  fallback: RouteFallback
  usable_count: number
  targets: RouteTargetView[]
  /** 跨模型回退链：本模型没有可用挂牌或都失败时依次换的备用模型（最多 2 个）；旧版本接口缺省 */
  fallback_models?: string[]
}

export interface KeyRoutesView {
  key_id: ID
  /** smart：没配置；custom：至少一个模型配置了 */
  mode: 'smart' | 'custom'
  routes: RouteModelView[]
  /** 生效中的「只用官方直连」（账号级或 Key 级任一开启；请求头 X-ST-Route 看不到） */
  official_only: boolean
  self_only: boolean
}

export interface RouteTargetInput {
  /** lst_… 或 6 位短码（不分大小写） */
  listing: string
  priority?: number
  weight?: number
}
export interface RouteModelInput {
  model_code: string
  fallback?: RouteFallback
  /** 可以为空数组：只配备用模型、本模型照常走智能路由 */
  targets: RouteTargetInput[]
  /** 备用模型（最多 2 个，同类型、在 Key 可用模型范围内） */
  fallback_models?: string[]
}

export const getKeyRoutes = (id: ID, opts?: RequestOptions) => http.get<KeyRoutesView>(p`/console/buy/keys/${id}/routes`, opts)
/** 整体替换；routes 为空数组 = 清空（全部回到智能路由）。自己的挂牌 403 self_listing_not_allowed */
export const putKeyRoutes = (id: ID, routes: RouteModelInput[], opts?: RequestOptions) =>
  http.put<KeyRoutesView>(p`/console/buy/keys/${id}/routes`, { routes }, opts)

/** 立即试调：平台用这把 Key 进程内调一次 /v1/chat/completions（max_tokens 8，按正常计费，约一分钱以内） */
export interface KeyTryResult {
  ok: boolean
  status: number
  request_id: string
  duration_ms: number
  model: string
  reply?: string
  input_tokens?: number
  output_tokens?: number
  error_code?: string
  message?: string
  fix?: string
  help?: string
}
export const tryKey = (key: string, model: string, opts?: RequestOptions, expectedPrice?: string) =>
  http.post<KeyTryResult>('/console/buy/keys/try', { key, model, expected_price_id: expectedPrice }, { timeoutMs: 70_000, ...opts })

/** 按 Key ID 由平台代为试调（刷新后没有明文也能测；鉴权、计费与明文试调相同） */
export const tryKeyById = (id: string, model: string, opts?: RequestOptions, expectedPrice?: string) =>
  http.post<KeyTryResult>(`/console/buy/keys/${encodeURIComponent(id)}/try`, { model, expected_price_id: expectedPrice }, { timeoutMs: 70_000, ...opts })

/** 买家自助验证的一道题 */
export interface KeyCheckItem {
  category: string
  /** 调用成功 */
  ok: boolean
  /** 回答与标准答案一致 */
  correct: boolean
  status: number
  request_id: string
  duration_ms: number
  error_code?: string
  message?: string
}
export interface KeyCheckResult {
  model: string
  planned: number
  items: KeyCheckItem[]
  called: number
  correct: number
  error_code?: string
  message?: string
  fix?: string
  help?: string
}
/** 用自己的 Key 发几道有标准答案的题（按正常价格计费）；model 可写「模型名@短码」只验一个挂牌 */
export const checkKeyById = (id: string, model: string, opts?: RequestOptions) =>
  http.post<KeyCheckResult>(`/console/buy/keys/${encodeURIComponent(id)}/check`, { model }, { timeoutMs: 200_000, ...opts })
