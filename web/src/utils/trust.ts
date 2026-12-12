/**
 * 可信报告、卖家等级的展示工具。纯函数、不依赖别名导入，tests/trust.test.ts 直接跑。
 * 口径：样本不足显示「样本不足」不出数字；比例向下取一位小数（不把 99.96% 显示成 100.0%）；不出现「信用」二字、不写评语。
 */
import type { CapacityVerdict, GradeCriterion, SellerGradeCode, TrustDeviation, TrustMetric, TrustUnit } from '../api/trust'

export const EMPTY = '—'

/** 验真 / 抽检的触发类型（模型详情「可用性指标」与可信报告共用） */
export const VERIFY_TRIGGER_LABEL: Record<string, string> = {
  listing: '上架验真',
  sample: '例行抽检',
  manual: '人工复验',
  dispute: '争议复验',
  change: '变更验真',
}
export const INSUFFICIENT = '样本不足'

export const GRADE_LABEL: Record<SellerGradeCode, string> = { preferred: '优选', normal: '正常', watch: '观察', suspended: '暂停' }
/** 标签色：优选绿、正常灰蓝、观察橙、暂停红 */
export const GRADE_TONE: Record<SellerGradeCode, 'success' | 'info' | 'warning' | 'danger'> = {
  preferred: 'success',
  normal: 'info',
  watch: 'warning',
  suspended: 'danger',
}
export const GRADE_ORDER: SellerGradeCode[] = ['preferred', 'normal', 'watch', 'suspended']

export const GRADE_HELP: Record<SellerGradeCode, string> = {
  preferred: '近 30 天各项客观指标都达到优选线（只做展示，不加路由权重）',
  normal: '近 30 天没有命中观察线，或样本还不够判定',
  watch: '近 30 天有指标低于观察线，平台智能路由降低其挂牌权重',
  suspended: '卖出能力冻结、已退出或账号禁用，挂牌不参与路由',
}
export const NEW_HELP = '首次上架不满 14 天或近 30 天有效请求不足 200 次，等级固定为「正常」'

export function gradeLabel(g: string | null | undefined): string {
  return (g && GRADE_LABEL[g as SellerGradeCode]) || GRADE_LABEL.normal
}

/** ppm → 百分比字符串，向下取 digits 位小数（999_960 → 99.9%） */
export function ppmPct(ppm: number | null | undefined, digits = 1): string {
  if (ppm === null || ppm === undefined || !Number.isFinite(ppm)) return EMPTY
  const scale = 10 ** digits
  const v = Math.floor((ppm / 10_000) * scale + 1e-9) / scale
  return `${v.toFixed(digits)}%`
}

/**
 * 成功率统一口径：一位小数、向下取整（999_960 → 99.9%，不会把不到 100% 的显示成 100.0%）。
 * 管理端与卖家端凡是显示「成功率」的地方都用它；费率、占比、误差等不是成功率，按各自口径。
 */
export function successPct(ppm: number | null | undefined): string {
  return ppmPct(ppm, 1)
}

function int(n: number): string {
  return Math.round(n).toLocaleString('en-US')
}

/** 带单位的数值；null 为「—」 */
export function unitValue(v: number | null | undefined, unit: TrustUnit | string): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return EMPTY
  switch (unit) {
    case 'ppm':
      return ppmPct(v)
    case 'ms':
      return Math.abs(v) >= 1000 ? `${(v / 1000).toFixed(2)} 秒` : `${int(v)} 毫秒`
    case 'tps_milli':
      return `${(v / 1000).toFixed(1)} token/s`
    case 'tps':
      return `${int(v)} token/s`
    case 'rpm':
      return `${int(v)} 次/分`
    case 'tpm':
      return `${int(v)} token/分`
    case 'tokens':
      return `${int(v)} token`
    case 'count':
      return `${int(v)} 次`
    case 'days':
      return `${int(v)} 天`
    case 'listings':
      return `${int(v)} 个`
    case 'requests':
      return `${int(v)} 次请求`
    case 'buyers':
      return `${int(v)} 位买家`
    default:
      return int(v)
  }
}

/** 指标主值：样本不足 →「样本不足」 */
export function metricText(m: TrustMetric | null | undefined): string {
  if (!m) return EMPTY
  if (m.insufficient) return INSUFFICIENT
  return unitValue(m.value, m.unit)
}

/** 报告里各指标的中文名（group.metric）；没收录的回落到 metric 原样 */
export const METRIC_LABEL: Record<string, string> = {
  'authenticity.identity_pass': '模型身份通过率',
  'authenticity.verify_pass': '验真与抽检通过率',
  'authenticity.capability': '能力抽测正确率',
  'authenticity.last_sample_at': '最近一次抽检',
  'authenticity.baseline': '参照值',
  'metering.consistency_7d': '与平台计数一致（7 天）',
  'metering.consistency_30d': '与平台计数一致（30 天）',
  'metering.last_probe': '计量检测',
  'stability.success_rate': '成功率',
  'stability.rate_429': '429 比例',
  'stability.ttft_p95': '首字延迟 P95',
  'stability.ttft_p95_short_input': '首字延迟 P95（短输入）',
  'stability.latency_p95': '总时延 P95',
  'stability.timeout_rate': '超时率',
  'stability.out_tps': '输出吞吐',
  'stability.probe_ttft_p95': '抽检首字 P95',
  'stability.sample_unavailable': '验真 / 抽检时上游不可用',
  'stability.ttft_p50': '首字延迟 P50（对比卖家承诺）',
  'capacity.peak_rpm': '实测峰值 RPM',
  'capacity.peak_tpm': '实测峰值 TPM',
  'capacity.probe': '限速检测',
  'overhead.last_measured': '附加量复测上限',
  'overhead.range': '附加量区间',
}

export const GROUP_LABEL: Record<string, string> = {
  authenticity: '真实性',
  metering: '计量诚实度',
  stability: '稳定',
  capacity: '容量',
  overhead: '附加提示词',
  dispute: '争议',
  grade: '卖家等级',
}

/** 能力抽测的题型名 */
export const CAP_CATEGORY: Record<string, string> = {
  arith: '算术',
  logic: '逻辑',
  code: '读代码',
  string: '字符串处理',
  follow: '按格式作答',
  fact: '常识',
}

/** 「算术 5/5 · 逻辑 4/5」；没有数据返回空串 */
export function capCategoryText(cats: { category: string; asked: number; correct: number }[] | null | undefined): string {
  return (cats ?? [])
    .filter((c) => c.asked > 0)
    .map((c) => `${CAP_CATEGORY[c.category] ?? c.category} ${c.correct}/${c.asked}`)
    .join(' · ')
}

export function metricLabel(group: string, metric: string): string {
  return METRIC_LABEL[`${group}.${metric}`] ?? GROUP_LABEL[metric] ?? metric
}

/** 偏差项里 baseline / observed 两个数各叫什么（默认「基线 / 实测」） */
const RULE_SIDES: Record<string, [string, string]> = {
  success_rate_low: ['标出线', '实测'],
  timeout_rate_high: ['标出线', '实测'],
  meter_mismatch_high: ['标出线', '实测'],
  capacity_below_declared: ['声明', '实测峰值'],
  capacity_unproven: ['声明', '实测峰值'],
  overhead_unstable: ['最小', '最大'],
  identity_not_all_passed: ['', '未通过'],
  verify_not_all_passed: ['', '未通过'],
  capability_below_ref: ['同模型最高', '本挂牌'],
  verify_failed_not_served: ['', '次数'],
  sample_upstream_unavailable: ['', '次数'],
  identity_pending_review: ['', '待复核'],
  rate_limit_probe_failed: ['', '429 比例'],
  ttft_p50_promise_missed: ['承诺', '实测'],
}

/** 偏差 / 信息项的一行文字：「首字延迟 P95：参照值 800 毫秒，实测 1.60 秒」 */
export function deviationText(d: TrustDeviation): string {
  const parts: string[] = []
  const [baseName, obsName] = RULE_SIDES[d.rule] ?? ['参照值', '实测']
  if (d.baseline !== null && d.baseline !== undefined) parts.push(`${baseName} ${unitValue(d.baseline, d.unit)}`)
  if (d.observed !== null && d.observed !== undefined) parts.push(`${obsName} ${unitValue(d.observed, d.unit)}`)
  return parts.length ? `${metricLabel(d.group, d.metric)}：${parts.join('，')}` : metricLabel(d.group, d.metric)
}

export const CAPACITY_VERDICT: Record<CapacityVerdict, { label: string; tone: 'success' | 'warning' | 'info' }> = {
  ok: { label: '未见限流', tone: 'success' },
  below_declared: { label: '声明值未达成', tone: 'warning' },
  unproven: { label: '未经验证', tone: 'info' },
  insufficient: { label: INSUFFICIENT, tone: 'info' },
}

/** 验真报告里检测项的结论码（pass / fail / gray / skip…） */
export function checkStatusText(s: string | null | undefined): string {
  switch (s) {
    case 'pass':
      return '通过'
    case 'fail':
      return '未通过'
    case 'gray':
      return '待复核'
    case 'skip':
    case 'skipped':
      return '未检测'
    case null:
    case undefined:
    case '':
      return EMPTY
    default:
      return s
  }
}

/**
 * 方法说明文字里的参数名（如 ttft_slower_ppm）代入当前值：*_ppm → 百分比，*_ms → 毫秒，其余按数字。
 * 只替换 params 里真有的键，防止误伤普通英文。
 */
export function fillParams(text: string, params: Record<string, number | undefined>): string {
  return text.replace(/\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b/g, (k) => {
    const v = params[k]
    if (v === undefined || v === null || typeof v !== 'number') return k
    if (k.endsWith('_ppm')) return ppmPct(v)
    if (k.endsWith('_ms')) return `${int(v)} 毫秒`
    return int(v)
  })
}

/** 差距的数值文字：ppm 用「百分点」，其余用单位 */
function gapText(v: number, unit: TrustUnit | string): string {
  const a = Math.abs(v)
  if (unit === 'ppm') return `${(Math.floor((a / 10_000) * 10 + 1e-9) / 10).toFixed(1)} 个百分点`
  return unitValue(a, unit)
}

export interface CriterionView {
  /** 离观察线：safe 安全 / hit 已命中 / none 没有观察线或不判 */
  watchState: 'safe' | 'hit' | 'none'
  watchText: string
  preferredState: 'met' | 'gap' | 'none'
  preferredText: string
}

/** 卖家后台「距离阈值多远」：直接用后端给的 watch_margin（≥ 0 余量）与 preferred_gap（≤ 0 已达到） */
export function criterionView(c: GradeCriterion): CriterionView {
  if (c.excluded) return { watchState: 'none', watchText: '申诉成立，暂不计算', preferredState: 'none', preferredText: '暂不计算' }
  if (c.insufficient) return { watchState: 'none', watchText: '样本不足，不判', preferredState: 'none', preferredText: '样本不足' }
  let watchState: CriterionView['watchState'] = 'none'
  let watchText = '无观察线'
  if (c.watch_threshold !== null && c.watch_threshold !== undefined && c.watch_margin !== null && c.watch_margin !== undefined) {
    if (c.watch_hit || c.watch_margin < 0) {
      watchState = 'hit'
      watchText = `已命中观察线（${c.better === 'higher' ? '低于' : '高于'} ${unitValue(c.watch_threshold, c.unit)}）`
    } else {
      watchState = 'safe'
      // 计次类、越少越好（争议、违规）：观察线是「高于 N 次」，余量 0 也还没命中，再发生 margin+1 次才命中；
      // 原来写「离观察线还有 0 次」读起来像已经压线
      watchText =
        c.unit === 'count' && c.better !== 'higher'
          ? `再有 ${int(c.watch_margin + 1)} 次将命中观察线`
          : `离观察线还有 ${gapText(c.watch_margin, c.unit)}`
    }
  }
  let preferredState: CriterionView['preferredState'] = 'none'
  let preferredText = '无优选线'
  if (c.preferred_threshold !== null && c.preferred_threshold !== undefined && c.preferred_gap !== null && c.preferred_gap !== undefined) {
    if (c.preferred_met || c.preferred_gap <= 0) {
      preferredState = 'met'
      preferredText = '已达到优选线'
    } else {
      preferredState = 'gap'
      preferredText = `距优选线还差 ${gapText(c.preferred_gap, c.unit)}`
    }
  }
  return { watchState, watchText, preferredState, preferredText }
}

export const CRITERION_LABEL: Record<string, string> = {
  success_rate: '成功率（30 天）',
  meter_consistency: '计量一致率（30 天）',
  sampling_pass: '抽检通过率（30 天）',
  dispute_upheld: '成立的争议（笔）',
  dispute_upheld_rate: '争议成立比例',
  violations: '经确认的违规处置',
  listed_days: '首次上架至今',
  requests: '有效请求（30 天）',
  listed_now: '在售挂牌数',
  buyers: '有成交的买家数（30 天）',
  pending_risk: '待核实的异常交易',
}

export const SUSPEND_REASON: Record<string, string> = {
  seller_frozen: '卖出能力已冻结',
  seller_exited: '已退出卖出',
  account_disabled: '账号已禁用',
}

export const APPEAL_TARGET_LABEL: Record<string, string> = {
  authenticity: '真实性',
  metering: '计量准确性',
  stability: '稳定性',
  capacity: '容量',
  overhead: '附加提示词',
  dispute: '争议统计',
  grade: '卖家等级',
}

/** 申诉状态：卖家端把「待复核」叫「复核中」 */
export const APPEAL_STATUS: Record<string, { label: string; tone: 'info' | 'success' | 'warning' | 'danger' }> = {
  open: { label: '待受理', tone: 'warning' },
  processing: { label: '处理中', tone: 'warning' },
  reviewing: { label: '复核中', tone: 'warning' },
  corrected: { label: '更正', tone: 'success' },
  maintained: { label: '维持', tone: 'info' },
  rejected: { label: '驳回', tone: 'danger' },
  withdrawn: { label: '已撤回', tone: 'info' },
}

export const APPEAL_DECISION: Record<string, { label: string; help: string }> = {
  correct: { label: '更正', help: '因平台故障等非卖家原因导致数据偏差，予以更正' },
  maintain: { label: '维持', help: '经核实数据无误，维持原结果' },
  reject: { label: '驳回', help: '证据与申诉对象无关、材料无法核实、重复提交或不在申诉范围' },
}

/** 卖家进度条三步（出结论一次生效，不再有「复核中」；历史记录中的复核中记录按已受理显示） */
export const APPEAL_STAGES = [
  { key: 'submitted', label: '已提交' },
  { key: 'accepted', label: '已受理' },
  { key: 'concluded', label: '已出结论' },
] as const

export function appealStageIndex(stage: string): number {
  const i = APPEAL_STAGES.findIndex((x) => x.key === (stage === 'reviewing' ? 'accepted' : stage))
  return i < 0 ? 0 : i
}

/** 时间线动作名 */
export const APPEAL_EVENT: Record<string, string> = {
  submit: '提交申诉',
  accept: '受理',
  propose: '初审',
  return: '复核退回',
  conclude: '出结论',
  withdraw: '撤回',
  recompute: '重算等级',
}

/** 可以按时段剔除的等级指标 */
export const PERIOD_CRITERIA = ['success_rate', 'meter_consistency', 'sampling_pass', 'dispute_upheld'] as const
/** 申诉对象默认剔除的指标（容量、附加提示词不影响等级） */
export const APPEAL_PERIOD_DEFAULT: Record<string, string[]> = {
  authenticity: ['sampling_pass'],
  metering: ['meter_consistency'],
  stability: ['success_rate'],
  dispute: ['dispute_upheld'],
  grade: [],
}

export const OVERRIDE_STATUS: Record<string, { label: string; tone: 'info' | 'success' | 'warning' | 'danger' }> = {
  pending: { label: '待审批', tone: 'warning' },
  active: { label: '生效中', tone: 'success' },
  rejected: { label: '已驳回', tone: 'danger' },
  ended: { label: '已结束', tone: 'info' },
  void: { label: '已作废', tone: 'info' },
}
export const OVERRIDE_END: Record<string, string> = {
  expired: '到期',
  revoked: '被撤销',
  hard_rule: '触发规则自动终止',
  canceled: '已取消',
  lapsed: '超过 7 天未审批，已失效',
}
