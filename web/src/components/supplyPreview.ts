import type { CallLog, CallLogDetail } from '../api/console/usage'

export type CallType = CallLog['call_type']

export interface SupplySummary {
  listings: number
  sellers: number
  backup_listings: number
  other_sellers: number
  backup_error?: string
  unconfirmed?: number
  pin_conflict?: boolean
  cooling?: number
  cooling_kept?: number
  pinned_cooling?: boolean
  cooling_shared?: boolean
  cooling_mixed?: boolean
  cooling_due?: number
  cooling_probation?: number
  pinned_recovery?: 'due' | 'probation'
  cooling_check_seconds?: number
  recovering?: number
  error_code?: string
  message?: string
  help?: string
}

export function exampleCallType(kind: string | null | undefined, protocol: string, lang: string): CallType {
  if (kind === 'embedding') return 'embeddings'
  if (kind === 'rerank') return 'rerank'
  if (protocol === 'anthropic') return 'messages'
  return lang === 'responses' || lang === 'codex' ? 'responses' : 'chat'
}

export function supplyText(s: SupplySummary, pinned: boolean, smart: boolean) {
  if (s.error_code || !s.listings) return s.message || '当前条件下暂无可用报价'
  if (pinned && s.pin_conflict) return '指定报价不支持所选能力，请换报价'
  if (!pinned) return `${s.listings} 条报价 · ${s.sellers} 家卖家` + (s.sellers === 1 ? '，仅一家供给' : '')
  const selected = s.pinned_cooling || s.pinned_recovery === 'due' ? '仍按指定报价尝试' : '指定报价可选'
  if (!smart) return `${selected}，失败时不切换`
  if (!s.backup_listings) return `${selected}，暂无可切换报价`
  const other = s.other_sellers ? `含 ${s.other_sellers} 家其他卖家` : '均为同一卖家'
  return `${selected}，另有 ${s.backup_listings} 条备选，${other}`
}

export function coolingText(s: SupplySummary, type: CallType, stream = false) {
  if (s.error_code || !s.listings) return ''
  const notes: string[] = []
  if (s.pinned_cooling) notes.push('指定报价正在冷却')
  if (s.cooling) notes.push(`已暂避 ${s.cooling} 条冷却中的报价`)
  if (s.cooling_kept) notes.push(`原路由保留 ${s.cooling_kept} 条冷却中的报价`)
  if (s.recovering) notes.push(`其中 ${s.recovering} 条正在验证恢复`)
  if (s.cooling_check_seconds) notes.push(`约 ${s.cooling_check_seconds} 秒后可重新检查`)
  const due = s.pinned_recovery === 'due'
  const observing = s.pinned_recovery === 'probation'
  if (due) notes.push('指定报价冷却结束，待下次调用验证')
  if (observing) notes.push('指定报价已恢复，观察中')
  const otherDue = (s.cooling_due ?? 0) - Number(due)
  const otherObserving = (s.cooling_probation ?? 0) - Number(observing)
  if (otherDue > 0) notes.push(`${otherDue} 条冷却结束，待下次调用验证`)
  if (otherObserving > 0) notes.push(`${otherObserving} 条已恢复，观察中`)
  if (!notes.length) return ''
  const scope = s.cooling_mixed ? '共享与本机状态' : s.cooling_shared ? '网关共享' : '当前网关'
  const protocol = { chat: 'Chat', messages: 'Messages', responses: 'Responses', embeddings: '向量', rerank: '重排' }[type]
  const mode = type === 'embeddings' || type === 'rerank' ? '' : stream ? '流式' : '非流式'
  return `${scope} · ${protocol}${mode ? ' ' + mode : ''} · ${notes.join('，')}。`
}

export interface Workload {
  stream?: boolean
  input: string
  max: string
  tools: boolean
  vision: boolean
  json: boolean
}

export function previewWorkload(w: Workload, type: CallType) {
  const query: Record<string, number> = {}
  const tags: string[] = []
  if (type === 'embeddings' || type === 'rerank') return { query, tags }
  for (const [key, label, raw] of [['input_tokens', '输入', w.input], ['max_tokens', '输出上限', w.max]] as const) {
    const value = raw.trim()
    if (!value) continue
    if (!/^\d+$/.test(value) || Number(value) < 1 || Number(value) > 2147483647) {
      return { error: label + '请填写 1 至 2147483647 的整数，也可留空', query: {}, tags: [] }
    }
    query[key] = Number(value)
    tags.push(label + ' ' + Number(value).toLocaleString('zh-CN'))
  }
  for (const [key, label] of [['stream', '流式'], ['tools', '工具'], ['vision', '图片'], ['json', 'JSON']] as const) {
    if (w[key] && !(type === 'messages' && key === 'json')) {
      query[key] = 1
      tags.push(label)
    }
  }
  return { query, tags }
}

// 不把扣费输入、跳过的计数或备用模型的计数当成原模型输入。
export function receiptInput(d: Pick<CallLogDetail, 'meter' | 'model_code' | 'requested_model_code'>) {
  if (d.requested_model_code && d.requested_model_code !== d.model_code) return
  const m = d.meter
  const n = m?.platform_input_tokens
  if (m && !m.count_skipped && !m.in_uncalibrated && n && Number.isSafeInteger(n) && n > 0) return n
}

type Receipt = Pick<CallLogDetail, 'success' | 'billing_state' | 'error_code' | 'model_code' | 'api_key_id' |
  'requested_model_code' | 'requested_listing_short_code' | 'fallback_allowed' | 'stream' | 'status_code' | 'route_mode'>

// 只复用回执中明确记录的意图。旧记录的最终交付挂牌不能当成买家指定。
export function recoveryPlan(log: Receipt) {
  const model = log.requested_model_code || log.model_code
  const supplyIssue = ['no_available_channel', 'no_official_listing', 'no_native_listing', 'no_clean_listing', 'route_preference_conflict'].includes(log.error_code || '')
  if (log.success || !model || model === '-' || log.billing_state === 'probe' || log.error_code?.startsWith('content_') ||
    (log.billing_state === 'blocked' && !supplyIssue)) return null
  const pin = log.requested_listing_short_code
  const key = log.route_mode === 'pinned' && !pin ? null : log.api_key_id
  const charged = log.billing_state.startsWith('charged')
  const caution = charged ? '这次已计费，请先核对扣费和已收到的内容，重新调用可能再次计费。'
    : log.stream ? '请先核对已收到的内容，避免重复调用。'
    : log.status_code === 429 ? '请按响应中的 Retry-After 等待，避免连续重试。' : ''
  return { model, key, name: pin ? model + '@' + pin : model, smart: !!pin && log.fallback_allowed === true, caution }
}

// 浏览器历史仅传不透明 ID。必须同时匹配当前报价和当前账号可选的 Key。
export function repeatKeyFor<T extends { id: string }>(state: unknown, model: string, listing: string | undefined, keys: readonly T[]) {
  if (!listing || !state || typeof state !== 'object') return
  if (!('model' in state && 'listing' in state && 'id' in state) || state.model !== model || state.listing !== listing) return
  return keys.find(k => k.id === state.id)
}
