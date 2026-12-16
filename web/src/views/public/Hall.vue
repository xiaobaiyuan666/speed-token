<script setup lang="ts">
import { refPriceBasis, refPriceLabel } from '@/utils/legal'
import Term from '@/components/Term.vue'
import type { TableSortable } from '@arco-design/web-vue'
/** 模型市场的快速接入与比较报价共用筛选、排序与对比。 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter, type LocationQueryRaw } from 'vue-router'
import { IconSearch, IconStar, IconStarFill } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import CopyText from '@/components/CopyText.vue'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { Message } from '@arco-design/web-vue'
import { getFilters, getIncidents, getTicker, type Incident, type MarketCatalogRow, type Ticker, type TickerRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { sellEntry } from '@/stores/workbench'
import { supplyText } from '@/utils/seller-group'
import { formatClock, formatLatency, formatNumber, formatTokensShort, yuanToMicro } from '@/utils/format'
import { getUpcomingRaises } from '@/api/price-changes'
import { DEGRADE_PPM, ORIGIN_LABEL, TPS_HELP, ppmPercent, tpsText, useWatchlist, vendorInitial } from './Hall/shared'
import { DISCOUNT_HELP, discountText, needsRefReview, rowDiscount } from '@/utils/discount'
import CatalogMatches from './Hall/CatalogMatches.vue'
import WatchAlerts from './Hall/WatchAlerts.vue'
import BuyerDemands from './Hall/BuyerDemands.vue'
import WatchSyncNotice from './Hall/WatchSyncNotice.vue'
import { catalogMatches, matchesModel, shouldSearchCatalog } from './Hall/catalog'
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
const { isWatched, toggle: toggleWatch, watchlist, storageText, syncing } = useWatchlist()
/** 手机宽度下两种视图都换成两行紧凑卡片（模型名 + 折扣；输入 / 输出价 + 操作），其余列不显示 */
const isMobile = useIsMobile()

/* ------------------------------------------------------------ 视图 */

// 只在首次进入时恢复偏好。之后按地址切换，浏览器后退也能回到原来的视图。
const VIEW_KEY = 'st.hall.view'
const isMarket = computed(() => route.query.view === 'market')
try {
  if (!route.query.view && localStorage.getItem(VIEW_KEY) === 'market') {
    router.replace({ query: { ...route.query, view: 'market' } })
  }
} catch { /* 未开放本地存储时，使用默认视图 */ }
watch(() => route.query.view, (v) => {
  if (v !== 'simple' && v !== 'market') return
  try {
    localStorage.setItem(VIEW_KEY, v)
  } catch { /* 隐私模式下仍可使用地址切换 */ }
}, { immediate: true })

/* ------------------------------------------------------------ 数据 */

const ticker = ref<Ticker | null>(null)
const loading = ref(true)
const loadError = ref('')
let etag: string | undefined
const vendorOptions = ref<string[]>([])
const catalog = ref<MarketCatalogRow[]>()
const loadingCatalog = ref(false)
let tickerRequest = 0

async function loadFilters() {
  if (loadingCatalog.value) return
  loadingCatalog.value = true
  try {
    const r = await getFilters({ silent: true })
    vendorOptions.value = r.vendors.map(v => v.vendor)
    catalog.value = r.catalog
  } catch {
    // 仍可按行情筛选，搜索或查看自选时提供目录重试。
    catalog.value = undefined
  } finally {
    loadingCatalog.value = false
  }
}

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
function showReference(row: TickerRow) {
  if (!refLabelOf(row)) return false
  return row.min_price_in_micros_per_m !== row.ref_price_in_micros_per_m ||
    (!isEmbedLike(row.kind) && row.min_price_out_micros_per_m !== row.ref_price_out_micros_per_m)
}

async function loadTicker(silent: boolean) {
  const request = ++tickerRequest
  if (!silent) loading.value = true
  try {
    const r = await getTicker(etag, { silent })
    if (request !== tickerRequest || r.notModified || !r.data) return
    etag = r.etag
    markChanges(ticker.value, r.data)
    ticker.value = r.data
    loadError.value = ''
    if (r.data.refresh_seconds && r.data.refresh_seconds * 1000 !== pollMs) restartPoll(r.data.refresh_seconds * 1000)
  } catch (e) {
    // 静默轮询失败不打扰；首屏失败显示错误条
    if (request === tickerRequest && !ticker.value) loadError.value = isApiError(e) ? e.display : '行情加载失败'
  } finally {
    if (request === tickerRequest) loading.value = false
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
  void loadFilters()
})
onBeforeUnmount(() => {
  tickerRequest++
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
  [f, isMarket],
  () => {
    if (route.path !== '/hall') return
    const q: LocationQueryRaw = { view: isMarket.value ? 'market' : 'simple' }
    if (route.query.demand === 'mine') q.demand = 'mine'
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

const filterCount = computed(() =>
  [f.vendor, f.origin, f.quality, f.maxIn != null, f.official, f.watch].filter(Boolean).length,
)
const moreFilters = ref(filterCount.value > 0)
const hasFilter = computed(() => !!f.q.trim() || filterCount.value > 0)
function clearFilters() {
  Object.assign(f, { q: '', vendor: '', origin: '', quality: '', maxIn: undefined, official: false, watch: false })
}

function showWatch() {
  clearFilters()
  f.watch = true
  moreFilters.value = true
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

const searchCatalog = computed(() => shouldSearchCatalog(f, maxInMicro.value))
const matches = computed(() => {
  if (!ticker.value || loadingCatalog.value) return []
  return catalogMatches(catalog.value ?? [], ticker.value.items, watchlist.value, f, maxInMicro.value)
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
  const list = all.filter((r) => {
    if (!matchesModel(r, f)) return false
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
  isWatched(code) ? '取消自选' : `加入自选（${storageText.value}）`
const watchEmptyText = computed(() => watchlist.value.length
  ? '自选模型不符合当前筛选条件'
  : `搜索模型，点击星标加入自选。${storageText.value}`)
const watchEmptyTextMobile = computed(() => watchlist.value.length
  ? watchEmptyText.value
  : `搜索模型加入自选，也可在模型详情页标题旁点击星标添加。${storageText.value}`)

/* ------------------------------------------------------------ 操作 */

function goModel(row: TickerRow, buy = false) {
  router.push({ path: `/hall/${encodeURIComponent(row.model_code)}`, query: buy ? { buy: '1' } : isMarket.value ? { pick: '1' } : undefined })
}
function onRowClick(record: Record<string, unknown>) {
  goModel(record as unknown as TickerRow)
}

/** 保留我要卖的意图，登录后进入卖家中心。 */
function goSell() {
  if (!session.loggedIn) router.push({ path: '/login', query: { mode: 'code', redirect: router.resolve(sellEntry(false)).fullPath } })
  else router.push(sellEntry(session.canSell))
}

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
 * 仅在有在售模型时展示市场统计，查询自选和暂无行情的目录条目时留出结果空间。
 * 卡片数变了，网格列数跟着变（--n）。
 */
const statCards = computed(() => {
  const s = summary.value
  if (!s?.model_count || f.watch || f.q.trim()) return []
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

</script>

<template>
  <div class="st-page hall">
    <PageHeader title="模型市场" no-breadcrumb>
      <template #extra>
        <WatchAlerts v-if="f.watch || watchlist.length" />
        <a-button @click="router.replace({ query: { ...route.query, demand: 'mine' } })">我的需求</a-button>
        <a-button v-if="!isMobile" @click="router.push('/sellers')">卖家与等级</a-button>
        <a-button type="outline" @click="goSell">我要卖</a-button>
      </template>
    </PageHeader>
    <BuyerDemands :catalog="catalog" />
    <div class="hall__paths">
      <nav class="hall__modes" aria-label="市场视图">
        <router-link v-for="mode in [{ key: 'simple', label: '快速接入' }, { key: 'market', label: '比较报价' }]"
          :key="mode.key" :to="{ path: '/hall', query: { ...route.query, view: mode.key } }"
          :aria-current="(mode.key === 'market') === isMarket ? 'page' : undefined"
          :class="{ 'is-current': (mode.key === 'market') === isMarket }">{{ mode.label }}</router-link>
      </nav>
      <router-link v-if="isMobile" to="/sellers" class="hall__count">卖家与等级</router-link>
      <span v-else class="hall__summary">
        <template v-if="isMarket">点报价看卖家，按自己的用量比价。</template>
        <template v-else><template v-if="summary?.model_count">{{ formatNumber(summary.model_count) }} 个模型 · </template>使用模型名接入，平台自动选择卖家。</template>
        价格按每百万 Token 计算。
      </span>
    </div>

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

    <div v-if="!isMarket && (dropsToday || raiseCount)" class="hall__changes">
      <template v-if="dropsToday > 0">今日 {{ dropsToday }} 个模型降价</template>
      <router-link v-if="raiseCount" to="/price-changes" class="hall__foot-link">{{ raiseCount }} 条调价预告</router-link>
    </div>

    <WatchSyncNotice />
    <div class="st-card hall__card">
      <a-alert v-if="loadError" type="error" class="hall__error">
        {{ loadError }}
        <template #action><a-button size="mini" @click="loadTicker(false)">重试</a-button></template>
      </a-alert>

      <!-- 比较报价与快速接入共用筛选条件 -->
      <div v-if="isMarket" class="hall__filters">
        <div class="hall__filter-row">
          <a-input v-model="f.q" allow-clear placeholder="搜索模型名、厂商" aria-label="搜索模型名、厂商" class="hall__search">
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
          <div class="hall__fg" role="group" aria-label="质量">
            <span class="hall__filter-label">质量：</span>
            <a-select v-model="f.quality" size="small" class="hall__quality" style="width: 168px" :options="QUALITY_OPTIONS" />
          </div>
          <div class="hall__fg" role="group" aria-label="价格">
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
          </div>
          <a-checkbox v-model="f.official">只看有官方直连的</a-checkbox>
          <a-checkbox v-model="f.watch">只看自选</a-checkbox>
          <a-link v-if="hasFilter" class="hall__clear" @click="clearFilters">清除筛选</a-link>
        </div>
      </div>

      <div v-else class="hall__filters">
        <div class="hall__find">
          <a-input v-model="f.q" allow-clear placeholder="搜索模型名、厂商" aria-label="搜索模型名、厂商">
            <template #prefix><IconSearch /></template>
          </a-input>
          <a-button :aria-expanded="moreFilters" aria-controls="hall-filters" @click="moreFilters = !moreFilters">
            {{ moreFilters ? '收起' : '筛选' }}<template v-if="filterCount"> ({{ filterCount }})</template>
          </a-button>
          <a-button v-if="hasFilter" type="text" size="small" @click="clearFilters">清除</a-button>
        </div>
        <div v-show="moreFilters" id="hall-filters" class="hall__filter-row">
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
          <div class="hall__fg" role="group" aria-label="质量">
            <span class="hall__filter-label">质量：</span>
            <a-select v-model="f.quality" size="small" class="hall__quality" style="width: 168px" :options="QUALITY_OPTIONS" />
          </div>
          <div class="hall__fg" role="group" aria-label="价格上限">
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
      </div>

      <PrivacyBar fold class="hall__notice" />

      <!-- 首屏骨架 -->
      <a-skeleton v-if="loading && !ticker" animation class="hall__skeleton">
        <a-skeleton-line :rows="6" :line-height="36" />
      </a-skeleton>

      <!-- 空市场仍可入驻与上架 -->
      <EmptyState
        v-else-if="ticker && ticker.items.length === 0 && !hasFilter"
        title="暂无在售模型"
        :description="catalog?.length ? '搜索模型名加入自选，之后可在「只看自选」查看报价。' : '当前没有可调用的报价。提供模型服务的卖家可在这里上架。'"
      >
        <a-button v-if="watchlist.length" type="primary" @click="showWatch">查看自选</a-button>
        <a-button :type="watchlist.length ? 'outline' : 'primary'" @click="goSell">上架模型</a-button>
      </EmptyState>

      <template v-else-if="ticker && !rows.length">
        <a-skeleton v-if="(f.watch && syncing && !matches.length) || (searchCatalog && loadingCatalog)" animation class="hall__skeleton">
          <a-skeleton-line :rows="2" :line-height="36" />
        </a-skeleton>
        <template v-else-if="!matches.length && (!searchCatalog || catalog)">
          <EmptyState v-if="isMobile" compact title="没有符合条件的模型" :description="f.watch ? watchEmptyTextMobile : '请调整筛选条件'">
            <a-button size="small" @click="clearFilters">清除筛选</a-button>
          </EmptyState>
          <EmptyState v-else compact title="没有符合条件的模型" :description="f.watch ? watchEmptyText : '请调整筛选条件'">
            <a-button size="small" @click="clearFilters">清除筛选</a-button>
          </EmptyState>
        </template>
      </template>

      <!-- 手机：两种视图都用两行紧凑卡片，点卡片进模型详情 -->
      <template v-else-if="ticker && isMobile">
        <div class="hall__mlist">
          <div v-for="r in rows" :key="r.model_code" class="hall__mcard" @click="goModel(r)">
            <div class="hall__mcard-top">
              <span class="hall__mcard-name st-num">{{ r.model_code }}</span>
              <span v-if="refBasisOf(r) && discountText(rowDiscount(r))" class="hall__save">{{ discountText(rowDiscount(r)) }}</span>
            </div>
            <!-- 手机卡片补一行规格与质量（厂商、上下文、在售挂牌数、24h 成功率），原来只有名字和价格 -->
            <div class="hall__mcard-meta">
              <span>{{ r.vendor }}</span>
              <span v-if="r.context_length">上下文 {{ shortTokens(r.context_length) }}</span>
              <router-link class="hall__count" :to="{ path: `/hall/${encodeURIComponent(r.model_code)}`, query: { pick: '1' } }" @click.stop>{{ supplyText(r) }}</router-link>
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
          :scroll="{ x: 1094 }"
          @row-click="onRowClick"
          @sorter-change="onSorter"
        >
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
                  <a-tooltip v-if="showReference(record)" :content="refBasisOf(record) ?? ''" mini>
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
            <a-table-column title="卖家与报价" data-index="count" :width="142" align="right" :sortable="sortable('count')">
              <template #cell="{ record }">
                <a-tooltip :content="`官方直连 ${record.official_count} · 中转 ${record.relay_count}，点击查看各卖家报价`" mini>
                  <router-link v-if="record.listing_count > 0" :to="{ path: `/hall/${encodeURIComponent(record.model_code)}`, query: { pick: '1' } }" class="hall__count st-num" @click.stop>
                    {{ supplyText(record as TickerRow) }}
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
          :scroll="{ x: 1602 }"
          @row-click="onRowClick"
          @sorter-change="onSorter"
        >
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
            <a-table-column title="卖家与报价" data-index="count" :width="142" align="right" :sortable="sortable('count')">
              <template #cell="{ record }">
                <a-tooltip :content="`官方直连 ${record.official_count} · 中转 ${record.relay_count}`" mini>
                  <router-link :to="{ path: `/hall/${encodeURIComponent(record.model_code)}`, query: { pick: '1' } }" class="hall__count st-num" :class="{ flash: isFlash(record.model_code, 'count') }" @click.stop>{{ supplyText(record as TickerRow) }}</router-link>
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

      <a-alert v-if="ticker && searchCatalog && !loadingCatalog && !catalog && (!rows.length || f.watch)" type="warning">
        模型目录暂不可用，目前只能查询在售行情。
        <template #action><a-button size="mini" @click="loadFilters">重试</a-button></template>
      </a-alert>
      <CatalogMatches
        v-if="matches.length"
        :matches="matches"
        :saved="watchlist"
        :watch-only="f.watch"
        :directory-available="!!catalog"
        :storage-text="storageText"
        :keyword="f.q"
        @toggle="toggleWatch"
        @show-watch="showWatch"
      />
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

    <details class="hall__foot">
      <summary>计费与统计口径</summary>
      <p>价格为每百万 Token 的人民币金额。<Term k="智能路由" />按实际命中的<Term k="挂牌" />和实际用量计费。<router-link to="/help/billing" class="hall__foot-link">计费细则</router-link></p>
      <p>成功率、首字延迟统计近 24 小时的买家调用。样本不足时显示标有「探测」的验真结果，无数据时显示「—」。成交量不含平台检测调用。<router-link to="/trust/methodology" class="hall__foot-link">统计口径</router-link></p>
      <p>模型由入驻卖家提供，平台提供撮合、验真、计量与结算服务并收取服务费。</p>
    </details>
  </div>
</template>

<style scoped>
.hall__paths { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 16px; margin: 4px 0 14px; }
.hall__modes { display: inline-flex; gap: 3px; background: var(--color-fill-2); padding: 3px; border-radius: 7px; }
.hall__modes a { padding: 7px 14px; font-size: 13px; color: var(--st-text-2); text-decoration: none; border-radius: 5px; }
.hall__modes a.is-current { font-weight: 600; color: var(--st-primary-active); background: var(--color-bg-2); box-shadow: 0 1px 3px #0e28411a; }
.hall__modes a:hover { color: var(--st-primary-active); }
@media (max-width: 767px) { .hall__paths { justify-content: space-between; font-size: 13px; } }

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

.hall__model-name :deep(.st-copy__text) { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.hall__src { margin-left: 4px; vertical-align: middle; }
.hall__pair { display: inline-flex; align-items: baseline; gap: 4px; white-space: nowrap; }
.hall__slash { color: var(--st-text-4); }
.hall__foot-link { color: var(--st-primary-fill); text-decoration: none; }
.hall__updated { text-align: center; font-size: 12px; color: var(--st-text-3); padding-top: 12px; }
.hall__foot { font-size: 12px; color: var(--st-text-3); }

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

@media (max-width: 767px) {
  .hall__fg .hall__select { width: 104px; }
  .hall__fg .hall__filter-label { margin-left: 0; }
}
.hall__na { color: var(--st-text-3); font-size: 12px; white-space: nowrap; }
.hall__ref-basis { font-size: 11px; color: var(--st-text-4, var(--st-text-3)); white-space: normal; }
.hall__summary, .hall__changes { font-size: 13px; color: var(--st-text-2); font-weight: 400; }
.hall__changes { display: flex; flex-wrap: wrap; gap: 12px; }
.hall__find { display: flex; align-items: center; gap: 8px; }
.hall__find :deep(.arco-input-wrapper) { max-width: 440px; min-width: 0; }
.hall__notice { margin-bottom: 12px; }
.hall__foot summary { cursor: pointer; width: fit-content; line-height: 24px; color: var(--st-text-2); }
.hall__foot p { margin: 6px 0; line-height: 1.7; }
@media (max-width: 767px) {
  .hall__summary { font-size: 12px; }
  .hall__mlist { gap: 0; }
  .hall__mcard { border: 0; border-radius: 0; padding: 14px 2px; }
  .hall__mcard + .hall__mcard { border-top: 1px solid var(--st-table-line); }
  .hall__mcard-bottom :deep(.arco-btn) { min-height: 32px; min-width: 58px; }
}
/* 数字来自验真探测（买家样本不足时的补位）的小标 */
.hall__probe { margin-left: 4px; font-size: 11px; color: var(--st-text-3, var(--color-text-3)); border-bottom: 1px dotted currentColor; cursor: help; }
.hall__verified { display: inline-block; padding: 0 8px; border-radius: 10px; font-size: 12px; line-height: 20px; color: var(--st-success); background: rgba(103, 169, 67, 0.12); }
.hall__count { color: var(--st-primary-active); text-decoration: none; white-space: nowrap; }
.hall__count-none { color: var(--st-text-4); }
</style>
