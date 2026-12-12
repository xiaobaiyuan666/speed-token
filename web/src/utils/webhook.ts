/**
 * 买家 Webhook 的纯函数：地址预检（与后端 server/internal/webhook/deliver.go ValidateURL 同口径，最终以后端为准）、
 * 投递状态文案、接收端验签示例代码。
 */

export const MAX_WEBHOOKS = 3

/** 前端预检地址；allowHttp 为真（开发 / 测试环境）时放行 http 与本机地址。返回错误文案，空串表示通过。 */
export function checkWebhookURL(raw: string, allowHttp = false): string {
  const s = raw.trim()
  if (!s) return '请填写 Webhook 地址'
  if (s.length > 500) return '地址最长 500 个字符'
  let u: URL
  try {
    u = new URL(s)
  } catch {
    return '地址格式不对，应形如 https://example.com/hooks/speedtoken'
  }
  if (u.protocol !== 'https:' && !(allowHttp && u.protocol === 'http:')) return 'Webhook 地址必须是 https'
  if (u.username || u.password) return '地址里不能带用户名密码'
  if (u.hash) return '地址里不能带 # 片段'
  const host = u.hostname.toLowerCase().replace(/^\[|\]$/g, '').replace(/\.$/, '')
  if (!host) return '地址缺少主机名'
  const loopback = host === 'localhost' || host.endsWith('.localhost') || host === '::1' || /^127\./.test(host)
  if (loopback) return allowHttp ? '' : '不能填内网、本机或保留地址'
  if (host.endsWith('.local') || host.endsWith('.internal') || isPrivateIP(host)) return '不能填内网、本机或保留地址'
  if (!host.includes('.') && !host.includes(':') && !allowHttp) return '请填写完整的公网域名'
  return ''
}

/** 常见私网 / 保留 IPv4 与 IPv6（预检用，完整清单在后端 netguard） */
export function isPrivateIP(host: string): boolean {
  const m = host.match(/^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/)
  if (m) {
    const [a, b] = [Number(m[1]), Number(m[2])]
    return a === 0 || a === 10 || a === 127 || (a === 100 && b >= 64 && b <= 127) || (a === 169 && b === 254) ||
      (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) || (a === 198 && (b === 18 || b === 19)) || a >= 224
  }
  if (host.includes(':')) {
    const h = host.toLowerCase()
    return h === '::' || h === '::1' || h.startsWith('fc') || h.startsWith('fd') || h.startsWith('fe80') || h.startsWith('::ffff:')
  }
  return false
}

export const DELIVERY_STATUS: Record<string, { label: string; color: string }> = {
  pending: { label: '待发 / 重试中', color: 'orange' },
  sent: { label: '成功', color: 'green' },
  failed: { label: '失败', color: 'red' },
  skipped: { label: '已跳过', color: 'gray' },
}

export function deliveryStatusLabel(s: string): string {
  return DELIVERY_STATUS[s]?.label ?? s
}

/** 订阅摘要：空数组 = 全部事件 */
export function eventsSummary(events: readonly string[], catalog: readonly { code: string; label: string }[]): string {
  if (!events.length || events.length >= catalog.length) return '全部事件'
  return events.map((e) => catalog.find((c) => c.code === e)?.label ?? e).join('、')
}

/** 接收端验签示例（Node.js）。header 名来自后端（X-ST-Signature） */
export function verifySample(header = 'X-ST-Signature'): string {
  return [
    `// ${header}: t=<unix 秒>,v1=<hex(HMAC-SHA256(密钥, "<t>.<原始请求体>"))>`,
    "const crypto = require('crypto')",
    'function verify(rawBody, sigHeader, secret) {',
    "  const parts = Object.fromEntries(sigHeader.split(',').map((s) => s.trim().split('=')))",
    '  if (Math.abs(Date.now() / 1000 - Number(parts.t)) > 300) return false // 拒绝 5 分钟以外的重放',
    "  const want = crypto.createHmac('sha256', secret).update(parts.t + '.' + rawBody).digest('hex')",
    "  const got = Buffer.from(parts.v1 || '')",
    '  return got.length === want.length && crypto.timingSafeEqual(Buffer.from(want), got)',
    '}',
  ].join('\n')
}
