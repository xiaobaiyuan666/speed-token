/**
 * 管理端「上游平台」只读页：平台自己（自营、托管账号）名下的上游货源，平台 → 分组 → 挂牌。
 * 后端 server/internal/asset/platform_admin.go；仅超管（成本、倍率、利润只给卖家本人与超管看）。
 * 写操作（改价、加分组、确认降幅）仍在卖家中心，经「托管账号 › 进入卖家中心」（两步验证，保留的安全措施）。
 */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime } from '../types'
import type { CostListing, PlatformBalance, PlatformDTO, PlatformGroup, SyncState } from '../console/sell-platforms'

/** 平台自己货源的概况（工作台系统状态「上游平台」一行与本页顶部共用） */
export interface UpstreamStatus {
  platforms: number
  groups: number
  /** 余额低于提醒线的平台数 */
  low_balance: number
  /** 最近一次读取上游倍率失败（未读取 / 上游不支持 / 返回格式异常）的分组数 */
  sync_failed: number
  /** 因上游成本高于净收入被系统暂停的挂牌数 */
  loss_paused: number
  /** 待确认事项数（与待办「上游待确认」同一口径） */
  pending: number
  need_seller: number
  anomaly: number
  listed_total: number
}

export interface UpstreamPendingItem {
  /** anomaly 上游倍率降幅异常待确认（分组）；need_seller 系统没有代为改价、待确认（挂牌） */
  kind: 'anomaly' | 'need_seller'
  asset_id: ID
  platform_id: ID
  platform_name: string
  group_name: string
  listing_id: ID | null
  model_code: string | null
  note: string
  at: ISOTime
}

/** 挂牌近 7 天实际经营（成本为估算：按当前上游成本单价乘用量，附加提示词按输入成本计） */
export interface Realized7d {
  requests: number
  revenue_micros: number
  cost_micros: number | null
  overhead_cost_micros: number | null
  overhead_tokens: number
  margin_micros: number | null
  margin_ppm: number | null
}

/** 暂停中的平台自有挂牌（卖家自己暂停的除外） */
export interface SelfOpPausedItem {
  listing_id: ID
  model_code: string
  platform_name: string
  group_name: string
  pause_reason: string
  paused_by: number
  paused_at: ISOTime
  pause_note: string | null
  retest_attempts: number
  /** 下次自动重测时间；null = 没有在自动重测 */
  retest_next_at: ISOTime | null
  /** 已转人工的原因 */
  retest_human_reason: string | null
  /** 暂停后最近一次验真：1 通过 2 未通过 3 灰区 */
  last_verdict: number | null
  last_error: string | null
  last_finished_at: ISOTime | null
  last_running: boolean
}

export interface AdminUpstreamGroup extends PlatformGroup {
  markup_ppm: number
  anomaly_change_id: ID | null
  sync_failure: { state: SyncState; last_ok_at: ISOTime | null; next_at: ISOTime | null } | null
  cost_listings: (CostListing & { realized_7d?: Realized7d })[]
}

export interface AdminUpstreamPlatform {
  seller_id: ID
  seller_name: string
  managed: boolean
  self_operated: boolean
  platform: PlatformDTO
  summary: { orders_24h: number; success_rate_24h_ppm: number | null }
  balance: PlatformBalance
  groups: AdminUpstreamGroup[]
}

export interface AdminUpstreamResp {
  status: UpstreamStatus
  platforms: AdminUpstreamPlatform[]
  pending: UpstreamPendingItem[]
  paused: SelfOpPausedItem[]
}

export const getAdminUpstream = (opts?: RequestOptions) => http.get<AdminUpstreamResp>('/admin/upstream-platforms', opts)
export const getAdminUpstreamSummary = (opts?: RequestOptions) => http.get<UpstreamStatus>('/admin/upstream-platforms/summary', opts)
