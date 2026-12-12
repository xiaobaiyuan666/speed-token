/**
 * 站内开发者文档用的公开接口：对外推理接入地址（游客可调，server/internal/market/api_base.go）。
 */
import { http, type RequestOptions } from './http'

export interface APIBase {
  /** OpenAI 格式（带 /v1） */
  base_url: string
  /** Anthropic 格式（不带 /v1） */
  anthropic_base_url: string
}

export const getAPIBase = (opts?: RequestOptions) => http.get<APIBase>('/market/api-base', { silent: true, ...opts, skipAuthRedirect: true })
