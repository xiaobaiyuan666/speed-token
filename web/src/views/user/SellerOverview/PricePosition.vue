<script setup lang="ts">
/**
 * 卖家概览「我的价格在市场里的位置」。
 * 每个有在售挂牌的模型一行：我的价（同模型多个挂牌取综合单价最低的那个）、市场最低价、7 天市场最低价走势、结论。
 * 结论：市场最低价就是我的挂牌 → 「最低价 ✓」；否则按综合单价（行情接口的 composite_weights 折算输入、输出价）写「比最低贵 x%」，不到 1% 写「和最低价持平」。
 * 数据：父组件传入的我的挂牌（/sell/listings）+ 行情 /market/ticker（60 秒刷新）。不新增后端接口。点行进资产详情调价。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import EmptyState from '@/components/EmptyState.vue'
import { getTicker, type Ticker, type TickerRow } from '@/api/market'
import type { OverviewListing } from '@/api/console/overview'
import { microToUnitPrice } from '@/utils/format'
import PriceSpark from '@/views/public/Hall/PriceSpark.vue'
import { priceVerdict, type Verdict } from './price-position'

const props = defineProps<{ listings: OverviewListing[] }>()
const router = useRouter()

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
    /* 行情读不到时这一块只显示我的价 */
  }
}
onMounted(() => {
  void load()
  timer = setInterval(() => document.visibilityState === 'visible' && void load(), 60_000)
})
onBeforeUnmount(() => timer && clearInterval(timer))

interface Row {
  model: string
  mine: OverviewListing
  market: TickerRow | null
  verdict: Verdict
}

const rows = computed<Row[]>(() => {
  const w = ticker.value?.composite_weights ?? { in: 1, out: 1 }
  const comp = (i: number, o: number) => i * w.in + o * w.out
  const byModel = new Map<string, OverviewListing>()
  for (const l of props.listings) {
    if (l.status !== 'listed' || !l.price) continue
    const cur = byModel.get(l.model_code)
    const c = comp(l.price.price_in_micros_per_m, l.price.price_out_micros_per_m)
    if (!cur || c < comp(cur.price!.price_in_micros_per_m, cur.price!.price_out_micros_per_m)) byModel.set(l.model_code, l)
  }
  const market = new Map((ticker.value?.items ?? []).map((r) => [r.model_code, r]))
  return [...byModel.entries()].slice(0, 6).map(([model, mine]) => {
    const m = market.get(model) ?? null
    const verdict = priceVerdict(
      { in: mine.price!.price_in_micros_per_m, out: mine.price!.price_out_micros_per_m, shortCode: mine.short_code },
      m ? { in: m.min_price_in_micros_per_m, out: m.min_price_out_micros_per_m, listing: m.min_price_listing } : null,
      w,
    )
    return { model, mine, market: m, verdict }
  })
})

const pair = (i: number | null | undefined, o: number | null | undefined) => (i == null ? '—' : `¥${microToUnitPrice(i)} / ¥${microToUnitPrice(o)}`)
</script>

<template>
  <div class="st-card pp">
    <div class="pp__head">
      <h3 class="st-section-title pp__title">价格竞争力</h3>
      <a-link class="pp__all" @click="router.push({ path: '/hall', query: { view: 'market' } })">查看市场 &gt;</a-link>
    </div>
    <EmptyState v-if="!rows.length" compact title="还没有在售的挂牌" description="挂牌上架后，这里对比你的价格和市场最低价。">
      <a-button size="small" @click="router.push('/sell/new')">上架资产</a-button>
    </EmptyState>
    <table v-else class="pp__table">
      <thead>
        <tr>
          <th>模型</th>
          <th class="is-num">我的价 / 市场最低 <span class="pp__unit">入 / 出</span></th>
          <th>7 天</th>
          <th class="is-num">位置</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="r in rows" :key="r.model" tabindex="0" title="调价" @click="router.push(`/sell/assets/${r.mine.asset_id}`)" @keydown.enter="router.push(`/sell/assets/${r.mine.asset_id}`)">
          <td class="pp__model">{{ r.model }}</td>
          <td class="is-num st-num">
            <div>{{ pair(r.mine.price?.price_in_micros_per_m, r.mine.price?.price_out_micros_per_m) }}</div>
            <div class="pp__muted pp__min">最低 {{ pair(r.market?.min_price_in_micros_per_m, r.market?.min_price_out_micros_per_m) }}</div>
          </td>
          <td><PriceSpark :values="r.market?.min_price_7d" /></td>
          <td class="is-num"><span :class="`pp__v is-${r.verdict.tone}`">{{ r.verdict.text }}</span></td>
        </tr>
      </tbody>
    </table>
    <div v-if="rows.length" class="pp__foot">单位：¥ / 百万 tokens，按综合单价比较。点击行可调价或设置自动调价。</div>
  </div>
</template>

<style scoped>
.pp { display: flex; flex-direction: column; min-width: 0; }
.pp__head { display: flex; align-items: baseline; margin-bottom: 12px; }
.pp__title { margin-bottom: 0; }
.pp__all { margin-left: auto; }
.pp__table { width: 100%; border-collapse: collapse; font-size: 13px; }
.pp__table th { font-weight: 400; font-size: 12px; color: var(--st-text-3); text-align: left; padding: 0 4px 6px; white-space: nowrap; }
.pp__table td { padding: 8px 4px; border-top: 1px solid var(--st-table-line); }
.pp__table tbody tr { cursor: pointer; }
.pp__table tbody tr:hover td, .pp__table tbody tr:focus-visible td { background: var(--st-fill-1, #F7F8FA); outline: none; }
.pp__table .is-num { text-align: right; white-space: nowrap; }
.pp__unit { font-size: 11px; color: var(--st-text-4); }
.pp__model { font-weight: 500; max-width: 150px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pp__muted { color: var(--st-text-3); }
.pp__min { font-size: 12px; }
.pp__v.is-ok { color: var(--st-success); }
.pp__v.is-warn { color: var(--st-warning); }
.pp__v.is-flat, .pp__v.is-none { color: var(--st-text-3); }
.pp__foot { margin-top: 10px; font-size: 12px; color: var(--st-text-3); }
</style>
