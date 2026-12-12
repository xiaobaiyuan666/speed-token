/**
 * 卖出能力开通（共享）：/api/console/sell/eligibility、/sell/agreements/sign。
 * 使用方：卖家概览 / 开通引导、卖家资料（KycTab seller 模式）、上架前置检查、结算参数。
 */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime, KycStatus, KycType, SellAbilityStatus } from '../types'

export interface SellEligibility {
  can_sell: boolean
  /** 后端为小写英文码（approved…） */
  kyc_status: KycStatus | Lowercase<KycStatus>
  kyc_type: KycType
  agreement_signed: boolean
  sell_status: SellAbilityStatus | Lowercase<SellAbilityStatus>
  frozen: boolean
  frozen_reason: string | null
  listing_limit: number
  listed_count: number
  /** 占用在售挂牌名额的挂牌数（验真中、待审核、已上架、已暂停；上限按此校验） */
  listing_used?: number
  // 以下字段后端已返回（server/internal/kyc/seller.go eligibility），状态码为小写英文码
  /** 签过当前生效版本的卖家协议 */
  current_agreement_signed?: boolean
  /** 当前生效的卖家协议版本 ID（签署框用） */
  agreement_id?: ID | null
  agreement_version?: string | null
  /** 实名 PENDING 或 APPROVED 才能签 */
  can_sign_agreement?: boolean
  /** 下一步：kyc / seller_agreement / null */
  next?: 'kyc' | 'seller_agreement' | null
  /** 平台免审上架开关开着、卖家自己没关免审 */
  auto_approve_on?: boolean
  /** 从这天起验真通过的挂牌才可能免审上架（卖出能力开通满 auto_approve_min_days 天）；还没开通为 null */
  auto_approve_from?: string | null
  auto_approve_min_days?: number
  // 资格查询的只读字段（只有 GET /sell/eligibility 返回，签署接口不带）
  /** 最近一次签署卖家协议的时间与版本（任一版本） */
  agreement_signed_at?: ISOTime | null
  agreement_signed_version?: string | null
  /** 自营卖家（服务费为 0） */
  self_operated?: boolean
  /** 当前平台服务费率（ppm）；平台未配置默认费率时为 null */
  service_fee_ppm?: number | null
  /** 是否卖家特殊费率 */
  service_fee_special?: boolean
  /** 结算申请最低金额（微元） */
  settle_min_micros?: number
  /** 个人卖家能否发起结算申请 */
  individual_settlement_enabled?: boolean
  /** 每月几号出上月对账单 */
  statement_day?: number
  /** 观察期天数：已有卖家档案用档案值，否则用系统默认（开通引导展示） */
  hold_days?: number
}

export interface SignAgreementReq {
  agreement_id: ID
  /** 页面展示的协议摘要版本；只在真的展示了摘要的地方传 */
  summary_version?: string
}

export const getEligibility = (opts?: RequestOptions) => http.get<SellEligibility>('/console/sell/eligibility', { silent: true, ...opts })
export const signSellerAgreement = (body: SignAgreementReq, opts?: RequestOptions) =>
  http.post<SellEligibility>('/console/sell/agreements/sign', body, opts)
