/**
 * 登录 / 注册 / 找回密码（公开接口 /api/auth/*）。
 * 字段以后端为准：server/internal/account/auth.go、agreements.go。
 * - 登录：密码与验证码二选一；验证码登录未注册时 404 not_found + next=register。
 * - 注册：已注册 409 conflict + next=login；成功直接登录（201）。
 * - 连续输错 5 次锁 10 分钟（429 too_many_requests，message 给出提示）。
 */
import type { SiteInfo } from '../utils/beian'
import { API_BASE, http, type RequestOptions } from './http'
import type { ID, ISOTime } from './types'

export type CodePurpose = 'register' | 'login' | 'reset'

export interface SendCodeReq {
  phone: string
  purpose: CodePurpose
}
export interface SendCodeResp {
  /** 下次可重发的秒数（60 秒倒计时） */
  resend_after: number
}

export interface RegisterReq {
  phone: string
  code: string
  /** 选填：8–64 位，字母、数字、符号至少两类；不填以后可在账号页设置 */
  password?: string
  /** 同意的用户服务协议、隐私政策当前版本 ID */
  agreement_ids: ID[]
  remember?: boolean
  /** 邀请人的用户 ID（usr_xxx，可选；只记录邀请关系） */
  invite_code?: string
  /** 验证码的用途：默认 register；login = 验证码登录时发现未注册，用同一个验证码当场注册 */
  code_purpose?: 'register' | 'login'
  /** 页面展示的协议重点条款摘要版本（utils/legal.ts AGREEMENT_SUMMARY_VERSION；签署记录存它） */
  summary_version?: string
}

export interface LoginReq {
  phone: string
  /** 账号登录 */
  password?: string
  /** 验证码登录 */
  code?: string
  /** 7 天内保持登录 */
  remember?: boolean
}

export interface LoginResp {
  user_id: ID
  /** 会话过期时间；会话本身在 HttpOnly Cookie 里 */
  expires_at: ISOTime
}

export interface ResetPasswordReq {
  phone: string
  code: string
  new_password: string
}

export interface AgreementVersion {
  id: ID
  kind: 'user_service' | 'seller' | 'privacy'
  version: string
  effective_from: ISOTime
  /** 正文地址 /api/agreements/{id}/content */
  content_url: string
  /** 已登录时：当前用户是否签过这一版；未登录为 null */
  signed?: boolean | null
  /** 正文文件的 SHA-256（签署记录存它；开发环境占位正文为 null） */
  content_sha256?: string | null
}

/** 运营主体（境内站唯一的签约、收款、开票方；系统设置 operator_entity，未填的项为空串） */
export interface OperatorEntity {
  name: string
  uscc: string
  address: string
  phone: string
  email: string
  /** 站点信息（页脚备案号、许可证号、亮照链接、投诉方式、规则中心；后台配置，运行时读） */
  site?: SiteInfo
  /** 平台对公收款账户（公开在计费细则与对公转账说明里）；未配置为 null，旧接口缺省 */
  offline_payee?: { name: string; bank: string; account: string } | null
}

/** 运营主体缺省全称（接口取不到时兜底） */
export const DEFAULT_OPERATOR_NAME = '示例网络科技有限公司'

export const AGREEMENT_NAME: Record<AgreementVersion['kind'], string> = {
  user_service: '用户服务协议',
  privacy: '隐私政策',
  seller: '卖家服务协议',
}

const AUTH_OPTS: RequestOptions = { skipAuthRedirect: true }

export const sendCode = (body: SendCodeReq, opts?: RequestOptions) => http.post<SendCodeResp>('/auth/code', body, { ...AUTH_OPTS, ...opts })
export const register = (body: RegisterReq, opts?: RequestOptions) => http.post<LoginResp>('/auth/register', body, { ...AUTH_OPTS, ...opts })
export const login = (body: LoginReq, opts?: RequestOptions) => http.post<LoginResp>('/auth/login', body, { ...AUTH_OPTS, ...opts })
export const refresh = (opts?: RequestOptions) => http.post<LoginResp>('/auth/refresh', undefined, opts)
export const logout = () => http.post<void>('/auth/logout', undefined, { skipAuthRedirect: true, silent: true })
export const resetPassword = (body: ResetPasswordReq, opts?: RequestOptions) =>
  http.post<{ ok: boolean }>('/auth/password/reset', body, { ...AUTH_OPTS, ...opts })
/** 当前生效的各类协议版本（数组） */
export const getCurrentAgreements = (opts?: RequestOptions) => http.get<AgreementVersion[]>('/agreements/current', opts)
/** 运营主体公示：页脚之外的协议、对账单与账单抬头、开票方展示用 */
export const getOperator = (opts?: RequestOptions) =>
  http.get<OperatorEntity>('/agreements/operator', { ...AUTH_OPTS, silent: true, ...opts })
/** 新用户体验额度当前设置（amount_micros 为 0 = 关闭，注册页不显示那句） */
export const getTrialCredit = (opts?: RequestOptions) =>
  http.get<{ amount_micros: number }>('/auth/trial-credit', { ...AUTH_OPTS, silent: true, ...opts })

/** 短信验证码能不能发（生产可能还没接短信）；available=false 时 message 是给用户看的提示 */
export const getSmsStatus = (opts?: RequestOptions) =>
  http.get<{ available: boolean; message?: string }>('/auth/sms-status', { ...AUTH_OPTS, silent: true, ...opts })

/**
 * 协议正文（Markdown 或纯文本，不是 JSON，所以不走 http 封装）。
 * 正文未上传时返回 null（后端 404「协议正文尚未上传」）。
 */
export async function getAgreementContent(a: Pick<AgreementVersion, 'id' | 'content_url'>): Promise<string | null> {
  const url = a.content_url?.startsWith('/api/') ? a.content_url : `${API_BASE}/agreements/${encodeURIComponent(a.id)}/content`
  const res = await fetch(url, { credentials: 'same-origin' })
  if (!res.ok) return null
  return res.text()
}
