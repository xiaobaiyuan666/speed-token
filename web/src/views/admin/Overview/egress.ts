/**
 * 「运行与对账」状态表：出站代理一行的颜色，以及整张状态表的行与运行监控默认页签的判定，抽出来便于测试。
 * 出站代理颜色：
 * - 未配置代理：灰。
 * - 后端给了实例数：全部正常绿、部分正常橙、都不正常（或健康检查不通、0 个实例）红。
 * - 旧后端没有 instances：按 egress_proxy_healthy 绿 / 红。
 */
export type EgressTone = 'green' | 'orange' | 'red' | 'gray'

export interface EgressToneInput {
  egress: { proxy_configured: boolean; instances?: number; instances_healthy?: number }
  egress_proxy_healthy: boolean
}

export function egressTone(s: EgressToneInput): EgressTone {
  if (!s.egress.proxy_configured) return 'gray'
  const n = s.egress.instances
  if (n === undefined || n === null) return s.egress_proxy_healthy ? 'green' : 'red'
  const ok = s.egress.instances_healthy ?? 0
  if (n > 0 && ok >= n) return 'green'
  if (ok > 0) return 'orange'
  return 'red'
}

/* ---------------- 运行与对账状态表（大白话、技术细节进悬停提示、全部正常收成一行） ---------------- */
// 不 import 其他模块（node --test 认不了无扩展名的相对路径），时间、数字的格式化由调用方传入。

export type StatusTone = EgressTone

/** 状态表一行：item 名称、state 状态、note 一句话说明、tip 悬停提示里的明细 */
export interface StatusRow {
  key: 'service' | 'config' | 'usage' | 'reconcile' | 'diffs' | 'egress'
  item: string
  tone: StatusTone
  state: string
  note: string
  tip?: string
  link?: 'egress'
}

/** 用到的服务状态字段（与 api/admin/overview.ts EngineStatus 一致） */
export interface StatusInput extends EgressToneInput {
  instances: { name: string; healthy: boolean; latency_ms: number | null; error: string | null }[]
  sync: { failed: number; abandoned: number; backlog: number; last_succeeded_at: string | null }
  deployments: { expected: number; synced: number }
  buyers: { total: number; engine_ready: number }
  usage_callback: { last_5m: number }
  reconcile: { watermark: string | null; daily_watermark: string | null }
  egress: EgressToneInput['egress'] & { denied_1h: number; last_denied_at: string | null }
}
/** 用到的对账概况字段（与 api/admin/overview.ts ReconcilePage 一致） */
export interface ReconcileInput {
  watermark: string | null
  callbacks_last_5m: number
  pending_backfill: number
  open_diffs: number
}
export interface StatusFmt {
  /** 时:分 */
  clock: (v: string) => string
  /** 月-日 时:分 */
  day: (v: string) => string
  number: (n: number) => string
  fromNow: (v: string) => string
}

const PLAIN_FMT: StatusFmt = { clock: (v) => v, day: (v) => v, number: (n) => String(n), fromNow: (v) => v }

/** 出站代理状态文字：实例数来自健康检查；旧后端没有 instances 时只写正常 / 异常 */
function egressState(s: StatusInput): string {
  if (!s.egress.proxy_configured) return '未配置'
  const n = s.egress.instances
  if (n === undefined || n === null) return s.egress_proxy_healthy ? '正常' : '异常'
  if (n === 0) return '无法连通'
  const ok = s.egress.instances_healthy ?? 0
  return ok >= n ? '正常' : `${ok} / ${n} 正常`
}

/**
 * 运行与对账状态表的各行（颜色判定与原「引擎与对账」一致，只改名称与说明，明细放进悬停提示）。
 * s：服务状态（没读到为 null）；r：对账概况（没读到为 null）；now：毫秒时间戳；canOps：可查看出站拒绝记录。
 */
export function statusRows(s: StatusInput | null, r: ReconcileInput | null, now: number, fmt: StatusFmt = PLAIN_FMT, canOps = false): StatusRow[] {
  const out: StatusRow[] = []
  if (s) {
    const n = s.instances.length
    const ok = s.instances.filter((i) => i.healthy).length
    const tone: StatusTone = ok === n && ok > 0 ? 'green' : ok ? 'orange' : 'red'
    out.push({
      key: 'service',
      item: '调用服务',
      tone,
      state: tone === 'green' ? '正常' : tone === 'red' ? '不可用' : `${ok} / ${n} 正常`,
      note: tone === 'green' ? '买家的调用经此转发到卖家接口' : tone === 'red' ? '买家调用无法转发，请立即排查' : '部分节点异常，其余节点照常转发',
      tip: s.instances.map((i) => `${i.name}${i.latency_ms !== null ? ` ${i.latency_ms}ms` : ''}${i.error ? `：${i.error}` : ''}`).join('；') || undefined,
    })
    const failed = s.sync.failed + s.sync.abandoned
    const cTone: StatusTone = failed ? 'red' : s.deployments.synced < s.deployments.expected || s.sync.backlog ? 'orange' : 'green'
    out.push({
      key: 'config',
      item: '挂牌配置',
      tone: cTone,
      // 文字跟颜色走：只有绿色才说「已全部生效」，红色说未生效几项，橙色说等待生效几项（或已生效几项）
      state:
        cTone === 'green'
          ? '已全部生效'
          : cTone === 'red'
            ? `${failed} 项未生效`
            : s.sync.backlog
              ? `${s.sync.backlog} 项等待生效`
              : `${s.deployments.synced} / ${s.deployments.expected} 已生效`,
      note: failed ? `${failed} 项变更未能生效，可在下方「技术运维」中重试` : s.sync.backlog ? `${s.sync.backlog} 项变更等待生效` : '挂牌与买家密钥的变更均已生效',
      tip: `最近一次生效 ${s.sync.last_succeeded_at ? fmt.clock(s.sync.last_succeeded_at) : '—'}；待处理 ${s.sync.backlog} 项；失败 ${failed} 项；买家密钥已生效 ${s.buyers.engine_ready} / ${s.buyers.total}`,
    })
  }
  const cb = s?.usage_callback.last_5m ?? r?.callbacks_last_5m
  if (cb !== undefined)
    out.push({ key: 'usage', item: '用量记录', tone: cb > 0 ? 'green' : 'gray', state: `近 5 分钟 ${fmt.number(cb)} 条`, note: '买家调用产生的用量记录，对账时逐条核对' })
  const wm = s?.reconcile.watermark ?? r?.watermark ?? null
  const lag = wm ? (now - new Date(wm).getTime()) / 60000 : null
  const rTone: StatusTone = lag === null ? 'gray' : lag < 10 ? 'green' : lag < 30 ? 'orange' : 'red'
  const rTip = [s?.reconcile.daily_watermark ? `每日对账已到 ${fmt.day(s.reconcile.daily_watermark)}` : '', r?.pending_backfill ? `待补录 ${r.pending_backfill} 条` : '']
    .filter(Boolean)
    .join('；')
  out.push({
    key: 'reconcile',
    item: '对账进度',
    tone: rTone,
    state: wm ? `已核对到 ${fmt.clock(wm)}` : '尚未对账',
    note: rTone === 'gray' ? '尚无对账记录' : rTone === 'green' ? '每分钟核对一次' : `核对已延迟 ${Math.floor(lag ?? 0)} 分钟`,
    tip: rTip || undefined,
  })
  if (r)
    out.push({ key: 'diffs', item: '对账差异', tone: r.open_diffs ? 'orange' : 'green', state: `${r.open_diffs} 条待处理`, note: '用量记录与实际消费不一致的条目，需人工处理，不自动更正' })
  if (s)
    out.push({
      key: 'egress',
      item: '对外访问',
      tone: egressTone(s),
      state: egressState(s),
      note: '平台访问卖家接口地址时使用的固定出口',
      tip: `近 1 小时拦截 ${s.egress.denied_1h} 次${s.egress.last_denied_at ? `，最近一次 ${fmt.fromNow(s.egress.last_denied_at)}` : ''}`,
      link: canOps ? 'egress' : undefined,
    })
  return out
}

/** 有没有某种颜色的行 */
export const hasTone = (rows: StatusRow[], ...tones: StatusTone[]) => rows.some((r) => tones.includes(r.tone))

/** 状态已读到、且没有橙色或红色项：状态表收成一行「运行与对账正常」 */
export const statusAllFine = (rows: StatusRow[], loaded: boolean) => loaded && rows.length > 0 && !hasTone(rows, 'orange', 'red')

/** 运行监控不带页签参数时默认打开哪一页：有待复核申请 → 复核申请；有红色异常 → 运行与对账；其余 → 自动处理 */
export function defaultSystemStatusTab(pendingReviews: number, hasRed: boolean): 'reviews' | 'engine' | 'overview' {
  if (pendingReviews > 0) return 'reviews'
  if (hasRed) return 'engine'
  return 'overview'
}
