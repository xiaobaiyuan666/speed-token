/**
 * 管理端「拉新活动」：兑换码批次、邀请奖励记录。字段以后端为准：server/internal/promo/coupon.go、referral.go。
 * 明文兑换码只在建批次的响应里出现一次（库里只存哈希与尾号）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { ReferralRules } from '../console/promo'
import type { GiftHitLike } from '@/utils/promo'

export interface CouponBatch {
  id: ID
  name: string
  amount_micros: Micro
  total_count: number
  redeemed_count: number
  valid_from: ISOTime
  valid_to: ISOTime
  new_users_only: boolean
  new_user_days: number
  require_paid: boolean
  status: 'active' | 'disabled'
  state: 'running' | 'not_started' | 'ended' | 'exhausted' | 'disabled'
  note: string | null
  created_by_name: string | null
  created_at: ISOTime
  disabled_at: ISOTime | null
  disable_reason: string | null
  denied_count: number
}

export interface CreateBatchReq {
  name: string
  amount_micros: Micro
  total_count: number
  valid_from: ISOTime
  valid_to: ISOTime
  new_users_only: boolean
  new_user_days: number
  require_paid: boolean
  note?: string
}

export interface CouponRedemption {
  code_tail: string
  user_id: ID
  user_name: string | null
  redeemed_at: ISOTime
}

export interface CouponDenial {
  user_id: ID
  user_name: string | null
  reason: string
  evidence: GiftHitLike | null
  created_at: ISOTime
}

export interface BatchDetail {
  batch: CouponBatch
  redemptions: CouponRedemption[]
  denials: CouponDenial[]
}

export interface ReferralRewardRow {
  id: ID
  inviter_id: ID
  inviter_name: string | null
  invitee_id: ID
  invitee_name: string | null
  order_id: ID | null
  status: 'rewarded' | 'skipped'
  skip_reason: string | null
  inviter_skip_reason: string | null
  inviter_amount_micros: Micro
  invitee_amount_micros: Micro
  evidence: GiftHitLike | null
  created_at: ISOTime
}

export interface ReferralRewardPage extends Page<ReferralRewardRow> {
  today: { rewarded: number; skipped: number; micros: Micro }
  rules: ReferralRules
}

export const listCouponBatches = (q?: PageQuery & { status?: string }, opts?: RequestOptions) =>
  http.get<Page<CouponBatch>>('/admin/coupon-batches', { ...opts, query: { ...q } })
export const createCouponBatch = (body: CreateBatchReq, opts?: RequestOptions) =>
  http.post<{ batch: CouponBatch; codes: string[] }>('/admin/coupon-batches', body, opts)
export const getCouponBatch = (id: ID, opts?: RequestOptions) => http.get<BatchDetail>(p`/admin/coupon-batches/${id}`, opts)
export const disableCouponBatch = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<{ ok: boolean }>(p`/admin/coupon-batches/${id}/disable`, { reason }, opts)
export const listReferralRewards = (q?: PageQuery & { status?: string; reason?: string; user_id?: string }, opts?: RequestOptions) =>
  http.get<ReferralRewardPage>('/admin/referral-rewards', { ...opts, query: { ...q } })
