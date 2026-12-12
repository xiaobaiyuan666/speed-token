/**
 * 状态页事故公告管理（运营、超管）。字段以 server/internal/market/incidents.go 为准。
 * 撤下（DELETE）不删数据：前台不再显示，管理端列表仍能看到（hidden = true）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ISOTime } from '../types'
import type { Incident, IncidentImpact } from '../market'

export interface IncidentInput {
  title: string
  impact: IncidentImpact
  /** 空 = 全站 */
  models: string[]
  body: string
  /** 缺省为现在；不能早于 30 天前、不能晚于现在 */
  started_at?: ISOTime
}

export const listIncidents = (opts?: RequestOptions) => http.get<{ items: Incident[] }>('/admin/status-incidents', opts)
export const createIncident = (body: IncidentInput, opts?: RequestOptions) => http.post<Incident>('/admin/status-incidents', body, opts)
export const updateIncident = (id: string, body: IncidentInput, opts?: RequestOptions) => http.put<Incident>(p`/admin/status-incidents/${id}`, body, opts)
/** 追加进展；resolve = true 同时标记恢复 */
export const addIncidentUpdate = (id: string, body: string, resolve = false, opts?: RequestOptions) =>
  http.post<Incident>(p`/admin/status-incidents/${id}/updates`, { body, resolve }, opts)
export const resolveIncident = (id: string, note = '', resolved_at?: ISOTime, opts?: RequestOptions) =>
  http.post<Incident>(p`/admin/status-incidents/${id}/resolve`, { note, resolved_at }, opts)
export const hideIncident = (id: string, opts?: RequestOptions) => http.del<{ ok: boolean }>(p`/admin/status-incidents/${id}`, opts)
