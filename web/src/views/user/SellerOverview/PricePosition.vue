<script setup lang="ts">
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { getTicker, type Ticker } from '@/api/market'
import { microToUnitPrice } from '@/utils/format'
import { trendOf } from '@/utils/sparkline'
import PriceSpark from '@/views/public/Hall/PriceSpark.vue'
import { priceVerdict, type ListedOffer } from './price-position'

const PositionDrawer = defineAsyncComponent(() => import('./PositionDrawer.vue'))
const props = defineProps<{ offers: ListedOffer[]; feeRate: number | null; frozen: boolean }>()
const selected = ref('')
const ticker = ref<Ticker | null>(null)
let etag: string | undefined
let timer: ReturnType<typeof setInterval> | null = null
async function load() {
  try {
    const r = await getTicker(etag, { silent: true })
    if (r.notModified || !r.data) return
    etag = r.etag
    ticker.value = r.data
  } catch {
    ticker.value = null
    etag = undefined
  }
}
onMounted(() => {
  void load()
  timer = setInterval(() => document.visibilityState === 'visible' && void load(), 60_000)
})
onBeforeUnmount(() => timer && clearInterval(timer))

// 概览按模型收起同一卖家的多条报价。抽屉按本次用量读取市场现价，比较所有可比挂牌。
const size = 6
const page = ref(1)
const groups = computed(() => {
  const byModel = new Map<string, ListedOffer[]>()
  for (const offer of props.offers) {
    const group = byModel.get(offer.model)
    if (group) group.push(offer)
    else byModel.set(offer.model, [offer])
  }
  return [...byModel.values()]
})
watch(groups, list => { page.value = Math.min(page.value, Math.ceil(list.length / size) || 1) })
const rows = computed(() => {
  const market = new Map((ticker.value?.items ?? []).map(r => [r.model_code, r]))
  const w = ticker.value?.composite_weights ?? { in: 1, out: 1 }
  const composite = ({ price }: ListedOffer) => price ? price.price_in_micros_per_m * w.in + price.price_out_micros_per_m * w.out : Infinity
  return groups.value.slice((page.value - 1) * size, page.value * size).map(group => {
    const mine = group.reduce((a, b) => composite(a) <= composite(b) ? a : b)
    const row = market.get(mine.model)
    const complete = group.every(o => o.price != null)
    const verdict = complete && mine.price && row ? priceVerdict(
      { in: mine.price.price_in_micros_per_m, out: mine.price.price_out_micros_per_m, shortCode: mine.short },
      { in: row.min_price_in_micros_per_m, out: row.min_price_out_micros_per_m, listing: row.min_price_listing, sellerCount: row.seller_count }, w,
    ) : null
    const showMinimum = row?.seller_count !== 1 && row?.min_price_in_micros_per_m != null && row.min_price_out_micros_per_m != null &&
      (!complete || row.min_price_in_micros_per_m !== mine.price?.price_in_micros_per_m || row.min_price_out_micros_per_m !== mine.price.price_out_micros_per_m)
    return { mine, row, count: group.length, complete, verdict, showMinimum }
  })
})
const showTrend = computed(() => rows.value.some(r => trendOf(r.row?.min_price_7d ?? [])))
const pair = (i: number | null | undefined, o: number | null | undefined) => i == null ? '—' : `¥${microToUnitPrice(i)} / ¥${microToUnitPrice(o)}`
</script>

<template>
  <div class="st-card pp">
    <div class="pp__head">
      <h3 class="st-section-title pp__title">价格竞争力</h3>
      <span class="pp__unit">入 / 出 · 元 / 百万 Token</span>
      <router-link class="pp__all" :to="{ path: '/hall', query: { view: 'market' } }">查看市场</router-link>
    </div>
    <table class="pp__table">
      <thead>
        <tr>
          <th>模型</th>
          <th class="is-num" title="每个模型取我按行情权重折算后综合单价最低的一份报价">我的最低报价</th>
          <th v-if="showTrend" class="pp__spark">7 天走势</th>
          <th class="is-num" title="按行情综合单价比较，含自有挂牌">综合单价</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="r in rows" :key="r.mine.model" @click="selected = r.mine.id">
          <td class="pp__model">{{ r.mine.model }}
            <div v-if="r.count > 1" class="pp__min">{{ r.count }} 份在售</div>
          </td>
          <td class="is-num st-num">
            <div v-if="r.complete">{{ pair(r.mine.price?.price_in_micros_per_m, r.mine.price?.price_out_micros_per_m) }}</div>
            <div v-else>查看现价</div>
            <div v-if="r.showMinimum" class="pp__min">最低 {{ pair(r.row?.min_price_in_micros_per_m, r.row?.min_price_out_micros_per_m) }}</div>
          </td>
          <td v-if="showTrend" class="pp__spark"><PriceSpark :values="r.row?.min_price_7d" /></td>
          <td class="is-num">
            <div v-if="r.verdict && r.verdict.text !== '—'" :class="'is-' + r.verdict.tone">{{ r.verdict.text }}</div>
            <button type="button" aria-haspopup="dialog" :aria-label="r.mine.model + ' 按量比价'">按量比价 ›</button>
          </td>
        </tr>
      </tbody>
    </table>
    <a-pagination v-if="groups.length > size" v-model:current="page" class="pp__pages" :total="groups.length" :page-size="size" size="small" simple />
    <PositionDrawer v-if="selected" :offers="offers" :initial="selected" :fee-rate="feeRate" :frozen="frozen" @close="selected = ''" />
  </div>
</template>

<style scoped>
.pp { display: flex; flex-direction: column; min-width: 0; container-type: inline-size; }
.pp__head { display: flex; gap: 4px 10px; flex-wrap: wrap; align-items: baseline; margin-bottom: 12px; }
.pp__title { margin-bottom: 0; }
.pp__all { margin-left: auto; font-size: 12px; color: var(--st-primary-fill); }
.pp__table { width: 100%; border-collapse: collapse; font-size: 13px; }
.pp__table th { font-weight: 400; font-size: 12px; color: var(--st-text-3); text-align: left; padding: 0 4px 6px; }
.pp__table td { padding: 8px 4px; border-top: 1px solid var(--st-table-line); }
.pp__table tbody tr { cursor: pointer; }
.pp__table tbody tr:hover td, .pp__table tbody tr:focus-within td { background: var(--st-fill-1, #F7F8FA); }
.pp__table .is-num { text-align: right; font-variant-numeric: tabular-nums; }
.pp__table .pp__spark { width: 20%; text-align: center; }
.pp__unit, .pp__min { font-size: 12px; color: var(--st-text-3); }
.pp__model { font-weight: 500; max-width: 150px; overflow-wrap: anywhere; }
.pp__table button { border: 0; background: none; padding: 3px 0; white-space: nowrap; color: var(--st-primary-fill); cursor: pointer; font-size: 13px; }
.pp__pages { align-self: flex-end; margin-top: 10px; }
.is-ok { color: var(--st-success); }
.is-warn { color: var(--st-warning); }
.is-flat, .is-none { color: var(--st-text-3); }
@container (max-width: 480px) {
  .pp__spark { display: none; }
  .pp__table { font-size: 12px; }
  .pp__table td { overflow-wrap: anywhere; }
}
</style>
