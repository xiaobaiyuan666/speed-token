<script setup lang="ts">
/**
 * 采购单近 30 天消耗曲线（北京自然日）：预付抵扣、记应付两组柱叠加，折线是累计采购成本。
 * 没有记录的日子补 0。微元 → 元只用于画图。配色取图表顺序。
 */
import { computed } from 'vue'
import { beijingDay } from '@/utils/keyQueryApi'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { BarChart, LineChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import type { PODaily } from '@/api/admin/procurement'
import { formatMoneyTrim } from '@/utils/format'

use([CanvasRenderer, BarChart, LineChart, GridComponent, TooltipComponent, LegendComponent])

const props = defineProps<{ daily: PODaily[] }>()

const days = computed(() => {
  const today = new Date()
  const map = new Map(props.daily.map((d) => [d.day, d]))
  const out: { day: string; consumed: number; payable: number }[] = []
  for (let i = 29; i >= 0; i--) {
    const day = beijingDay(today, -i)
    const d = map.get(day)
    out.push({ day, consumed: d?.consumed_micros ?? 0, payable: d?.payable_micros ?? 0 })
  }
  return out
})

const hasUsage = computed(() => days.value.some(d => d.consumed !== 0 || d.payable !== 0))
const axisMoney = (v: number) => '¥' + v.toLocaleString('en-US', { maximumFractionDigits: 6 })

const option = computed(() => {
  let acc = 0
  const cum = days.value.map((d) => (acc += d.consumed + d.payable) / 1_000_000)
  return {
    grid: { left: 4, right: 4, top: 36, bottom: 4, containLabel: true },
    legend: { top: 0, right: 0, textStyle: { color: '#656B75', fontSize: 12 } },
    tooltip: { trigger: 'axis', valueFormatter: (v: number) => formatMoneyTrim(Math.round(v * 1_000_000)) },
    xAxis: { type: 'category', data: days.value.map((d) => d.day.slice(5)), axisLine: { lineStyle: { color: '#E2E5EA' } }, axisLabel: { color: '#656B75' } },
    yAxis: [
      { type: 'value', minInterval: 0.000001, splitLine: { lineStyle: { color: '#F0F0F0' } }, axisLabel: { color: '#656B75', formatter: axisMoney } },
      { type: 'value', minInterval: 0.000001, splitLine: { show: false }, axisLabel: { color: '#656B75', formatter: axisMoney } },
    ],
    series: [
      { name: '预付抵扣', type: 'bar', stack: 'c', barMaxWidth: 18, itemStyle: { color: '#409EFF' }, data: days.value.map((d) => d.consumed / 1_000_000) },
      { name: '记应付', type: 'bar', stack: 'c', barMaxWidth: 18, itemStyle: { color: '#F7BA1E' }, data: days.value.map((d) => d.payable / 1_000_000) },
      { name: '近 30 天累计', type: 'line', yAxisIndex: 1, smooth: true, showSymbol: false, itemStyle: { color: '#67A943' }, data: cum },
    ],
  }
})
</script>

<template>
  <v-chart v-if="hasUsage" class="cc" :option="option" autoresize />
  <p v-else class="cc-empty">近 30 天没有预付抵扣或新增应付</p>
</template>

<style scoped>
.cc-empty { margin: 12px 0; color: var(--color-text-3); font-size: 13px; }
.cc { height: 260px; width: 100%; }
</style>
