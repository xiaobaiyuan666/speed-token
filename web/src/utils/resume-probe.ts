/**
 * 恢复上架前的连通检测（「恢复前自动跑一次连通性检测，失败则保持暂停」）。
 * 卖家点「恢复」→ 后端建检测任务（挂牌仍暂停）→ probe 进程测连通，通过才恢复。页面轮询
 * GET /api/console/sell/quick/probe/{task_id}，outcome 写结果。这里是纯函数（不依赖 Vue / http），web/tests/resume-probe.test.ts 覆盖。
 */

/** 恢复检测结果（server/internal/asset/resume_probe.go resumeOutcome） */
export interface ResumeOutcome {
  resumed: string[]
  skipped: { listing_id: string; reason: string }[]
  /** 连通未通过（或检测本身失败）时的说明；通过时没有 */
  reason?: string
}

export interface ResumeTaskLike {
  /** pending / running / done / failed */
  status: string
  outcome?: ResumeOutcome | null
}

/** 汇总成一句提示：ok = 至少恢复了 1 个且没有连通失败 */
export function resumeOutcomeText(o: ResumeOutcome | null): { ok: boolean; text: string } {
  if (!o) return { ok: false, text: '连通检测没有返回结果，请稍后刷新查看' }
  if (o.reason) return { ok: false, text: o.reason }
  const n = o.resumed.length
  const skip = o.skipped.length ? `；${o.skipped.length} 个没恢复：${[...new Set(o.skipped.map((x) => x.reason))].join('；')}` : ''
  if (n === 0) return { ok: false, text: `连通检测已通过，但没有挂牌被恢复${skip}` }
  return { ok: true, text: `连通检测通过，已恢复 ${n} 个挂牌${skip}` }
}

export interface PollOpts {
  /** 两次查询的间隔（毫秒），默认 1500 */
  interval?: number
  /** 最多查几次，默认 80（约 2 分钟，与上架检测一致） */
  tries?: number
  /** 页面离开时返回 false 停止轮询 */
  alive?: () => boolean
  sleep?: (ms: number) => Promise<void>
}

/** 轮询检测任务直到完成；超时或页面离开返回 null（挂牌状态以列表为准） */
export async function pollResumeTask<T extends ResumeTaskLike>(fetch: () => Promise<T>, opts: PollOpts = {}): Promise<T | null> {
  const interval = opts.interval ?? 1500
  const tries = opts.tries ?? 80
  const sleep = opts.sleep ?? ((ms: number) => new Promise<void>((r) => setTimeout(r, ms)))
  for (let i = 0; i < tries; i++) {
    if (opts.alive && !opts.alive()) return null
    const t = await fetch()
    if (t.status === 'done' || t.status === 'failed') return t
    await sleep(interval)
  }
  return null
}
