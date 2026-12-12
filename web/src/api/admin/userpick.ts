/** 用户选择器：GET /admin/users/pick?q=（运营、财务、超管；admin/userpick.go） */
import { http, type RequestOptions } from '../http'
import type { ID } from '../types'

export interface PickedUser {
  id: ID
  /** 昵称 → 企业名称 → 脱敏手机号 */
  label: string
  phone_masked: string
  nickname: string | null
  enterprise_name: string | null
  kyc_type: 'none' | 'individual' | 'enterprise'
  sell_status: string
}
/** q：usr_… / 11 位手机号 / 尾号 4 位 / 昵称或企业名（至少 2 个字）；最多 10 条 */
export const pickUsers = (q: string, opts?: RequestOptions) => http.get<{ items: PickedUser[] }>('/admin/users/pick', { ...opts, query: { q } })
