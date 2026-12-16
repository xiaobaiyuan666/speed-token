/**
 * 路由偏好补齐、跨模型回退链、缓存节省的纯函数。测试见 web/tests/route-prefs.test.ts（node --test）。
 * 只做展示与输入预检；校验以后端为准（server/internal/apikey/routeprefs.go、routes.go）。
 */
import type { ModelPriceCap, RoutePrefsPatch, RoutePrefsView, RouteSort, SellerRef, VendorCaps, VendorRow } from '@/api/console/routing'

/** 这把 Key 是否设了单独路由（Key 级来源偏好、Key 级路由偏好、自定义路由任一项）。路由配置页顶部据此显示「当前有 N 个 Key 设了单独路由」 */
export function hasOwnRoute(k: {
  route_source?: string
  custom_route_models?: string[]
  route_summary?: { source_from?: string; custom_models?: number; key_prefs?: boolean }
}): boolean {
  const s = k.route_summary
  if (s) return s.source_from === 'key' || s.source_from === 'both' || (s.custom_models ?? 0) > 0 || !!s.key_prefs
  return k.route_source === 'official_only' || (k.custom_route_models?.length ?? 0) > 0
}

export const ROUTE_SELLERS_MAX = 50
export const MODEL_CAPS_MAX = 50
export const FALLBACK_MODELS_MAX = 2

export const SORT_OPTIONS: { value: RouteSort; label: string; desc: string }[] = [
  { value: 'balanced', label: '智能均衡', desc: '综合价格、成功率与响应速度自动分配，适合大多数场景。' },
  { value: 'price', label: '低价优先', desc: '优先使用在售价格最低的挂牌，失败时依次切换。' },
  { value: 'stable', label: '稳定优先', desc: '优先使用近 24 小时成功率高、响应快的挂牌，价格可能略高。' },
  { value: 'ttft', label: '首 Token 延迟优先', desc: '按近 24 小时首 Token 延迟中位数从低到高，无数据的挂牌排在最后' },
  { value: 'throughput', label: '吞吐优先', desc: '按输出吞吐（Token/s）从高到低，无数据的挂牌排在最后' },
]

export function sortLabel(s: RouteSort | null | undefined): string {
  return SORT_OPTIONS.find((o) => o.value === (s ?? 'balanced'))?.label ?? '智能均衡'
}

/* ---- 路由配置简化：三张路由方式卡片 + 折扣上限 ---- */

export type RouteMode = 'balanced' | 'price' | 'stable'

/** 路由方式卡片（智能均衡为默认）；首 Token 延迟优先、吞吐优先放在高级设置 */
export const ROUTE_MODES = SORT_OPTIONS.filter((o) => o.value === 'balanced' || o.value === 'price' || o.value === 'stable') as {
  value: RouteMode
  label: string
  desc: string
}[]
/** 高级设置里的排序 */
export const ADVANCED_SORTS = SORT_OPTIONS.filter((o) => o.value === 'ttft' || o.value === 'throughput')

/** 当前排序对应的卡片：没设为智能均衡；ttft / throughput（高级设置中的排序）不对应任何卡片，返回 null */
export function routeMode(sort: RouteSort | null | undefined): RouteMode | null {
  const s = sort ?? 'balanced'
  return s === 'balanced' || s === 'price' || s === 'stable' ? s : null
}

export const DISCOUNT_MIN = 1
export const DISCOUNT_MAX = 10
export const DISCOUNT_STEP = 0.5
const RATIO_NONE = 1_000_000

/** 比例 ppm → 折数（1～10，步长 0.5）；没设、0 或 ≥ 10 折为 10（不限） */
export function ratioToDiscount(ppm: number | null | undefined): number {
  if (!ppm || ppm <= 0 || ppm >= RATIO_NONE) return DISCOUNT_MAX
  return Math.round(ppm / 50_000) / 2
}

/** 折数 → 比例 ppm（按 0.5 折取整并限制在 1～10 折） */
export function discountToRatio(d: number): number {
  const v = Math.min(DISCOUNT_MAX, Math.max(DISCOUNT_MIN, Math.round((Number.isFinite(d) ? d : DISCOUNT_MAX) * 2) / 2))
  return Math.round(v * 2) * 50_000
}

/** 「最高 5 折」/「最高 6.5 折」；不限返回「不限」 */
export function discountText(ppm: number | null | undefined): string {
  const d = ratioToDiscount(ppm)
  return d >= DISCOUNT_MAX ? '不限' : `最高 ${d} 折`
}

/** 编辑中的折数表（厂商 → 折数）→ 提交的 vendor_caps（10 折不提交） */
export function discountsToCaps(d: Record<string, number>): VendorCaps {
  const out: VendorCaps = {}
  for (const [v, n] of Object.entries(d)) {
    const r = discountToRatio(n)
    if (r < RATIO_NONE) out[v] = r
  }
  return out
}

/** 折扣上限一句话：「DeepSeek 最高 5 折 · 智谱 最高 3 折」；都不限返回空串 */
export function vendorCapsSummary(caps: VendorCaps | null | undefined): string {
  return Object.entries(caps ?? {})
    .filter(([, r]) => r > 0 && r < RATIO_NONE)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([v, r]) => `${v} ${discountText(r)}`)
    .join(' · ')
}

/** 折扣上限的厂商行：接口给的在售厂商，再补上已设了上限但当前没有在售挂牌的厂商（排在最后，便于改回不限） */
export function vendorRows(vendors: VendorRow[] | null | undefined, caps: VendorCaps | null | undefined): VendorRow[] {
  const rows = [...(vendors ?? [])]
  const seen = new Set(rows.map((r) => r.vendor))
  for (const v of Object.keys(caps ?? {}).sort()) {
    if (!seen.has(v)) rows.push({ vendor: v, models: 0, ref_models: 0 })
  }
  return rows
}

export function emptyPrefs(): RoutePrefsView {
  return {
    allow_sellers: null,
    exclude_sellers: null,
    max_price_in_micros_per_m: null,
    max_price_out_micros_per_m: null,
    model_caps: null,
    sort: null,
    no_retention: null,
    no_training: null,
    vendor_caps: null,
  }
}

/** 单价上限输入（元 / 百万 token，最多 4 位小数）→ 微元；空串 = 不限（0）；非法返回 null */
export function capInputToMicros(input: string): number | null {
  const s = input.trim().replace(/,/g, '')
  if (s === '') return 0
  const m = /^(\d+)(?:\.(\d{0,4}))?$/.exec(s)
  if (!m) return null
  const v = Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(4, '0') || '0') * 100
  return Number.isSafeInteger(v) ? v : null
}

/** 微元 → 输入框里的元（不限 / null 为空串） */
export function microsToCapInput(v: number | null | undefined): string {
  if (!v) return ''
  const yuan = Math.floor(v / 1_000_000)
  const frac = String(v % 1_000_000).padStart(6, '0').slice(0, 4).replace(/0+$/, '')
  return frac ? `${yuan}.${frac}` : String(yuan)
}

function yuanText(v: number): string {
  const s = microsToCapInput(v)
  return s ? `¥${s}` : '不限'
}

/** 单价上限一句话：「输入 ≤ ¥2 · 输出 ≤ ¥8」；两项都不限返回空串 */
export function capText(inMicros: number | null | undefined, outMicros: number | null | undefined): string {
  const parts: string[] = []
  if (inMicros) parts.push(`输入 ≤ ${yuanText(inMicros)}`)
  if (outMicros) parts.push(`输出 ≤ ${yuanText(outMicros)}`)
  return parts.join(' · ')
}

function sellerSummary(p?: RoutePrefsView | null): string[] {
  const on: string[] = []
  if (p?.allow_sellers != null) on.push(p.allow_sellers.length ? `只选 ${p.allow_sellers.length} 个卖家` : '放行名单为空')
  if (p?.exclude_sellers?.length) on.push(`排除 ${p.exclude_sellers.length} 个卖家`)
  return on
}

/** 偏好摘要（「排除 2 个卖家 · 价格优先 · 只用不留存」）；全是默认返回空串 */
export function prefsSummary(p: RoutePrefsView | null | undefined): string {
  if (!p) return ''
  const on = sellerSummary(p)
  const cap = capText(p.max_price_in_micros_per_m, p.max_price_out_micros_per_m)
  if (cap) on.push(`单价上限 ${cap}`)
  if (p.model_caps?.length) on.push(`${p.model_caps.length} 个模型单独限价`)
  if (p.sort && p.sort !== 'balanced') on.push(sortLabel(p.sort))
  const vc = vendorCapsSummary(p.vendor_caps)
  if (vc) on.push(`折扣上限 ${vc}`)
  if (p.no_retention) on.push('只用不留存')
  if (p.no_training) on.push('只用不训练')
  return on.join(' · ')
}

/** 这份偏好有没有任何一项设了（Key 级：有 = 单独设置，没有 = 使用账户路由配置） */
export function prefsSet(p: RoutePrefsView | null | undefined): boolean {
  return !!p && Object.values(p).some((v) => v !== null && v !== undefined)
}

/* ---- 路由配置「高级设置」折叠：什么时候自动展开、收起时一行摘要列出非默认的高级项 ---- */

export interface AdvancedState {
  route_source?: 'any' | 'official_only'
  self_only?: boolean
  allow_overhead?: boolean
  prefs?: RoutePrefsView | null
}

/** 默认收起；地址带 ?adv=1（错误提示里的改法链接直达）时展开 */
export function shouldOpenAdvanced(_v: AdvancedState | null | undefined, adv: unknown): boolean {
  return adv === '1' || (Array.isArray(adv) && adv.includes('1'))
}

/** 收起时的一行摘要：非默认的高级项；都是默认返回空串 */
export function advancedSummary(v: AdvancedState | null | undefined): string {
  const on: string[] = []
  const p = v?.prefs
  if (v?.route_source === 'official_only') on.push('只用官方直连')
  on.push(...sellerSummary(p))
  const cap = capText(p?.max_price_in_micros_per_m, p?.max_price_out_micros_per_m)
  if (cap) on.push(`单价上限 ${cap}`)
  if (p?.model_caps?.length) on.push(`${p.model_caps.length} 个模型单独限价`)
  if (p?.sort && routeMode(p.sort) === null) on.push(`排序：${sortLabel(p.sort)}`)
  if (p?.no_retention) on.push('只用不留存')
  if (p?.no_training) on.push('只用不训练')
  if (v?.self_only) on.push('只用自营')
  if (v?.allow_overhead) on.push('允许附加提示词')
  return on.join(' · ')
}

export type PrefKey = keyof RoutePrefsView

/** Key 级某一项的来源：key = 这把 Key 自己设了；account = 沿用账号级；default = 都没设 */
export function prefSource(key: RoutePrefsView | null | undefined, account: RoutePrefsView | null | undefined, k: PrefKey): 'key' | 'account' | 'default' {
  if (key && key[k] !== null && key[k] !== undefined) return 'key'
  if (account && account[k] !== null && account[k] !== undefined) return 'account'
  return 'default'
}

/** 编辑态 → 部分更新请求体：只带改了的项（与 base 不同的）；没有改动返回 null */
export function prefsPatch(base: RoutePrefsView, next: RoutePrefsView): RoutePrefsPatch | null {
  const out: RoutePrefsPatch = {}
  const refs = (v: SellerRef[] | null | undefined) => v?.map((s) => s.ref) ?? null
  const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b)
  if (!same(refs(base.allow_sellers), refs(next.allow_sellers))) out.allow_sellers = refs(next.allow_sellers)
  if (!same(refs(base.exclude_sellers), refs(next.exclude_sellers))) out.exclude_sellers = refs(next.exclude_sellers)
  if (base.max_price_in_micros_per_m !== next.max_price_in_micros_per_m) out.max_price_in_micros_per_m = next.max_price_in_micros_per_m
  if (base.max_price_out_micros_per_m !== next.max_price_out_micros_per_m) out.max_price_out_micros_per_m = next.max_price_out_micros_per_m
  const caps = (v: ModelPriceCap[] | null) => (v === null ? null : [...v].sort((a, b) => a.model_code.localeCompare(b.model_code)))
  if (!same(caps(base.model_caps), caps(next.model_caps))) out.model_caps = next.model_caps
  if (base.sort !== next.sort) out.sort = next.sort
  if (base.no_retention !== next.no_retention) out.no_retention = next.no_retention
  if (base.no_training !== next.no_training) out.no_training = next.no_training
  const vcaps = (v: VendorCaps | null | undefined) => (v == null ? null : Object.entries(v).sort(([a], [b]) => a.localeCompare(b)))
  if (!same(vcaps(base.vendor_caps), vcaps(next.vendor_caps))) out.vendor_caps = next.vendor_caps ?? null
  return Object.keys(out).length ? out : null
}

/** 往放行或排除名单添加卖家（按 ref 去重；同一卖家的不同挂牌由后端按所有者合并；超上限返回错误文案） */
export function addSellerRef(list: SellerRef[] | null, s: SellerRef): { list: SellerRef[]; error: string } {
  const cur = list ?? []
  if (cur.some((x) => x.ref === s.ref)) return { list: cur, error: '' }
  if (cur.length >= ROUTE_SELLERS_MAX) return { list: cur, error: `每份名单最多 ${ROUTE_SELLERS_MAX} 个` }
  return { list: [...cur, s], error: '' }
}

/** 跨模型回退链的前端预检：最多 2 个、不重复、不能是本模型 */
export function checkFallbackModels(model: string, list: string[]): string {
  if (list.length > FALLBACK_MODELS_MAX) return `最多选 ${FALLBACK_MODELS_MAX} 个备用模型`
  if (list.includes(model)) return '备用模型不能是它自己'
  if (new Set(list).size !== list.length) return '备用模型重复'
  return ''
}

/** 回退链一句话：「gpt-4o → gpt-4o-mini → claude-haiku」 */
export function fallbackChainText(model: string, list: string[] | null | undefined): string {
  return [model, ...(list ?? [])].join(' → ')
}

export interface CostLineItem {
  item: string
  tokens: number
  unit_price_micros_per_m: number
}

/**
 * 缓存节省（微元）：缓存读取的 token 如果按非缓存输入价计费要多付的钱 = 缓存读 token × (输入单价 − 缓存读单价) ÷ 1,000,000，
 * 四舍五入到微元；缓存读单价不低于输入单价、没有缓存读时为 0。用量明细抽屉「缓存为你节省」用。
 */
export function cacheSavedMicros(items: CostLineItem[] | null | undefined): number {
  if (!items?.length) return 0
  const input = items.find((x) => x.item === 'input')
  const cr = items.find((x) => x.item === 'cache_read')
  if (!input || !cr || cr.tokens <= 0) return 0
  const diff = input.unit_price_micros_per_m - cr.unit_price_micros_per_m
  if (diff <= 0) return 0
  return Math.round((cr.tokens * diff) / 1_000_000)
}
