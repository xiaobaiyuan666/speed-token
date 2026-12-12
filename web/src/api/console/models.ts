/**
 * 用户控制台只读模型目录（GET /api/console/models，server/internal/catalog/console.go）。
 * 只含启用中的模型；listable = 已登记验真基线、卖家可以上架。平台模型下拉、Key「可用模型」、模型筛选共用。
 */
import { http, type RequestOptions } from '../http'
import type { Origin } from '../types'
import type { ModelKind } from '@/utils/model-kind'

export interface CatalogModel {
  model_code: string
  display_name: string
  vendor: string
  origin: Origin
  aliases: string[]
  context_length: number | null
  max_output_tokens: number | null
  capabilities: Record<string, boolean>
  /** 启用且已登记验真基线：卖家可以上架 */
  listable: boolean
  /** 对话模型还没有验真基线：上架走「首个上架采集」 */
  baseline_pending?: boolean
  status: 'enabled' | 'disabled'
  /** chat 对话 / embedding 向量 / rerank 重排 */
  kind: ModelKind
}

export interface CatalogQuery {
  q?: string
  vendor?: string
  /** true：只要可上架的 */
  listable?: boolean
}

/** 平台模型候选（上游写法与平台统一名对不上时给卖家一键确认） */
export interface MatchCandidate {
  model_code: string
  display_name: string
}
/** exact：与模型名或别名相同；normalized：去掉写法差异（大小写、厂商前缀、括号标注、日期、点与连字符）后唯一对上 */
export type MatchedBy = 'exact' | 'normalized'

/** 上游模型名 → 平台统一模型名（GET /api/console/models/match，catalog/match.go） */
export const matchCatalogModel = (name: string, opts?: RequestOptions) =>
  http.get<{ model_code: string | null; matched_by: MatchedBy | null; suggestions: MatchCandidate[] }>('/console/models/match', { ...opts, query: { name } })

export const listCatalogModels = (q?: CatalogQuery, opts?: RequestOptions) =>
  http.get<{ items: CatalogModel[] }>('/console/models', { ...opts, query: { ...q, listable: q?.listable ? 'true' : undefined } })
