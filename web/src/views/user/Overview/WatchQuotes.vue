<script setup lang="ts">
/**
 * 总览「自选行情」。
 * 行：模型、最低价（输入 / 输出，元 / 百万 tokens）、7 天走势小图（复用模型列表的 PriceSpark）、较昨日、涨价预告日期。
 * 数据：账号自选（useWatchlist，已同步到账号）+ 行情接口 /market/ticker（60 秒刷新，带 ETag）+ 涨价预告 /market/price-changes。
 * 没有自选时取近 30 天花费前 5 的模型（父组件传 fallback），标题改「常用模型行情」；两样都没有时显示去模型列表的空状态。
 * 较昨日：min_price_7d 末两天（当天最低综合单价）比，不到 1% 写持平；某天没有在售为 null 时不算。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import EmptyState from '@/components/EmptyState.vue'
import { getTicker, type TickerRow } from '@/api/market'
import { getUpcomingRaises, type UpcomingRaise } from '@/api/price-changes'
import { microToUnitPrice, formatTime } from '@/utils/format'
import PriceSpark from '@/views/public/Hall/PriceSpark.vue'
import { useWatchlist } from '@/views/public/Hall/shared'

const props = defineProps<{ fallback: string[] }>()

const MAX_ROWS = 6
const router = useRouter()
const { watchlist } = useWatchlist()

const rows = ref<TickerRow[]>([])
const raises = ref<UpcomingRaise[]>([])
const loading = ref(true)
const computedAt = ref('')
let etag: string | undefined
let timer: ReturnType<typeof setInterval> | null = null

async function loadTicker() {
  try {
    const r = await getTicker(etag, { silent: true })
    if (r.notModified || !r.data) return
    etag = r.etag
    rows.value = r.data.items
    computedAt.value = r.data.computed_at
  } catch {
    /* 行情读不到不打扰：保留上一份 */
  } finally {
    loading.value = false
  }
}
async function loadRaises() {
  try {
    raises.value = (await getUpcomingRaises({ page_size: 100 }, { silent: true })).items
  } catch {
    raises.value = []
  }
}

onMounted(() => {
  void loadTicker()
  void loadRaises()
  timer = setInterval(() => {
    if (document.visibilityState === 'visible') void loadTicker()
  }, 60_000)
})
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})

const usingWatch = computed(() => watchlist.value.length > 0)
const codes = computed(() => (usingWatch.value ? watchlist.value : props.fallback).slice(0, MAX_ROWS))
const shown = computed(() => {
  const byCode = new Map(rows.value.map((r) => [r.model_code, r]))
  return codes.value.map((c) => byCode.get(c)).filter((r): r is TickerRow => !!r)
})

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
  if (r.min_price_in_micros_per_m == null) return '暂无在售'
  const inP = microToUnitPrice(r.min_price_in_micros_per_m)
  if (r.kind && r.kind !== 'chat') return `¥${inP}`
  return `¥${inP} / ¥${microToUnitPrice(r.min_price_out_micros_per_m)}`
}
</script>

<template>
  <div class="st-card wq">
    <div class="wq__head">
      <h3 class="st-section-title wq__title">{{ usingWatch ? '自选行情' : '常用模型行情' }}</h3>
      <span v-if="computedAt" class="wq__at">{{ formatTime(computedAt, 'HH:mm') }} 更新</span>
    </div>
    <a-spin :loading="loading" class="wq__body">
      <EmptyState v-if="!shown.length && !loading" compact title="暂无自选模型" description="在模型列表中点击星标添加自选。">
        <a-button @click="router.push('/hall')">模型列表</a-button>
      </EmptyState>
      <table v-else class="wq__table">
        <thead>
          <tr>
            <th>模型</th>
            <th class="is-num">最低价 <span class="wq__unit">入 / 出 · 百万 tokens</span></th>
            <th>7 天</th>
            <th class="is-num">较昨日</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="r in shown" :key="r.model_code" tabindex="0" @click="router.push(`/hall/${r.model_code}`)" @keydown.enter="router.push(`/hall/${r.model_code}`)">
            <td class="wq__model">
              <span class="wq__name">{{ r.model_code }}</span>
              <span v-if="raiseOf.get(r.model_code)" class="wq__raise" :title="`有挂牌已公示涨价，${formatTime(raiseOf.get(r.model_code)!.effective_from, 'MM-DD HH:mm')} 生效`">
                涨价预告 {{ formatTime(raiseOf.get(r.model_code)!.effective_from, 'MM-DD') }}
              </span>
            </td>
            <td class="is-num st-num">{{ price(r) }}</td>
            <td><PriceSpark :values="r.min_price_7d" /></td>
            <td class="is-num st-num">
              <span v-if="dayChange(r)" :class="`wq__chg is-${dayChange(r)!.dir}`">{{ dayChange(r)!.text }}</span>
              <span v-else class="wq__chg is-none">—</span>
            </td>
          </tr>
        </tbody>
      </table>
    </a-spin>
    <div class="wq__foot">
      <a-link @click="router.push('/price-changes')">涨价预告</a-link>
      <a-link @click="router.push({ path: '/hall', query: { view: 'market' } })">市场</a-link>
    </div>
  </div>
</template>

<style scoped>
.wq { display: flex; flex-direction: column; min-width: 0; }
.wq__head { display: flex; align-items: baseline; gap: 8px; margin-bottom: 12px; }
.wq__title { margin-bottom: 0; }
.wq__at { font-size: 12px; color: var(--st-text-3); }
.wq__body { display: block; flex: 1; }
.wq__table { width: 100%; border-collapse: collapse; font-size: 13px; }
.wq__table th { font-weight: 400; font-size: 12px; color: var(--st-text-3); text-align: left; padding: 0 4px 6px; white-space: nowrap; }
.wq__table td { padding: 8px 4px; border-top: 1px solid var(--st-table-line); vertical-align: middle; }
.wq__table tbody tr { cursor: pointer; }
.wq__table tbody tr:hover td, .wq__table tbody tr:focus-visible td { background: var(--st-fill-1, #F7F8FA); outline: none; }
.wq__table .is-num { text-align: right; }
.wq__unit { font-size: 11px; color: var(--st-text-4); }
.wq__model { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.wq__name { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 160px; }
.wq__raise { font-size: 11px; color: var(--st-warning); }
.wq__chg.is-down { color: var(--st-success); }
.wq__chg.is-up { color: var(--st-warning); }
.wq__chg.is-flat, .wq__chg.is-none { color: var(--st-text-3); }
.wq__foot { display: flex; justify-content: space-between; margin-top: 12px; font-size: 13px; }
</style>
