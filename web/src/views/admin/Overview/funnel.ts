/**
 * 转化漏斗的纯逻辑（FunnelCard.vue）：每步的比例文字与条长。不依赖 Vue，便于 node --test。
 */
import type { FunnelStep } from '../../../api/admin/overview'

export interface FunnelRow extends FunnelStep {
  /** 条长：占注册人数的百分比（0–100） */
  barPct: number
  /** 「占注册 40%，较上一步 50%」；留存写「注册满 7 天的 N 人中 M 人」 */
  sub: string
}

const pct = (n: number, d: number) => (d > 0 ? Math.round((n / d) * 1000) / 10 : 0)

export function funnelRows(steps: FunnelStep[]): FunnelRow[] {
  const reg = steps.find((s) => s.key === 'registered')?.count ?? 0
  return steps.map((s, i) => {
    if (s.key === 'registered') return { ...s, barPct: reg ? 100 : 0, sub: '窗口内新注册' }
    if (s.key === 'retained_7d') {
      return { ...s, barPct: pct(s.count, s.base), sub: s.base ? `注册满 7 天的 ${s.base} 人中 ${pct(s.count, s.base)}% 仍在调用` : '还没有注册满 7 天的用户' }
    }
    const prev = steps[i - 1]
    const stepRate = prev && prev.key !== 'registered' && prev.count ? `，较上一步 ${pct(s.count, prev.count)}%` : ''
    return { ...s, barPct: pct(s.count, reg), sub: `占注册 ${pct(s.count, reg)}%${stepRate}` }
  })
}

/** 分钟 → 「45 分钟」「3.5 小时」「2.1 天」；null 为「暂无」 */
export function minutesText(m: number | null): string {
  if (m === null || m === undefined) return '暂无'
  if (m < 60) return `${m} 分钟`
  if (m < 48 * 60) return `${Math.round((m / 60) * 10) / 10} 小时`
  return `${Math.round((m / 1440) * 10) / 10} 天`
}
