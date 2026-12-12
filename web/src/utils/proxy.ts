/**
 * 卖家出站代理的展示文案与表单工具（共用）。
 * 配了代理的资产：平台经 egress 反向代理、再经卖家代理访问上游（上游看到的是卖家代理的出口 IP）；
 * 凭证用 egress 公钥封装存库，任何界面都不回显，只显示「已配置账号」。
 * 前端校验只是提前提示，规则以后端 internal/platform/proxyaddr 为准（含 DNS 解析到内网的拦截）。
 */
import type { ProxyInput, ProxyScheme, ProxyView } from '@/api/types'
import { formatTime } from './format'

export const PROXY_SCHEME_LABEL: Record<ProxyScheme, string> = { http: 'HTTP', https: 'HTTPS', socks5: 'SOCKS5' }

/** 各类型的常见端口（选类型时端口为空就填上） */
export const PROXY_DEFAULT_PORT: Record<ProxyScheme, number> = { http: 3128, https: 3129, socks5: 1080 }

/** egress 记的代理链路失败原因（egress_denied_logs.reason）→ 中文 */
export const PROXY_FAILURE_TEXT: Record<string, string> = {
  proxy_forbidden: '代理地址解析到内网或保留地址，已拦截',
  proxy_unreachable: '代理连接失败或握手超时',
  proxy_auth_failed: '代理账号或密码不对',
  proxy_refused: '代理拒绝转发到上游',
  proxy_unavailable: '代理配置暂不可用（平台侧）',
  upstream_redirect: '上游返回跳转，已拦截',
  upstream_tls_failed: '上游证书校验失败（代理可能在中间解密）',
}

export const proxyFailureText = (code: string | null | undefined) => (code ? (PROXY_FAILURE_TEXT[code] ?? code) : '')

/** 「SOCKS5 · 1.2.3.4:1080 · 已配置账号」；没有代理返回「不使用（经平台出口）」 */
export function proxyText(v: ProxyView | null | undefined): string {
  if (!v) return '不使用（经平台出口）'
  return `${PROXY_SCHEME_LABEL[v.scheme] ?? v.scheme} · ${v.host}:${v.port}${v.auth_configured ? ' · 已配置账号' : ''}`
}

/**
 * 近 24 小时失败摘要：「近 24 小时代理失败记录 3 条（同类 5 秒内合并），最近：代理账号或密码不对（11-12 10:20）」；没有失败返回空串。
 * failures_24h 是 egress_denied_logs 的行数，egress 对同一 (host, port, ip, reason) 5 秒内只写一行，不等于失败请求数，所以写「记录 N 条」。
 */
export function proxyFailureSummary(v: ProxyView | null | undefined): string {
  if (!v || !v.failures_24h) return ''
  const last = v.last_failure_reason ? `，最近：${proxyFailureText(v.last_failure_reason)}` : ''
  const at = v.last_failure_at ? `（${formatTime(v.last_failure_at, 'MM-DD HH:mm')}）` : ''
  return `近 24 小时代理失败记录 ${v.failures_24h} 条（同类 5 秒内合并）${last}${at}`
}

/** 代理表单（第 1 步、修改配置）。凭证只在内存里，不进本地草稿 */
export interface ProxyForm {
  /** none = 不使用 */
  scheme: ProxyScheme | 'none'
  host: string
  port: number | undefined
  username: string
  password: string
}

export const emptyProxyForm = (): ProxyForm => ({ scheme: 'none', host: '', port: undefined, username: '', password: '' })

/** 表单校验：返回第一条错误；空串为通过（不使用代理也算通过） */
export function checkProxyForm(f: ProxyForm): string {
  if (f.scheme === 'none') return ''
  const host = f.host.trim()
  if (!host) return '请填写代理主机'
  if (/[\s/?#@]/.test(host) || /^[a-z0-9+.-]+:\/\//i.test(host)) return '代理主机只填域名或 IP，不带协议、路径和账号'
  const port = f.port
  if (!port || !Number.isInteger(port)) return '请填写代理端口'
  if (!(port === 80 || port === 443 || (port >= 1024 && port <= 65535))) return '代理端口只允许 80、443 或 1024～65535'
  const enc = new TextEncoder()
  if (enc.encode(f.username).length > 255 || enc.encode(f.password).length > 255) return '代理用户名和密码各不能超过 255 字节'
  if (/[\r\n]/.test(f.username) || /[\r\n]/.test(f.password)) return '代理用户名和密码不能换行'
  if (f.username.includes(':')) return '代理用户名不能包含英文冒号'
  if (f.password && !f.username) return '填了密码就要填用户名'
  return ''
}

/** 表单 → 请求体；不使用代理返回 null（由调用方决定是「不传」还是「去掉代理」） */
export function toProxyInput(f: ProxyForm): ProxyInput | null {
  if (f.scheme === 'none') return null
  const body: ProxyInput = { scheme: f.scheme, host: f.host.trim(), port: f.port }
  if (f.username) {
    body.username = f.username
    body.password = f.password
  }
  return body
}

/** 表单是否等于已保存的代理（只比类型、主机、端口；凭证填了就算改动，因为看不到旧值） */
export function sameAsSaved(f: ProxyForm, v: ProxyView | null | undefined): boolean {
  if (!v) return f.scheme === 'none'
  return f.scheme === v.scheme && f.host.trim().toLowerCase() === v.host.toLowerCase() && f.port === v.port && !f.username && !f.password
}

/**
 * 本次提交会不会把已配置的代理账号去掉：已保存的代理配了账号，表单仍是代理（类型、主机或端口变了）但没填用户名。
 * 账号密码看不到旧值、后端也不会沿用，提交前要让卖家明确确认（或重填）。
 */
export function dropsSavedAuth(f: ProxyForm, v: ProxyView | null | undefined): boolean {
  return !!v?.auth_configured && f.scheme !== 'none' && !f.username && !sameAsSaved(f, v)
}

/** 表单与已保存的代理相同（只是打开了表单没改）时的提示 */
export const PROXY_UNCHANGED_TEXT = '出站代理没有变化（已配置的账号密码会继续沿用；要更换账号请重新填写用户名和密码）'

/** dropsSavedAuth 为真时二次确认的文案 */
export const PROXY_DROP_AUTH_CONFIRM = {
  title: '新代理不带账号密码？',
  content: '当前代理配置了账号，本次没有填写用户名和密码。账号密码看不到旧值、也不会沿用，提交后新代理不带账号；如果新代理需要账号，请取消并填写。',
  okText: '不带账号提交',
}
