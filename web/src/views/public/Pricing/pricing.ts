/**
 * 实时价格页（/pricing）的纯函数：走势补齐空小时、「快速接入」去向、统计项标题。
 * 只用类型导入，node --test 可直接加载（tests/pricing.test.ts）。
 */
import type { PricePoint } from '@/api/market'

export type HistoryRange = '48h' | '7d'

export const RANGE_LABEL: Record<HistoryRange, string> = { '48h': '48 小时', '7d': '7 天' }

/** 走势图的一格：value 是折扣（折，1 位小数）；这一小时没有数据或不低于官方价为 null（曲线断开） */
export interface ChartSlot {
  hour: string
  value: number | null
  /** 这一小时有价格记录（区分「没有数据」与「不低于官方价」） */
  has: boolean
}

const HOUR = 3_600_000

/** 从 from 到 to（含，均为整点）逐小时排开，接口只返回有数据的小时，其余补 null */
export function fillHourly(points: readonly PricePoint[], from: string, to: string): ChartSlot[] {
  const start = Date.parse(from)
  const end = Date.parse(to)
  if (!Number.isFinite(start) || !Number.isFinite(end) || end < start) return []
  const byHour = new Map<number, PricePoint>()
  for (const p of points) {
    const t = Date.parse(p.hour)
    if (Number.isFinite(t)) byHour.set(t, p)
  }
  const out: ChartSlot[] = []
  // 最多 7 天 + 1 格，防止异常区间撑爆
  for (let t = start, n = 0; t <= end && n <= 24 * 7; t += HOUR, n++) {
    const p = byHour.get(t)
    const d = p?.discount_tenths
    out.push({ hour: new Date(t).toISOString(), value: typeof d === 'number' && d >= 1 && d < 100 ? d / 10 : null, has: !!p })
  }
  return out
}

/** 「快速接入」：登录后进模型详情并打开接入面板（建 Key 并带上模型）；游客先注册，注册后回到同一处 */
export function accessTarget(loggedIn: boolean, modelCode: string): { path: string; query: Record<string, string> } {
  const detail = `/hall/${encodeURIComponent(modelCode)}`
  if (loggedIn) return { path: detail, query: { buy: '1' } }
  return { path: '/register', query: { redirect: `${detail}?buy=1` } }
}

/** 统计项标题：当前折扣 / 48 小时平均 / 48 小时最低（7 天同理） */
export function statLabels(range: HistoryRange): { current: string; avg: string; min: string } {
  const r = RANGE_LABEL[range]
  return { current: '当前折扣', avg: `${r}平均`, min: `${r}最低` }
}
