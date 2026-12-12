/**
 * 上线准备：12 项在后端统一判定，仅超管。字段以后端为准：server/internal/admin/setup_status.go。
 * 返回每项的 key、标题、状态（done 已完成 / todo 未完成 / optional 可选）、说明与「去填写」地址，以及进度汇总。
 */
import { http, type RequestOptions } from '../http'
import type { SetupItem } from '@/utils/setup-check'

export interface SetupStatusResp {
  items: SetupItem[]
  /** 已完成或可选的项数 */
  ready: number
  total: number
  /** 必做项全部完成 */
  complete: boolean
}

export const getSetupStatus = (opts?: RequestOptions) => http.get<SetupStatusResp>('/admin/setup-status', opts)
