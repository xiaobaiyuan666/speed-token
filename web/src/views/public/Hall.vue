<script setup lang="ts">
import { refPriceBasis, refPriceLabel } from '@/utils/legal'
import Term from '@/components/Term.vue'
import type { TableSortable } from '@arco-design/web-vue'
/**
 * 模型列表（原交易大厅）
 * - 两种视图：默认「简洁」（聚合 API 的样子：模型、上下文、在售最低价、较官方价、成功率、首字延迟、接入），
 * - 「在售最低」不写「市场最低」（广告法第 9 条）；划线参考价旁标来源、采集日期、汇率口径，取不到的不划线、不算「较官方价」。
 *   「市场视图」就是原来的交易大厅原样（4 张卡、10 列、我要卖、卖家与等级）。所有人首次都是简洁视图，
 *   之后记住本浏览器上次的选择（localStorage `st.hall.view`）；地址带 ?view=market 直接进市场视图。
 * - 行情表：GET /api/market/ticker（ETag + computed_at，按 refresh_seconds 静默轮询，304 不重绘；变化的单元格闪浅蓝底）
 * - 筛选项：GET /api/market/filters（厂商胶囊）；隐私提示条见 Hall/PrivacyBar.vue（GET /api/market/notices）
 * - 搜索、厂商、境内外、质量、输入价上限、只看有官方直连、只看自选、排序：即时生效，写进 URL 查询参数
 * - 自选：本机一份，登录后与账号合并同步（views/public/Hall/shared.ts）
 * - 「7 天走势」小图（ticker min_price_7d；只在市场视图）；两种视图都可勾选 2～4 个模型进 /compare 对比（简洁视图悬停行时出现）；
 *   有进行中的事故公告时顶部显示横幅（GET /api/market/incidents?active=1，可关闭，按事故 ID 集合记在 sessionStorage），右上角「服务状态」进 /status
 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter, type LocationQueryRaw } from 'vue-router'
import { IconSearch, IconStar, IconStarFill } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import CopyText from '@/components/CopyText.vue'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { Message } from '@arco-design/web-vue'
import { getFilters, getIncidents, getTicker, type Incident, type Ticker, type TickerRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { sellEntry } from '@/stores/workbench'
import { formatClock, formatLatency, formatNumber, formatTime, formatTokensShort, yuanToMicro } from '@/utils/format'
import { getUpcomingRaises } from '@/api/price-changes'
import { DEGRADE_PPM, ORIGIN_LABEL, TPS_HELP, ppmPercent, tpsText, useWatchlist, vendorInitial } from './Hall/shared'
import { DISCOUNT_HELP, discountText, needsRefReview, rowDiscount } from '@/utils/discount'
import PrivacyBar from './Hall/PrivacyBar.vue'
import PriceSpark from './Hall/PriceSpark.vue'
import { MAX_COMPARE, MIN_COMPARE, toggleCompare } from '@/utils/compare'
import { bannerKey, bannerText } from '@/utils/status-page'
import { shortTokens } from './ModelDetail/labels'
import { isEmbedLike, kindLabel, kindTagColor } from '@/utils/model-kind'
import { useIsMobile } from '@/composables/viewport'
import { probeHint, successFromProbe, successShown, ttftFromProbe, ttftShown } from '@/utils/quality'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const { isWatched, toggle: toggleWatch } = useWatchlist()
/** 手机宽度下两种视图都换成两行紧凑卡片（模型名 + 折扣；输入 / 输出价 + 操作），其余列不显示 */
const isMobile = useIsMobile()

/* ------------------------------------------------------------ 视图 */

type HallView = 'simple' | 'market'
const VIEW_KEY = 'st.hall.view'
function readView(): HallView {
  try {
    return localStorage.getItem(VIEW_KEY) === 'market' ? 'market' : 'simple'
  } catch {
    return 'simple'
  }
}
/** 地址里的 view 优先（方便分享市场视图），否则用本浏览器上次的选择 */
const qView = route.query.view
const view = ref<HallView>(qView === 'market' ? 'market' : qView === 'simple' ? 'simple' : readView())
const isMarket = computed(() => view.value === 'market')
function setView(v: HallView) {
  view.value = v
  try {
    localStorage.setItem(VIEW_KEY, v)
  } catch {
    /* 隐私模式等写不进去：只在本页内生效 */
  }
}
/** 顶栏「模型」「市场」都在 /hall 下：已在本页时点顶栏，组件复用不会重建，跟着地址里的 view 切 */
watch(
  () => route.query.view,
  (v) => {
    if ((v === 'market' || v === 'simple') && v !== view.value) setView(v)
  },
)

/* ------------------------------------------------------------ 数据 */

const ticker = ref<Ticker | null>(null)
const loading = ref(true)
const loadError = ref('')
let etag: string | undefined
const vendorOptions = ref<string[]>([])

/** 变化的单元格：`${model}:${field}` → 闪一下浅蓝底 */
const flashing = reactive(new Set<string>())
/** 成交量按 M 显示；有成交但不足 0.05M 时显示「<0.1M」，避免显示成 0.0M 像没成交。 */
function volumeM(n: number | null | undefined): string {
  if (n !== null && n !== undefined && n > 0 && n < 50_000) return '<0.1M'
  return formatTokensShort(n, 'M')
}

type FlashField = 'in' | 'out' | 'count' | 'success' | 'ttft' | 'volume'
const FLASH_FIELDS: Record<FlashField, (r: TickerRow) => unknown> = {
  in: (r) => r.min_price_in_micros_per_m,
  out: (r) => r.min_price_out_micros_per_m,
  count: (r) => r.listing_count,
  success: (r) => successShown(r),
  ttft: (r) => ttftShown(r),
  volume: (r) => r.volume_24h_tokens,
}
function markChanges(prev: Ticker | null, next: Ticker) {
  if (!prev) return
  const old = new Map(prev.items.map((r) => [r.model_code, r]))
  for (const row of next.items) {
    const o = old.get(row.model_code)
    if (!o) continue
    for (const [f, get] of Object.entries(FLASH_FIELDS) as [FlashField, (r: TickerRow) => unknown][]) {
      if (get(o) !== get(row)) {
        const k = `${row.model_code}:${f}`
        flashing.add(k)
        setTimeout(() => flashing.delete(k), 1600)
      }
    }
  }
}
const isFlash = (code: string, f: FlashField) => flashing.has(`${code}:${f}`)
/**
 * 在售最低价只在「纯净计费」挂牌里取，只有「买家承担」挂牌的模型最低价为空。
 * 原来显示「— / —」像是买不了；改写明只有买家承担报价，悬停说明，点进详情看卖家报价。
 */
const onlyBuyerBorne = (r: { min_price_in_micros_per_m: number | null; listing_count: number }) =>
  r.min_price_in_micros_per_m === null && r.listing_count > 0
const BUYER_BORNE_TIP =
  '该模型目前只有「买家承担」上游附加提示词的报价：单价之外每次另计固定成本，不计入在售最低价。智能路由默认不选这类挂牌，需先在「路由配置 › 高级设置」开启「允许附加提示词的挂牌」才能调用。'
/** 划线参考价的完整出处（悬停用）：缺依据或低于 1 折待复核时 null，这时不显示划线价和折扣 */
const refBasisOf = (r: TickerRow) => (needsRefReview(rowDiscount(r)) ? null : refPriceBasis(r))
/** 价格下方的短标签「官方参考价 · 采集日期」 */
const refLabelOf = (r: TickerRow) => (refBasisOf(r) ? refPriceLabel(r) : null)

async function loadTicker(silent: boolean) {
  if (!silent) loading.value = true
  try {
    const r = await getTicker(etag, { silent })
    if (r.notModified || !r.data) return
    etag = r.etag
    markChanges(ticker.value, r.data)
    ticker.value = r.data
    loadError.value = ''
    if (r.data.refresh_seconds && r.data.refresh_seconds * 1000 !== pollMs) restartPoll(r.data.refresh_seconds * 1000)
  } catch (e) {
    // 静默轮询失败不打扰；首屏失败显示错误条
    if (!ticker.value) loadError.value = isApiError(e) ? e.display : '行情加载失败'
  } finally {
    loading.value = false
  }
}

let pollMs = 60_000
let timer: ReturnType<typeof setInterval> | undefined
function restartPoll(ms: number) {
  pollMs = Math.max(10_000, ms)
  if (timer) clearInterval(timer)
  timer = setInterval(() => {
    if (document.visibilityState === 'visible') loadTicker(true)
  }, pollMs)
}
function onVisible() {
  if (document.visibilityState === 'visible' && ticker.value) loadTicker(true)
}

onMounted(async () => {
  restartPoll(pollMs)
  document.addEventListener('visibilitychange', onVisible)
  loadTicker(false)
  loadIncidents()
  getFilters({ silent: true })
    .then((r) => (vendorOptions.value = r.vendors.map((v) => v.vendor)))
    .catch(() => {})
})
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
  document.removeEventListener('visibilitychange', onVisible)
})

/* ------------------------------------------------------------ 筛选与排序（写进 URL） */

type SortField = 'model' | 'in' | 'out' | 'count' | 'success' | 'ttft' | 'volume'
const SORT_FIELDS: SortField[] = ['model', 'in', 'out', 'count', 'success', 'ttft', 'volume']
const QUALITY_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'success_99', label: '24h 成功率 ≥ 99%' },
  { value: 'success_97', label: '24h 成功率 ≥ 97%' },
  { value: 'ttft_1s', label: '首字延迟 ≤ 1s' },
]

const qs = (k: string) => {
  const v = route.query[k]
  return typeof v === 'string' ? v : ''
}
const f = reactive({
  q: qs('q'),
  vendor: qs('vendor'),
  origin: qs('origin'),
  quality: qs('quality'),
  maxIn: qs('max_in') ? Number(qs('max_in')) : (undefined as number | undefined),
  official: qs('official') === '1',
  watch: qs('watch') === '1',
  sort: (SORT_FIELDS.includes(qs('sort') as SortField) ? qs('sort') : 'volume') as SortField,
  order: (qs('order') === 'asc' ? 'asc' : 'desc') as 'asc' | 'desc',
})

watch(
  [f, view],
  () => {
    const q: LocationQueryRaw = {}
    if (view.value === 'market') q.view = 'market'
    if (f.q.trim()) q.q = f.q.trim()
    if (f.vendor) q.vendor = f.vendor
    if (f.origin) q.origin = f.origin
    if (f.quality) q.quality = f.quality
    if (f.maxIn !== undefined && f.maxIn !== null && !Number.isNaN(f.maxIn)) q.max_in = String(f.maxIn)
    if (f.official) q.official = '1'
    if (f.watch) q.watch = '1'
    if (!(f.sort === 'volume' && f.order === 'desc')) {
      q.sort = f.sort
      q.order = f.order
    }
    router.replace({ query: q })
  },
  { deep: true },
)

/** 简洁视图把「质量」「价格上限」收进「更多筛选」；地址里带了这两项时默认展开，免得筛选生效却看不见 */
const moreFilters = ref(!!(f.quality || f.maxIn !== undefined))
const moreActive = computed(() => !!(f.quality || (f.maxIn !== undefined && f.maxIn !== null)))

const hasFilter = computed(
  () => !!(f.q.trim() || f.vendor || f.origin || f.quality || (f.maxIn !== undefined && f.maxIn !== null) || f.official || f.watch),
)
function clearFilters() {
  Object.assign(f, { q: '', vendor: '', origin: '', quality: '', maxIn: undefined, official: false, watch: false })
}

const vendors = computed(() => {
  if (vendorOptions.value.length) return vendorOptions.value
  const s = new Set((ticker.value?.items ?? []).map((r) => r.vendor))
  return [...s]
})

const maxInMicro = computed(() => {
  if (f.maxIn === undefined || f.maxIn === null || Number.isNaN(f.maxIn)) return null
  const m = yuanToMicro(String(f.maxIn))
  return m === null ? null : Number(m)
})

const SORT_GET: Record<SortField, (r: TickerRow) => number | string | null> = {
  model: (r) => r.model_code,
  in: (r) => r.min_price_in_micros_per_m,
  out: (r) => r.min_price_out_micros_per_m,
  count: (r) => r.listing_count,
  success: (r) => successShown(r),
  ttft: (r) => ttftShown(r),
  volume: (r) => r.volume_24h_tokens,
}

const rows = computed(() => {
  const all = ticker.value?.items ?? []
  const kw = f.q.trim().toLowerCase()
  const list = all.filter((r) => {
    if (kw && ![r.model_code, r.display_name, r.vendor].some((s) => (s || '').toLowerCase().includes(kw))) return false
    if (f.vendor && r.vendor !== f.vendor) return false
    if (f.origin && r.origin !== f.origin) return false
    if (f.official && r.official_count <= 0) return false
    if (f.watch && !isWatched(r.model_code)) return false
    if (f.quality === 'success_99' && !((successShown(r) ?? -1) >= 990_000)) return false
    if (f.quality === 'success_97' && !((successShown(r) ?? -1) >= 970_000)) return false
    if (f.quality === 'ttft_1s' && !((ttftShown(r) ?? Infinity) <= 1000)) return false
    if (maxInMicro.value !== null && !(r.min_price_in_micros_per_m !== null && r.min_price_in_micros_per_m <= maxInMicro.value)) return false
    return true
  })
  const get = SORT_GET[f.sort]
  const dir = f.order === 'asc' ? 1 : -1
  return [...list].sort((a, b) => {
    const va = get(a)
    const vb = get(b)
    // 空值（样本不足、无价）总排在最后
    if (va === null && vb === null) return a.model_code.localeCompare(b.model_code)
    if (va === null) return 1
    if (vb === null) return -1
    const c = typeof va === 'string' ? va.localeCompare(vb as string) : (va as number) - (vb as number)
    return c !== 0 ? c * dir : a.model_code.localeCompare(b.model_code)
  })
})

const sortOrderOf = (field: SortField) => (f.sort === field ? (f.order === 'asc' ? 'ascend' : 'descend') : '')
function sortable(field: SortField): TableSortable {
  return { sortDirections: ['ascend', 'descend'] as ('ascend' | 'descend')[], sorter: true, sortOrder: sortOrderOf(field) as TableSortable['sortOrder'] }
}
function onSorter(dataIndex: string, direction: string) {
  const field = dataIndex as SortField
  if (!SORT_FIELDS.includes(field)) return
  if (!direction) {
    // Arco 第三次点击会取消排序：改为在升降序之间切换
    f.order = f.order === 'asc' ? 'desc' : 'asc'
    return
  }
  f.sort = field
  f.order = direction === 'ascend' ? 'asc' : 'desc'
}

/* ------------------------------------------------------------ 对比、事故横幅 */

const compareKeys = ref<string[]>([])
function onCompareToggle(code: string) {
  const r = toggleCompare(compareKeys.value, code)
  if (r.error) Message.warning(r.error)
  compareKeys.value = r.list
}
const inCompare = (code: string) => compareKeys.value.includes(code)
function goCompare() {
  if (compareKeys.value.length < MIN_COMPARE) return
  router.push({ path: '/compare', query: { items: compareKeys.value.join(',') } })
}

const incidents = ref<Incident[]>([])
const BANNER_KEY = 'st.hall.incident-closed'
const bannerClosed = ref<string | null>(null)
try {
  bannerClosed.value = sessionStorage.getItem(BANNER_KEY)
} catch {
  /* 忽略 */
}
const banner = computed(() => bannerText(incidents.value))
const showBanner = computed(() => !!banner.value && bannerClosed.value !== bannerKey(incidents.value))
function closeBanner() {
  bannerClosed.value = bannerKey(incidents.value)
  try {
    sessionStorage.setItem(BANNER_KEY, bannerClosed.value)
  } catch {
    /* 忽略 */
  }
}
function loadIncidents() {
  getIncidents(true, { silent: true })
    .then((r) => (incidents.value = r.items))
    .catch(() => {})
}
const watchTip = (code: string) =>
  isWatched(code) ? '取消自选' : session.loggedIn ? '加入自选（同步到账号）' : '加入自选（保存在本浏览器，登录后同步到账号）'
const watchEmptyText = computed(() => (session.loggedIn ? '暂无自选模型，可点击模型名前的星标添加' : '自选保存在本浏览器，登录后同步到账号'))
/** 手机卡片没有星标，说明改为到模型详情页添加 */
const watchEmptyTextMobile = computed(
  () => `暂无自选模型，可点开模型卡片，在模型详情页标题旁点击星标添加${session.loggedIn ? '' : '（自选保存在本浏览器，登录后同步到账号）'}`,
)

/* ------------------------------------------------------------ 操作 */

function goModel(row: TickerRow, buy = false) {
  router.push({ path: `/hall/${encodeURIComponent(row.model_code)}`, query: buy ? { buy: '1' } : undefined })
}
function onRowClick(record: Record<string, unknown>) {
  goModel(record as unknown as TickerRow)
}
/** 「我要卖」：未登录先登录并回到本页；已开通卖出进上架资产，未开通进卖家中心开通引导 */
function goSell() {
  if (!session.loggedIn) router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })
  else router.push(sellEntry(session.canSell))
}

// 简洁视图描述只留一份，props 与游客插槽共用，避免两处改漏
const simpleDesc = '一个 Key 调用全部模型，兼容 OpenAI / Anthropic 接口。'
/**
 * 游客首屏：简洁视图下未登录的访客给一个明确的主按钮「注册即可调用」，
 * 进注册页并带 redirect（与 Login / Register 同一参数名；注册成功后按 afterRegisterTarget 进快速开始，并记下来源页）。
 * 已登录用户、市场视图都不变。
 */
const showGuestCta = computed(() => !isMarket.value && !session.loggedIn)
function goRegister() {
  router.push({ path: '/register', query: { redirect: route.fullPath } })
}

/** 来源小标：列表不显示在售挂牌数后，用它代替，让来源信息不从列表消失 */
/** 账号只有赠送余额（体验额度）可用：自营模型名旁加「可用体验额度」小标 */
const giftOnly = computed(() => session.loggedIn && (session.cashBalance ?? 0) <= 0 && (session.giftBalance ?? 0) > 0)
const sourceLabel = (r: TickerRow) => (r.official_count > 0 ? '有官方直连' : '仅中转')

const summary = computed(() => ticker.value?.summary)

/**
 * 简洁视图里全部模型的成功率、首字延迟都样本不足时，两列合成一列「服务质量」写「数据积累中」，
 * 不再整列「—」；按全部在售模型判断（不随筛选变），有任意一个模型有数据就恢复两列。
 */
const qualityPending = computed(() => {
  const items = ticker.value?.items ?? []
  return items.length > 0 && items.every((r) => successShown(r) == null && ttftShown(r) == null)
})

/**
 * 市场视图统计卡数值为 0 或没有数据时不显示这张卡（「在售模型」除外，它为 0 时整页是空状态）。
 * 卡片数变了，网格列数跟着变（--n）。
 */
const statCards = computed(() => {
  const s = summary.value
  if (!s) return []
  const cards: { label: string; value: string }[] = [{ label: '在售模型', value: formatNumber(s.model_count) }]
  if (s.listing_count > 0) cards.push({ label: '在售挂牌', value: formatNumber(s.listing_count) })
  if ((s.volume_24h_tokens ?? 0) > 0) cards.push({ label: '24h 成交量', value: volumeM(s.volume_24h_tokens) })
  if (s.success_rate_24h_ppm != null) cards.push({ label: '24h 平均成功率', value: ppmPercent(s.success_rate_24h_ppm) })
  return cards
})

/**
 * 简洁视图的市场动态行：一行字，不恢复统计卡。
 * 降价数：min_price_7d 末两天（当天最低综合单价）比，降 1% 以上算；涨价预告数：/market/price-changes 的 total。
 */
const dropsToday = computed(() =>
  (ticker.value?.items ?? []).filter((r) => {
    const v = r.min_price_7d ?? []
    const last = v[v.length - 1]
    const prev = v[v.length - 2]
    return typeof last === 'number' && typeof prev === 'number' && prev > 0 && last < prev * 0.99
  }).length,
)
const raiseCount = ref<number | null>(null)
onMounted(() => {
  getUpcomingRaises({ page_size: 1 }, { silent: true })
    .then((r) => (raiseCount.value = r.total))
    .catch(() => (raiseCount.value = null))
})
const refreshSec = computed(() => ticker.value?.refresh_seconds || 60)

/**
 * 平台能力条（只在简洁视图）：首页第一屏先说平台做了什么，再是披露与表格。每一条都由当前数据或已上线的机制支撑，
 * 没有数据支撑的不出（比如没有任何模型有多个挂牌时，不写「多挂牌自动切换」）；不写折扣、不写卖家数量。
 */
const valuePoints = computed(() => {
  const t = ticker.value
  if (!t || !t.items.length) return []
  const pts: { title: string; text: string }[] = []
  if (t.summary.listing_count > 0)
    pts.push({ title: '验真后上架', text: `${formatNumber(t.summary.listing_count)} 个在售挂牌都通过了 7 组验真检测，在售期间持续抽检` })
  let n = 0
  let ok = 0
  for (const r of t.items) {
    if (r.probe_success_rate_24h_ppm != null && (r.probe_n_24h ?? 0) > 0) {
      n += r.probe_n_24h!
      ok += r.probe_success_rate_24h_ppm * r.probe_n_24h!
    }
  }
  if (n > 0) pts.push({ title: '质量数据公开', text: `近 24 小时平台探测 ${formatNumber(n)} 次，成功率 ${ppmPercent(Math.round(ok / n))}` })
  const multi = t.items.filter((r) => r.listing_count > 1).length
  if (multi > 0) pts.push({ title: '多挂牌自动切换', text: `${multi} 个模型有多个挂牌供应，智能路由按价格与质量选择，失败时自动切换` })
  pts.push({ title: '平台独立计量', text: '每次调用由平台独立计数并与上游上报核对，上游上报偏高时按平台计数计费' })
  pts.push({ title: '统一余额与账单', text: '一个 Key、一个余额调用全部模型，按实际用量计费' })
  return pts
})
</script>

<template>
  <div class="st-page hall">
    <PageHeader
      title="模型"
      :description="isMarket ? '在售模型的最低价、供给与服务质量。' : simpleDesc"
    >
      <!-- 游客多一行计费说明：只写计费细则第一、四节能对上的事实——充值后按每次调用的实际用量从余额扣（余额不足即拦截，第四节）、无包月；不写体验额度（发放有条件） -->
      <template v-if="showGuestCta" #description>
        {{ simpleDesc }}
        <span class="hall__guest-line">充值后按每次调用的实际用量从账户余额扣费，没有月费 · <router-link to="/help/billing" class="hall__foot-link">计费细则</router-link></span>
      </template>
      <template #extra>
        <!-- 游客主按钮：只在简洁视图、未登录时出现 -->
        <a-button v-if="showGuestCta" type="primary" @click="goRegister">注册即可调用</a-button>
        <!-- 简洁 / 市场视图切换「我要卖」「卖家与等级」（卖家列表入口）只在市场视图 -->
        <template v-if="isMarket">
          <a-button @click="router.push('/sellers')">卖家与等级</a-button>
          <a-tooltip :disabled="session.canSell" content="卖出前要先实名。个人实名的卖出收入只能转入余额在平台消费，暂不能提现；要结算到银行账户请用企业实名。">
            <a-button type="primary" @click="goSell">我要卖</a-button>
          </a-tooltip>
        </template>
        <a-button @click="router.push('/status')">服务状态</a-button>
        <a-radio-group :model-value="view" type="button" class="hall__view" @change="(v) => setView(v as HallView)">
          <a-radio value="simple">简洁视图</a-radio>
          <a-radio value="market">市场视图</a-radio>
        </a-radio-group>
      </template>
    </PageHeader>

    <!-- 平台能力条（只在简洁视图）：放在披露条之前，第一屏先说平台做了什么 -->
    <ul v-if="!isMarket && valuePoints.length" class="hall__values" :style="{ '--n': valuePoints.length }">
      <li v-for="p in valuePoints" :key="p.title" class="hall__value">
        <div class="hall__value-title">{{ p.title }}</div>
        <div class="hall__value-text">{{ p.text }}</div>
      </li>
    </ul>

    <!-- 隐私提示条（模型列表顶部）：后台正式文案；简洁视图默认折成首行 +「展开」 -->
    <PrivacyBar :fold="!isMarket" />

    <!-- 进行中的事故公告 -->
    <a-alert v-if="showBanner" type="warning" closable class="hall__incident" @close="closeBanner">
      {{ banner }}
      <template #action><a-link @click="router.push('/status')">查看服务状态</a-link></template>
    </a-alert>

    <!-- 窄条卡片（只在市场视图）；数值为 0 或没有数据的卡不显示 -->
    <div v-if="isMarket && statCards.length" class="hall__stats" :style="{ '--n': statCards.length }">
      <div v-for="c in statCards" :key="c.label" class="hall__stat">
        <div class="hall__stat-label">{{ c.label }}</div>
        <div class="hall__stat-value st-num">{{ c.value }}</div>
      </div>
    </div>

    <!-- 市场动态（只在简洁视图） -->
    <div v-if="!isMarket && ticker" class="hall__pulse">
      <span class="hall__pulse-dot" aria-hidden="true" />
      <span>{{ formatTime(ticker.computed_at, 'HH:mm') }} 更新</span>
      <!-- 数值为 0 的动态段不显示 -->
      <template v-if="summary?.model_count">
        <span class="hall__pulse-sep">·</span>
        <span>在售 {{ formatNumber(summary.model_count) }} 个模型</span>
      </template>
      <template v-if="dropsToday > 0">
        <span class="hall__pulse-sep">·</span>
        <span class="is-down">今日 {{ dropsToday }} 个模型降价</span>
      </template>
      <!-- 调价预告放在右侧，使用次要颜色。 -->
      <span class="hall__pulse-market">
        <a-link v-if="raiseCount" class="hall__pulse-link hall__pulse-minor" @click="router.push('/price-changes')">{{ raiseCount }} 条调价预告</a-link>
        <span v-if="raiseCount" class="hall__pulse-sep">·</span>
        <a-link class="hall__pulse-link" @click="setView('market')">市场视图 ›</a-link>
      </span>
    </div>

    <div class="st-card hall__card">
      <a-alert v-if="loadError" type="error" class="hall__error">
        {{ loadError }}
        <template #action><a-button size="mini" @click="loadTicker(false)">重试</a-button></template>
      </a-alert>

      <!-- 筛选：市场视图照原样 -->
      <div v-if="isMarket" class="hall__filters">
        <div class="hall__filter-row">
          <a-input v-model="f.q" allow-clear placeholder="搜索模型名、厂商" class="hall__search">
            <template #prefix><IconSearch /></template>
          </a-input>
          <span class="hall__filter-label">厂商：</span>
          <a-radio-group v-model="f.vendor" type="button" size="small">
            <a-radio value="">全部</a-radio>
            <a-radio v-for="v in vendors" :key="v" :value="v">{{ v }}</a-radio>
          </a-radio-group>
        </div>
        <div class="hall__filter-row">
          <span class="hall__filter-label">产地：</span>
          <a-radio-group v-model="f.origin" type="button" size="small">
            <a-radio value="">全部</a-radio>
            <a-radio value="domestic">境内</a-radio>
            <a-radio value="overseas">境外</a-radio>
          </a-radio-group>
          <span class="hall__filter-label">质量：</span>
          <a-select v-model="f.quality" size="small" class="hall__quality" style="width: 168px" :options="QUALITY_OPTIONS" />
          <span class="hall__filter-label">价格：</span>
          <a-input-number
            v-model="f.maxIn"
            size="small"
            class="hall__price"
            :min="0"
            :precision="2"
            :step="1"
            allow-clear
            placeholder="输入价不高于"
          >
            <template #prefix>¥</template>
          </a-input-number>
          <a-checkbox v-model="f.official">只看有官方直连的</a-checkbox>
          <a-checkbox v-model="f.watch">只看自选</a-checkbox>
          <a-link v-if="hasFilter" class="hall__clear" @click="clearFilters">清除筛选</a-link>
        </div>
      </div>

      <!-- 筛选：简洁视图（搜索、厂商、产地、只看官方直连、只看自选；质量、价格上限收进「更多筛选」） -->
      <div v-else class="hall__filters">
        <div class="hall__filter-row">
          <a-input v-model="f.q" allow-clear placeholder="搜索模型名、厂商" class="hall__search">
            <template #prefix><IconSearch /></template>
          </a-input>
          <!-- 标签与下拉框成组，手机上换行时不再把「产地：」和它的下拉框拆到两行 -->
          <span class="hall__fg">
            <span class="hall__filter-label">厂商：</span>
            <a-select v-model="f.vendor" size="small" class="hall__select" placeholder="全部">
              <a-option value="">全部</a-option>
              <a-option v-for="v in vendors" :key="v" :value="v">{{ v }}</a-option>
            </a-select>
          </span>
          <span class="hall__fg">
            <span class="hall__filter-label">产地：</span>
            <a-select v-model="f.origin" size="small" class="hall__select" placeholder="全部">
              <a-option value="">全部</a-option>
              <a-option value="domestic">境内</a-option>
              <a-option value="overseas">境外</a-option>
            </a-select>
          </span>
          <a-checkbox v-model="f.official">只看官方直连</a-checkbox>
          <a-checkbox v-model="f.watch">只看自选</a-checkbox>
          <a-link class="hall__more" @click="moreFilters = !moreFilters">
            更多筛选<span v-if="moreActive && !moreFilters" class="hall__more-dot" />
          </a-link>
          <a-link v-if="hasFilter" class="hall__clear" @click="clearFilters">清除筛选</a-link>
        </div>
        <div v-if="moreFilters" class="hall__filter-row">
          <span class="hall__filter-label">质量：</span>
          <a-select v-model="f.quality" size="small" class="hall__quality" style="width: 168px" :options="QUALITY_OPTIONS" />
          <span class="hall__filter-label">价格上限：</span>
          <a-input-number
            v-model="f.maxIn"
            size="small"
            class="hall__price"
            :min="0"
            :precision="2"
            :step="1"
            allow-clear
            placeholder="输入价不高于"
          >
            <template #prefix>¥</template>
          </a-input-number>
        </div>
      </div>

      <!-- 首屏骨架 -->
      <a-skeleton v-if="loading && !ticker" animation class="hall__skeleton">
        <a-skeleton-line :rows="6" :line-height="36" />
      </a-skeleton>

      <!-- 平台没有任何在售挂牌：「上架模型」按钮只在市场视图 -->
      <EmptyState
        v-else-if="ticker && ticker.items.length === 0"
        title="暂无在售模型"
        :description="isMarket ? '上架模型接口后将在此展示' : '暂无可调用的模型'"
      >
        <a-button v-if="isMarket" type="primary" @click="goSell">上架模型</a-button>
      </EmptyState>

      <!-- 手机：两种视图都用两行紧凑卡片，点卡片进模型详情 -->
      <template v-else-if="ticker && isMobile">
        <div class="hall__mlist">
          <EmptyState v-if="!rows.length" compact title="没有符合条件的模型" :description="f.watch ? watchEmptyTextMobile : '请调整筛选条件'">
            <a-button size="small" @click="clearFilters">清除筛选</a-button>
          </EmptyState>
          <div v-for="r in rows" :key="r.model_code" class="hall__mcard" @click="goModel(r)">
            <div class="hall__mcard-top">
              <span class="hall__mcard-name st-num">{{ r.model_code }}</span>
              <span v-if="refBasisOf(r) && discountText(rowDiscount(r))" class="hall__save">{{ discountText(rowDiscount(r)) }}</span>
            </div>
            <!-- 手机卡片补一行规格与质量（厂商、上下文、在售挂牌数、24h 成功率），原来只有名字和价格 -->
            <div class="hall__mcard-meta">
              <span>{{ r.vendor }}</span>
              <span v-if="r.context_length">上下文 {{ shortTokens(r.context_length) }}</span>
              <span>{{ r.listing_count }} 个挂牌</span>
              <span v-if="successShown(r) != null">{{ successFromProbe(r) ? '探测成功率' : '成功率' }} {{ ppmPercent(successShown(r)) }}</span>
            </div>
            <div class="hall__mcard-bottom">
              <span v-if="onlyBuyerBorne(r)" class="hall__na">仅「买家承担」报价</span>
              <span v-else class="hall__pair" :class="{ flash: isFlash(r.model_code, 'in') || isFlash(r.model_code, 'out') }">
                <UnitPrice :value="r.min_price_in_micros_per_m" bare primary />
                <span class="hall__slash">/</span>
                <span v-if="isEmbedLike(r.kind)" class="hall__na">—</span>
                <UnitPrice v-else :value="r.min_price_out_micros_per_m" bare primary />
              </span>
              <a-button type="primary" size="mini" @click.stop="goModel(r, true)">接入</a-button>
            </div>
          </div>
        </div>
        <div class="hall__updated">
          价格为在售最低 输入 / 输出，单位元 / 百万 token · 数据更新于 {{ formatClock(ticker.computed_at) }} · 每 {{ refreshSec }} 秒刷新
        </div>
      </template>

      <!-- 简洁视图 -->
      <template v-else-if="ticker && !isMarket">
        <a-table
          key="simple"
          :data="rows"
          row-key="model_code"
          :pagination="false"
          :bordered="false"
          size="medium"
          class="hall__table"
          :scroll="{ x: 1056 }"
          @row-click="onRowClick"
          @sorter-change="onSorter"
        >
          <template #empty>
            <EmptyState compact title="没有符合条件的模型" :description="f.watch ? watchEmptyText : '请调整筛选条件'">
              <a-button size="small" @click="clearFilters">清除筛选</a-button>
            </EmptyState>
          </template>
          <template #columns>
            <a-table-column title="模型" data-index="model" :width="260" :sortable="sortable('model')">
              <template #cell="{ record }">
                <div class="hall__model">
                  <a-tooltip :content="watchTip(record.model_code)" mini>
                    <span class="hall__star" :class="{ on: isWatched(record.model_code) }" @click.stop="toggleWatch(record.model_code)">
                      <IconStarFill v-if="isWatched(record.model_code)" /><IconStar v-else />
                    </span>
                  </a-tooltip>
                  <div class="hall__model-text">
                    <div class="hall__model-name">
                      <CopyText :text="record.model_code" success-text="已复制模型名" />
                      <!-- 「对比」不单占一列，平时淡显，悬停这一行、已有勾选或键盘聚焦时完全显示；触屏始终显示 -->
                      <span
                        class="hall__cmp hall__cmp--hover"
                        :class="{ on: compareKeys.length > 0 }"
                        @click.stop
                      >
                        <a-checkbox :model-value="inCompare(record.model_code)" @change="onCompareToggle(record.model_code)">对比</a-checkbox>
                      </span>
                    </div>
                    <div class="hall__model-sub">
                      {{ record.vendor }} · {{ ORIGIN_LABEL[record.origin] ?? record.origin }}
                      <a-tag size="small" class="st-tag hall__src" :class="record.official_count > 0 ? 'st-tag--blue' : 'st-tag--gray'">
                        {{ sourceLabel(record as TickerRow) }}
                      </a-tag>
                      <a-tag v-if="giftOnly && record.self_operated" size="small" class="st-tag st-tag--green hall__src">可用体验额度</a-tag>
                      <!-- 向量 / 重排模型打类型标签 -->
                      <a-tag v-if="kindTagColor(record.kind)" size="small" :color="kindTagColor(record.kind)" class="hall__src">{{ kindLabel(record.kind) }}</a-tag>
                    </div>
                  </div>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="上下文" :width="88" align="right">
              <template #cell="{ record }">
                <span class="st-num">{{ shortTokens(record.context_length) }}</span>
              </template>
            </a-table-column>
            <a-table-column data-index="in" :width="196" align="right" :sortable="sortable('in')">
              <template #title>
                <a-tooltip content="本站在售挂牌里的最低价（不是全网比价）；智能路由按实际命中的挂牌计费，单价可能不同" mini><span>在售最低 输入 / 输出</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <div class="hall__price-cell" :class="{ flash: isFlash(record.model_code, 'in') || isFlash(record.model_code, 'out') }">
                  <a-tooltip v-if="onlyBuyerBorne(record)" :content="BUYER_BORNE_TIP" mini><span class="hall__na">仅「买家承担」报价</span></a-tooltip>
                  <span v-else class="hall__pair">
                    <UnitPrice :value="record.min_price_in_micros_per_m" bare primary />
                    <span class="hall__slash">/</span>
                    <span v-if="isEmbedLike(record.kind)" class="hall__na">—</span>
                    <UnitPrice v-else :value="record.min_price_out_micros_per_m" bare primary />
                  </span>
                  <!-- 划线参考价标采集日期，来源与汇率口径放悬停；取不到的不显示划线价 -->
                  <a-tooltip v-if="refLabelOf(record)" :content="refBasisOf(record) ?? ''" mini>
                    <div class="hall__ref">
                      <UnitPrice :value="record.ref_price_in_micros_per_m" bare strike /> /
                      <template v-if="isEmbedLike(record.kind)">—</template><UnitPrice v-else :value="record.ref_price_out_micros_per_m" bare strike />
                      <div class="hall__ref-basis">{{ refLabelOf(record) }}</div>
                    </div>
                  </a-tooltip>
                </div>
              </template>
            </a-table-column>
            <a-table-column :width="96" align="center">
              <template #title>
                <a-tooltip :content="DISCOUNT_HELP" mini><span>较官方价</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <!-- 「X 折」代替「省 N%」；参考价缺依据时不显示 -->
                <a-tooltip v-if="refBasisOf(record) && discountText(rowDiscount(record))" :content="`官方参考价：${refBasisOf(record)}`" mini>
                  <span class="hall__save">{{ discountText(rowDiscount(record)) }}</span>
                </a-tooltip>
                <span v-else class="hall__save-none">—</span>
              </template>
            </a-table-column>
            <!-- 全部模型样本不足时两列合成一列 -->
            <!-- 简洁视图也写明有几个在售挂牌（同台比价是平台的主要价值），点了直达该模型的卖家报价 -->
            <a-table-column title="在售挂牌" data-index="count" :width="104" align="right" :sortable="sortable('count')">
              <template #cell="{ record }">
                <a-tooltip :content="`官方直连 ${record.official_count} · 中转 ${record.relay_count}，点击查看各卖家报价`" mini>
                  <router-link v-if="record.listing_count > 0" :to="{ path: `/hall/${encodeURIComponent(record.model_code)}`, query: { view: 'market' } }" class="hall__count st-num" @click.stop>
                    {{ record.listing_count }} 个
                  </router-link>
                  <span v-else class="hall__count-none">—</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column v-if="qualityPending" :width="228" align="center">
              <template #title>
                <a-tooltip content="在售挂牌都已通过上架验真；近 24 小时调用样本足够后，这里改为成功率与首字延迟两列" mini><span>服务质量</span></a-tooltip>
              </template>
              <template #cell>
                <!-- 样本不足时显示在售挂牌的验真状态 -->
                <a-tooltip content="上架前已通过 7 组验真检测（连通性、流式输出、模型身份、计量等），在售期间持续抽检" mini>
                  <span class="hall__verified">已验真</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column v-if="!qualityPending" title="24h 成功率" data-index="success" :width="120" align="right" :sortable="sortable('success')">
              <template #cell="{ record }">
                <span
                  class="st-num"
                  :class="{
                    flash: isFlash(record.model_code, 'success'),
                    warn: (successShown(record) ?? DEGRADE_PPM) < DEGRADE_PPM,
                  }"
                >
                  {{ ppmPercent(successShown(record)) }}
                </span>
                <a-tooltip v-if="successFromProbe(record)" :content="probeHint(record)" mini><span class="hall__probe">探测</span></a-tooltip>
              </template>
            </a-table-column>
            <a-table-column v-if="!qualityPending" title="首字延迟" data-index="ttft" :width="108" align="right" :sortable="sortable('ttft')">
              <template #cell="{ record }">
                <span class="st-num" :class="{ flash: isFlash(record.model_code, 'ttft') }">{{ formatLatency(ttftShown(record)) }}</span>
                <a-tooltip v-if="ttftFromProbe(record)" :content="probeHint(record)" mini><span class="hall__probe">探测</span></a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="84" align="center" fixed="right">
              <template #cell="{ record }">
                <a-button type="primary" size="mini" @click.stop="goModel(record as TickerRow, true)">接入</a-button>
              </template>
            </a-table-column>
          </template>
        </a-table>
        <div class="hall__updated">
          数据更新于 {{ formatClock(ticker.computed_at) }} · 每 {{ refreshSec }} 秒刷新
        </div>
      </template>

      <!-- 市场视图：原交易大厅原样 -->
      <template v-else-if="ticker">
        <a-table
          key="market"
          :data="rows"
          row-key="model_code"
          :pagination="false"
          :bordered="false"
          size="medium"
          class="hall__table"
          :scroll="{ x: 1576 }"
          @row-click="onRowClick"
          @sorter-change="onSorter"
        >
          <template #empty>
            <EmptyState compact title="没有符合条件的模型" :description="f.watch ? watchEmptyText : '请调整筛选条件'">
              <a-button size="small" @click="clearFilters">清除筛选</a-button>
            </EmptyState>
          </template>
          <template #columns>
            <a-table-column title="对比" :width="56" align="center">
              <template #cell="{ record }">
                <span class="hall__cmp" @click.stop>
                  <a-checkbox :model-value="inCompare(record.model_code)" @change="onCompareToggle(record.model_code)" />
                </span>
              </template>
            </a-table-column>
            <a-table-column title="" :width="40">
              <template #cell="{ record }">
                <a-tooltip :content="watchTip(record.model_code)" mini>
                  <span class="hall__star" :class="{ on: isWatched(record.model_code) }" @click.stop="toggleWatch(record.model_code)">
                    <IconStarFill v-if="isWatched(record.model_code)" /><IconStar v-else />
                  </span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="模型" data-index="model" :width="196" :sortable="sortable('model')">
              <template #cell="{ record }">
                <div class="hall__model">
                  <span class="hall__vendor-icon">{{ vendorInitial(record.vendor) }}</span>
                  <div class="hall__model-text">
                    <div class="hall__model-name st-num">
                      {{ record.model_code }}
                      <a-tooltip v-if="record.official_count > 0" content="有官方直连挂牌" mini>
                        <span class="hall__official-dot" />
                      </a-tooltip>
                    </div>
                    <div class="hall__model-sub">
                      {{ record.vendor }} · {{ ORIGIN_LABEL[record.origin] ?? record.origin }}
                      <a-tag v-if="kindTagColor(record.kind)" size="small" :color="kindTagColor(record.kind)" class="hall__src">{{ kindLabel(record.kind) }}</a-tag>
                    </div>
                  </div>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="在售最低输入价" data-index="in" :width="132" align="right" :sortable="sortable('in')">
              <template #cell="{ record }">
                <div class="hall__price-cell" :class="{ flash: isFlash(record.model_code, 'in') }">
                  <a-tooltip v-if="onlyBuyerBorne(record)" :content="BUYER_BORNE_TIP" mini><span class="hall__na">仅「买家承担」报价</span></a-tooltip>
                  <UnitPrice v-else :value="record.min_price_in_micros_per_m" bare primary />
                  <a-tooltip v-if="record.ref_price_in_micros_per_m && refLabelOf(record)" :content="refBasisOf(record) ?? ''" mini>
                    <div class="hall__ref">
                      <UnitPrice :value="record.ref_price_in_micros_per_m" bare strike />
                      <div class="hall__ref-basis">{{ refLabelOf(record) }}</div>
                    </div>
                  </a-tooltip>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="在售最低输出价" data-index="out" :width="132" align="right" :sortable="sortable('out')">
              <template #cell="{ record }">
                <div v-if="isEmbedLike(record.kind)" class="hall__price-cell"><span class="hall__na">—（不计费）</span></div>
                <div v-else class="hall__price-cell" :class="{ flash: isFlash(record.model_code, 'out') }">
                  <UnitPrice :value="record.min_price_out_micros_per_m" bare primary />
                  <a-tooltip v-if="record.ref_price_out_micros_per_m && refLabelOf(record)" :content="refBasisOf(record) ?? ''" mini>
                    <div class="hall__ref">参考价 <UnitPrice :value="record.ref_price_out_micros_per_m" bare strike /></div>
                  </a-tooltip>
                </div>
              </template>
            </a-table-column>
            <a-table-column :width="96" align="center">
              <template #title>
                <a-tooltip :content="DISCOUNT_HELP" mini><span>较官方价</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <!-- 「X 折」代替「省 N%」；参考价缺依据时不显示 -->
                <a-tooltip v-if="refBasisOf(record) && discountText(rowDiscount(record))" :content="`官方参考价：${refBasisOf(record)}`" mini>
                  <span class="hall__save">{{ discountText(rowDiscount(record)) }}</span>
                </a-tooltip>
                <span v-else class="hall__save-none">—</span>
              </template>
            </a-table-column>
            <!-- 详细（市场）视图也展示 7 天最低价走势，与简洁视图同一组件；手机卡片里按列标题成行 -->
            <a-table-column :width="96" align="center">
              <template #title>
                <a-tooltip content="近 7 天每天的最低综合单价走势（绿色降价、橙色涨价）" mini><span>7 天走势</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <PriceSpark :values="record.min_price_7d" />
              </template>
            </a-table-column>
            <a-table-column title="在售挂牌" data-index="count" :width="116" align="right" :sortable="sortable('count')">
              <template #cell="{ record }">
                <a-tooltip :content="`官方直连 ${record.official_count} · 中转 ${record.relay_count}`" mini>
                  <span class="st-num" :class="{ flash: isFlash(record.model_code, 'count') }">{{ record.listing_count }}</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="24h 成功率" data-index="success" :width="128" align="right" :sortable="sortable('success')">
              <template #cell="{ record }">
                <span
                  class="st-num"
                  :class="{
                    flash: isFlash(record.model_code, 'success'),
                    warn: (successShown(record) ?? DEGRADE_PPM) < DEGRADE_PPM,
                  }"
                >
                  {{ ppmPercent(successShown(record)) }}
                </span>
                <a-tooltip v-if="successFromProbe(record)" :content="probeHint(record)" mini><span class="hall__probe">探测</span></a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="首字延迟" data-index="ttft" :width="116" align="right" :sortable="sortable('ttft')">
              <template #cell="{ record }">
                <span class="st-num" :class="{ flash: isFlash(record.model_code, 'ttft') }">{{ formatLatency(ttftShown(record)) }}</span>
                <a-tooltip v-if="ttftFromProbe(record)" :content="probeHint(record)" mini><span class="hall__probe">探测</span></a-tooltip>
              </template>
            </a-table-column>
            <!-- 缓存价、输出速度（与首字延迟、24 小时成功率并列） -->
            <a-table-column :width="120" align="right">
              <template #title>
                <a-tooltip content="命中提示词缓存时的输入价（在售最低价挂牌）；不支持缓存显示「—」" mini><span>缓存价</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <div class="hall__price-cell">
                  <UnitPrice v-if="record.min_price_cache_read_micros_per_m != null" :value="record.min_price_cache_read_micros_per_m" bare primary />
                  <span v-else class="hall__na">—</span>
                  <div v-if="record.min_price_cache_read_micros_per_m != null && record.ref_price_cache_read_micros_per_m && refLabelOf(record)" class="hall__ref">
                    参考价 <UnitPrice :value="record.ref_price_cache_read_micros_per_m" bare strike />
                  </div>
                </div>
              </template>
            </a-table-column>
            <a-table-column :width="108" align="right">
              <template #title>
                <a-tooltip :content="`近 24 小时全部在售挂牌合计。${TPS_HELP}`" mini><span>输出速度</span></a-tooltip>
              </template>
              <template #cell="{ record }">
                <span class="st-num">{{ tpsText(record.out_tps_24h_milli) }}<template v-if="record.out_tps_24h_milli != null"> tok/s</template></span>
              </template>
            </a-table-column>
            <a-table-column title="24h 成交量" data-index="volume" :width="128" align="right" :sortable="sortable('volume')">
              <template #cell="{ record }">
                <a-tooltip :content="`请求数 ${formatNumber(record.sample_n_24h)}`" mini>
                  <span class="st-num" :class="{ flash: isFlash(record.model_code, 'volume') }">
                    {{ volumeM(record.volume_24h_tokens) }}
                  </span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="90" align="center" fixed="right">
              <template #cell="{ record }">
                <a-button type="primary" size="mini" @click.stop="goModel(record as TickerRow, true)">接入</a-button>
              </template>
            </a-table-column>
          </template>
        </a-table>
        <div class="hall__updated">
          数据更新于 {{ formatClock(ticker.computed_at) }} · 每 {{ refreshSec }} 秒刷新
        </div>
      </template>
    </div>

    <!-- 对比栏：勾选 2～4 个模型 -->
    <div v-if="compareKeys.length" class="hall__cmpbar">
      <span class="hall__cmpbar-label">已选 {{ compareKeys.length }} / {{ MAX_COMPARE }}：</span>
      <a-tag v-for="k in compareKeys" :key="k" closable @close="onCompareToggle(k)">{{ k }}</a-tag>
      <span class="hall__cmpbar-gap" />
      <a-link @click="compareKeys = []">清空</a-link>
      <a-tooltip :disabled="compareKeys.length >= MIN_COMPARE" :content="`至少选 ${MIN_COMPARE} 个模型`" mini>
        <a-button type="primary" size="small" :disabled="compareKeys.length < MIN_COMPARE" @click="goCompare">开始对比</a-button>
      </a-tooltip>
    </div>

    <div class="hall__foot">
      <template v-if="isMarket">价格单位：元 / 百万 tokens。样本不足的指标显示「—」；成交量不含平台检测调用。<router-link to="/trust/methodology" class="hall__foot-link">统计口径</router-link></template>
      <template v-else>
        价格单位：元 / 百万 tokens；<Term k="智能路由" />按实际命中的<Term k="挂牌" />计费。成功率、首字延迟为近 24 小时买家请求的数据（不含验真与抽检调用）；买家请求样本不足时，显示平台验真探测的结果并标「探测」，两者都没有时显示「—」 · <router-link to="/help/billing" class="hall__foot-link">计费细则</router-link>
      </template>
    </div>
    <!-- 居间说明 -->
    <div class="hall__foot">模型由入驻<Term k="卖家" /><Term k="挂牌" />供应，平台提供撮合、<Term k="验真" />、<Term k="计量" />与结算服务并收取平台服务费。</div>
  </div>
</template>

<style scoped>
.hall__stats { display: grid; grid-template-columns: repeat(var(--n, 4), minmax(0, 1fr)); gap: 12px; }
.hall__stat {
  height: 72px;
  box-sizing: border-box;
  padding: 12px 18px;
  background: var(--st-bg-card);
  border: 1px solid var(--st-table-line);
  border-radius: var(--st-radius-card);
  display: flex;
  flex-direction: column;
  justify-content: center;
}
.hall__stat-label { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.hall__stat-value { font-size: 20px; line-height: 28px; color: var(--st-text-1); }
.hall__card { padding-bottom: 12px; }
.hall__error { margin-bottom: 12px; }
.hall__filters { display: flex; flex-direction: column; gap: 10px; margin-bottom: 12px; }
.hall__filter-row { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 10px; }
.hall__filter-label { font-size: 13px; color: var(--st-text-3); margin-left: 6px; }
.hall__fg { display: inline-flex; align-items: center; white-space: nowrap; }
.hall__fg .hall__select { width: 132px; }
.hall__search { width: 260px; margin-right: 8px; }
.hall__price { width: 150px; }
.hall__clear { margin-left: 4px; }
.hall__skeleton { padding: 8px 0; }
.hall__table :deep(.arco-table-tr) { cursor: pointer; }
.hall__table :deep(.arco-table-th .arco-table-cell) { white-space: nowrap; }
.hall__table :deep(.arco-table-tr:hover .arco-table-td) { background: var(--st-row-hover); }
.hall__star { color: var(--st-text-4); cursor: pointer; font-size: 16px; display: inline-flex; }
.hall__star.on { color: var(--st-warning); }
.hall__model { display: flex; align-items: center; gap: 10px; }
.hall__vendor-icon {
  width: 20px;
  height: 20px;
  border-radius: 4px;
  background: var(--st-primary-light);
  color: var(--st-primary-fill);
  font-size: 12px;
  font-weight: 600;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
}
.hall__model-text { min-width: 0; }
.hall__model-name { font-size: 14px; font-weight: 600; color: var(--st-text-1); display: flex; align-items: center; gap: 6px; }
.hall__model-sub { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.hall__official-dot { width: 6px; height: 6px; border-radius: 50%; background: var(--st-primary-fill); display: inline-block; }
.hall__price-cell { display: inline-flex; flex-direction: column; align-items: flex-end; padding: 0 4px; border-radius: 4px; }
.hall__ref { font-size: 11px; color: var(--st-text-4); line-height: 14px; }
.hall__save { display: inline-block; padding: 0 6px; border-radius: 4px; font-size: 12px; line-height: 20px; color: var(--st-success); background: var(--st-success-light); white-space: nowrap; }
.hall__save-none { color: var(--st-text-4); }
.warn { color: var(--st-warning); }
.flash { animation: st-flash 1.5s ease-out; border-radius: 4px; }
@keyframes st-flash {
  0% { background: var(--st-primary-light); }
  100% { background: transparent; }
}
.hall__more { margin-left: 4px; position: relative; }
.hall__more-dot { width: 6px; height: 6px; border-radius: 50%; background: var(--st-primary-fill); display: inline-block; margin-left: 4px; vertical-align: middle; }
.hall__model-name :deep(.st-copy__text) { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.hall__src { margin-left: 4px; vertical-align: middle; }
.hall__pair { display: inline-flex; align-items: baseline; gap: 4px; white-space: nowrap; }
.hall__slash { color: var(--st-text-4); }
.hall__foot-link { color: var(--st-primary-fill); text-decoration: none; }
.hall__updated { text-align: center; font-size: 12px; color: var(--st-text-3); padding-top: 12px; }
.hall__foot { font-size: 12px; color: var(--st-text-3); }
.hall__guest-line { display: block; margin-top: 2px; color: var(--st-text-2); }
.hall__incident { margin-bottom: 0; }
.hall__cmp { display: inline-flex; flex: none; white-space: nowrap; }
/* 不用 visibility:hidden（隐藏后键盘聚焦不到）：平时低不透明度但可聚焦，悬停行 / 已有勾选 / 聚焦时完全显示；触屏（无悬停）始终显示 */
.hall__cmp--hover { margin-left: 6px; font-weight: 400; opacity: 0.72; transition: opacity 0.15s; }
.hall__cmp--hover :deep(.arco-checkbox-label) { font-size: 12px; color: var(--st-text-3); }
.hall__table :deep(.arco-table-tr:hover) .hall__cmp--hover, .hall__cmp--hover.on, .hall__cmp--hover:focus-within { opacity: 1; }
@media (hover: none) { .hall__cmp--hover { opacity: 1; } }
/* 手机紧凑卡片 */
.hall__mlist { display: flex; flex-direction: column; gap: 8px; }
.hall__mcard { padding: 10px 12px; border: 1px solid var(--st-table-line); border-radius: 8px; background: var(--st-bg-card); cursor: pointer; }
.hall__mcard-top, .hall__mcard-bottom { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.hall__mcard-bottom { margin-top: 6px; }
.hall__mcard-meta { display: flex; flex-wrap: wrap; gap: 0 10px; margin-top: 2px; font-size: 12px; line-height: 18px; color: var(--st-text-3); }
.hall__mcard-name { font-size: 14px; font-weight: 600; color: var(--st-text-1); min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.hall__cmpbar {
  position: sticky;
  bottom: 12px;
  z-index: 5;
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  padding: 10px 16px;
  background: var(--st-bg-card);
  border: 1px solid var(--st-table-line);
  border-radius: var(--st-radius-card);
  box-shadow: 0 4px 12px rgba(0, 0, 0, 0.08);
}
.hall__cmpbar-label { font-size: 13px; color: var(--st-text-2); }
.hall__cmpbar-gap { flex: 1; }
@media (max-width: 900px) {
  .hall__stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .hall__search { width: 100%; }
}
/* 手机宽度：表格由布局改卡片；视图切换换到下一行时撑满 */
@media (max-width: 767px) {
  .hall__fg .hall__select { width: 104px; }
  .hall__fg .hall__filter-label { margin-left: 0; }
  .hall__view { width: 100%; display: flex; }
  .hall__view :deep(.arco-radio-button) { flex: 1; text-align: center; }
}
.hall__na { color: var(--st-text-3); font-size: 12px; white-space: nowrap; }
.hall__ref-basis { font-size: 11px; color: var(--st-text-4, var(--st-text-3)); white-space: normal; }
.hall__pulse { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; margin-bottom: 12px; font-size: 13px; color: var(--st-text-2); }
.hall__pulse-dot { width: 6px; height: 6px; border-radius: 50%; background: var(--st-success); }
.hall__pulse-sep { color: var(--st-text-4); }
.hall__pulse .is-down { color: var(--st-success); }
.hall__pulse-link { font-size: 13px; }
.hall__pulse-market { margin-left: auto; display: inline-flex; align-items: center; gap: 6px; }
.hall__pulse-minor { color: var(--st-text-3) !important; }
/* 平台能力条 */
.hall__values { list-style: none; margin: 0; padding: 0; display: grid; grid-template-columns: repeat(var(--n, 4), minmax(0, 1fr)); gap: 12px; }
.hall__value { padding: 12px 16px; background: var(--color-bg-2); border: 1px solid var(--st-border, var(--color-border-2)); border-radius: var(--st-radius-card, 8px); }
.hall__value-title { font-size: 14px; font-weight: 600; line-height: 22px; color: var(--st-text-1, var(--color-text-1)); }
.hall__value-text { margin-top: 2px; font-size: 12px; line-height: 18px; color: var(--st-text-3); }
@media (max-width: 1100px) { .hall__values { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
@media (max-width: 767px) {
  .hall__values { gap: 8px; }
  .hall__value { padding: 8px 12px; }
  .hall__value-text { display: none; }
}
/* 数字来自验真探测（买家样本不足时的补位）的小标 */
.hall__probe { margin-left: 4px; font-size: 11px; color: var(--st-text-3, var(--color-text-3)); border-bottom: 1px dotted currentColor; cursor: help; }
.hall__verified { display: inline-block; padding: 0 8px; border-radius: 10px; font-size: 12px; line-height: 20px; color: var(--st-success); background: rgba(103, 169, 67, 0.12); }
.hall__count { color: var(--st-primary-active); text-decoration: none; white-space: nowrap; }
.hall__count-none { color: var(--st-text-4); }
</style>
