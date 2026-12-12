/**
 * 认定程序两端共用的展示工具：状态、类别、复测与结论文案，申诉截止提示，证据样本与时段校验。
 * 纯函数、不依赖别名导入，tests/cases.test.ts 直接跑。时间按浏览器本地时区显示（与 formatTime 一致）。
 */
import type { CaseKind, CaseResult, CaseSample, CaseStatus, RetestResult } from '../api/admin/cases'

type Color = 'gray' | 'orange' | 'green' | 'red' | 'blue'

/** 状态标签（管理端口径）：草稿灰、申诉期橙、已申诉蓝、待复核橙、结案绿、撤销灰 */
export const CASE_STATUS: Record<CaseStatus, { label: string; color: Color }> = {
  draft: { label: '草稿', color: 'gray' },
  disclosed: { label: '申诉期', color: 'orange' },
  appealed: { label: '卖家已申诉', color: 'blue' },
  concluded: { label: '待超管复核', color: 'orange' },
  closed: { label: '已结案', color: 'green' },
  cancelled: { label: '已撤销', color: 'gray' },
}

/**
 * 卖家端状态文案：出结论、复核是平台内部步骤，卖家只看到「平台处理中」，结论在结案后才给（与后端只在 closed 时下发 conclusion 一致）。
 */
export const SELLER_CASE_STATUS: Record<CaseStatus, { label: string; color: Color }> = {
  draft: { label: '—', color: 'gray' },
  disclosed: { label: '待申诉', color: 'orange' },
  appealed: { label: '已申诉', color: 'blue' },
  concluded: { label: '平台处理中', color: 'blue' },
  closed: { label: '已结案', color: 'green' },
  cancelled: { label: '已撤销', color: 'gray' },
}

export const CASE_KIND_LABEL: Record<CaseKind, string> = {
  adulteration: '掺假',
  metering: '计量虚报',
  duplicate_id: '响应 ID 重复',
  tampering: '响应被改写或夹带内容',
  address: '接口地址异常',
  source_breach: '货源保证违约',
  other: '其他',
}
export const CASE_KIND_OPTIONS = (Object.keys(CASE_KIND_LABEL) as CaseKind[]).map((value) => ({ value, label: CASE_KIND_LABEL[value] }))

export const CASE_RESULT_LABEL: Record<CaseResult, string> = { upheld: '认定成立', dismissed: '认定不成立' }
export const RETEST_RESULT_LABEL: Record<RetestResult, string> = {
  confirmed: '复测证实',
  not_confirmed: '复测未证实',
  inconclusive: '复测无法判断',
}

/** 流程步骤（a-steps 当前步序号，从 1 起）：立案 → 披露 → 申诉 → 出结论 → 结案 */
export const CASE_STEPS = ['立案取证', '披露证据', '卖家申诉', '出结论', '复核结案'] as const
export function caseStep(status: CaseStatus, appealed = false): number {
  switch (status) {
    case 'draft':
      return 1
    case 'disclosed':
      return 3
    case 'appealed':
      return appealed ? 4 : 3
    case 'concluded':
      return 5
    case 'closed':
      return 6
    case 'cancelled':
      return 1
  }
}

const pad = (n: number) => String(n).padStart(2, '0')
/** 「11月24日 18:00」（本地时区） */
export function monthDayTime(iso: string): string {
  const d = new Date(iso)
  return `${d.getMonth() + 1}月${d.getDate()}日 ${pad(d.getHours())}:${pad(d.getMinutes())}`
}
/** 「11月24日」 */
export function monthDay(iso: string): string {
  const d = new Date(iso)
  return `${d.getMonth() + 1}月${d.getDate()}日`
}

/**
 * 申诉截止提示：「申诉截止 11月24日 18:00（还剩 3 天）」；不到 1 天写小时；过了写「申诉已截止（11月24日 18:00）」；没披露返回 ''。
 */
export function deadlineText(deadline: string | null | undefined, now: Date = new Date()): string {
  if (!deadline) return ''
  const at = new Date(deadline)
  const ms = at.getTime() - now.getTime()
  if (ms <= 0) return `申诉已截止（${monthDayTime(deadline)}）`
  const hours = Math.floor(ms / 3_600_000)
  const left = hours >= 24 ? `还剩 ${Math.floor(hours / 24)} 天` : hours >= 1 ? `还剩 ${hours} 小时` : '不到 1 小时'
  return `申诉截止 ${monthDayTime(deadline)}（${left}）`
}

/** 挂牌详情、我的挂牌顶部提示 */
export function listingCaseBanner(c: { listing: { model_code: string; short_code?: string }; status: CaseStatus; appeal_deadline: string | null; appeal_open: boolean }): string {
  const who = c.listing.short_code ? `${c.listing.model_code}（${c.listing.short_code}）` : c.listing.model_code
  let tail = ''
  if (c.status === 'disclosed' && c.appeal_deadline) tail = c.appeal_open ? `，申诉截止 ${monthDay(c.appeal_deadline)}` : '，申诉已截止，等平台出结论'
  else if (c.status === 'appealed') tail = c.appeal_open && c.appeal_deadline ? `，已申诉（截止 ${monthDay(c.appeal_deadline)} 前可修改）` : '，已申诉，等平台出结论'
  else if (c.status === 'concluded') tail = '，平台处理中'
  return `该挂牌 ${who} 有进行中的认定程序${tail}。涉事时段内的结算明细暂挂，结案前不结算。`
}

/** 卖家列表「下一步」：要不要我做什么 */
export function sellerNextStep(c: { status: CaseStatus; appeal_open: boolean; appealed: boolean; request_retest: boolean; retest_done: boolean }): string {
  if (c.status === 'disclosed') return c.appeal_open ? '查看证据包，截止前可申诉' : '申诉已截止，等平台出结论'
  if (c.status === 'appealed') {
    if (c.request_retest && !c.retest_done) return '已申诉，等平台复测'
    return c.appeal_open ? '已申诉，截止前可修改' : '已申诉，等平台出结论'
  }
  if (c.status === 'concluded') return '平台处理中'
  if (c.status === 'closed') return '已结案，可看结论'
  return ''
}

export const SAMPLE_FIELD_MAX = 4000
export const SAMPLE_MAX = 200

export function emptySample(): CaseSample {
  return { request_id: '', at: undefined, request_summary: '', response_summary: '', baseline: '', diff: '' }
}

/** 一条样本的问题（空表示可以保存）；与后端 cleanEvidence 同口径 */
export function sampleError(s: CaseSample, i: number): string {
  const where = `第 ${i + 1} 条样本`
  const need: [keyof CaseSample, string][] = [
    ['request_summary', '请求摘要'],
    ['response_summary', '卖家接口响应摘要'],
    ['baseline', '参照结果'],
    ['diff', '差异说明'],
  ]
  for (const [k, label] of need) {
    const v = String(s[k] ?? '').trim()
    if (!v) return `${where}的${label}没填`
    if ([...v].length > SAMPLE_FIELD_MAX) return `${where}的${label}超过 ${SAMPLE_FIELD_MAX} 字`
  }
  if ((s.request_id ?? '').trim().length > 64) return `${where}的请求 ID 过长`
  return ''
}

/** 提交前整理样本：去首尾空白，空请求 ID、空时间不传 */
export function cleanSample(s: CaseSample): CaseSample {
  const out: CaseSample = {
    request_summary: s.request_summary.trim(),
    response_summary: s.response_summary.trim(),
    baseline: s.baseline.trim(),
    diff: s.diff.trim(),
  }
  const rid = (s.request_id ?? '').trim()
  if (rid) out.request_id = rid
  if (s.at) out.at = s.at
  return out
}

/** 冲正时段只能在涉事时段内收窄（后端同口径）；返回问题说明，空表示可以 */
export function narrowError(caseFrom: string, caseTo: string, from: string | null | undefined, to: string | null | undefined): string {
  const cf = new Date(caseFrom).getTime()
  const ct = new Date(caseTo).getTime()
  const f = from ? new Date(from).getTime() : cf
  const t = to ? new Date(to).getTime() : ct
  if (f < cf || t > ct) return '冲正时段只能在涉事时段内收窄，不能放大'
  if (f >= t) return '冲正时段的开始必须早于结束'
  return ''
}

export const MAX_CASE_DAYS = 183

/** 立案时段的问题（后端：开始早于结束、结束不晚于现在、最长 183 天） */
export function periodError(from: string | null | undefined, to: string | null | undefined, now: Date = new Date()): string {
  if (!from || !to) return '请选涉事时段'
  const f = new Date(from).getTime()
  const t = new Date(to).getTime()
  if (f >= t) return '开始必须早于结束'
  if (t > now.getTime()) return '涉事时段不能晚于现在'
  if (t - f > MAX_CASE_DAYS * 86_400_000) return `涉事时段最长 ${MAX_CASE_DAYS} 天：冲正只限证据覆盖的时段，更长的请分别取证`
  return ''
}

/**
 * 从「需复核暂停」发起时的默认涉事时段：结束 = 暂停时间（暂停后挂牌不接新请求），开始 = 结束前 days 天（默认 7 天，运营按证据改）。
 */
export function periodFromPause(pausedAt: string, days = 7, now: Date = new Date()): { from: string; to: string } {
  const to = Math.min(new Date(pausedAt).getTime(), now.getTime())
  return { from: new Date(to - days * 86_400_000).toISOString(), to: new Date(to).toISOString() }
}
