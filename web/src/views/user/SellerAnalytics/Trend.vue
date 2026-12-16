<script setup lang="ts">
import { computed, ref } from 'vue'
import type { AnalyticsDay } from '@/api/console/sell-analytics'
import { formatMoneyTrim, formatNumber } from '@/utils/format'
import { successPct } from '@/utils/trust'
import { bars, pctOf, shortDay } from './analytics'

const props = defineProps<{ rows: AnalyticsDay[] }>()
const labels = {
  paid_buyers: '扣费买家',
  income_micros: '成交收入',
  share_ppm: '路由份额',
  selected_n: '选中次数',
  req_n: '请求数',
  success_rate_ppm: '成功率',
}
const metric = ref<keyof typeof labels>('paid_buyers')
const active = ref<string>()
const points = computed(() => bars(props.rows, day => day[metric.value]))
const current = computed(() => props.rows.find(row => row.day === active.value) ?? props.rows.at(-1))

function display(value: number | null) {
  if (value == null) return '—'
  if (metric.value === 'income_micros') return formatMoneyTrim(value)
  if (metric.value === 'share_ppm') return pctOf(value)
  if (metric.value === 'success_rate_ppm') return successPct(value)
  return formatNumber(value)
}
</script>

<template>
  <div class="trend">
    <div class="trend__head">
      <h3>按日趋势</h3>
      <div class="trend__select">
        <a-select v-model="metric" aria-label="趋势指标" size="small">
          <a-option v-for="(label, name) in labels" :key="name" :value="name">{{ label }}</a-option>
        </a-select>
      </div>
    </div>
    <div class="trend__plot" :class="{ dense: rows.length > 10 }">
      <button v-for="(point, i) in points" :key="point.day" type="button" :aria-pressed="current?.day === point.day"
        :aria-label="point.day + ' ' + labels[metric] + ' ' + display(point.v)"
        @mouseenter="active = point.day" @focus="active = point.day" @click="active = point.day">
        <span class="trend__track">
          <span class="trend__bar" :style="{ height: point.h + '%' }">
            <span v-if="points.length <= 10" class="trend__value">{{ display(point.v) }}</span>
          </span>
        </span>
        <span class="trend__day">{{ points.length <= 10 || i % 6 === 0 || i === points.length - 1 ? shortDay(point.day) : '' }}</span>
      </button>
    </div>
    <div v-if="current" class="trend__detail">
      <strong>{{ current.day }}</strong>
      <span>扣费买家 {{ formatNumber(current.paid_buyers) }}</span>
      <span>收入 {{ formatMoneyTrim(current.income_micros) }}</span>
      <span>选中 {{ formatNumber(current.selected_n) }} / 候选 {{ formatNumber(current.candidate_n) }}（{{ pctOf(current.share_ppm) }}）</span>
      <span>请求 {{ formatNumber(current.req_n) }} · 成功率 {{ successPct(current.success_rate_ppm) }}</span>
      <span>失败 {{ formatNumber(current.fail_n) }}</span>
      <span v-if="current.ttft_p50_ms != null">首字 {{ formatNumber(current.ttft_p50_ms) }} 毫秒</span>
    </div>
  </div>
</template>

<style scoped>
.trend { min-width: 0; container-type: inline-size; }
.trend__head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 12px; }
.trend__head h3 { font-weight: 600; font-size: 14px; margin: 0; }
.trend__select { width: 120px; flex: none; }
.trend__plot { display: flex; height: 154px; padding: 0 12px; }
.trend__plot button { background: none; border: 0; padding: 20px 0 0; display: flex; flex-direction: column; align-items: center; min-width: 0; flex: 1; color: var(--st-text-2); cursor: pointer; font: inherit; font-size: 11px; }
.trend__track { width: 76%; max-width: 46px; flex: 1; display: flex; align-items: end; }
.trend__bar { width: 100%; position: relative; background: var(--st-primary-fill); opacity: .62; border-radius: 3px 3px 0 0; }
[aria-pressed=true] .trend__bar { opacity: 1; }
[aria-pressed=true] .trend__day { color: var(--st-primary-active); font-weight: 600; }
.trend__value { position: absolute; bottom: calc(100% + 3px); left: 50%; transform: translateX(-50%); white-space: nowrap; }
.trend__day { display: block; white-space: nowrap; padding-top: 6px; height: 20px; }
.trend__detail { display: flex; flex-wrap: wrap; gap: 3px 14px; margin-top: 12px; font-size: 12px; color: var(--st-text-2); line-height: 1.65; }
@container (max-width: 495px) {
  .trend__value { display: none; }
  .trend__plot { height: 112px; }
}
@container (max-width: 320px) {
  .trend__plot:not(.dense) button:nth-child(even) .trend__day,
  .trend__plot.dense button:nth-child(12n+7) .trend__day { visibility: hidden; }
}
</style>
