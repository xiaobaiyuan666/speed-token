/**
 * 审计哈希链：链概况、最近 30 天根哈希、区间校验。仅超管。
 * 后端：server/internal/admin/auditchain.go、server/internal/platform/audit/chain.go。
 */
import { http, type RequestOptions } from '../http'
import type { ISOTime } from '../types'

export interface AuditChainStatus {
  sealed_rows: number
  unsealed_rows: number
  last_seq: number
  last_hash: string
  last_sealed_at: ISOTime | null
  oldest_unsealed_created_at: ISOTime | null
  roots_unpublished: number
  last_root_day: string | null
}

export interface AuditChainRoot {
  day: string
  first_seq: number | null
  last_seq: number
  row_count: number
  root_hash: string
  computed_at: ISOTime
  storage_key: string | null
  storage_sha256: string | null
  stored_at: ISOTime | null
}

export type AuditChainBreakKind = 'hash_mismatch' | 'prev_mismatch' | 'gap'

export interface AuditChainBreak {
  chain_seq: number
  audit_id: string
  kind: AuditChainBreakKind
  detail: string
}

export type AuditRootStorage = 'ok' | 'mismatch' | 'missing' | 'not_published' | 'unavailable' | 'not_computed'

export interface AuditChainDay {
  day: string
  row_count: number
  last_seq: number
  recomputed_root: string
  stored_root: string | null
  stored_match: boolean | null
  storage: AuditRootStorage
  storage_detail?: string
  ok: boolean
  stored_row_count: number | null
}

export interface AuditChainVerify {
  from: string
  to: string
  ok: boolean
  rows_checked: number
  anchor_seq: number
  first_seq: number | null
  last_seq: number | null
  unsealed_in_range: number
  breaks: AuditChainBreak[]
  breaks_truncated: boolean
  days: AuditChainDay[]
  checked_at: ISOTime
}

export const getAuditChain = (opts?: RequestOptions) => http.get<{ status: AuditChainStatus; roots: AuditChainRoot[] }>('/admin/audit/chain', opts)

/** from、to 为北京日期 YYYY-MM-DD（含两端，最长 92 天）。 */
export const verifyAuditChain = (from: string, to: string, opts?: RequestOptions) =>
  http.get<AuditChainVerify>('/admin/audit/chain/verify', { ...opts, query: { from, to } })
