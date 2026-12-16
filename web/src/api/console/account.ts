/**
 * 账号与实名（/api/console/account*）。
 * 字段以后端为准：server/internal/account/profile.go（accountDTO、invoiceProfile）、
 * server/internal/kyc/console.go（stateDTO、recordDTO、submitReq）、server/internal/notify/settings.go。
 * stores/session 读 getMe（GET /api/console/me，与 /account 同一处理函数）判断登录态。
 * 签卖家协议在 sell-onboarding.ts；收款账户在 payout.ts。
 *
 * 状态码是小写英文码（approved、need_more…）；StatusTag 两种大小写都认。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, KycStatus, KycType, Page, SellAbilityStatus } from '../types'

/** 后端小写英文码；大写形式保留给开发模拟数据 */
export type KycStatusCode = 'none' | 'pending' | 'need_more' | 'approved' | 'rejected' | 'expired' | KycStatus
export type SellStatusCode = 'none' | 'reviewing' | 'approved' | 'rejected' | 'frozen' | 'exiting' | 'exited' | SellAbilityStatus

export interface Account {
  id: ID
  /** 脱敏手机号 138****1234 */
  phone: string
  /** 展示名，未设置为 null */
  nickname: string | null
  /** 预留头像字段，当前恒为 null */
  avatar_url: string | null
  email: string | null
  status: 'active' | 'disabled' | 'closed'
  kyc_type: KycType
  kyc_status: KycStatusCode
  kyc_verified_at: ISOTime | null
  can_sell: boolean
  sell_frozen_reason: string | null
  created_at: ISOTime
  /** 以下字段后端恒返回；开发模拟数据可能没有 */
  sell_status?: SellStatusCode
  has_password?: boolean
  password_changed_at?: ISOTime | null
  last_login_at?: ISOTime | null
  /** 引擎用户与 Key 已就绪；未就绪时调用会 503 */
  engine_ready?: boolean
  unread_messages?: number
  /** OpenAI 格式接入地址（带 /v1） */
  api_base_url?: string
  /** 已确认过首次创建 Key 的隐私披露；false 时创建 Key 要带 disclosure_ack */
  disclosure_acked?: boolean
  /** 注册时发的新用户体验额度（微元；没发或老账号为 0）；还剩多少看钱包 gift_micros */
  trial_credit_micros?: number
  /** 平台托管账号（如 SpeedToken 自营，只能由超管从管理端「托管账号」进入）；卖家中心据此常驻身份提示 */
  managed_by_platform?: boolean
  /** 平台自营卖家：卖家中心隐藏结算申请、收款账户、对账单、成为平台供应商、等级申诉，旧地址打开时说明「自营身份不适用」 */
  self_operated?: boolean
}

export interface AccountPatch {
  /** 空串表示清除 */
  nickname?: string
  /** 空串表示解绑 */
  email?: string
  /** 已有密码时必填 */
  old_password?: string
  new_password?: string
}

/** 后端 kind：individual 个人 / enterprise 企业（提交时兼容 personal） */
export type KycKind = 'individual' | 'enterprise'

export interface KycMaterial {
  key: string
  name: string
  content_type: string
  preview_url: string | null
}

export interface KycRecord {
  id: ID
  kind: KycKind
  /** 个人：姓名；企业：企业名称 */
  real_name: string
  id_no_tail: string
  /** 脱敏证件号 **************CE41 */
  id_no_masked: string
  valid_until: string | null
  legal_person_name: string | null
  operator_name: string | null
  operator_phone: string | null
  operator_email: string | null
  materials: KycMaterial[]
  status: Exclude<KycStatusCode, 'none' | 'NONE'>
  provider_result: 'not_called' | 'passed' | 'failed'
  auto_approved: boolean
  /** 驳回意见或补充说明 */
  opinion: string | null
  expire_reason: string | null
  supplement_note: string | null
  submitted_at: ISOTime
  supplemented_at: ISOTime | null
  decided_at: ISOTime | null
  /** 支付宝刷脸；没走刷脸为 null */
  face?: KycFace | null
  /** 提交成功、刷脸刚发起时的跳转地址（电脑端做成二维码，手机端直接打开） */
  face_url?: string
}

/** 支付宝刷脸状态：刷脸中 / 已通过 / 未完成（超时、未通过、取消）/ 渠道不可用（已转人工） */
export interface KycFace {
  state: 'pending' | 'passed' | 'incomplete' | 'unavailable'
  started_at: ISOTime | null
  expires_at: ISOTime | null
}

/** GET /console/account/kyc/face */
export interface KycFaceStatus {
  status: Exclude<KycStatusCode, 'none' | 'NONE'>
  face: KycFace | null
  /** 刷脸中时的跳转地址 */
  url?: string
  opinion: string | null
  remaining_today: number
}

export interface KycState {
  status: KycStatusCode
  kyc_type: KycType
  verified_at: ISOTime | null
  latest: KycRecord | null
  /** 首次提交、驳回后重新提交、失效后重新认证、已通过后变更（升级企业） */
  can_submit: boolean
  /** NEED_MORE 时可补充资料 */
  can_supplement: boolean
  sell_status: SellStatusCode
  can_sell: boolean
  agreement_signed: boolean
  frozen_reason: string | null
  /** 仍然有效的实名：同一主体换证审核中或被驳回时给（最新一条不是「已通过」，但原实名照常有效） */
  active?: KycRecord | null
  /** 当前有效实名的证件有效期（30 天内到期时给） */
  expiring_on?: string | null
  /** 换证无缝衔接的窗口（天） */
  renew_window_days?: number
  /** 个人实名此刻能否系统自动核验通过（开关打开且接了核验渠道）；false 时是人工审核约 1 个工作日 */
  /** 个人实名走支付宝刷脸 */
  individual_face?: boolean
  individual_auto?: boolean
}

export interface SubmitKycReq {
  kind: KycKind
  /** 个人：姓名；企业：企业名称 */
  real_name: string
  /** 个人：身份证号；企业：统一社会信用代码 */
  id_no: string
  /** 证件有效期截止 YYYY-MM-DD；空表示长期 */
  valid_until?: string | null
  legal_person_name?: string
  legal_person_id_no?: string
  operator_name?: string
  operator_phone?: string
  operator_email?: string
  /** /api/console/files（purpose=kyc）返回的 key */
  materials: string[]
  /** 《个人信息处理授权书》 */
  authorized: boolean
  /** 提交时一起签卖家协议 */
  sign_seller_agreement_id?: ID
  /** 页面展示的卖家协议摘要版本 */
  summary_version?: string
}

export interface InvoiceProfile {
  title: string
  tax_no: string
  address: string
  phone: string
  bank_name: string
  bank_account: string
  email: string
  updated_at?: ISOTime
  /** 抬头、税号与当前生效实名不一致的字段（只提示不拦） */
  kyc_mismatch?: Array<'title' | 'tax_no'>
}

/** 按生效实名给开票信息的默认值；没有生效实名为 null */
export interface InvoiceKYCDefault {
  kind: 'individual' | 'enterprise'
  /** 企业全称 / 个人姓名 */
  title: string
  /** 企业统一社会信用代码；个人或老的企业实名为空（只有尾号） */
  tax_no: string
  tax_no_tail: string
}

export type NotifyCategory = 'buy' | 'sell' | 'funds' | 'system'

export interface NotifyItem {
  event: string
  label: string
  category: NotifyCategory
  /** 站内信必发（site_locked） */
  site: boolean
  email: boolean
  /** 该事件的短信订阅状态，渠道可用性由 sms_available 表示 */
  sms: boolean
  site_locked?: boolean
  sms_available?: boolean
  /** 该事件有邮件渠道（余额预警、Key 额度、在用挂牌涨价或下架、对账单待确认）；false 时 email 恒为 false */
  email_available?: boolean
}

export interface NotifySettings {
  items: NotifyItem[]
}

export const getAccount = (opts?: RequestOptions) => http.get<Account>('/console/account', opts)
/** 当前会话（与 getAccount 同一处理函数），会话探测用 */
export const getMe = (opts?: RequestOptions) => http.get<Account>('/console/me', opts)
export const patchAccount = (body: AccountPatch, opts?: RequestOptions) => http.patch<Account>('/console/account', body, opts)
/** 更换手机号：先给新号码发验证码，再用登录密码 + 验证码提交（成功后其他设备需重新登录） */
export const sendPhoneChangeCode = (newPhone: string, opts?: RequestOptions) =>
  http.post<{ resend_after: number }>('/console/account/phone/code', { new_phone: newPhone }, opts)
export const changePhone = (body: { new_phone: string; code: string; password: string }, opts?: RequestOptions) =>
  http.post<Account>('/console/account/phone', body, opts)
export const getKyc = (opts?: RequestOptions) => http.get<KycState>('/console/account/kyc', opts)
export const submitKyc = (body: SubmitKycReq, opts?: RequestOptions) =>
  http.post<KycRecord>('/console/account/kyc', body, { idempotencyKey: true, ...opts })
/** 查刷脸状态（刷脸中时后端顺便查一次支付宝） */
export const getKycFace = (opts?: RequestOptions) => http.get<KycFaceStatus>('/console/account/kyc/face', opts)
/** 取消刷脸中的申请（记为未完成，可重新提交） */
export const cancelKycFace = (opts?: RequestOptions) => http.post<{ ok: boolean }>('/console/account/kyc/face/cancel', undefined, opts)
export const supplementKyc = (id: ID, body: { materials: string[]; note?: string }, opts?: RequestOptions) =>
  http.post<KycRecord>(p`/console/account/kyc/${id}/supplement`, body, opts)
/** 没有填过时返回 null */
export const getInvoiceProfile = (opts?: RequestOptions) => http.get<InvoiceProfile | null>('/console/account/invoice-profile', opts)
export const getInvoiceKYCDefault = (opts?: RequestOptions) =>
  http.get<InvoiceKYCDefault | null>('/console/account/invoice-profile/kyc-default', opts)
export const putInvoiceProfile = (body: Omit<InvoiceProfile, 'kyc_mismatch'>, opts?: RequestOptions) =>
  http.put<InvoiceProfile>('/console/account/invoice-profile', body, opts)
export const getNotifySettings = (opts?: RequestOptions) => http.get<NotifySettings>('/console/account/notify-settings', opts)
export const putNotifySettings = (body: { items: { event: string; email?: boolean; sms?: boolean }[] }, opts?: RequestOptions) =>
  http.put<NotifySettings>('/console/account/notify-settings', body, opts)

/* ---------------- 对系统自动结论申请人工复核 ---------------- */

export interface MyAutoReview {
  id: ID
  request_no: string
  rule: string
  /** 被复核的系统规则中文名 */
  rule_label: string
  object_type: string
  object_id: string
  reason: string
  /** pending 待复核；upheld 维持系统结论；overturned 已改判 */
  status: 'pending' | 'upheld' | 'overturned'
  conclusion: string | null
  handled_at: string | null
  created_at: string
}

export const listMyAutoReviews = (page = 1, opts?: RequestOptions) =>
  http.get<Page<MyAutoReview>>('/console/auto-reviews', { ...opts, query: { page } })
/** 一条可以申请人工复核的系统结论（对本人不利、30 天内、还没申请过） */
export interface AutoReviewEligible {
  rule: string
  rule_label: string
  object_type: string
  object_id: string
  created_at: string
}
export const listAutoReviewEligible = (opts?: RequestOptions) =>
  http.get<{ items: AutoReviewEligible[] }>('/console/auto-reviews/eligible', opts)
/** object_type / object_id 由站内信「申请人工复核」链接或「可以申请复核的系统结论」带来；只有系统自动做出、对本人不利的结论能申请（30 天内） */
export const createAutoReview = (body: { object_type: string; object_id: string; reason: string }, opts?: RequestOptions) =>
  http.post<MyAutoReview>('/console/auto-reviews', body, opts)

/** 敏感个人信息单独同意（个人信息保护法第 28、29 条）：实名页、收款账户页弹窗同意后记一行（场景、文本版本、时间、IP） */
export const createSensitiveConsent = (body: { scene: 'kyc' | 'payout'; version: string }, opts?: RequestOptions) =>
  http.post<{ id: ID; consented_at: ISOTime }>('/console/account/sensitive-consents', body, opts)
