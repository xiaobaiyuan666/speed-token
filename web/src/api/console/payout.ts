/**
 * 账号与实名「收款账户」页签（/api/console/sell/payout-accounts*）；发起结算申请时读列表。
 * 字段以后端为准：server/internal/settlement/payout.go（PayoutAccount）、http.go（payoutBody、handleVerifyPayout）。
 * 写接口经卖出闸门（未实名 403 kyc_required、未签协议 403 seller_agreement_required、冻结 403 forbidden）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, KycType, Page, PayoutAccountStatus } from '../types'
import type { PayoutHistoryItem } from '../generated/settlement'

/** 后端小写英文码 pending / verified / failed / disabled；StatusTag kind="payoutAccount" 两种大小写都认 */
export type PayoutStatusCode = 'pending' | 'verified' | 'failed' | 'disabled' | PayoutAccountStatus

export interface PayoutAccount {
  id: ID
  user_id: ID
  holder_name: string
  bank_name: string
  account_kind: 'corporate' | 'personal'
  account_no_tail: string
  status: PayoutStatusCode
  is_default: boolean
  verified_at: ISOTime | null
  verify_method: string | null
  /** 验证失败原因等 */
  verify_note: string | null
  changed_at: ISOTime
  /** 修改后的冷却期截止时间，期内不能发起结算申请 */
  cooldown_until: ISOTime
  in_cooldown: boolean
  /** 已验证且不在冷却期：可用于发起结算申请 */
  usable: boolean
  created_at: ISOTime
  subject_name?: string | null
  kyc_type?: KycType | null
  name_matches?: boolean | null
  /** 账户核验渠道结论（matched 一致 / mismatched 不一致 / bounced 退票 / unavailable 服务不可用）；没核验为 null */
  channel_outcome?: 'matched' | 'mismatched' | 'bounced' | 'unavailable' | null
  channel_source?: 'fake' | 'unconfigured' | 'provider' | null
  channel_note?: string | null
  channel_checked_at?: ISOTime | null
}

export interface PayoutAccountInput {
  /** 户名固定为实名主体名称（企业名称 / 实名姓名） */
  holder_name: string
  bank_name: string
  account_no: string
  /** 企业只能 corporate，个人只能 personal */
  account_kind: 'corporate' | 'personal'
}

export interface VerifyPayoutResp {
  account: PayoutAccount
  verify_method: string
  message: string
}

export const listPayoutAccounts = (opts?: RequestOptions) => http.get<Page<PayoutAccount>>('/console/sell/payout-accounts', opts)
export const listPayoutHistory = (id: ID, page: number, opts?: RequestOptions) =>
  http.get<Page<PayoutHistoryItem>>(p`/console/sell/payout-accounts/${id}/history`, { ...opts, query: { page, page_size: 10 } })
export const createPayoutAccount = (body: PayoutAccountInput, opts?: RequestOptions) =>
  http.post<PayoutAccount>('/console/sell/payout-accounts', body, opts)
/** 修改后重提（回到待验证、进入冷却期）；也用于设为默认 { is_default: true } */
export const updatePayoutAccount = (id: ID, body: Partial<PayoutAccountInput> & { is_default?: boolean }, opts?: RequestOptions) =>
  http.patch<PayoutAccount>(p`/console/sell/payout-accounts/${id}`, body, opts)
/** 软停用；有进行中的结算申请时 409 */
export const disablePayoutAccount = (id: ID, opts?: RequestOptions) =>
  http.del<{ id: ID; status: PayoutStatusCode }>(p`/console/sell/payout-accounts/${id}`, opts)
/**
 * 提交收款账户核验申请。由后端判定是否需要财务人工复核。
 */
export const verifyPayoutAccount = (id: ID, opts?: RequestOptions) =>
  http.post<VerifyPayoutResp>(p`/console/sell/payout-accounts/${id}/verify`, {}, opts)

/** 户名预检：应填的户名（实名主体名称）与账户类型；未实名时 holder_name、account_kind 为 null */
export interface ExpectedHolder {
  holder_name: string | null
  account_kind: 'corporate' | 'personal' | null
  kyc_type: KycType
  /** 新增或修改后的冷却天数 */
  cooldown_days: number
}
export const getExpectedHolder = (opts?: RequestOptions) => http.get<ExpectedHolder>('/console/sell/payout-accounts/expected-holder', opts)

/** 户名比对口径（与后端 normHolder 一致：去掉所有空白后完全相同） */
export const sameHolder = (a: string, b: string) => a.replace(/\s/g, '') === b.replace(/\s/g, '')
