/**
 * 涨价预告的文字口径。纯函数，测试见 web/tests/price-change.test.ts（node --test）。
 * 单价单位：微元 / 百万 token；显示保留 2 位，有更多有效位时到 4 位（与 UnitPrice 一致）。
 */
import type { PriceSet } from '@/api/price-changes'

/** 微元 / 百万 token → 元数字串（2～4 位小数） */
export function unitYuan(micros: number): string {
  const abs = Math.abs(micros)
  const digits = abs % 10_000 === 0 ? 2 : abs % 1_000 === 0 ? 3 : 4
  return (micros / 1_000_000).toFixed(digits)
}

/** 涨跌幅（一位小数，带符号）；原价为 0 时返回 null */
export function changePct(oldV: number, newV: number): string | null {
  if (!oldV) return null
  const pct = Math.round(((newV - oldV) / oldV) * 1000) / 10
  return (pct > 0 ? '+' : '') + pct.toFixed(1) + '%'
}

export interface PriceDiffItem {
  label: string
  from: string
  to: string
  pct: string | null
  up: boolean
}

/** 列出有变化的单价项（输入、输出、缓存读、缓存写；两边都支持缓存才比缓存价） */
export function priceDiffs(cur: PriceSet, next: PriceSet): PriceDiffItem[] {
  const rows: [string, number | null, number | null][] = [
    ['输入', cur.price_in_micros_per_m, next.price_in_micros_per_m],
    ['输出', cur.price_out_micros_per_m, next.price_out_micros_per_m],
    ['缓存读', cur.price_cache_read_micros_per_m, next.price_cache_read_micros_per_m],
    ['缓存写', cur.price_cache_write_micros_per_m, next.price_cache_write_micros_per_m],
  ]
  const out: PriceDiffItem[] = []
  for (const [label, a, b] of rows) {
    if (a === null || b === null || a === b) continue
    out.push({ label, from: unitYuan(a), to: unitYuan(b), pct: changePct(a, b), up: b > a })
  }
  return out
}

/** 一行摘要：「输入 ¥1.00 → ¥1.20（+20.0%）；输出 …」 */
export function priceDiffText(cur: PriceSet, next: PriceSet): string {
  const d = priceDiffs(cur, next)
  if (!d.length) return '价格调整'
  return d.map((x) => `${x.label} ¥${x.from} → ¥${x.to}${x.pct ? `（${x.pct}）` : ''}`).join('；')
}

/** 距生效还有多久：「2 天 5 小时后生效」「45 分钟后生效」；已到点返回「即将生效」 */
export function untilText(effectiveFrom: string, now: number = Date.now()): string {
  const ms = new Date(effectiveFrom).getTime() - now
  if (!(ms > 0)) return '即将生效'
  const mins = Math.floor(ms / 60_000)
  const d = Math.floor(mins / 1440)
  const h = Math.floor((mins % 1440) / 60)
  const m = mins % 60
  if (d > 0) return `${d} 天${h ? ` ${h} 小时` : ''}后生效`
  if (h > 0) return `${h} 小时${m ? ` ${m} 分钟` : ''}后生效`
  return `${Math.max(m, 1)} 分钟后生效`
}
