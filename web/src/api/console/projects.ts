/**
 * 买家「项目」（轻量团队管控；/api/console/buy/projects*）。
 * 字段以后端 server/internal/project/project.go 的 DTO / BudgetDTO 为准。
 * 项目的预算、只用官方直连、只用自营、允许的模型都在网关执行，与 Key / 账号级设置取最严。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro } from '../types'
import type { QuotaPeriod } from './keys'

export interface ProjectBudget {
  period: QuotaPeriod
  /** 每周期预算（微元）；不设周期为 null */
  limit_micros: Micro | null
  /** 本周期已入账费用（按 usage_records.project_id：请求当时 Key 所属的项目） */
  used_micros: Micro
  remaining_micros: Micro | null
  /** 已用 / 预算（ppm，可能超过 1000000）；不设预算为 null */
  used_ppm: number | null
  start_at: ISOTime | null
  /** 下次重置时间（北京时间零点） */
  reset_at: ISOTime | null
  /** 预警阈值（ppm，升序）；空数组 = 不预警 */
  alert_thresholds_ppm: number[]
}

export interface ProjectUsage7d {
  requests: number
  cost_micros: Micro
}

export interface Project {
  /** prj_… */
  id: ID
  name: string
  note: string | null
  archived: boolean
  archived_at: ISOTime | null
  budget: ProjectBudget
  official_only: boolean
  self_only: boolean
  /** 允许的模型；null = 不限（与 Key 的模型范围取交集） */
  model_scope: string[] | null
  key_count: number
  enabled_key_count: number
  /** 近 7 个北京时间自然日（含今天） */
  usage_7d: ProjectUsage7d
  version: number
  created_at: ISOTime
  updated_at: ISOTime
}

export interface ProjectKeyBrief {
  id: ID
  name: string
  key_masked: string
  status: 'enabled' | 'disabled'
}

export interface ProjectDetail extends Project {
  keys: ProjectKeyBrief[]
}

export interface ProjectList {
  items: Project[]
  /** 每账号最多多少个未归档项目 */
  limit: number
  /** 未分组（默认）Key 的汇总 */
  unassigned: { key_count: number; usage_7d: ProjectUsage7d }
}

export interface ProjectInput {
  name: string
  note?: string | null
  budget_period?: QuotaPeriod
  budget_limit_micros?: Micro | null
  alert_thresholds_ppm?: number[] | null
  official_only?: boolean
  self_only?: boolean
  model_scope?: string[] | null
}

export type ProjectPatch = Partial<ProjectInput>

export const listProjects = (includeArchived = false, opts?: RequestOptions) =>
  http.get<ProjectList>('/console/buy/projects', { ...opts, query: includeArchived ? { include_archived: true } : {} })
export const getProject = (id: ID, opts?: RequestOptions) => http.get<ProjectDetail>(p`/console/buy/projects/${id}`, opts)
export const createProject = (body: ProjectInput, opts?: RequestOptions) => http.post<Project>('/console/buy/projects', body, opts)
export const updateProject = (id: ID, body: ProjectPatch, opts?: RequestOptions) => http.patch<Project>(p`/console/buy/projects/${id}`, body, opts)
/** 归档：项目里还有启用中的 Key 时 409（先移走或停用） */
export const archiveProject = (id: ID, opts?: RequestOptions) => http.post<Project>(p`/console/buy/projects/${id}/archive`, undefined, opts)
export const unarchiveProject = (id: ID, opts?: RequestOptions) => http.post<Project>(p`/console/buy/projects/${id}/unarchive`, undefined, opts)
/** 把若干 Key 移进项目（最多 20 把） */
export const addProjectKeys = (id: ID, keyIds: ID[], opts?: RequestOptions) =>
  http.post<{ project_id: ID; moved: number }>(p`/console/buy/projects/${id}/keys`, { key_ids: keyIds }, opts)
/** 设置一把 Key 的项目；null = 移出（回到未分组） */
export const setKeyProject = (keyId: ID, projectId: ID | null, opts?: RequestOptions) =>
  http.put<{ key_id: ID; project_id: ID | null }>(p`/console/buy/keys/${keyId}/project`, { project_id: projectId }, opts)
