import type { CallLogDetail } from '../api/console/usage'

/**
 * 测试调用成功后的「本次调用」说明：把平台做了什么摆出来——由哪个挂牌供应、是不是智能路由选的、
 * 本次费用与对比官方参考价、计量核对结果、有没有发生线路切换。纯逻辑，便于 node --test。
 * 数据取自调用详情（GET /api/console/buy/logs/{request_id}）；入账有几秒延迟，由 KeyTryButton 轮询。
 */
/** 由（官方参考价成本，实际费用）给出「X 折」文字，不显示时空串。由调用方传入 utils/discount 的实现（本文件不带值导入，node --test 可直接加载） */
export type DiscountFn = (refCost: number, cost: number) => string

/** 调用详情里本组件用到的字段（CallLogDetail 的子集；测试里不必造全量对象） */
type RouteSnapshot = Pick<CallLogDetail, 'route_mode' | 'listing_short_code' | 'requested_listing_short_code' |
  'requested_model_code' | 'route_changed' | 'fallback_allowed' | 'fallback_reason'> & {
  model_code?: string
  attempts?: { attempt: number; status_code: number | null; listing_short_code?: string | null }[] | null
}

export interface EvidenceLog extends RouteSnapshot {
  seller_name: string | null
  self_operated: boolean
  source_tag: 'official' | 'relay' | null
  cost_micros: number | string
  ref_cost_micros?: number | string | null
  meter?: { meter_state: string | null } | null
}

export interface EvidenceRow {
  label: string
  text: string
  /** 值得强调的一行（折扣、发生过切换） */
  strong?: boolean
}

export function sourceLabel(l: Pick<EvidenceLog, 'self_operated' | 'source_tag'>): string {
  if (l.self_operated) return '自营'
  if (l.source_tag === 'official') return '官方直连'
  if (l.source_tag === 'relay') return '中转'
  return ''
}

const num = (v: number | string | null | undefined) => (v == null ? NaN : Number(v))

/** 微元 → 「¥0.000123」：试调一次不到一分钱，按 6 位小数显示，去掉末尾多余的 0（至少留 2 位） */
export function tinyMoney(micros: number | string | null | undefined): string {
  const n = num(micros)
  if (!Number.isFinite(n) || n < 0) return ''
  const s = (n / 1_000_000).toFixed(6).replace(/0+$/, '')
  const [i, d = ''] = s.split('.')
  return `¥${i}.${d.padEnd(2, '0')}`
}

const REASONS = {
  pinned_failure: '指定报价调用失败，转用其他报价',
  model_unavailable: '原模型暂无可用报价，转用备用模型',
  model_failed: '原模型调用失败，转用备用模型',
}

/** 同一报价也可能多次尝试。只有存在明确的调用记录，才报告换用和授权。 */
export function routeEvidence(log: RouteSnapshot): EvidenceRow[] {
  const pin = log.requested_listing_short_code
  const model = log.requested_model_code
  const result: EvidenceRow[] = []
  const selected = pin ? '指定报价 ' + (model || '') + '@' + pin
    : log.route_mode === 'pinned' ? '指定报价（原短码未记录）'
      : model && model !== log.model_code ? '平台选择 · ' + model : '平台选择'
  const permission = log.fallback_allowed == null ? '' : log.fallback_allowed ? '允许失败替代' : '不允许失败替代'
  result.push({ label: '请求选择', text: [selected, permission].filter(Boolean).join(' · ') })
  const reason = log.fallback_reason && REASONS[log.fallback_reason]
  if (reason) result.push({ label: '换用原因', text: reason, strong: true })
  else if (log.route_changed === true) result.push({ label: '报价变更', text: '实际报价与指定报价不同，未记录原因', strong: true })
  else if (log.attempts && log.attempts.length > 1) {
    const count = new Set(log.attempts.map(a => a.listing_short_code).filter(Boolean)).size
    result.push({ label: '请求尝试', text: '共尝试 ' + log.attempts.length + ' 次' + (count > 1 ? '，涉及 ' + count + ' 份报价' : '') })
  }
  return result
}

export function evidenceRows(log: EvidenceLog, discount: DiscountFn): EvidenceRow[] {
  const rows: EvidenceRow[] = []
  const src = sourceLabel(log)
  const who = [log.seller_name, src && `（${src}）`, log.listing_short_code && ` @${log.listing_short_code}`].filter(Boolean).join('')
  if (who) rows.push({ label: '供应挂牌', text: who })
  rows.push(...routeEvidence(log))

  const cost = num(log.cost_micros)
  if (Number.isFinite(cost) && cost > 0) {
    const d = discount(num(log.ref_cost_micros), cost)
    rows.push({ label: '本次费用', text: tinyMoney(cost) + (d ? `，约为官方参考价的 ${d}` : ''), strong: !!d })
  }

  const ms = log.meter?.meter_state
  if (ms === 'consistent') rows.push({ label: '计量核对', text: '平台计数与上游上报一致' })
  else if (ms === 'rebilled') rows.push({ label: '计量核对', text: '上游上报偏高，已按平台计数计费', strong: true })

  return rows
}

/* ---- 买家自助验证 ----
 * 接口返回每道题是否调用成功、是否答对；供应挂牌、计量核对、费用取自这几次调用的详情（就是买家账单里的那几条）。
 * 只陈述这一次验证看到的事实，不下「该挂牌可信 / 不可信」的结论——三道题的样本不足以下结论，长期数字看可信报告。
 */

export interface CheckItemLike {
  category: string
  ok: boolean
  correct: boolean
  duration_ms: number
}
export interface CheckResultLike {
  planned: number
  items: CheckItemLike[]
  called: number
  correct: number
}

export const CHECK_CATEGORY: Record<string, string> = {
  arith: '算术',
  logic: '逻辑',
  code: '读代码',
  string: '字符串处理',
  follow: '按格式作答',
  fact: '常识',
}

export type CheckTone = 'ok' | 'warn' | 'fail'

/** 一句结论与语气：全部答对 ok；有答错 warn；一题都没调通 fail */
export function checkHeadline(r: CheckResultLike): { tone: CheckTone; text: string } {
  if (r.called === 0) return { tone: 'fail', text: '调用未成功，未能完成验证' }
  const part = r.called < r.planned ? `（计划 ${r.planned} 题，后续调用未成功）` : ''
  if (r.correct === r.called) return { tone: r.called < r.planned ? 'warn' : 'ok', text: `已作答 ${r.called} 题，全部答对${part}` }
  return { tone: 'warn', text: `已作答 ${r.called} 题，答对 ${r.correct} 题${part}` }
}

/** 每道题一行：「算术：答对，1.2 秒」 */
export function checkItemText(it: CheckItemLike): string {
  const name = CHECK_CATEGORY[it.category] ?? it.category
  const sec = it.duration_ms < 1000 ? `${it.duration_ms} 毫秒` : `${(it.duration_ms / 1000).toFixed(1)} 秒`
  if (!it.ok) return `${name}：调用未成功`
  return `${name}：${it.correct ? '答对' : '回答与标准答案不一致'}，${sec}`
}

/** 由这几次调用的详情给出：供应挂牌、计量核对、合计费用。logs 可以少于题数（详情还没入账的先不算） */
export function checkEvidence(logs: EvidenceLog[], discount: DiscountFn): EvidenceRow[] {
  const rows: EvidenceRow[] = []
  if (!logs.length) return rows

  const who = new Map<string, number>()
  for (const l of logs) {
    const src = sourceLabel(l)
    const name = [l.seller_name, src && `（${src}）`, l.listing_short_code && ` @${l.listing_short_code}`].filter(Boolean).join('')
    if (name) who.set(name, (who.get(name) ?? 0) + 1)
  }
  if (who.size === 1) rows.push({ label: '供应挂牌', text: `${[...who.keys()][0]}，${logs.length} 次调用均由它供应` })
  else if (who.size > 1) rows.push({ label: '供应挂牌', text: [...who.entries()].map(([n, c]) => `${n} ${c} 次`).join('；') })

  let judged = 0
  let consistent = 0
  let rebilled = 0
  for (const l of logs) {
    const ms = l.meter?.meter_state
    if (ms === 'consistent' || ms === 'rebilled' || ms === 'under_report' || ms === 'deviation_raw') judged++
    if (ms === 'consistent') consistent++
    if (ms === 'rebilled') rebilled++
  }
  if (judged > 0) {
    const text =
      consistent === judged
        ? `${judged} 次调用的平台计数与上游上报一致`
        : rebilled > 0
          ? `${judged} 次里 ${rebilled} 次上游上报偏高，已按平台计数计费`
          : `${judged} 次里 ${consistent} 次与上游上报一致`
    rows.push({ label: '计量核对', text, strong: rebilled > 0 })
  }

  let cost = 0
  let refCost = 0
  let refAll = true
  for (const l of logs) {
    const c = num(l.cost_micros)
    if (Number.isFinite(c) && c > 0) cost += c
    const r = num(l.ref_cost_micros)
    if (Number.isFinite(r) && r > 0) refCost += r
    else refAll = false
  }
  if (cost > 0) {
    const d = refAll ? discount(refCost, cost) : ''
    rows.push({ label: '合计费用', text: tinyMoney(cost) + (d ? `，约为官方参考价的 ${d}` : ''), strong: !!d })
  }
  return rows
}
