/**
 * 内容安全两端共用的展示工具：买家与卖家明细的「内容安全拦截」、Playground 的中断提示、
 * 管理端「风控 › 内容安全」的状态文案、正文留存状态、查看申请状态、护栏模式与估算费用、词库导入预检。
 * 纯函数、不依赖别名导入，tests/content-safety.test.ts 直接跑。
 *
 * 标签用正式术语（内容安全拦截、待复核、确认违规、误判、法律保全、拒绝转发、中断输出、扣下响应）；大白话只放说明小字与悬停。
 */
import type { GuardMode, HitAction, HitDetail, HitDirection, HitStage, HitStatus, ViewRequest, ViewStatus, WordCategory } from '../api/admin/content-safety'

type Color = 'gray' | 'orange' | 'green' | 'red' | 'blue'

// ---------------- 买家、卖家、Playground

/** 网关错误码（httpx.CodeContentBlocked）：输入与输出命中同一个码 */
export const CONTENT_BLOCKED_CODE = 'content_blocked'
export const CONTENT_CHECK_UNAVAILABLE_CODE = 'content_check_unavailable'

/** 用量明细、卖出明细状态列的正式标签 */
export const CONTENT_BLOCKED_LABEL = '内容安全拦截'

/** 买家用量明细悬停说明 */
export const CONTENT_BLOCKED_HINT =
  '请求或生成内容未通过内容安全检查，已中断。输入被拦截不计费；输出中途被拦截按实际用量计费。如认为误判，可凭请求 ID 申请人工复核。'

/** 卖家卖出明细悬停说明（输入命中不转发给卖家，所以卖家看到的都是输出中途被拦截） */
export const CONTENT_BLOCKED_SELLER_HINT =
  '模型生成内容未通过平台内容安全检查，平台已中断输出。按上游实际产生的用量照常结算，不计入挂牌失败、不影响成功率。'

/** Playground 气泡里替换已生成内容的提示（已生成的部分不再显示） */
export const PLAYGROUND_BLOCKED_TEXT = '生成内容未通过内容安全检查，已中断'
/** Playground 输入被拦截（还没有任何输出）：没有转发、不计费 */
export const PLAYGROUND_INPUT_BLOCKED_TEXT = '请求内容未通过内容安全检查，没有转发、不计费'

/** Playground 的拦截提示：还没收到任何输出（partial = false）是输入被拦，否则是生成内容中途被拦 */
export function playgroundBlockedText(partial: boolean | null | undefined): string {
  return partial ? PLAYGROUND_BLOCKED_TEXT : PLAYGROUND_INPUT_BLOCKED_TEXT
}

export function isContentBlocked(code: string | null | undefined): boolean {
  return code === CONTENT_BLOCKED_CODE
}

// ---------------- 管理端：命中记录

export const HIT_STATUS: Record<HitStatus, { label: string; color: Color }> = {
  pending: { label: '待复核', color: 'orange' },
  confirmed: { label: '确认违规', color: 'red' },
  false_positive: { label: '误判', color: 'gray' },
}
export const HIT_DIRECTION: Record<HitDirection, string> = { input: '输入', output: '输出' }
export const HIT_STAGE: Record<HitStage, string> = {
  input: '输入检查',
  output_body: '非流式输出',
  stream_segment: '流式分段',
  stream_final: '流式结束前检查',
}
export const HIT_ACTION: Record<HitAction, string> = { rejected: '拒绝转发', interrupted: '中断输出', withheld: '拦截响应' }
export const HIT_ACTION_HINT: Record<HitAction, string> = {
  rejected: '输入命中，请求未转发，不计费',
  interrupted: '输出过程中命中，已中断输出，按实际用量计费',
  withheld: '输出命中，响应未返回买家，按实际用量计费',
}
export const RISK_LEVEL: Record<string, string> = { none: '无', low: '低', medium: '中', high: '高' }
export const VIEW_STATUS: Record<ViewStatus, { label: string; color: Color }> = {
  pending: { label: '待审批', color: 'orange' },
  approved: { label: '已批准', color: 'green' },
  rejected: { label: '已驳回', color: 'gray' },
}

/** 命中来源（content_hits.provider） */
export const PROVIDER_LABEL: Record<string, string> = { keyword: '平台词库', aliyun: '阿里云 AI 安全护栏', fake: '测试' }
export const providerText = (p: string | null | undefined) => (p ? PROVIDER_LABEL[p] ?? p : '—')

/** 词库分类（与 server keyword.CategoryLabels 一致；批量导入也认这些中文名） */
export const WORD_CATEGORY: Record<WordCategory, string> = {
  politics: '涉政有害',
  porn: '色情低俗',
  violence: '暴力恐怖',
  contraband: '违禁违法',
  fraud: '诈骗欺诈',
  other: '其他',
}
export const WORD_CATEGORIES = Object.keys(WORD_CATEGORY) as WordCategory[]

/** 阿里云 AI 安全护栏常见标签代码的中文（不全；未知代码原样显示） */
const GUARD_LABELS: Record<string, string> = {
  political_content: '涉政有害',
  political_figure: '涉政人物',
  pornographic_content: '色情低俗',
  sexual_content: '色情低俗',
  sexual: '色情低俗',
  violent_content: '暴力恐怖',
  violence: '暴力恐怖',
  terrorist_content: '暴恐',
  contraband_content: '违禁违法',
  contraband: '违禁违法',
  illegal_content: '违法违规',
  fraud_content: '诈骗欺诈',
  fraud: '诈骗欺诈',
  abuse: '辱骂',
  inappropriate_content: '不良内容',
  prompt_injection: '提示词攻击',
  sensitive_data: '敏感数据',
  watch: '关注',
}

/** 标签代码 → 中文（词库分类优先，其次护栏标签，未知原样） */
export function hitLabelText(code: string): string {
  return (WORD_CATEGORY as Record<string, string>)[code] ?? GUARD_LABELS[code] ?? code
}

export function hitLabelsText(codes: string[] | null | undefined): string {
  const out = [...new Set((codes ?? []).map(hitLabelText))]
  return out.length ? out.join('、') : '—'
}

/** 北京时间的日期 YYYY-MM-DD（正文清除日期按北京日历显示） */
export function bjDate(iso: string | null | undefined): string {
  if (!iso) return '—'
  const t = Date.parse(iso)
  if (Number.isNaN(t)) return '—'
  return new Date(t + 8 * 3600_000).toISOString().slice(0, 10)
}

/** 详情抽屉「正文」一栏的状态：已加密 / 已清除 / 法律保全中 */
export function bodyStatusText(d: Pick<HitDetail, 'body_available' | 'body_purge_at' | 'body_purged_at' | 'legal_hold' | 'legal_hold_until'>): string {
  if (d.body_purged_at) return `已清除（${bjDate(d.body_purged_at)}）`
  if (!d.body_available) return '未留存正文'
  if (d.legal_hold) return `已加密，法律保全中（${bjDate(d.legal_hold_until)} 前不清除）`
  return `已加密（6 个月后清除：${bjDate(d.body_purge_at)}）`
}

/** 查看申请的状态文案（含「已批准」后的三种情况：可查看、已查看、已过期） */
export function viewStateText(v: Pick<ViewRequest, 'status' | 'expires_at' | 'viewed_at'>, now = Date.now()): string {
  if (v.status === 'pending') return '待审批'
  if (v.status === 'rejected') return '已驳回'
  if (v.viewed_at) return '已查看'
  if (v.expires_at && Date.parse(v.expires_at) <= now) return '已过期'
  return '已批准，可查看一次'
}

/** 复核表单的校验：结论必选、备注必填且 ≤500 字、快捷处置只在确认违规时允许 */
export function reviewFormError(f: { status: string; note: string; ops: string[] }): string {
  if (f.status !== 'confirmed' && f.status !== 'false_positive') return '请选择复核结论'
  const n = f.note.trim()
  if (!n) return '请填写备注'
  if ([...n].length > 500) return '备注最多 500 字'
  if (f.status !== 'confirmed' && f.ops.length) return '只有确认违规时才能选快捷处置'
  return ''
}

// ---------------- 管理端：阿里云 AI 安全护栏

export const GUARD_MODE_LABEL: Record<GuardMode, string> = { off: '关闭', sample: '抽检', always: '全量' }

export function guardModeText(mode: GuardMode, percent: number): string {
  return mode === 'sample' ? `抽检 ${percent}%` : GUARD_MODE_LABEL[mode] ?? mode
}

/** 各模式的说明小字 */
export function guardModeHint(mode: GuardMode, configured: boolean, watchDays: number): string {
  if (!configured) return '阿里云 AI 安全护栏未配置，当前仅使用平台敏感词库检查。'
  if (mode === 'off') return '关闭时仅使用平台敏感词库检查（不收费），识别能力弱于 AI 安全护栏。'
  const watch = watchDays > 0 ? `近 ${watchDays} 天有命中记录的用户全部送检。` : ''
  if (mode === 'sample') return `按比例随机抽检，抽中请求的输入与输出送 AI 安全护栏检查，未抽中的仅经平台敏感词库检查。${watch}`
  return '所有请求的输入与输出在平台敏感词库检查后送 AI 安全护栏检查。'
}

/** 费用悬停说明 */
export function guardCostHint(pricePer10k: number): string {
  return `按 ${pricePer10k} 元 / 万次估算，以阿里云账单为准。只计成功返回结论的调用；词库已命中的不再送护栏。`
}

/** 估算费用（元）显示：两位小数 */
export function yuanText(v: number | null | undefined): string {
  return `¥${(Number(v) || 0).toFixed(2)}`
}

/** 抽检比例输入校验：1～100 的整数（0 等于关闭，请直接选关闭） */
export function percentError(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isInteger(v) || v < 1 || v > 100) return '抽检比例取 1～100 的整数'
  return ''
}

// ---------------- 管理端：词库导入预检（与 server keyword.ParseLines 同口径：空行、# 开头跳过）

export const IMPORT_MAX_LINES = 5000

/** 导入文本的有效行数（只做前端提示，后端仍逐行校验） */
export function importLineCount(text: string): number {
  return text.split(/\r?\n/).filter((l) => {
    const t = l.trim()
    return t !== '' && !t.startsWith('#')
  }).length
}

export function importTextError(text: string): string {
  const lines = text.split(/\r?\n/).length
  if (importLineCount(text) === 0) return '请至少填写一个词'
  if (lines > IMPORT_MAX_LINES) return `单次最多 ${IMPORT_MAX_LINES} 行，请分批导入`
  return ''
}
