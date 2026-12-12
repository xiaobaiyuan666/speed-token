<script setup lang="ts">
/**
 * 「趋势」页签的模型整体趋势（从报价页签下方挪出单列一页签）：GET /api/market/models/{code}/trend?range=7d|24h，
 * 全部在售挂牌合计的成功率、首字延迟 P50、输出吞吐三张小图（7 天按 6 小时、24 小时按 1 小时一个点）。
 * 逐挂牌的曲线在「可用性指标」页签。
 */
import { computed, ref, watch } from 'vue'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { LineChart } from 'echarts/charts'
import { GridComponent, TooltipComponent } from 'echarts/components'
import { getModelTrend, type MetricPoint, type ModelTrend } from '@/api/market'
import { isApiError } from '@/api/errors'
import { formatTime } from '@/utils/format'
import { TPS_HELP } from '../Hall/shared'
import { hasAnySample, hasProbePoint } from '@/utils/quality'

use([CanvasRenderer, LineChart, GridComponent, TooltipComponent])

const props = defineProps<{ modelCode: string }>()
const range = ref<'7d' | '24h'>('7d')
const data = ref<ModelTrend | null>(null)
const loading = ref(false)
const error = ref('')

async function load() {
  loading.value = true
  error.value = ''
  try {
    data.value = await getModelTrend(props.modelCode, range.value, { silent: true })
  } catch (e) {
    error.value = isApiError(e) ? e.display : '趋势加载失败'
  } finally {
    loading.value = false
  }
}
watch(() => [props.modelCode, range.value], load, { immediate: true })

type Kind = 'success' | 'ttft' | 'tps'
const CHARTS: { kind: Kind; title: string; tip?: string }[] = [
  { kind: 'success', title: '成功率' },
  { kind: 'ttft', title: '首字延迟（P50）' },
  { kind: 'tps', title: '输出吞吐（token/s）', tip: TPS_HELP },
]
const VALUE: Record<Kind, (p: MetricPoint) => number | null> = {
  success: (p) => (p.success_rate_ppm === null ? null : p.success_rate_ppm / 10_000),
  ttft: (p) => (p.ttft_p50_ms === null ? null : p.ttft_p50_ms / 1000),
  tps: (p) => (p.out_tps_milli === null || p.out_tps_milli === undefined ? null : p.out_tps_milli / 1000),
}
const COLOR_VAR: Record<Kind, string> = { success: '--st-success', ttft: '--st-primary-fill', tps: '--st-warning' }

function option(kind: Kind) {
  const d = data.value
  if (!d) return {}
  const color = getComputedStyle(document.body).getPropertyValue(COLOR_VAR[kind]).trim() || undefined
  const fmt = (v: number | null | undefined) =>
    v === null || v === undefined ? '—' : kind === 'success' ? `${Number(v).toFixed(1)}%` : kind === 'ttft' ? `${Number(v).toFixed(2)}s` : `${Number(v).toFixed(1)}`
  return {
    color: color ? [color] : undefined,
    grid: { left: 40, right: 8, top: 10, bottom: 22 },
    tooltip: { trigger: 'axis', valueFormatter: fmt },
    xAxis: {
      type: 'category',
      boundaryGap: false,
      data: d.points.map((p) => formatTime(p.t, range.value === '24h' ? 'HH:mm' : 'MM-DD HH:mm')),
      axisLabel: { fontSize: 10, hideOverlap: true },
    },
    yAxis:
      kind === 'success'
        ? { type: 'value', min: (v: { min: number }) => Math.max(0, Math.floor(v.min - 2)), max: 100, axisLabel: { fontSize: 10, formatter: '{value}%' } }
        : { type: 'value', axisLabel: { fontSize: 10, formatter: kind === 'ttft' ? '{value}s' : '{value}' } },
    series: [{ name: CHARTS.find((c) => c.kind === kind)!.title, type: 'line', showSymbol: true, symbolSize: 4, connectNulls: false, areaStyle: { opacity: 0.08 }, data: d.points.map(VALUE[kind]) }],
  }
}
const options = computed(() => Object.fromEntries(CHARTS.map((c) => [c.kind, option(c.kind)])) as Record<Kind, ReturnType<typeof option>>)
const hasData = computed(() => hasAnySample(data.value?.points))
const probeNote = computed(() => hasProbePoint(data.value?.points))
</script>

<template>
  <section class="tp">
    <div class="tp__bar">
      <span class="st-section-title tp__title">模型整体趋势</span>
      <span class="tp__muted">全部在售挂牌合计{{ data ? ` · ${data.listing_count} 个挂牌` : '' }}</span>
      <a-radio-group v-model="range" type="button" size="mini" class="tp__range">
        <a-radio value="7d">近 7 天</a-radio>
        <a-radio value="24h">近 24 小时</a-radio>
      </a-radio-group>
    </div>
    <a-alert v-if="error" type="error" class="tp__err">
      {{ error }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin v-else :loading="loading" class="tp__spin">
      <p v-if="data && !hasData" class="tp__muted">所选时间段内暂无调用样本。</p>
      <p v-else-if="probeNote" class="tp__muted">买家请求较少的时段，成功率与首字延迟用平台探测的结果（存活探测与例行抽检）；输出吞吐只按买家请求计算。</p>
      <div v-if="data" class="tp__charts">
        <div v-for="c in CHARTS" :key="c.kind" class="tp__chart">
          <div class="tp__chart-title">
            {{ c.title }}
            <a-tooltip v-if="c.tip" :content="c.tip" mini><icon-question-circle class="tp__q" /></a-tooltip>
          </div>
          <VChart :option="options[c.kind]" autoresize class="tp__canvas" />
        </div>
      </div>
    </a-spin>
  </section>
</template>

<style scoped>
.tp { margin-top: 20px; }
.tp__bar { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; margin-bottom: 8px; }
.tp__title { margin: 0; }
.tp__range { margin-left: auto; }
.tp__muted { font-size: 12px; color: var(--st-text-3); }
.tp__err { margin-bottom: 8px; }
.tp__spin { display: block; }
.tp__charts { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
.tp__chart { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 8px 10px 4px; min-width: 0; }
.tp__chart-title { font-size: 12px; font-weight: 600; display: flex; align-items: center; gap: 4px; }
.tp__q { color: var(--st-text-4); cursor: help; }
.tp__canvas { height: 150px; }
@media (max-width: 900px) {
  .tp__charts { grid-template-columns: 1fr; }
}
</style>
