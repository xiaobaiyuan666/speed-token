/**
 * 按请求 ID 搜不到时（列表为空、但 /buy/lookup 查到了用量记录），说清是哪一项筛选把它挡住了（审查修正）。
 * lookup 接口只按请求 ID 查，不管其他筛选；所以前端拿返回的时间、Key、模型、卖家、成功与否、计费状态和当前筛选逐项比。
 * 纯函数，不依赖 Vue，供 tests/usage-lookup.test.ts 直接测。
 */
export interface LookupFacts {
  /** 请求所在的自然日 YYYY-MM-DD（由调用方按本地时间换算） */
  day: string
  api_key_id?: string | null
  listing_id?: string | null
  model_code?: string
  success: boolean
  billing_state?: string
}
export interface LookupFilters {
  from: string
  to: string
  key: string
  listing: string
  model: string
  status: '' | 'success' | 'failed' | 'blocked'
  billing: string
}

const STATUS_TEXT = { success: '成功', failed: '失败', blocked: '已拦截' } as const

function statusOf(f: LookupFacts): 'success' | 'failed' | 'blocked' {
  if (f.billing_state === 'blocked') return 'blocked'
  return f.success ? 'success' : 'failed'
}

/** 返回挡住这条请求的筛选项（中文短语）；空数组 = 没找出是哪一项。 */
export function lookupMismatch(l: LookupFacts, f: LookupFilters): string[] {
  const out: string[] = []
  if (l.day && (l.day < f.from || l.day > f.to)) out.push('时间范围')
  if (f.key && l.api_key_id && f.key !== l.api_key_id) out.push('API Key')
  if (f.model && l.model_code && f.model !== l.model_code) out.push('模型')
  if (f.listing && f.listing !== (l.listing_id ?? '')) out.push('卖家')
  if (f.status) {
    const s = statusOf(l)
    // 「失败」筛选包含被拦截的（与列表接口同口径：billing_state 2、3）
    const hit = f.status === 'failed' ? s !== 'success' : s === f.status
    if (!hit) out.push(`状态（该请求为「${STATUS_TEXT[s]}」）`)
  }
  if (f.billing && l.billing_state && f.billing !== l.billing_state) out.push('计费状态')
  return out
}

/** 提示文字：「被当前筛选里的 xx 挡住了」；找不出是哪一项时写「被当前筛选条件过滤掉了」。 */
export function lookupMismatchText(l: LookupFacts, f: LookupFilters): string {
  const m = lookupMismatch(l, f)
  return m.length ? `该请求不符合当前筛选条件（${m.join('、')}），请调整筛选。` : '该请求不符合当前筛选条件，请清空筛选后重试。'
}

/**
 * 在「请求 ID」（平台 ID 前缀匹配）模式下搜的其实是自己的追踪号（lookup 按 client_request_id 兜底匹配上了，审查修正）：
 * 列表为空的真正原因是搜索模式不对，不是筛选。提示切到「我的追踪号」；若当前筛选也确实挡住，再补一句。
 */
export function clientIdHintText(l: LookupFacts, f: LookupFilters): string {
  const m = lookupMismatch(l, f)
  const base = '该 ID 为自定义请求 ID，请切换查询方式'
  return m.length ? `${base}，并调整筛选条件（${m.join('、')}）。` : `${base}。`
}
