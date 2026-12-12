/**
 * 兑换码、邀请奖励。字段以后端为准：server/internal/promo/coupon.go、referral.go。
 * 兑到、奖励到的都是赠送余额：只能用于平台自营模型、不可退。
 */
import { http, type RequestOptions } from '../http'
import type { ISOTime, Micro } from '../types'

export interface RedeemResult {
  batch_name: string
  amount_micros: Micro
  /** 兑换后的赠送余额 */
  gift_micros: Micro
  code_tail: string
}

export interface MyCoupon {
  batch_name: string
  code_tail: string
  amount_micros: Micro
  redeemed_at: ISOTime
}

export interface ReferralRules {
  inviter_reward_micros: Micro
  invitee_reward_micros: Micro
  min_recharge_micros: Micro
  inviter_daily_max: number
  inviter_monthly_max: number
  daily_total_micros: Micro
}

export interface InviteRecord {
  phone_masked: string
  registered_at: ISOTime
  status: 'pending' | 'rewarded' | 'skipped'
  reason?: string
  my_reward_micros: Micro
  rewarded_at: ISOTime | null
}

export interface InviteInfo {
  invite_code: string
  /** /register?invite=usr_xxx，前端拼上当前域名 */
  invite_path: string
  enabled: boolean
  rules: ReferralRules
  stats: { invited: number; rewarded: number; earned_micros: Micro }
  records: InviteRecord[]
}

export const redeemCoupon = (code: string, opts?: RequestOptions) => http.post<RedeemResult>('/console/wallet/coupons/redeem', { code }, opts)
export const listMyCoupons = (opts?: RequestOptions) => http.get<{ items: MyCoupon[] }>('/console/wallet/coupons', opts)
export const getInvite = (opts?: RequestOptions) => http.get<InviteInfo>('/console/invite', opts)
