/**
 * Playground（server/internal/playground）。
 *
 * - GET/POST /api/console/playground/key：专用 Key 状态 / 开通。平台为买家建一把「Playground」专用 Key，
 *   明文只在服务端派生使用，浏览器只拿到脱敏信息。
 * - POST /api/console/playground/chat：流式，回 text/event-stream（start / delta / done / error）。
 *   不走 http.ts（它按 JSON 读完整个响应），这里用 fetch 读流，写请求照样带 CSRF 头。
 * - GET /api/console/playground/charges：按请求 ID 查实际入账费用。
 */
import { ApiError, parseErrorBody } from '../errors'
import { CSRF_COOKIE, CSRF_HEADER, http, notifyUnauthorized, readCookie, type RequestOptions } from '../http'
import type { ID, Micro } from '../types'
import { createSSEParser, type ChatMessage, type TurnUsage } from '@/utils/playground'

export interface PlaygroundKeyBrief {
  id: ID
  name: string
  key_masked: string
  status: 'enabled' | 'disabled'
  expired: boolean
  quota_limit_micros: Micro | null
  quota_used_micros: Micro
  model_scope: string[] | null
  ip_limited: boolean
}

export interface PlaygroundKeyState {
  /** 已开通且可以直接发 */
  ready: boolean
  key: PlaygroundKeyBrief | null
  /** 还没确认过建 Key 的隐私披露（首次建 Key 要确认） */
  needs_disclosure: boolean
  hourly_limit: number
  max_parallel: number
  max_tokens_limit: number
  /** Key 存在但用不了的原因 */
  blocked?: 'disabled' | 'expired' | 'ip_limited'
}

export const getPlaygroundKey = (opts?: RequestOptions) => http.get<PlaygroundKeyState>('/console/playground/key', opts)
export const enablePlayground = (disclosureAck: boolean, opts?: RequestOptions) =>
  http.post<PlaygroundKeyState>('/console/playground/key', { disclosure_ack: disclosureAck }, opts)

export interface PlaygroundCharge {
  request_id: string
  billed: boolean
  buyer_cost_micros: Micro
  paid_by_gift_micros: Micro
  /** 结果已定：billed = false 且 settled = false 时还可能有后续尝试没入账，继续查 */
  settled: boolean
}

export const getPlaygroundCharges = (ids: string[], opts?: RequestOptions) =>
  http.get<{ items: PlaygroundCharge[] }>('/console/playground/charges', { ...opts, query: { ids: ids.join(',') } })

export interface ChatBody {
  expected_price_id?: ID
  model: string
  system?: string
  messages: ChatMessage[]
  temperature?: number
  top_p?: number
  max_tokens?: number
  /** 追踪号（X-Request-Id） */
  ref?: string
}

export interface StartEvent {
  request_id: string
  listing: string
  source: string
  /** 实际调用的模型（换用备用模型时为备用模型） */
  model: string
  /** 网关按 Key 的备用模型换了模型时，原来选的模型 */
  fallback_from?: string
  max_tokens_capped: number | null
}

export interface DoneEvent {
  request_id: string
  listing: string
  source: string
  status: number
  model?: string
  fallback_from?: string
  ttft_ms: number | null
  total_ms: number
  usage: TurnUsage | null
  finish_reason: string
  est_cost_micros: number | null
}

export interface ErrorEvent {
  status: number
  code: string
  message: string
  fix?: string
  help?: string
  request_id: string
  total_ms: number
  /** 已经出过字后中途出错 */
  partial: boolean
}

export interface StreamHandlers {
  onStart?: (e: StartEvent) => void
  onDelta?: (content: string, reasoning: string) => void
  onDone?: (e: DoneEvent) => void
  onError?: (e: ErrorEvent) => void
}

/**
 * 发一轮并逐片回调。发出前的校验错误（参数、没开通、限频）抛 ApiError；之后的结果走 onDone / onError。
 * signal 中止 = 停止生成（网关按客户端断开记账：已生成部分照常计费）。
 */
export async function streamChat(body: ChatBody, h: StreamHandlers, signal?: AbortSignal): Promise<void> {
  const headers: Record<string, string> = { 'Content-Type': 'application/json', Accept: 'text/event-stream' }
  const csrf = readCookie(CSRF_COOKIE)
  if (csrf) headers[CSRF_HEADER] = csrf
  let res: Response
  try {
    res = await fetch('/api/console/playground/chat', { method: 'POST', headers, body: JSON.stringify(body), credentials: 'same-origin', signal })
  } catch {
    throw new ApiError({ status: 0, code: signal?.aborted ? 'aborted' : 'network_error' })
  }
  if (!res.ok || !(res.headers.get('Content-Type') ?? '').startsWith('text/event-stream')) {
    let json: unknown
    try {
      json = await res.json()
    } catch {
      json = undefined
    }
    const err = parseErrorBody(json)
    if (res.status === 401) notifyUnauthorized('user')
    throw new ApiError({ status: res.status, code: err?.code ?? 'bad_response', serverMessage: err?.message, requestId: err?.request_id, body: err })
  }
  let finished = false
  const parser = createSSEParser((ev) => {
    let d: any
    try {
      d = JSON.parse(ev.data)
    } catch {
      return
    }
    if (ev.event === 'start') h.onStart?.(d)
    else if (ev.event === 'delta') h.onDelta?.(d.c ?? '', d.r ?? '')
    else if (ev.event === 'done') {
      finished = true
      h.onDone?.(d)
    } else if (ev.event === 'error') {
      finished = true
      h.onError?.(d)
    }
  })
  const reader = res.body!.getReader()
  const dec = new TextDecoder()
  try {
    for (;;) {
      const { value, done } = await reader.read()
      if (done) break
      parser.push(dec.decode(value, { stream: true }))
    }
    parser.push(dec.decode())
    parser.end()
  } catch {
    if (signal?.aborted) throw new ApiError({ status: 0, code: 'aborted' })
    if (!finished) h.onError?.({ status: 0, code: 'network_error', message: '连接中断', request_id: '', total_ms: 0, partial: true })
    return
  }
  if (!finished) h.onError?.({ status: 0, code: 'network_error', message: '连接中断，没有收到结果', request_id: '', total_ms: 0, partial: true })
}
