/**
 * 运行与对账页的后端原始报错 → 一句中文。原文只放悬停（title），表格里不直接显示英文报错和第三方产品名。
 * - syncErrorText：同步任务「最近错误」（engine_sync_tasks.last_error，网关调用错误、超时、被重新同步替代等）
 * - egressReasonText：出站代理拒绝记录的原因代码（server/internal/egress proxy.go、reverse.go 的 Reason*）
 */

const SYNC_PATTERNS: [RegExp, string][] = [
  [/superseded by rebuild/i, '已被「重新同步全部配置」取代，无需处理'],
  [/^panic:/i, '同步程序异常，需技术人员排查'],
  [/master key|\b401\b|\b403\b|unauthori[sz]ed|forbidden/i, '网关鉴权失败，需检查网关主密钥配置'],
  [/deadline exceeded|timeout|timed out/i, '调用网关超时，系统会自动重试'],
  [/connection refused|no such host|dial tcp|connection reset|broken pipe|\bEOF\b|unreachable/i, '网关服务连接失败，系统会自动重试'],
  [/\b5\d\d\b/, '网关返回服务器错误，系统会自动重试'],
  [/\b404\b|not found/i, '网关里找不到对应配置，可尝试重新同步'],
  [/\b4\d\d\b/, '网关拒绝了这次同步（请求内容有误），需技术人员排查'],
]

/** 第三方产品名与内部前缀换成平台说法 */
function scrub(s: string): string {
  return s.replace(/^engine:\s*/i, '').replace(/LiteLLM/gi, '网关')
}

export function syncErrorText(raw: string | null | undefined): string {
  const s = (raw ?? '').trim()
  if (!s) return '—'
  for (const [re, text] of SYNC_PATTERNS) if (re.test(s)) return text
  // 后端已是中文的报错：去掉内部前缀与第三方产品名后原样显示
  if (/[一-鿿]/.test(s)) return scrub(s)
  return '同步失败，原因见悬停'
}

const EGRESS_REASON: Record<string, string> = {
  host_not_allowed: '目标主机不在登记名单',
  port_not_allowed: '端口不在允许范围',
  forbidden_ip: '目标地址属于禁止访问的网段',
  plain_http: '不允许明文 HTTP',
  resolve_failed: '域名无法解析',
  bad_request: '目标地址格式错误',
  allowlist_unavailable: '未取到主机名单，按安全规则拒绝',
  proxy_forbidden: '代理地址属于禁止访问的网段',
  proxy_unreachable: '代理连接失败',
  proxy_auth_failed: '代理鉴权失败',
  proxy_refused: '代理拒绝转发',
  proxy_unavailable: '代理不可用（缺路由或配置无效）',
  upstream_redirect: '上游返回重定向，已拦截',
  upstream_tls_failed: '经代理连接上游时证书校验失败',
}

export function egressReasonText(code: string | null | undefined): string {
  const c = (code ?? '').trim()
  if (!c) return '—'
  return EGRESS_REASON[c] ?? (/[一-鿿]/.test(c) ? c : '其他原因，见悬停')
}
