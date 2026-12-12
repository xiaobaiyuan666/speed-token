/**
 * 24 小时可用性色条的文字口径。纯函数，测试见 web/tests/uptime.test.ts（node --test）。
 */
import type { UptimeSlot } from '@/api/market'

/** 成功率 ppm → 百分比，向下取一位小数：与档位阈值一致，949,999 ppm 显示 94.9%，不会出现「95.0%」却是橙色 */
export function floorPct(ppm: number): string {
  return (Math.floor(ppm / 1000) / 10).toFixed(1)
}

function n(v: number): string {
  return v.toLocaleString('en-US')
}

/** 一格的悬停文字；from 是已格式化的时段起点。请求数含 429，成功率不含 429（分母 = 请求 − 429）。 */
export function uptimeTipText(s: Pick<UptimeSlot, 'sample_n' | 'err_429_n' | 'success_rate_ppm' | 'level' | 'probe_n' | 'source'>, from: string): string {
  const n429 = s.err_429_n ?? 0
  // 这一格来自平台探测（买家请求少于探测次数）
  if (s.source === 'probe' && s.success_rate_ppm !== null)
    return `${from} 起 1 小时：平台探测 ${n(s.probe_n ?? 0)} 次，成功率 ${floorPct(s.success_rate_ppm)}%` + (s.sample_n > 0 ? `；买家请求 ${n(s.sample_n)} 次` : '')
  if (s.sample_n <= 0) return `${from} 起 1 小时：没有请求`
  const reqs = `${n(s.sample_n)} 次请求` + (n429 > 0 ? `（其中 ${n(n429)} 次被限流 429）` : '')
  if (s.level === 'limited' || s.success_rate_ppm === null) return `${from} 起 1 小时：${reqs}，全部被限流，没有可算的成功率`
  return `${from} 起 1 小时：${reqs}，成功率 ${floorPct(s.success_rate_ppm)}%` + (n429 > 0 ? '（不含 429）' : '')
}
