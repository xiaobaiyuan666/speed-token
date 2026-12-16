/**
 * 统一错误体：{"error":{"code","message","request_id"}}。
 * 错误码 → 中文提示。清单以、4.2 和为准。
 */

export interface ApiErrorBody {
  error: {
    code: string
    message?: string
    request_id?: string
    /** 403 kyc_required / seller_agreement_required 时后端给出「下一步该去的页面标识」（后端 httpx.errorDetail.Next，取值 kyc / seller_agreement） */
    next?: string
    [k: string]: unknown
  }
}

/** 错误码中文提示。key 是后端 error.code。 */
export const ERROR_MESSAGES: Record<string, string> = {
  // 推理接口（对买家）——控制台页面展示调用记录的错误时也用
  invalid_request: '请求参数有误',
  invalid_api_key: 'API Key 无效、已禁用或已过期',
  insufficient_balance: '余额不足，请先充值',
  gift_not_applicable: '赠送余额只能用于平台自营挂牌',
  key_quota_exceeded: '该 Key 的额度已用完',
  model_not_allowed: '该模型不在此 Key 的可用范围内',
  self_listing_not_allowed: '不能调用自己的挂牌',
  ip_not_allowed: '调用方 IP 不在该 API Key 的 IP 白名单内',
  route_preference_conflict: '指定的挂牌与路由配置冲突（只用官方直连 / 只用自营挂牌）',
  model_not_found: '模型不存在',
  request_too_large: '请求体超过大小上限',
  rate_limit_exceeded: '请求过于频繁，请稍后再试',
  upstream_error: '上游接口返回错误',
  no_official_listing: '该模型当前没有可用的官方直连挂牌',
  no_native_listing: '该模型当前没有 Anthropic 原生协议的挂牌',
  no_clean_listing: '该模型当前只有附加提示词计入的挂牌：请在路由配置「高级设置」中打开「允许附加提示词的挂牌」，或指定挂牌',
  no_available_channel: '当前没有可用的挂牌，请稍后再试',
  content_blocked: '内容安全拦截：请求或生成内容未通过内容安全检查，已中断',
  content_check_unavailable: '内容安全检查服务暂时不可用，请稍后重试',

  // 控制台
  kyc_required: '请先完成实名认证',
  seller_agreement_required: '请先签署《卖家服务协议》',
  sensitive_consent_required: '提交前请先阅读并单独同意敏感个人信息的处理',
  individual_settlement_disabled: '个人卖家暂不能发起结算申请，可将卖出收入转入余额',
  overhead_not_measured: '平台还没有实测出该挂牌的附加提示词（或实测为 0），不能改为「附加提示词由买家承担」',

  // 通用（HTTP 语义）——后端如用其他码名，在这里补
  unauthorized: '登录已失效，请重新登录',
  forbidden: '没有权限执行此操作',
  not_found: '内容不存在或已删除',
  quote_changed: '所选报价已变化或失效，请核对现价后重试',
  conflict: '状态已变化，请刷新后重试',
  csrf_failed: '页面已过期，请刷新后重试',
  password_change_required: '当前密码为系统签发的初始密码，请先修改密码',
  idempotency_conflict: '重复提交，请刷新后查看结果',
  too_many_requests: '操作过于频繁，请稍后再试',
  method_not_allowed: '不支持的请求方式',
  internal_error: '服务暂时不可用，请稍后再试',
  not_implemented: '该功能暂未开放',
  service_unavailable: '服务暂时不可用，请稍后再试',
  /** 短信服务不可用（与后端 auth.SMSUnavailableMessage 同文） */
  sms_unavailable: '短信服务暂不可用，无法注册或使用验证码登录',

  // 前端自造（没有拿到后端错误体时）
  network_error: '网络异常，请检查网络后重试',
  bad_response: '服务返回了无法识别的内容',
  timeout: '请求超时，请稍后再试',
  aborted: '请求已取消',
}

const STATUS_FALLBACK: Record<number, string> = {
  400: 'invalid_request',
  401: 'unauthorized',
  403: 'forbidden',
  404: 'not_found',
  409: 'conflict',
  413: 'request_too_large',
  429: 'too_many_requests',
}

export class ApiError extends Error {
  /** HTTP 状态码；网络错误时为 0 */
  readonly status: number
  /** 后端 error.code，或前端自造码（network_error 等） */
  readonly code: string
  /** 后端原始 message（英文或技术描述，不直接给用户看） */
  readonly serverMessage: string
  readonly requestId?: string
  readonly body?: ApiErrorBody['error']

  constructor(init: { status: number; code: string; serverMessage?: string; requestId?: string; body?: ApiErrorBody['error'] }) {
    super(errorText(init.code, init.status, init.serverMessage))
    this.name = 'ApiError'
    this.status = init.status
    this.code = init.code
    this.serverMessage = init.serverMessage ?? ''
    this.requestId = init.requestId
    this.body = init.body
  }

  /** 给用户看的中文提示（带请求 ID，便于反馈） */
  get display(): string {
    return this.requestId ? `${this.message}（请求 ID：${this.requestId}）` : this.message
  }
}

const GENERIC_DETAIL_CODES = new Set(['invalid_request', 'conflict', 'forbidden', 'not_found', 'too_many_requests', 'kyc_required'])

/** 错误码 → 中文。未登记的码：按 HTTP 状态兜底；5xx 一律「服务暂时不可用」。 */
export function errorText(code: string, status = 0, serverMessage?: string): string {
  // 通用码（参数校验、状态冲突、权限、不存在）的后端 message 是给用户看的中文具体原因（
  // message 不放上游原文、内部地址、SQL），如「驳回必须填写原因」「模型身份灰区尚未裁决放行」；含中文时优先显示它
  if (serverMessage && GENERIC_DETAIL_CODES.has(code) && /[一-龥]/.test(serverMessage)) return serverMessage
  const known = ERROR_MESSAGES[code]
  if (known) return known
  if (status >= 500) return ERROR_MESSAGES.internal_error
  const byStatus = STATUS_FALLBACK[status]
  if (byStatus && ERROR_MESSAGES[byStatus]) return ERROR_MESSAGES[byStatus]
  return serverMessage || '操作失败，请稍后再试'
}

/**
 * 错误码 → 去处理的入口：弹错误提示时带一个按钮，点了直接去对应页面。
 * match 可选：同一个通用码（如 conflict）只在后端 message 命中时才给（如「收款账户」相关的 409 给「添加收款账户」）。
 * 推理接口错误体的 help 字段也是控制台相对路径，前端展示调用错误时优先用它。
 */
export interface ErrorAction {
  label: string
  to: string
  match?: RegExp
}

export const ERROR_ACTIONS: Record<string, ErrorAction[]> = {
  kyc_required: [{ label: '实名认证', to: '/account?tab=kyc' }],
  seller_agreement_required: [{ label: '签署协议', to: '/sell/profile' }],
  insufficient_balance: [{ label: '充值', to: '/wallet?action=recharge' }],
  gift_not_applicable: [{ label: '充值', to: '/wallet?action=recharge' }],
  key_quota_exceeded: [{ label: '管理 API Key', to: '/buy/keys' }],
  invalid_api_key: [{ label: '管理 API Key', to: '/buy/keys' }],
  ip_not_allowed: [{ label: '管理 API Key', to: '/buy/keys' }],
  model_not_allowed: [{ label: '管理 API Key', to: '/buy/keys' }],
  route_preference_conflict: [{ label: '路由配置', to: '/buy/routing?adv=1' }],
  no_official_listing: [{ label: '路由配置', to: '/buy/routing' }],
  no_clean_listing: [{ label: '路由配置', to: '/buy/routing?adv=1' }],
  individual_settlement_disabled: [{ label: '转入余额', to: '/sell/statements?tab=transfers&action=transfer' }],
  conflict: [{ label: '添加收款账户', to: '/sell/profile?tab=payout', match: /收款账户/ }],
  invalid_request: [{ label: '添加收款账户', to: '/sell/profile?tab=payout', match: /收款账户/ }],
}

/** 取错误的处理入口：后端 help（推理接口错误体）优先，其次按错误码登记的入口；管理端接口不给（员工不走买家 / 卖家页面）。 */
export function errorAction(e: Pick<ApiError, 'code' | 'serverMessage' | 'body'>): ErrorAction | undefined {
  const help = e.body?.help
  if (typeof help === 'string' && help.startsWith('/')) {
    const reg = ERROR_ACTIONS[e.code]?.find((a) => !a.match)
    return { label: reg?.label ?? '处理', to: help }
  }
  return ERROR_ACTIONS[e.code]?.find((a) => !a.match || a.match.test(e.serverMessage))
}

/**
 * 409 conflict 里「单子已被别人处理 / 状态已变」这类过期状态（写操作遇到时自动重载当前页）；
 * 业务规则拦截（「该主体已在其他账号完成实名」等）也用 409，重载会丢正在填的表单，不算。后端没给中文原因的按过期状态处理。
 */
const STALE_RE = /已处理|已复核|已审核|已裁决|已经核对过|已经复核过|已提交或已结束|已结束|不在[^，。；]*状态|不在待|不在审核中|当前状态|状态已变化|已被之后/

export function isStaleConflict(err: { status: number; code: string; serverMessage: string }): boolean {
  return err.status === 409 && err.code === 'conflict' && (!/[一-龥]/.test(err.serverMessage) || STALE_RE.test(err.serverMessage))
}

/** 「复制错误详情」的文本：提示、错误码、HTTP 状态、请求 ID、时间（反馈给客服用）。 */
export function errorDetailText(e: ApiError): string {
  return [
    `提示：${e.message}`,
    `错误码：${e.code}`,
    e.status ? `HTTP 状态：${e.status}` : '',
    e.requestId ? `请求 ID：${e.requestId}` : '',
    `时间：${new Date().toLocaleString('zh-CN', { hour12: false })}`,
  ]
    .filter(Boolean)
    .join('\n')
}

export function isApiError(e: unknown): e is ApiError {
  return e instanceof ApiError
}

export function parseErrorBody(json: unknown): ApiErrorBody['error'] | undefined {
  if (json && typeof json === 'object' && 'error' in json) {
    const err = (json as ApiErrorBody).error
    if (err && typeof err === 'object' && typeof err.code === 'string') return err
  }
  return undefined
}
