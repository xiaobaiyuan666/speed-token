/**
 * 平台托管账号：平台自营卖家等没有可登录手机号的账号；超管两步验证后拿一次性交接码进入它的卖家中心。仅超管。
 */
import { http, p, type RequestOptions } from '../http'
import type { ISOTime } from '../types'

export interface ManagedAccount {
  id: string
  name: string
  self_operated: boolean
  can_sell: boolean
  platforms: number
  listed: number
  created_at: ISOTime
}

export const listManaged = (opts?: RequestOptions) => http.get<{ items: ManagedAccount[] }>('/admin/managed-accounts', opts)
export const createSelfOperated = (opts?: RequestOptions) => http.post<{ items: ManagedAccount[] }>('/admin/managed-accounts', { kind: 'self_operated' }, opts)
export const enterManaged = (id: string, otp: string, opts?: RequestOptions) =>
  http.post<{ url: string; expires_in: number }>(p`/admin/managed-accounts/${id}/enter`, { otp }, opts)
