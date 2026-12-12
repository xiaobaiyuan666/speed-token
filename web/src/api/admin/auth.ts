/**
 * 管理端登录（/api/admin/auth/*，强制两步验证）。
 * 字段以后端为准：server/internal/admin/auth.go（staffDTO、loginResp、totpSetup）。
 * - 登录响应 status = ok（已登录，staff 有值）或 totp_setup_required（首次登录须绑定认证器，totp_setup 有值，未建会话）。
 * - 绑定：POST /api/admin/auth/totp/bind {setup_token, otp}，成功即登录（同 ok 响应）。
 * - 开发环境 ST_DEV_SKIP_TOTP=1 时跳过两步验证，直接返回 ok。
 * - 密码 / 验证码错误统一 401「账号、密码或两步验证码不正确」；连续失败锁定 429。
 */
import { http, type RequestOptions } from '../http'
import type { AdminRole, ID, ISOTime } from '../types'

export interface StaffLoginReq {
  username: string
  password: string
  /** TOTP 六位码；首次登录（未绑定）可空 */
  otp: string
}

export interface Staff {
  id: ID
  username: string
  display_name: string
  role: AdminRole
  last_login_at: ISOTime | null
  /** 以下字段后端恒返回；开发模拟数据可能没有 */
  status?: 'active' | 'disabled'
  totp_bound?: boolean
  totp_bound_at?: ISOTime | null
  must_change_password?: boolean
  created_at?: ISOTime
  updated_at?: ISOTime
  /** 环境：dev | test | prod（只在 /auth/me 与登录响应） */
  env?: string
  /** 前端展示用环境标签（如「生产」「测试」）；由 env 推导 */
  env_label?: string
  /**
   * 单管理员模式（系统设置 approval_single_admin，只在 /auth/me 与登录响应）。
   * true：同一员工可以复核 / 审批自己发起的单，复核类设置保存即生效；不再提示「需另一位…复核」。
   */
  single_admin?: boolean
  /** 功能模块开关（系统设置 admin_modules，只在 /auth/me 与登录响应）：打开的模块在侧栏所属分组常驻 */
  modules?: Partial<Record<AdminModule, boolean>>
}

/** 可开关的功能模块：平台采购与供应商、会计分录、银行文件、关联账户、违约认定 */
export type AdminModule = 'procurement' | 'accounting' | 'bank_files' | 'account_links' | 'cases'

export interface TotpSetup {
  setup_token: string
  /** base32，给不能扫码的认证器手输 */
  secret: string
  /** otpauth:// URI，可生成二维码 */
  otpauth_uri: string
  expires_at: ISOTime
}

export interface StaffLoginResp {
  status: 'ok' | 'totp_setup_required'
  staff: Staff | null
  totp_setup: TotpSetup | null
}

const ENV_LABEL: Record<string, string> = { dev: '开发', test: '测试', prod: '生产' }

/** 补上顶栏用的 env_label */
export function withEnvLabel(s: Staff): Staff {
  return { ...s, env_label: s.env_label || (s.env ? ENV_LABEL[s.env] ?? s.env : undefined) }
}

export const staffLogin = (body: StaffLoginReq, opts?: RequestOptions) =>
  http.post<StaffLoginResp>('/admin/auth/login', body, { skipAuthRedirect: true, ...opts })
export const bindTotp = (body: { setup_token: string; otp: string }, opts?: RequestOptions) =>
  http.post<StaffLoginResp>('/admin/auth/totp/bind', body, { skipAuthRedirect: true, ...opts })
export const staffLogout = () => http.post<void>('/admin/auth/logout', undefined, { skipAuthRedirect: true, silent: true })
/** 当前后台会话 */
export const getStaffMe = (opts?: RequestOptions) => http.get<Staff>('/admin/auth/me', opts)

/**
 * POST /admin/auth/password：本人改密码。要当前密码；新密码至少 10 位、同时有字母和数字、不能与当前相同。
 * 成功后其他会话全部下线，当前会话换新（响应是最新的员工信息）；后端写审计 staff.password_change。
 */
export const changeStaffPassword = (body: { current_password: string; new_password: string }, opts?: RequestOptions) =>
  http.post<Staff>('/admin/auth/password', body, opts)
