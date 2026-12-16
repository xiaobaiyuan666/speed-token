/**
 * 路由偏好（/api/console/buy/routing）：route_source、allow_overhead（只做账号级）、self_only（只做账号级）。
 * PUT 是部分更新：只传要改的字段（一项都不传返回 400），不会冲掉其他项。
 * 字段以后端 server/internal/gateway/routing.go 的 RoutingDTO 为准。快速买入面板也调用 putRouting。
 * 路由偏好：放行和排除卖家、单价上限（全局 / 按模型）、排序、只用不留存 / 不训练；账号级在 prefs 里，Key 级走 /buy/keys/{id}/route-prefs（逐项覆盖账号级）。
 * 路由配置简化：排序新增 stable（稳定优先）；折扣上限 vendor_caps（厂商 → 比例 ppm）；GET 返回 vendors（有在售挂牌的厂商行）。
 */
import { http, type RequestOptions } from '../http'

export interface ModelBrief {
  model_code: string
  display_name: string
}

export interface RoutingPref {
  /** any 不限；official_only 只用官方直连挂牌 */
  route_source: 'any' | 'official_only'
  /** 智能路由是否可以选「附加提示词由买家承担」的挂牌（默认 false）；「模型名@短码」指定不受此开关限制 */
  allow_overhead: boolean
  /** 只用自营挂牌（原厂货源与集中采购来的都算自营）；账号级，默认 false */
  self_only: boolean
}

export interface RoutingView extends RoutingPref {
  /** 「当前有纯净计费挂牌的模型：7 / 8」 */
  models_with_clean: number
  /** 只有买家承担附加提示词挂牌的模型（未打开开关时智能路由返回 503 no_clean_listing） */
  models_without_clean: ModelBrief[]
  /** 「当前有官方直连挂牌的模型：6 / 8」 */
  models_total: number
  models_with_official: number
  /** 打开开关时二次确认列出 */
  models_without_official: ModelBrief[]
  /** 「当前有自营挂牌的模型：5 / 8」；旧版本接口缺省 */
  models_with_self?: number
  /** 没有自营挂牌的模型（开「只用自营挂牌」时这些模型返回 503） */
  models_without_self?: ModelBrief[]
  /** 充值余额低于最低余额、只剩赠送余额（顶部橙色提示） */
  gift_only: boolean
  /** 账号级路由偏好；旧版本接口缺省 */
  prefs?: RoutePrefsView
  /** 折扣上限的厂商行（当前有在售挂牌的模型所属厂商，模型多的在前）；旧版本接口缺省 */
  vendors?: VendorRow[]
}

export interface VendorRow {
  /** 模型目录的厂商原值（折扣上限按它存） */
  vendor: string
  /** 有在售挂牌的模型数 */
  models: number
  /** 其中有官方参考价（受折扣上限约束）的模型数 */
  ref_models: number
}

/** 排序方式：balanced 智能均衡（默认）/ price 低价优先 / stable 稳定优先/ ttft 首 Token 延迟优先 / throughput 吞吐优先 */
export type RouteSort = 'balanced' | 'price' | 'stable' | 'ttft' | 'throughput'

/** 折扣上限：厂商 → 比例 ppm（100000～950000，步长 50000；10 折 = 不限，不出现） */
export type VendorCaps = Record<string, number>

/** 卖家（不含卖家 ID）：ref 是这个卖家的一个挂牌短码，display_name 同报价表的卖家展示名 */
export interface SellerRef {
  ref: string
  display_name: string
}

export interface ModelPriceCap {
  model_code: string
  /** 微元 / 百万 token；0 = 该项不限 */
  in_micros_per_m: number
  out_micros_per_m: number
}

/** 一份路由偏好；null 项 = 没设（账号级用默认，Key 级沿用账号级） */
export interface RoutePrefsView {
  /** null 沿用上级，空数组表示开启限制且没有可选卖家 */
  allow_sellers: SellerRef[] | null
  exclude_sellers: SellerRef[] | null
  max_price_in_micros_per_m: number | null
  max_price_out_micros_per_m: number | null
  model_caps: ModelPriceCap[] | null
  sort: RouteSort | null
  no_retention: boolean | null
  no_training: boolean | null
  /** 折扣上限；null = 没设（Key 级沿用账号级），{} = 不限；旧版本接口缺省 */
  vendor_caps?: VendorCaps | null
}

/** 部分更新：不出现 = 不改；null = 清除。两份名单都传挂牌短码 */
export interface RoutePrefsPatch {
  allow_sellers?: string[] | null
  exclude_sellers?: string[] | null
  max_price_in_micros_per_m?: number | null
  max_price_out_micros_per_m?: number | null
  model_caps?: ModelPriceCap[] | null
  sort?: RouteSort | null
  no_retention?: boolean | null
  no_training?: boolean | null
  vendor_caps?: VendorCaps | null
}

export interface RecentSeller extends SellerRef {
  models: string[]
  calls: number
  /** 平台自营（平台自有与平台采购挂牌合并成一行）：排除它 = 排除全部自营挂牌 */
  self_operated?: boolean
}

export interface KeyRoutePrefsView {
  key_id: string
  /** 这把 Key 自己设的（null 项沿用账号级） */
  key: RoutePrefsView
  account: RoutePrefsView
  /** 合并后的生效值（每项都有值） */
  effective: RoutePrefsView
}

export const getRouting = (opts?: RequestOptions) => http.get<RoutingView>('/console/buy/routing', opts)
export const putRouting = (body: Partial<RoutingPref> & RoutePrefsPatch, opts?: RequestOptions) => http.put<RoutingView>('/console/buy/routing', body, opts)
/** 最近 30 天用过的卖家（两份名单的候选项） */
export const getRoutingSellers = (opts?: RequestOptions) => http.get<{ items: RecentSeller[] }>('/console/buy/routing/sellers', opts)
export const getKeyRoutePrefs = (id: string, opts?: RequestOptions) =>
  http.get<KeyRoutePrefsView>(`/console/buy/keys/${encodeURIComponent(id)}/route-prefs`, opts)
/** 部分更新；reset: true 清空 Key 级（全部沿用账号级） */
export const putKeyRoutePrefs = (id: string, body: RoutePrefsPatch & { reset?: boolean }, opts?: RequestOptions) =>
  http.put<KeyRoutePrefsView>(`/console/buy/keys/${encodeURIComponent(id)}/route-prefs`, body, opts)
