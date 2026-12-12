/**
 * Key 安全与「高级：自定义路由」的纯函数。测试见 web/tests/key-routes.test.ts（node --test）。
 * 只做输入预检与展示口径；IP 规范化、挂牌校验以后端为准（server/internal/apikey/routes.go）。
 */
import type { RouteUnusableReason, SellerGradeCode } from '@/api/console/keys'

export const ALLOWLIST_MAX = 50
export const CONCURRENCY_MIN = 1
export const CONCURRENCY_MAX = 1000
export const ROUTE_MODELS_MAX = 20
export const ROUTE_TARGETS_MAX = 10
export const PRIORITY_MIN = 1
export const PRIORITY_MAX = 10
export const WEIGHT_MIN = 1
export const WEIGHT_MAX = 100

function isIPv4(s: string): boolean {
  const parts = s.split('.')
  if (parts.length !== 4) return false
  return parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255 && (p.length === 1 || p[0] !== '0'))
}

function isIPv6(s: string): boolean {
  if (!s.includes(':') || !/^[0-9a-fA-F:.]+$/.test(s)) return false
  const dbl = s.split('::')
  if (dbl.length > 2) return false
  // 末段可以是 IPv4（::ffff:1.2.3.4）
  let groups = 0
  for (const half of dbl) {
    if (!half) continue
    const segs = half.split(':')
    for (let i = 0; i < segs.length; i++) {
      const g = segs[i]
      if (i === segs.length - 1 && g.includes('.')) {
        if (!isIPv4(g)) return false
        groups += 2
        continue
      }
      if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return false
      groups++
    }
  }
  return dbl.length === 2 ? groups <= 7 : groups === 8
}

/** 一条白名单的预检：返回错误文字，合法返回空串 */
export function checkAllowEntry(raw: string): string {
  const s = raw.trim()
  if (!s) return ''
  const [addr, bits, extra] = s.split('/')
  if (extra !== undefined) return `「${s}」格式不对`
  const v4 = isIPv4(addr)
  const v6 = !v4 && isIPv6(addr)
  if (!v4 && !v6) return `「${s}」不是 IPv4 / IPv6 地址或网段`
  if (bits !== undefined) {
    if (!/^\d{1,3}$/.test(bits)) return `「${s}」网段位数不对`
    const n = Number(bits)
    if (n > (v4 ? 32 : 128)) return `「${s}」网段位数超出范围`
    if (n === 0) return `「${s}」等于不限，要不限请选「不限」`
  }
  return ''
}

/** 多行文本（换行、逗号、空格分隔）→ 去重后的条目与错误列表 */
export function parseAllowlistText(text: string): { items: string[]; errors: string[] } {
  const seen = new Set<string>()
  const items: string[] = []
  const errors: string[] = []
  for (const tok of text.split(/[\s,，;；]+/)) {
    const s = tok.trim()
    if (!s) continue
    const key = s.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    const e = checkAllowEntry(s)
    if (e) errors.push(e)
    else items.push(s)
  }
  if (items.length + errors.length > ALLOWLIST_MAX) errors.push(`最多 ${ALLOWLIST_MAX} 条，当前 ${items.length + errors.length} 条`)
  return { items, errors }
}

export interface ShareInput {
  priority: number
  weight: number
  usable: boolean
}

export interface Share {
  /** 预计正常情况下的分流比例（0–1）；只有最靠前、有可用挂牌的优先级分到流量 */
  share: number
  /** primary 主用；backup 备用（前面的失败才轮到）；unusable 当前不可用（网关跳过） */
  role: 'primary' | 'backup' | 'unusable'
  /** 第几级（按有可用挂牌的优先级从 1 数起）；unusable 为 0 */
  level: number
}

/**
 * 预计分流：网关在「最靠前、有可用挂牌的优先级」里按权重分流；失败先换同级没试过的，再降一级。
 * 正常情况下流量全部落在第一级，后面的是备用。不可用的挂牌不参与。
 */
export function routeShares(targets: ShareInput[]): Share[] {
  const levels = [...new Set(targets.filter((t) => t.usable).map((t) => t.priority))].sort((a, b) => a - b)
  const top = levels[0]
  const topSum = targets.reduce((s, t) => (t.usable && t.priority === top ? s + Math.max(0, t.weight) : s), 0)
  return targets.map((t) => {
    if (!t.usable) return { share: 0, role: 'unusable', level: 0 }
    const level = levels.indexOf(t.priority) + 1
    if (t.priority !== top) return { share: 0, role: 'backup', level }
    return { share: topSum > 0 ? Math.max(0, t.weight) / topSum : 0, role: 'primary', level }
  })
}

/** 百分比文字：整数，非 0 不显示成 0%、非 100 不显示成 100% */
export function shareText(share: number): string {
  if (share <= 0) return '0%'
  if (share >= 1) return '100%'
  const p = Math.round(share * 100)
  return `${Math.min(99, Math.max(1, p))}%`
}

export const REASON_TEXT: Record<RouteUnusableReason, string> = {
  paused: '已暂停',
  delisted: '已下架',
  blocked: '暂不可用',
  official_only: '与「只用官方直连」冲突',
  self_only: '与「只用自营」冲突',
  gone: '已不存在',
}

export const reasonText = (r?: string | null) => (r ? (REASON_TEXT as Record<string, string>)[r] ?? '暂不可用' : '')

export const GRADE_TEXT: Record<SellerGradeCode, string> = { preferred: '优选', normal: '正常', watch: '观察', suspended: '暂停' }

/** 卖家等级文字；没算过为空串 */
export const gradeText = (g?: string | null) => (g ? (GRADE_TEXT as Record<string, string>)[g] ?? '' : '')

/** 某个模型整组不可用时的提示；有可用挂牌返回空串 */
export function groupWarning(usableCount: number, fallback: 'smart' | 'none'): string {
  if (usableCount > 0) return ''
  return fallback === 'smart' ? '当前全部不可用，将走平台智能路由' : '当前全部不可用，调用会返回 503'
}
