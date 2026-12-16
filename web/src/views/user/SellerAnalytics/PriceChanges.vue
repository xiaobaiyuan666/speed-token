<script setup lang="ts">
import { computed, ref } from 'vue'
import type { PriceEffect } from '@/api/console/sell-analytics'
import { formatMoneyTrim, formatNumber, microToUnitPrice } from '@/utils/format'
import { repeatText } from './analytics'
import { changedRates, comparisonRows, durationText, repeatChange } from './changes'

const props = defineProps<{ changes: PriceEffect[] }>()
const active = ref(0)
const item = computed(() => props.changes[active.value] ?? props.changes[0])
const periods = computed(() => [item.value.before, item.value.after])
const incomplete = computed(() => periods.value.some(p => p.excluded))
const canRepeat = computed(() => periods.value.every(p => p.crosses_day))
const stamp = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
})
const time = (iso: string) => stamp.format(new Date(iso))
const rate = (n: number | null) => n == null ? '不单计' : '¥' + microToUnitPrice(n)
const metric = (n: number | null, money: boolean) => n == null ? '—' : money ? formatMoneyTrim(n) : formatNumber(n)
</script>

<template>
  <section class="effect" aria-label="调价前后经营对比">
    <div class="effect__head">
      <b>调价生效时间</b>
      <a-select v-if="changes.length > 1" v-model="active" size="small" aria-label="选择调价时间">
        <a-option v-for="(change, i) in changes" :key="change.effective_at" :value="i">{{ time(change.effective_at) }}</a-option>
      </a-select>
      <b v-else>{{ time(item.effective_at) }}</b>
    </div>
    <div class="effect__rates">
      <span v-for="r in changedRates(item)" :key="r.label">{{ r.label }} <b>{{ rate(r.before) }} → {{ rate(r.after) }}</b></span>
      <small>每百万 Token</small>
    </div>
    <p>{{ time(item.start) }} 至 {{ time(item.end) }} · 前后各 {{ durationText(item) }}</p>
    <table>
      <thead>
        <tr><th scope="col">指标</th><th scope="col">调价前</th><th scope="col">调价后</th><th scope="col">增减</th></tr>
      </thead>
      <tbody>
        <tr v-for="r in comparisonRows(item)" :key="r.label">
          <th scope="row">{{ r.label }}</th>
          <td>{{ metric(r.before, r.money) }}</td>
          <td>{{ metric(r.after, r.money) }}</td>
          <td>{{ r.delta != null && r.delta > 0 ? '+' : '' }}{{ metric(r.delta, r.money) }}</td>
        </tr>
        <tr>
          <th scope="row">复购率</th>
          <td v-for="(period, i) in periods" :key="i">{{ period.crosses_day ? repeatText(period.buyers) : '—' }}</td>
          <td>{{ repeatChange(item) }}</td>
        </tr>
      </tbody>
    </table>
    <p v-if="incomplete" class="effect__notice">调价前 {{ item.before.excluded }} 笔、调价后 {{ item.after.excluded }} 笔缺少匹配的计费版本，未计入比较。仅列可核对数据，不计算增减。</p>
    <p v-else-if="!item.before.calls || !item.after.calls" class="effect__notice">调价{{ item.before.calls ? '后' : item.after.calls ? '前' : '前后' }}暂无扣费，不计算增减。</p>
    <p v-else-if="periods.some(p => p.buyers.paid === 1)" class="effect__notice">有时段仅 1 位扣费买家，样本较少。</p>
    <p v-if="!canRepeat">观察时段未跨过北京时间零点时，不展示该时段的复购。</p>
    <p>按请求开始时间和计费版本统计。只计其他买家的正扣费，含赠金，未扣后续退款。买家在同一时段内至少两个北京自然日有扣费才算复购。</p>
    <p>前后等长，限统计期内相邻两次报价的生效时段。暂停、流量和路由变化也会影响结果。</p>
  </section>
</template>

<style scoped>
.effect { container-type: inline-size; min-width: 0; font-size: 13px; font-variant-numeric: tabular-nums; color: var(--st-text-2); }
.effect__head, .effect__rates { display: flex; flex-wrap: wrap; gap: 8px 14px; align-items: center; line-height: 1.6; }
.effect__head { margin: 4px 0 10px; justify-content: space-between; }
.effect__head :deep(.arco-select) { width: 156px; }
.effect__rates { padding: 10px; border-radius: 6px; background: var(--st-bg-page); }
.effect b, .effect tbody td:nth-child(3) { color: var(--st-text-1); font-weight: 600; }
.effect small, .effect p { font-size: 12px; line-height: 1.6; color: var(--st-text-3); }
.effect p { margin: 10px 0; }
.effect .effect__notice { color: var(--st-text-2); }
.effect table { width: 100%; border-collapse: collapse; }
.effect th { font-weight: 400; }
.effect th, .effect td { padding: 9px 6px; text-align: right; line-height: 1.5; border-bottom: 1px solid var(--st-table-line); }
.effect th:first-child { text-align: left; }
.effect thead { background: var(--st-bg-page); color: var(--st-text-2); }
@container (max-width: 414px) {
  .effect table { table-layout: fixed; font-size: 12px; }
  .effect th, .effect td { padding: 8px 2px; overflow-wrap: anywhere; }
  .effect tr > :last-child { display: none; }
  .effect th:first-child { width: 76px; }
}
</style>
