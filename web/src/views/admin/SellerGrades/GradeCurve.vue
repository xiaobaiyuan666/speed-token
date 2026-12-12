<script setup lang="ts">
/**
 * 每日得分曲线：成功率、计量一致率、抽检通过率三条折线（近 90 天，样本不足的日子断开），
 * 下方每日等级色条（人工调整的日子加斜纹，悬停看生效等级与公式结果）。
 */
import { computed } from 'vue'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { LineChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import type { AdminGradeDay } from '@/api/admin/trust'
import { GRADE_LABEL, GRADE_TONE } from '@/utils/trust'

use([CanvasRenderer, LineChart, GridComponent, TooltipComponent, LegendComponent])

const props = defineProps<{ history: AdminGradeDay[] }>()
const SERIES = [
  { key: 'success_rate', name: '成功率', color: '#409EFF' },
  { key: 'meter_consistency', name: '计量一致率', color: '#67A943' },
  { key: 'sampling_pass', name: '抽检通过率', color: '#F7BA1E' },
]
const option = computed(() => ({
  grid: { left: 52, right: 16, top: 32, bottom: 28 },
  legend: { top: 0, right: 0, textStyle: { color: '#656B75', fontSize: 12 } },
  tooltip: { trigger: 'axis', valueFormatter: (v: number | null) => (v === null || v === undefined ? '样本不足' : `${v.toFixed(1)}%`) },
  xAxis: { type: 'category', data: props.history.map((h) => h.day.slice(5)), axisLine: { lineStyle: { color: '#E2E5EA' } }, axisLabel: { color: '#656B75' } },
  yAxis: { type: 'value', max: 100, splitLine: { lineStyle: { color: '#F0F0F0' } }, axisLabel: { color: '#656B75', formatter: (v: number) => `${v}%` } },
  series: SERIES.map((s) => ({
    name: s.name,
    type: 'line',
    connectNulls: false,
    showSymbol: props.history.length < 20,
    itemStyle: { color: s.color },
    data: props.history.map((h) => {
      const v = h.values?.[s.key]
      return v === null || v === undefined ? null : Math.floor(v / 1000) / 10
    }),
  })),
}))
</script>

<template>
  <div>
    <v-chart v-if="history.length" class="gc" :option="option" autoresize />
    <div v-if="history.length" class="gc-bar">
      <a-tooltip
        v-for="h in history"
        :key="h.day"
        :content="`${h.day}：${GRADE_LABEL[h.grade]}${h.manual ? `（人工调整，公式结果 ${GRADE_LABEL[h.formula_grade]}）` : ''}${h.is_new ? ' · 新上架' : ''}`"
        mini
      >
        <i class="gc-cell" :class="[`is-${GRADE_TONE[h.grade]}`, { 'is-manual': h.manual }]" />
      </a-tooltip>
    </div>
    <div v-else class="gc-empty">还没有每日历史</div>
  </div>
</template>

<style scoped>
.gc { height: 240px; width: 100%; }
.gc-bar { display: flex; flex-wrap: wrap; gap: 2px; margin-top: 6px; }
.gc-cell { display: inline-block; width: 8px; height: 16px; border-radius: 2px; }
.gc-cell.is-success { background: var(--st-success); }
.gc-cell.is-info { background: var(--st-info); opacity: 0.5; }
.gc-cell.is-warning { background: var(--st-warning); }
.gc-cell.is-danger { background: var(--st-danger); }
.gc-cell.is-manual { background-image: repeating-linear-gradient(45deg, rgba(255, 255, 255, 0.6) 0 2px, transparent 2px 4px); }
.gc-empty { font-size: 12px; color: var(--st-text-3); }
</style>
