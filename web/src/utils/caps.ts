/**
 * 挂牌能力声明与核实（按能力路由）的纯函数与类型。
 * 后端：server/internal/platform/caps（取值、校验）、asset/caps.go（卖家声明接口）、market/caps.go（报价、可信报告）。
 *
 * 能力状态：none 未声明 / declared 声明待核实 / supported 平台核实支持 / unsupported 平台核实不支持。
 * 声明在下一次全量验真或定期复测时核实；声明了却核实不支持的，验真「功能声明」组判失败（卖家须修上游或取消声明）。
 */

export type CapState = 'none' | 'declared' | 'supported' | 'unsupported'
export type CapKey = 'tools' | 'vision' | 'json_mode'

/** 卖家声明（PUT /api/console/sell/listings/{id}/capabilities 的请求体；数值 null = 未承诺） */
export interface CapsDecl {
  tools: boolean
  vision: boolean
  json_mode: boolean
  context_length: number | null
  max_output: number | null
  ttft_p50_ms: number | null
}

/** 对外能力展示（卖家挂牌 DTO、报价行、可信报告共用） */
export interface CapsView {
  tools: CapState
  vision: CapState
  json_mode: CapState
  declared: CapsDecl
  verified_at: string | null
}

/** 「承诺 vs 实测」一项：status met 达成 / missed 未达成 / unknown 无承诺或无实测 */
export interface PromiseItem {
  declared: number | null
  measured: number | null
  status: 'met' | 'missed' | 'unknown'
}

export interface CapsPromise {
  context_length: number | null
  max_output: number | null
  ttft_p50_ms: PromiseItem
  /** traffic 近 7 天真实流量 / probe 验真探针 */
  ttft_source?: 'traffic' | 'probe'
}

export const CAP_KEYS: readonly CapKey[] = ['tools', 'vision', 'json_mode']
export const CAP_LABELS: Record<CapKey, string> = { tools: '工具调用', vision: '图片输入', json_mode: 'JSON 模式' }

/** 与后端 caps.MaxContextLen 等一致 */
export const CAP_LIMITS = { context: 10_000_000, maxOutput: 1_000_000, ttftMs: 600_000 } as const

export const CAPS_HELP =
  '声明后平台会在下一次验真或定期复测时自动核实：工具调用（返回函数调用且参数是合法 JSON）、图片输入（能描述内联小图）、JSON 模式（response_format 返回可解析的 JSON）。' +
  '请求用到某项能力时只路由到核实支持的挂牌；声明了却核实不支持的，验真「功能声明」组不通过。未声明的能力也会实测，不支持不影响验真。上下文、最大输出、首字延迟是对买家的承诺，可信报告里与实测对比。'

export function capStateText(s: CapState | undefined | null): string {
  switch (s) {
    case 'supported':
      return '已核实'
    case 'declared':
      return '待核实'
    case 'unsupported':
      return '不支持'
  }
  return '未声明'
}

export function capStateColor(s: CapState | undefined | null): string {
  switch (s) {
    case 'supported':
      return 'green'
    case 'declared':
      return 'arcoblue'
    case 'unsupported':
      return 'red'
  }
  return 'gray'
}

export interface CapBadge {
  key: CapKey
  label: string
  state: CapState
  color: string
  title: string
}

/**
 * 标签列表：默认只列支持与待核实的（买家视角）；withUnsupported 时也列核实不支持的（卖家视角、可信报告）。
 * view 缺省（旧缓存）返回空数组。
 */
export function capBadges(view: CapsView | null | undefined, withUnsupported = false): CapBadge[] {
  if (!view) return []
  const out: CapBadge[] = []
  for (const k of CAP_KEYS) {
    const s = view[k] ?? 'none'
    if (s === 'none' || (s === 'unsupported' && !withUnsupported)) continue
    const declared = view.declared?.[k] ?? false
    let title = `${CAP_LABELS[k]}：${capStateText(s)}`
    if (s === 'supported') title += declared ? '（卖家声明，平台验真实测通过）' : '（平台验真实测通过）'
    if (s === 'declared') title += '（卖家已声明，平台尚未核实）'
    if (s === 'unsupported') title += declared ? '（卖家声明了，但平台实测不通过）' : '（平台实测不支持）'
    out.push({ key: k, label: CAP_LABELS[k], state: s, color: capStateColor(s), title })
  }
  return out
}

/** token 数的短写：128000 → 128K，1048576 → 1M（整除时），其余千分位 */
export function formatTokenCount(n: number | null | undefined): string {
  if (n === null || n === undefined || !Number.isFinite(n)) return '—'
  if (n >= 1_000_000 && n % 1_000_000 === 0) return `${n / 1_000_000}M`
  if (n >= 1_048_576 && n % 1_048_576 === 0) return `${n / 1_048_576}M`
  if (n >= 1000 && n % 1000 === 0) return `${n / 1000}K`
  if (n >= 1024 && n % 1024 === 0) return `${n / 1024}K`
  return n.toLocaleString('en-US')
}

/** 首字延迟承诺与实测的一句话，如「承诺 ≤ 800 ms · 实测 650 ms（达成）」 */
export function ttftPromiseText(p: PromiseItem | null | undefined, source?: string): string {
  if (!p || p.declared === null || p.declared === undefined) {
    if (p?.measured != null) return `未承诺 · 实测 ${p.measured} ms${sourceText(source)}`
    return '未承诺'
  }
  const m = p.measured == null ? '暂无实测' : `实测 ${p.measured} ms${sourceText(source)}`
  const st = p.status === 'met' ? '（达成）' : p.status === 'missed' ? '（未达成）' : ''
  return `承诺 ≤ ${p.declared} ms · ${m}${st}`
}

function sourceText(source?: string): string {
  if (source === 'traffic') return '，近 7 天真实请求'
  if (source === 'probe') return '，平台验真检测'
  return ''
}

/* ---------- 卖家表单 ---------- */

/** 表单：数值用字符串（空 = 未承诺） */
export interface CapsForm {
  tools: boolean
  vision: boolean
  json_mode: boolean
  context: string
  maxOut: string
  ttft: string
}

export function emptyCapsForm(): CapsForm {
  return { tools: false, vision: false, json_mode: false, context: '', maxOut: '', ttft: '' }
}

export function capsToForm(view: CapsView | null | undefined): CapsForm {
  const d = view?.declared
  if (!d) return emptyCapsForm()
  const s = (v: number | null | undefined) => (v == null ? '' : String(v))
  return { tools: !!d.tools, vision: !!d.vision, json_mode: !!d.json_mode, context: s(d.context_length), maxOut: s(d.max_output), ttft: s(d.ttft_p50_ms) }
}

function parseIntField(s: string): number | null | 'bad' {
  const t = s.trim().replace(/[,_\s]/g, '')
  if (!t) return null
  const m = /^(\d+)([kKmM]?)$/.exec(t)
  if (!m) return 'bad'
  let v = Number(m[1])
  if (m[2] === 'k' || m[2] === 'K') v *= 1000
  if (m[2] === 'm' || m[2] === 'M') v *= 1_000_000
  return Number.isSafeInteger(v) ? v : 'bad'
}

/** 校验表单，返回第一条错误（无错为 null）。catalogCtx：目录模型上下文长度；embed：向量、重排模型只能声明上下文 */
export function checkCapsForm(f: CapsForm, opts: { catalogCtx?: number | null; embed?: boolean } = {}): string | null {
  const ctx = parseIntField(f.context)
  const out = parseIntField(f.maxOut)
  const ttft = parseIntField(f.ttft)
  if (opts.embed && (f.tools || f.vision || f.json_mode || out !== null || ttft !== null)) return '向量、重排模型只能声明上下文长度'
  if (ctx === 'bad' || out === 'bad' || ttft === 'bad') return '请填写正整数（可写 128K、1M）'
  if (ctx !== null) {
    if (ctx < 1 || ctx > CAP_LIMITS.context) return `上下文长度须在 1～${CAP_LIMITS.context.toLocaleString('en-US')} token 之间`
    if (opts.catalogCtx && ctx > opts.catalogCtx) return `上下文长度不能超过模型目录的 ${opts.catalogCtx.toLocaleString('en-US')} token`
  }
  if (out !== null) {
    if (out < 1 || out > CAP_LIMITS.maxOutput) return `最大输出须在 1～${CAP_LIMITS.maxOutput.toLocaleString('en-US')} token 之间`
    if (ctx !== null && out > ctx) return '最大输出不能超过声明的上下文长度'
  }
  if (ttft !== null && (ttft < 1 || ttft > CAP_LIMITS.ttftMs)) return `目标首字延迟须在 1～${CAP_LIMITS.ttftMs.toLocaleString('en-US')} 毫秒之间`
  return null
}

/** 表单 → 请求体（先 checkCapsForm 通过再调用） */
export function formToDecl(f: CapsForm): CapsDecl {
  const n = (s: string) => {
    const v = parseIntField(s)
    return v === 'bad' ? null : v
  }
  return { tools: f.tools, vision: f.vision, json_mode: f.json_mode, context_length: n(f.context), max_output: n(f.maxOut), ttft_p50_ms: n(f.ttft) }
}

/** 两份声明是否相同（没改就不发请求） */
export function sameDecl(a: CapsDecl | null | undefined, b: CapsDecl | null | undefined): boolean {
  const z = (d: CapsDecl | null | undefined): CapsDecl => d ?? { tools: false, vision: false, json_mode: false, context_length: null, max_output: null, ttft_p50_ms: null }
  const x = z(a)
  const y = z(b)
  return (
    !!x.tools === !!y.tools &&
    !!x.vision === !!y.vision &&
    !!x.json_mode === !!y.json_mode &&
    (x.context_length ?? null) === (y.context_length ?? null) &&
    (x.max_output ?? null) === (y.max_output ?? null) &&
    (x.ttft_p50_ms ?? null) === (y.ttft_p50_ms ?? null)
  )
}

/** 表单有没有填任何声明（向导里显示「已声明 x 项」） */
export function declCount(f: CapsForm): number {
  return [f.tools, f.vision, f.json_mode, !!f.context.trim(), !!f.maxOut.trim(), !!f.ttft.trim()].filter(Boolean).length
}
