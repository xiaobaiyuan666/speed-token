import { http, type RequestOptions } from '../http'
import type { ModelKind } from '@/utils/model-kind'

export interface ComparisonHistory {
  from: string
  to: string
  models: string[]
  model_code: string
  listing?: string
  kind: ModelKind | ''
  limit: number
  over_limit: boolean
  calls: number
  estimated: number
  incomplete: number
  cost_micros: string
  groups: { input: number; output: number; read: number; write: number; calls: number }[]
}

export interface UnavailableListing {
  short_code: string
  model_code: string
  seller_fold_key: string
  reason: 'paused' | 'delisted' | 'unverified' | 'unpriced' | 'offline'
  calls: number
  last_used: string
}
export interface AlternativeReport {
  items: UnavailableListing[]
  truncated: boolean
  eligible?: string[]
}

export const getComparisonHistory = (days: 7 | 30, model: string, opts?: RequestOptions, listing?: string) =>
  http.get<ComparisonHistory>('/console/buy/usage/compare', { ...opts, query: { days, model: model || undefined, listing } })

export const getAlternatives = (listing?: string, opts?: RequestOptions) =>
  http.get<AlternativeReport>('/console/buy/usage/alternatives', { ...opts, query: { listing } })
