/**
 * Playground（多轮对话与多模型对比）的纯函数。
 * 不依赖 Vue、Arco、@/ 别名，web/tests/playground.test.ts 覆盖。
 *
 * 后端：server/internal/playground（POST /api/console/playground/chat 回 SSE：start / delta / done / error）。
 */

/** 对比模式最多几栏（与后端同时进行中的调用上限一致） */
export const MAX_COLUMNS = 3

/** max_tokens 上限（与后端 maxTokensLimit 一致；再由网关按模型输出上限收紧） */
export const MAX_TOKENS_LIMIT = 32768

/** 用量标签：买家在用量明细按它筛选 */
export const PLAYGROUND_TAG = 'playground'

export type Role = 'user' | 'assistant'

export interface ChatMessage {
  role: Role
  content: string
}

/** 一栏对话里的一条：assistant 那条带本轮的结果与统计 */
export interface TurnItem extends ChatMessage {
  /** assistant：生成中 */
  pending?: boolean
  /** assistant：失败（不进入后续轮次的上下文） */
  error?: string
  /** assistant：内容安全拦截：气泡只显示拦截提示，已生成的部分不显示 */
  blocked?: boolean
  /** assistant：思考内容（有的模型有） */
  reasoning?: string
  stats?: TurnStats
  /** assistant：属于第几轮（发送时的轮次号；对比模式只比同一轮） */
  turn?: number
}

export interface TurnUsage {
  prompt_tokens: number
  completion_tokens: number
  cached_tokens: number
}

export interface TurnStats {
  requestId?: string
  listing?: string
  source?: string
  ttftMs?: number | null
  totalMs?: number
  usage?: TurnUsage | null
  /** 预估费用（微元）：挂牌当前单价 × usage */
  estMicros?: number | null
  /** 实际入账费用（微元）：用量入账后才有 */
  actualMicros?: number | null
  /** 其中赠送余额（含体验额度）支付的部分 */
  giftMicros?: number | null
  /** 已入账但未计费（失败、拦截） */
  unbilled?: boolean
  finishReason?: string
  maxTokensCapped?: number | null
  /** 出错时后端给的「去处理」控制台路径 */
  help?: string
  /** 实际调用的模型（网关按 Key 的备用模型换了模型时与所选不同） */
  model?: string
  /** 换用了备用模型时，原来选的模型 */
  fallbackFrom?: string
}

// ---------------- SSE ----------------

export interface SSEEvent {
  event: string
  data: string
}

/**
 * 增量 SSE 解析：push 任意切开的文本片段，每凑齐一个事件（空行结尾）回调一次。
 * 支持 \r\n、多行 data（按 \n 拼接）、注释行（: 开头）；没有 event 行的按 message。
 */
export function createSSEParser(onEvent: (ev: SSEEvent) => void) {
  let buf = ''
  let name = ''
  let data: string[] = []
  const dispatch = () => {
    if (data.length) onEvent({ event: name || 'message', data: data.join('\n') })
    name = ''
    data = []
  }
  const line = (ln: string) => {
    if (ln === '') return dispatch()
    if (ln.startsWith(':')) return
    const i = ln.indexOf(':')
    const field = i < 0 ? ln : ln.slice(0, i)
    let value = i < 0 ? '' : ln.slice(i + 1)
    if (value.startsWith(' ')) value = value.slice(1)
    if (field === 'event') name = value
    else if (field === 'data') data.push(value)
  }
  return {
    push(chunk: string) {
      buf += chunk
      let i: number
      while ((i = buf.indexOf('\n')) >= 0) {
        let ln = buf.slice(0, i)
        if (ln.endsWith('\r')) ln = ln.slice(0, -1)
        buf = buf.slice(i + 1)
        line(ln)
      }
    },
    end() {
      if (buf) line(buf.endsWith('\r') ? buf.slice(0, -1) : buf)
      buf = ''
      dispatch()
    },
  }
}

// ---------------- 请求 ----------------

/**
 * 一栏的历史 → 发给后端的 messages：失败或生成中的 assistant 不带；空的 assistant 不带；
 * 最后一条必须是 user（后端校验）。
 */
export function toRequestMessages(items: TurnItem[]): ChatMessage[] {
  const out: ChatMessage[] = []
  for (const it of items) {
    if (it.role === 'assistant' && (it.error || it.pending || !it.content.trim())) continue
    out.push({ role: it.role, content: it.content })
  }
  while (out.length && out[out.length - 1].role !== 'user') out.pop()
  return out
}

/** 「模型名@短码」拆开；短码 6 位小写字母数字 */
export function parseModelParam(s: string): { model: string; short: string } {
  const v = s.trim()
  const i = v.lastIndexOf('@')
  if (i > 0 && /^[a-z0-9]{6}$/.test(v.slice(i + 1))) return { model: v.slice(0, i), short: v.slice(i + 1) }
  return { model: v, short: '' }
}

/** 拼 model 参数：选了挂牌时用「模型名@短码」 */
export function modelParam(model: string, short?: string | null): string {
  return short ? `${model}@${short}` : model
}

/** 向量、重排模型不进 Playground（缺省按对话） */
export function playgroundAllowed(kind?: string | null): boolean {
  return kind !== 'embedding' && kind !== 'rerank'
}

export interface Params {
  temperature: number | null
  top_p: number | null
  max_tokens: number | null
}

/** 参数校验（与后端一致）；返回错误文字，没问题为空串。null 表示用模型默认值 */
export function paramsError(p: Params): string {
  if (p.temperature != null && !(p.temperature >= 0 && p.temperature <= 2)) return 'temperature 取值 0～2'
  if (p.top_p != null && !(p.top_p > 0 && p.top_p <= 1)) return 'top_p 取值大于 0、不超过 1'
  if (p.max_tokens != null && !(Number.isInteger(p.max_tokens) && p.max_tokens >= 1 && p.max_tokens <= MAX_TOKENS_LIMIT))
    return `max_tokens 取值 1～${MAX_TOKENS_LIMIT} 的整数`
  return ''
}

/** 请求体里的参数：null 的不带 */
export function paramsBody(p: Params): Record<string, number> {
  const out: Record<string, number> = {}
  if (p.temperature != null) out.temperature = p.temperature
  if (p.top_p != null) out.top_p = p.top_p
  if (p.max_tokens != null) out.max_tokens = p.max_tokens
  return out
}

/** 追踪号（X-Request-Id）：pg-<时间>-<轮次>-<栏>，买家可在用量明细按追踪号查 */
export function newRef(turn: number, column: number, now = Date.now()): string {
  return `pg-${now.toString(36)}-${turn}-${column + 1}`
}

// ---------------- 展示 ----------------

/** 毫秒 → 「850 毫秒」「1.2 秒」；没有为「—」 */
export function msText(ms: number | null | undefined): string {
  if (ms == null || !Number.isFinite(ms)) return '—'
  return ms < 1000 ? `${Math.round(ms)} 毫秒` : `${(ms / 1000).toFixed(1)} 秒`
}

/** 微元 → 元，小额保留到 0.000001 元（去掉末尾 0，至少两位小数） */
export function costText(micros: number | null | undefined): string {
  if (micros == null || !Number.isFinite(micros)) return '—'
  const neg = micros < 0
  const abs = Math.abs(Math.round(micros))
  const yuan = Math.floor(abs / 1_000_000)
  let frac = String(abs % 1_000_000).padStart(6, '0').replace(/0+$/, '')
  if (frac.length < 2) frac = frac.padEnd(2, '0')
  return `${neg ? '-' : ''}¥${yuan}.${frac}`
}

/** 一轮的费用：已入账用实收；确定未计费（失败、拦截）为 0（实收）；否则用预估 */
export function turnCost(s: TurnStats | undefined): { micros: number | null; actual: boolean } {
  if (!s) return { micros: null, actual: false }
  if (s.unbilled) return { micros: 0, actual: true }
  if (s.actualMicros != null) return { micros: s.actualMicros, actual: true }
  return { micros: s.estMicros ?? null, actual: false }
}

export interface ColumnSummary {
  turns: number
  promptTokens: number
  completionTokens: number
  /** 合计费用（实收优先，其次预估） */
  costMicros: number
  /** 全部轮次都已入账 */
  allActual: boolean
  /** 首字延迟的平均（只算有值的轮次） */
  avgTtftMs: number | null
}

/** 一栏的合计（对比模式栏底显示） */
export function summarize(items: TurnItem[]): ColumnSummary {
  const out: ColumnSummary = { turns: 0, promptTokens: 0, completionTokens: 0, costMicros: 0, allActual: true, avgTtftMs: null }
  let ttftSum = 0
  let ttftN = 0
  for (const it of items) {
    if (it.role !== 'assistant' || it.pending || !it.stats) continue
    out.turns++
    const u = it.stats.usage
    if (u) {
      out.promptTokens += u.prompt_tokens
      out.completionTokens += u.completion_tokens
    }
    const c = turnCost(it.stats)
    if (c.micros != null) out.costMicros += c.micros
    if (!c.actual && it.stats.requestId) out.allActual = false
    if (it.stats.ttftMs != null) {
      ttftSum += it.stats.ttftMs
      ttftN++
    }
  }
  if (ttftN) out.avgTtftMs = Math.round(ttftSum / ttftN)
  if (!out.turns) out.allActual = false
  return out
}

/**
 * 对比模式里每栏「本轮」的统计：取每栏最后一条 assistant；它属于别的轮次（新加的栏、这一轮没发出去）、还在生成或出错时为 undefined，
 * 不会拿上一轮的数据去比。
 */
export function roundStats(columns: TurnItem[][], turn: number): (TurnStats | undefined)[] {
  return columns.map((items) => {
    let last: TurnItem | undefined
    for (let i = items.length - 1; i >= 0; i--)
      if (items[i].role === 'assistant') {
        last = items[i]
        break
      }
    if (!last || last.pending || last.error || last.turn !== turn) return undefined
    return last.stats
  })
}

/** 对比模式里最快 / 最便宜的栏（下标；数据不够为 -1）：按本轮比（未计费的那栏不参与「最便宜」） */
export function bestColumns(lasts: (TurnStats | undefined)[]): { fastest: number; cheapest: number } {
  let fastest = -1
  let cheapest = -1
  lasts.forEach((s, i) => {
    if (!s) return
    if (s.ttftMs != null && (fastest < 0 || s.ttftMs < (lasts[fastest]!.ttftMs ?? Infinity))) fastest = i
    if (s.unbilled) return
    const c = turnCost(s).micros
    if (c != null && (cheapest < 0 || c < (turnCost(lasts[cheapest]).micros ?? Infinity))) cheapest = i
  })
  const valid = lasts.filter(Boolean).length
  return valid >= 2 ? { fastest, cheapest } : { fastest: -1, cheapest: -1 }
}

/** 专用 Key 用不了的原因 → 提示 */
export function blockedText(reason?: string | null): string {
  switch (reason) {
    case 'disabled':
      return '在线体验专用 Key 已停用，请在 API Key 页启用'
    case 'expired':
      return '在线体验专用 Key 已过期，请在 API Key 页修改有效期，或删除后重新开通'
    case 'ip_limited':
      return '在线体验专用 Key 已设置 IP 白名单，无法使用，请在 API Key 页移除白名单'
    default:
      return ''
  }
}

export interface ChargeLike {
  billed: boolean
  buyer_cost_micros: number
  paid_by_gift_micros: number
  /** 结果已定（后端 /charges）；缺省按未定 */
  settled?: boolean
}

/**
 * 把 /charges 的一条结果写进本轮统计：已计费写实收；未计费只有在结果已定（settled）或已是最后一次查询（final）时才标「未计费」，
 * 否则保持预估、继续查——网关重试时先失败的那次可能先入账。
 */
export function applyCharge(s: TurnStats, c: ChargeLike, final: boolean): void {
  if (c.billed) {
    s.actualMicros = c.buyer_cost_micros
    s.giftMicros = c.paid_by_gift_micros
    s.unbilled = false
  } else if (c.settled || final) s.unbilled = true
}

/** 本轮还没入账、需要继续查实收的请求 ID（最多 20 个，与后端一致） */
export function pendingChargeIds(columns: TurnItem[][]): string[] {
  const out: string[] = []
  for (const col of columns)
    for (const it of col) {
      const s = it.stats
      if (it.role === 'assistant' && s?.requestId && s.actualMicros == null && !s.unbilled && !out.includes(s.requestId)) out.push(s.requestId)
    }
  return out.slice(-20)
}
