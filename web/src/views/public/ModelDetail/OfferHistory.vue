<script setup lang="ts">
import { computed } from 'vue'
import type { OfferHistory } from '@/api/market'
import { formatNumber } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { ppmPct } from '@/utils/trust'
import { offerCalendar } from './offerHistory'

const props = defineProps<{ history: OfferHistory }>()
const rows = computed(() => offerCalendar(props.history).map(({ date, level, sample }) => {
  const rate = !sample ? '无请求' : level === 'limited' ? '全部限流' : level === 'low' ? '样本不足' : ppmPct(sample.success_rate_ppm)
  const tip = date + ' · ' + (sample ? `${formatNumber(sample.requests)} 次请求 · ${sample.limited} 次限流 · ` : '') + rate
  return { date, level, sample, rate, tip }
}))
const comparable = computed(() => props.history.days.filter(day => day.success_rate_ppm != null).length)
</script>

<template>
  <div class="hist">
    <p v-if="!history.days.length">近 30 天暂无买家请求记录</p>
    <details v-else>
      <summary>
        <span>近 30 天 · {{ history.days.length }} 天有请求 · {{ comparable }} 天样本达标</span>
        <span class="hist__link">按日查看</span>
        <span class="hist__bar" role="img" aria-label="按日成功率，左侧最早，右侧为今天">
          <a-tooltip v-for="d in rows" :key="d.date" :content="d.tip" mini>
            <i :class="d.level" />
          </a-tooltip>
        </span>
      </summary>
      <div class="hist__table" tabindex="0" role="region" aria-label="每日买家请求">
        <table>
          <thead>
            <tr><th>北京日</th><th>买家请求</th><th>限流</th><th>成功率</th></tr>
          </thead>
          <tbody>
            <tr v-for="d in rows.slice().reverse()" :key="d.date">
              <td>{{ d.date.slice(5) }}</td>
              <td>{{ formatNumber(d.sample?.requests ?? 0) }}</td>
              <td>{{ formatNumber(d.sample?.limited) }}</td>
              <td>{{ d.rate }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p>只统计买家请求，今天统计至 {{ beijingShort(history.as_of).slice(-5) }}。每日扣除限流后满 {{ formatNumber(Math.max(1, history.min_samples)) }} 次才显示成功率。</p>
      <p>从左至右按日期排列。绿 ≥ 95%，橙 ≥ 80% 且低于 95%，红低于 80%，浅红为全部限流，灰色为样本不足或无请求。</p>
    </details>
  </div>
</template>

<style scoped>
.hist { margin-top: 14px; font-size: 12px; color: var(--st-text-2); }
summary { display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 7px; cursor: pointer; list-style: none; }
summary::-webkit-details-marker { display: none; }
.hist__link { color: var(--st-primary-fill); }
.hist__link::after { content: ' ▾'; }
details[open] .hist__link::after { content: ' ▴'; }
.hist__bar { display: flex; width: 100%; gap: 2px; height: 13px; }
i { display: block; flex: 1; border-radius: 2px; background: var(--st-table-line); }
.ok { background: var(--st-success); }
.degraded { background: var(--st-warning); }
.down { background: var(--st-danger); }
.limited { background: var(--st-danger); opacity: .4; }
.low { background: var(--st-text-3); opacity: .6; }
.hist__table { margin-top: 10px; max-height: 214px; overflow: auto; font-variant-numeric: tabular-nums; }
table { width: 100%; border-collapse: collapse; }
th, td { padding: 6px 4px; text-align: right; border-bottom: 1px solid var(--st-table-line); }
th { position: sticky; top: 0; background: var(--st-bg-page); font-weight: 500; }
th:first-child, td:first-child { text-align: left; }
p { color: var(--st-text-3); line-height: 1.6; margin: 8px 0 0; }
</style>
