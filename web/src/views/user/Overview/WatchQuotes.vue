<script setup lang="ts">
// 自选优先，其次显示当前区间常用模型。首次接入也使用同一份行情。
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { errText } from '../Wallet/helpers'
import { getTicker, type TickerRow } from '@/api/market'
import { getUpcomingRaises, type UpcomingRaise } from '@/api/price-changes'
import { microToUnitPrice, formatTime } from '@/utils/format'
import PriceSpark from '@/views/public/Hall/PriceSpark.vue'
import { useWatchlist } from '@/views/public/Hall/shared'
import WatchAlerts from '@/views/public/Hall/WatchAlerts.vue'
import WatchSyncNotice from '@/views/public/Hall/WatchSyncNotice.vue'
import { accessTarget } from '@/views/public/Pricing/pricing'
import { kindLabel } from '@/utils/model-kind'
import { pickOverviewQuotes, watchEntries } from './quotes'

const props = defineProps<{ fallback: string[]; firstCall: boolean }>()

const MAX_ROWS = 6
const router = useRouter()
const { watchlist } = useWatchlist()

const rows = ref<TickerRow[]>([])
const raises = ref<UpcomingRaise[]>([])
const loading = ref(true)
const error = ref('')
const computedAt = ref('')
let etag: string | undefined
let tickerRequest = 0

async function loadTicker() {
  const request = ++tickerRequest
  try {
    const r = await getTicker(etag, { silent: true })
    if (request !== tickerRequest) return
    error.value = ''
    if (r.notModified || !r.data) return
    etag = r.etag
    rows.value = r.data.items
    computedAt.value = r.data.computed_at
  } catch (e) {
    if (request === tickerRequest) error.value = errText(e)
  } finally {
    if (request === tickerRequest) loading.value = false
  }
}
async function loadRaises() {
  try {
    raises.value = (await getUpcomingRaises({ page_size: 100 }, { silent: true })).items
  } catch {
    raises.value = []
  }
}

const usingWatch = computed(() => watchlist.value.length > 0)
const codes = computed(() => (usingWatch.value ? watchlist.value : props.fallback).slice(0, MAX_ROWS))
const shown = computed(() => pickOverviewQuotes(rows.value, codes.value, props.firstCall))

const entries = computed(() => {
  if (!usingWatch.value) return shown.value.map(quote => ({ code: quote.model_code, quote }))
  return computedAt.value ? watchEntries(rows.value, codes.value) : []
})

function goToMarket(code: string, quote?: TickerRow) {
  if (quote) router.push({ path: `/hall/${encodeURIComponent(code)}`, query: usingWatch.value ? { pick: '1' } : undefined })
  else router.push({ path: '/hall', query: { watch: '1', q: code } })
}

watch(() => codes.value.length > 0 || props.firstCall, (active, _, onCleanup) => {
  if (!active) return
  void loadTicker()
  const timer = setInterval(() => {
    if (document.visibilityState === 'visible') void loadTicker()
  }, 60_000)
  onCleanup(() => {
    tickerRequest++
    clearInterval(timer)
  })
}, { immediate: true })
watch(() => codes.value.length > 0, active => {
  if (active) void loadRaises()
}, { immediate: true })

/** 每个模型最早一条还没生效的涨价 */
const raiseOf = computed(() => {
  const m = new Map<string, UpcomingRaise>()
  for (const r of raises.value) {
    const cur = m.get(r.model_code)
    if (!cur || r.effective_from < cur.effective_from) m.set(r.model_code, r)
  }
  return m
})

function dayChange(r: TickerRow): { text: string; dir: 'up' | 'down' | 'flat' } | null {
  const v = r.min_price_7d ?? []
  const last = v[v.length - 1]
  const prev = v[v.length - 2]
  if (typeof last !== 'number' || typeof prev !== 'number' || prev <= 0) return null
  const ppm = Math.round(((last - prev) / prev) * 1_000_000)
  if (Math.abs(ppm) < 10_000) return { text: '持平', dir: 'flat' }
  const pct = (Math.abs(ppm) / 10_000).toFixed(1)
  return ppm > 0 ? { text: `+${pct}%`, dir: 'up' } : { text: `-${pct}%`, dir: 'down' }
}

function price(r: TickerRow): string {
  if (r.min_price_in_micros_per_m == null) return r.listing_count > 0 ? '查看报价' : '暂无在售'
  const inP = microToUnitPrice(r.min_price_in_micros_per_m)
  if (r.kind && r.kind !== 'chat') return `¥${inP}`
  return `¥${inP} / ¥${microToUnitPrice(r.min_price_out_micros_per_m)}`
}
</script>

<template>
  <WatchSyncNotice />
  <div v-if="codes.length" class="st-card wq">
    <div class="wq__head">
      <h3 class="st-section-title wq__title">{{ usingWatch ? '自选行情' : '常用模型行情' }}</h3>
      <span v-if="computedAt" class="wq__at">{{ formatTime(computedAt, 'HH:mm') }} 更新</span>
      <span v-if="usingWatch" class="wq__all"><WatchAlerts /></span>
    </div>
    <a-alert v-if="error" type="error">{{ error }} <a-link @click="loadTicker">重试</a-link></a-alert>
    <a-spin v-if="loading || entries.length" :loading="loading" class="wq__body">
      <table v-if="entries.length" class="wq__table">
        <thead v-if="entries.some(entry => entry.quote)">
          <tr>
            <th>模型</th>
            <th class="is-num">最低价 <span class="wq__unit">入 / 出 · 百万 tokens</span></th>
            <th>7 天</th>
            <th class="is-num">较昨日</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="{ code, quote } in entries" :key="code" tabindex="0" @click="goToMarket(code, quote)" @keydown.enter="goToMarket(code, quote)">
            <td class="wq__model">
              <span class="wq__name">{{ code }}</span>
              <span v-if="quote && raiseOf.get(code)" class="wq__raise" :title="`有挂牌已公示涨价，${formatTime(raiseOf.get(code)!.effective_from, 'MM-DD HH:mm')} 生效`">
                涨价预告 {{ formatTime(raiseOf.get(code)!.effective_from, 'MM-DD') }}
              </span>
            </td>
            <template v-if="quote">
              <td class="is-num st-num">{{ price(quote) }}</td>
              <td class="wq__spark"><PriceSpark :values="quote.min_price_7d" /></td>
              <td class="is-num st-num">
                <span v-if="dayChange(quote)" :class="`wq__chg is-${dayChange(quote)!.dir}`">{{ dayChange(quote)!.text }}</span>
                <span v-else class="wq__chg is-none">—</span>
              </td>
            </template>
            <td v-else colspan="3" class="is-num wq__at">暂无在售行情 <icon-arrow-right /></td>
          </tr>
        </tbody>
      </table>
    </a-spin>
    <span v-else-if="!error" class="wq__at">暂无对应模型的报价</span>
    <div class="wq__foot">
      <a-link @click="router.push('/price-changes')">涨价预告</a-link>
      <a-link v-if="usingWatch" @click="router.push({ path: '/hall', query: { watch: '1', view: 'market' } })">查看全部自选</a-link>
      <a-link v-else @click="router.push({ path: '/hall', query: { view: 'market' } })">市场</a-link>
    </div>
  </div>
  <section v-else-if="shown.length" class="st-card wq">
    <div class="wq__head">
      <h3 class="st-section-title wq__title">在售模型</h3>
      <span class="wq__at">最低价 · 输入 / 输出（每百万 Token）</span>
      <a-link class="wq__all" @click="router.push('/hall')">查看全部</a-link>
    </div>
    <a-alert v-if="error" type="error">报价未更新，{{ error }} <a-link @click="loadTicker">重试</a-link></a-alert>
    <router-link v-for="r in shown" :key="r.model_code" :to="accessTarget(true, r.model_code)" class="wq__entry">
      <span class="wq__code">{{ r.model_code }}</span>
      <span class="wq__kind">{{ kindLabel(r.kind) }}</span>
      <span class="st-num">{{ price(r) }}</span>
      <span class="wq__go">接入 <icon-arrow-right /></span>
    </router-link>
  </section>
</template>

<style scoped>
.wq { display: flex; flex-direction: column; min-width: 0; }
.wq__head { display: flex; align-items: baseline; gap: 8px; margin-bottom: 12px; }
.wq__title { margin-bottom: 0; }
.wq__at { font-size: 12px; color: var(--st-text-3); }
.wq__body { display: block; overflow-x: auto; }
.wq__table { width: 100%; border-collapse: collapse; font-size: 13px; }
.wq__table th { font-weight: 400; font-size: 12px; color: var(--st-text-3); text-align: left; padding: 0 4px 6px; white-space: nowrap; }
.wq__table td { padding: 8px 4px; border-top: 1px solid var(--st-table-line); vertical-align: middle; }
.wq__table tbody tr { cursor: pointer; }
.wq__table tbody tr:hover td, .wq__table tbody tr:focus-visible td { background: var(--st-fill-1, #F7F8FA); outline: none; }
.wq__table .is-num { text-align: right; }
.wq__unit { font-size: 11px; color: var(--st-text-4); }
.wq__model > span { display: block; }
.wq__name { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 160px; }
.wq__raise { font-size: 11px; color: var(--st-warning); }
.wq__chg.is-down { color: var(--st-success); }
.wq__chg.is-up { color: var(--st-warning); }
.wq__chg.is-flat, .wq__chg.is-none { color: var(--st-text-3); }
.wq__foot { display: flex; justify-content: space-between; margin-top: 12px; font-size: 13px; }
.wq__all { margin-left: auto; }
.wq__entry {
  display: grid; grid-template-columns: minmax(0, 2fr) 1fr minmax(max-content, 1fr) auto; align-items: center;
  gap: 8px 16px; padding: 12px 4px; color: var(--st-text-1); font-size: 13px; text-decoration: none; border-top: 1px solid var(--st-table-line);
}
.wq__entry:hover, .wq__entry:focus-visible { background: var(--st-fill-1, #F7F8FA); }
.wq__code { font-weight: 500; overflow-wrap: anywhere; }
.wq__kind { color: var(--st-text-3); }
.wq__go { color: var(--st-primary); }
@media (max-width: 640px) {
  .wq__table tr { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; }
  .wq__table th:nth-child(n+3) { display: none; }
  .wq__table td:nth-child(n+3) { border: none; padding-top: 0; font-size: 12px; }
  .wq__table tr:has(.wq__spark .spark--none) td:nth-child(n+3) { display: none; }
  .wq__table .wq__spark::before { content: '7 天 '; color: var(--st-text-3); }
  .wq__table td:nth-child(4)::before { content: '较昨日 '; color: var(--st-text-3); }
  .wq__name { white-space: normal; overflow-wrap: anywhere; }
  .wq__unit { display: block; }
  .wq__head { flex-wrap: wrap; }
  .wq__head .wq__at { order: 1; width: 100%; }
  .wq__entry { grid-template-columns: auto 1fr auto; gap: 4px 10px; }
  .wq__entry .st-num { grid-row: 2; grid-column: 1 / 3; font-size: 12px; }
  .wq__go { grid-column: 3; grid-row: 1 / 3; white-space: nowrap; }
}
</style>
