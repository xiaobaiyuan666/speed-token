/**
 * fetch 封装。所有接口函数都经这里发请求。
 *
 * - 同源 `/api`（开发时 vite 代理到 127.0.0.1:18080），带 Cookie（credentials: same-origin）。
 * - 写请求自动带 CSRF 头：用户侧读 Cookie `st_csrf`，管理端（/api/admin/*）读 `st_admin_csrf`，
 *   写入请求头 `X-CSRF-Token`（双提交 Cookie）。名称与后端 server/internal/platform/auth/session.go 的
 *   DefaultRealms、CSRFHeader 一致，改动须两边同步。
 * - 统一解析错误体 {"error":{"code","message","request_id"}} 为 ApiError，code 映射成中文（errors.ts）。
 * - 默认对错误弹出提示（error-toast.ts：带去处理按钮、复制错误详情、409 过期状态自动重载）；传 silent: true 由调用方自己处理。
 * - 401：调用 setUnauthorizedHandler 注册的处理函数（main.ts 里注册为跳登录页）。
 * - 支持 Idempotency-Key（收入转余额必填）、ETag（行情表）、FormData（文件上传）。
 * - /api/auth/* 带设备 ID 头 X-ST-Device-Id（utils/device.ts）。
 */
import { VERIFICATION_HEADER, verificationPurpose, verifyDevice } from './deviceVerification'
import { ApiError, parseErrorBody } from './errors'
import { showApiError } from './error-toast'
import { DEVICE_HEADER, deviceId } from '@/utils/device'

export const API_BASE = '/api'
export const CSRF_COOKIE = 'st_csrf'
export const ADMIN_CSRF_COOKIE = 'st_admin_csrf'
export const CSRF_HEADER = 'X-CSRF-Token'

export type Query = Record<string, string | number | boolean | null | undefined | (string | number)[]>

export interface RequestOptions {
  query?: Query
  /** 普通对象按 JSON 发送；FormData 原样发送 */
  body?: unknown
  headers?: Record<string, string>
  /** 写操作的幂等键；传 true 自动生成 */
  idempotencyKey?: string | true
  signal?: AbortSignal
  /** 不弹错误提示 */
  silent?: boolean
  /** 401 时不触发跳登录（会话探测、游客页面用） */
  skipAuthRedirect?: boolean
  /** 带 If-None-Match；返回 304 时 requestRaw 的 notModified 为 true */
  etag?: string
  /** 超时毫秒，默认 30 秒 */
  timeoutMs?: number
}

export interface RawResponse<T> {
  status: number
  data: T | undefined
  etag?: string
  notModified: boolean
  headers: Headers
}

/** 401 处理器：scope 是请求属于用户侧还是管理端 */
export type UnauthorizedScope = 'user' | 'admin'
let unauthorizedHandler: ((scope: UnauthorizedScope) => void) | null = null
export function setUnauthorizedHandler(fn: (scope: UnauthorizedScope) => void) {
  unauthorizedHandler = fn
}

/**
 * 管理端写请求（/api/admin/* 的非 GET，登录相关的 /api/admin/auth/* 除外）成功后的通知。
 * AdminLayout 注册，用来防抖刷新顶栏、侧栏的待办数字；不注册时什么也不做。
 */
let adminWriteHandler: (() => void) | null = null
export function setAdminWriteHandler(fn: (() => void) | null) {
  adminWriteHandler = fn
}

/** 供不走 requestRaw 的请求（utils/download.ts 下载文件）在 401 时触发同一个跳登录处理 */
export function notifyUnauthorized(scope: UnauthorizedScope) {
  unauthorizedHandler?.(scope)
}

export function readCookie(name: string): string | undefined {
  const hit = document.cookie.split('; ').find((p) => p.startsWith(name + '='))
  return hit ? decodeURIComponent(hit.slice(name.length + 1)) : undefined
}

export function newIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) return crypto.randomUUID()
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`
}

export function buildUrl(path: string, query?: Query): string {
  const url = path.startsWith('/api') ? path : API_BASE + path
  if (!query) return url
  const qs = new URLSearchParams()
  for (const [k, v] of Object.entries(query)) {
    if (v === undefined || v === null || v === '') continue
    if (Array.isArray(v)) v.forEach((item) => qs.append(k, String(item)))
    else qs.append(k, String(v))
  }
  const s = qs.toString()
  return s ? `${url}?${s}` : url
}

const SAFE_METHODS = new Set(['GET', 'HEAD', 'OPTIONS'])

/** 底层请求：返回状态、数据、ETag。一般用 http.get/post 等。 */
export async function requestRaw<T>(method: string, path: string, opts: RequestOptions = {}): Promise<RawResponse<T>> {
  const url = buildUrl(path, opts.query)
  const headers: Record<string, string> = { Accept: 'application/json', ...opts.headers }
  let body: BodyInit | undefined
  if (opts.body instanceof FormData) {
    body = opts.body
  } else if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json'
    body = JSON.stringify(opts.body)
  }
  const upper = method.toUpperCase()
  if (!SAFE_METHODS.has(upper)) {
    const csrf = readCookie(url.startsWith('/api/admin') ? ADMIN_CSRF_COOKIE : CSRF_COOKIE)
    if (csrf) headers[CSRF_HEADER] = csrf
  }
  if (opts.idempotencyKey) {
    headers['Idempotency-Key'] = opts.idempotencyKey === true ? newIdempotencyKey() : opts.idempotencyKey
  }
  if (opts.etag) headers['If-None-Match'] = opts.etag
  // 登录、注册带设备 ID（关联账户识别；服务端只存 HMAC）
  if (url.startsWith('/api/auth/')) headers[DEVICE_HEADER] = deviceId()

  const ctrl = new AbortController()
  const timeout = setTimeout(() => ctrl.abort('timeout'), opts.timeoutMs ?? 30_000)
  const onAbort = () => ctrl.abort('aborted')
  opts.signal?.addEventListener('abort', onAbort)

  const scope: UnauthorizedScope = url.startsWith('/api/admin') ? 'admin' : 'user'
  let res: Response
  try {
    res = await fetch(url, { method: upper, headers, body, credentials: 'same-origin', signal: ctrl.signal })
  } catch {
    const code = ctrl.signal.aborted ? (ctrl.signal.reason === 'timeout' ? 'timeout' : 'aborted') : 'network_error'
    throw report(new ApiError({ status: 0, code }), opts)
  } finally {
    clearTimeout(timeout)
    opts.signal?.removeEventListener('abort', onAbort)
  }

  const etag = res.headers.get('ETag') ?? undefined
  if (res.status === 304) return { status: 304, data: undefined, etag, notModified: true, headers: res.headers }

  const text = await res.text()
  let json: unknown = undefined
  if (text) {
    try {
      json = JSON.parse(text)
    } catch {
      if (res.ok) throw report(new ApiError({ status: res.status, code: 'bad_response' }), opts)
    }
  }

  if (!res.ok) {
    const err = parseErrorBody(json)
    const apiErr = new ApiError({
      status: res.status,
      code: err?.code ?? (res.status >= 500 ? 'internal_error' : 'bad_response'),
      serverMessage: err?.message,
      requestId: err?.request_id ?? res.headers.get('X-ST-Request-Id') ?? undefined,
      body: err,
    })
    const purpose = verificationPurpose(upper, url, err?.next)
    if (purpose && res.status === 403 && !headers[VERIFICATION_HEADER]) {
      const result = await verifyDevice(purpose, (code) => requestRaw<T>(upper, path, {
        ...opts,
        // 重试沿用第一次提交的 JSON 和幂等键，避免等待验证码时表单变化。
        body: typeof body === 'string' ? JSON.parse(body) : body,
        idempotencyKey: headers['Idempotency-Key'],
        headers: { ...opts.headers, [VERIFICATION_HEADER]: code },
      }), opts.signal)
      if (!result) throw new ApiError({ status: 0, code: 'aborted' })
      return result
    }
    if (purpose && headers[VERIFICATION_HEADER]) throw apiErr
    if (res.status === 401 && !opts.skipAuthRedirect) {
      unauthorizedHandler?.(scope)
      throw apiErr // 跳登录本身就是提示，不再弹 Message
    }
    throw report(apiErr, opts, { admin: scope === 'admin', method: upper })
  }

  if (scope === 'admin' && !SAFE_METHODS.has(upper) && !url.startsWith('/api/admin/auth/')) adminWriteHandler?.()

  return { status: res.status, data: json as T, etag, notModified: false, headers: res.headers }
}

function report(err: ApiError, opts: RequestOptions, ctx: { admin: boolean; method: string } = { admin: false, method: 'GET' }): ApiError {
  // 带「去处理」按钮与「复制错误详情」；写操作遇到 409 conflict 自动重载当前页
  if (!opts.silent && err.code !== 'aborted') showApiError(err, ctx)
  return err
}

export async function request<T>(method: string, path: string, opts?: RequestOptions): Promise<T> {
  const r = await requestRaw<T>(method, path, opts)
  return r.data as T
}

export const http = {
  get: <T>(path: string, opts?: RequestOptions) => request<T>('GET', path, opts),
  post: <T>(path: string, body?: unknown, opts?: RequestOptions) => request<T>('POST', path, { ...opts, body }),
  put: <T>(path: string, body?: unknown, opts?: RequestOptions) => request<T>('PUT', path, { ...opts, body }),
  patch: <T>(path: string, body?: unknown, opts?: RequestOptions) => request<T>('PATCH', path, { ...opts, body }),
  del: <T>(path: string, opts?: RequestOptions) => request<T>('DELETE', path, opts),
}

/** 路径参数编码，避免拼接出错：p`/console/buy/keys/${id}` */
export function p(strings: TemplateStringsArray, ...values: (string | number)[]): string {
  return strings.reduce((acc, s, i) => acc + s + (i < values.length ? encodeURIComponent(String(values[i])) : ''), '')
}
