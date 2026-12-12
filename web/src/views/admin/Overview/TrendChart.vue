<script setup lang="ts">
/**
 * 交易趋势折线（高 280px）。金额维度按微元传入，图上按元显示（只做展示换算，不参与计算）。
 * 配色取图表顺序首色 #409EFF。
 */
import { computed } from 'vue'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { LineChart } from 'echarts/charts'
import { GridComponent, TooltipComponent } from 'echarts/components'
import type { OverviewTrendPoint } from '@/api/admin/overview'
import { formatMoney, formatNumber } from '@/utils/format'
import type { TrendDim } from './trend'

use([CanvasRenderer, LineChart, GridComponent, TooltipComponent])

const props = defineProps<{ points: OverviewTrendPoint[]; dim: TrendDim }>()

const isMoney = computed(() => props.dim !== 'req_n')
const option = computed(() => ({
  grid: { left: 56, right: 16, top: 16, bottom: 28 },
  tooltip: {
    trigger: 'axis',
    valueFormatter: (v: number) => (isMoney.value ? formatMoney(Math.round(v * 1_000_000)) : formatNumber(v)),
  },
  xAxis: { type: 'category', data: props.points.map((p) => p.day.slice(5)), axisLine: { lineStyle: { color: '#E2E5EA' } }, axisLabel: { color: '#656B75' } },
  yAxis: {
    type: 'value',
    splitLine: { lineStyle: { color: '#F0F0F0' } },
    axisLabel: { color: '#656B75', formatter: (v: number) => (isMoney.value ? `¥${formatNumber(v)}` : formatNumber(v)) },
  },
  series: [
    {
      type: 'line',
      smooth: true,
      showSymbol: props.points.length <= 31,
      itemStyle: { color: '#409EFF' },
      areaStyle: { color: 'rgba(64,158,255,0.08)' },
      // 微元 → 元只用于画图
      data: props.points.map((p) => {
        const v = p[props.dim]
        if (v === null || v === undefined) return 0
        return isMoney.value ? Number(v) / 1_000_000 : Number(v)
      }),
    },
  ],
}))
</script>

<template>
  <v-chart class="tc" :option="option" autoresize />
</template>

<style scoped>
.tc { height: 280px; width: 100%; }
</style>
