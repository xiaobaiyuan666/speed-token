/**
 * 测试调用成功后的「本次调用」说明：把平台做了什么摆出来——由哪个挂牌供应、是不是智能路由选的、
 * 本次费用与对比官方参考价、计量核对结果、有没有发生线路切换。纯逻辑，便于 node --test。
 * 数据取自调用详情（GET /api/console/buy/logs/{request_id}）；入账有几秒延迟，由 KeyTryButton 轮询。
 */
/** 由（官方参考价成本，实际费用）给出「X 折」文字，不显示时空串。由调用方传入 utils/discount 的实现（本文件不带值导入，node --test 可直接加载） */
export type DiscountFn = (refCost: number, cost: number) => string

/** 调用详情里本组件用到的字段（CallLogDetail 的子集；测试里不必造全量对象） */
export interface EvidenceLog {
  seller_name: string | null
  listing_short_code: string | null
  self_operated: boolean
  source_tag: 'official' | 'relay' | null
  route_mode: 'smart' | 'pinned'
  cost_micros: number | string
  ref_cost_micros?: number | string | null
  meter?: { meter_state: string | null } | null
  attempts?: { attempt: number; status_code: number | null }[] | null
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

/**
 * 组出要显示的几行。listingCount 是该模型当前在售挂牌数（行情表），不知道传 undefined。
 * 没有内容可说的行不出（比如没有官方参考价就不写折扣），不凑数。
 */
export function evidenceRows(log: EvidenceLog, listingCount: number | null | undefined, discount: DiscountFn): EvidenceRow[] {
  const rows: EvidenceRow[] = []

  const src = sourceLabel(log)
  const who = [log.seller_name, src && `（${src}）`, log.listing_short_code && ` @${log.listing_short_code}`].filter(Boolean).join('')
  if (who) {
    let how = ''
    if (log.route_mode === 'pinned') how = '，按你的指定'
    else if (typeof listingCount === 'number' && listingCount > 1) how = `，智能路由从 ${listingCount} 个在售挂牌中选出`
    else how = '，智能路由选择'
    rows.push({ label: '供应挂牌', text: who + how })
  }

  const cost = num(log.cost_micros)
  if (Number.isFinite(cost) && cost > 0) {
    const d = discount(num(log.ref_cost_micros), cost)
    rows.push({ label: '本次费用', text: tinyMoney(cost) + (d ? `，约为官方参考价的 ${d}` : ''), strong: !!d })
  }

  const ms = log.meter?.meter_state
  if (ms === 'consistent') rows.push({ label: '计量核对', text: '平台计数与上游上报一致' })
  else if (ms === 'rebilled') rows.push({ label: '计量核对', text: '上游上报偏高，已按平台计数计费', strong: true })

  const tries = log.attempts?.length ?? 0
  if (tries > 1) rows.push({ label: '线路切换', text: `前 ${tries - 1} 个挂牌未成功，已自动切换，本次仍调用成功`, strong: true })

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
