<script setup lang="ts">
/**
 * 页签「可用性指标」：近 24 小时 / 近 7 天；挂牌多选；成功率、首字延迟（P50） 两张折线图（每条线一个挂牌）；
 * 下方验真与抽检记录表。另有输出吞吐（token/s）折线图，口径见 Hall/shared.ts TPS_HELP。接口 GET /api/market/models/{code}/metrics?range=&listings=
 */
import { computed, ref, watch } from 'vue'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { LineChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import EmptyState from '@/components/EmptyState.vue'
import { getModelMetrics, type ModelMetrics, type QuoteRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import { formatTime } from '@/utils/format'
import { VERIFY_TRIGGER_LABEL } from '@/utils/trust'
import { TPS_HELP } from '../Hall/shared'
import { hasAnySample, hasProbePoint } from '@/utils/quality'

use([CanvasRenderer, LineChart, GridComponent, LegendComponent, TooltipComponent])

const props = defineProps<{ modelCode: string; quotes: QuoteRow[]; active: boolean }>()

const range = ref<'24h' | '7d'>('24h')
const selected = ref<string[]>([])
const data = ref<ModelMetrics | null>(null)
const loading = ref(false)
const error = ref('')
let loadedKey = ''

const options = computed(() => props.quotes.map((q) => ({ value: q.short_code, label: `${q.asset_name}（${q.short_code}）` })))

async function load() {
  const key = `${props.modelCode}|${range.value}|${selected.value.join(',')}`
  if (key === loadedKey) return
  loading.value = true
  error.value = ''
  try {
    data.value = await getModelMetrics(props.modelCode, { range: range.value, listings: selected.value }, { silent: true })
    loadedKey = key
  } catch (e) {
    error.value = isApiError(e) ? e.display : '指标加载失败'
  } finally {
    loading.value = false
  }
}
// 页签切到这里才加载
watch(
  () => [props.active, range.value, selected.value.join(','), props.modelCode],
  () => {
    if (props.active) load()
  },
  { immediate: true },
)

/** 图表线条颜色：取主题变量，按顺序循环 */
const PALETTE_VARS = ['--st-primary-fill', '--st-success', '--st-warning', '--st-danger', '--st-info', '--st-primary-active']
function palette(): string[] {
  const cs = getComputedStyle(document.body)
  return PALETTE_VARS.map((v) => cs.getPropertyValue(v).trim()).filter(Boolean)
}

function chartOption(kind: 'success' | 'ttft' | 'tps') {
  const d = data.value
  if (!d) return {}
  const fmtT = (t: string) => formatTime(t, range.value === '24h' ? 'HH:mm' : 'MM-DD HH:mm')
  const xs = d.series[0]?.points.map((p) => fmtT(p.t)) ?? []
  return {
    color: palette(),
    grid: { left: 48, right: 16, top: 36, bottom: 28 },
    tooltip: {
      trigger: 'axis',
      valueFormatter: (v: number | null) =>
        v === null || v === undefined ? '—' : kind === 'success' ? `${Number(v).toFixed(1)}%` : kind === 'tps' ? `${Number(v).toFixed(1)} token/s` : `${Number(v).toFixed(2)}s`,
    },
    legend: { type: 'scroll', top: 0 },
    xAxis: { type: 'category', data: xs, boundaryGap: false },
    yAxis:
      kind === 'success'
        ? { type: 'value', min: (v: { min: number }) => Math.max(0, Math.floor(v.min - 2)), max: 100, axisLabel: { formatter: '{value}%' } }
        : { type: 'value', axisLabel: { formatter: kind === 'tps' ? '{value}' : '{value}s' } },
    series: d.series.map((s) => ({
      name: `${s.asset_name}（${s.short_code}）`,
      type: 'line',
      showSymbol: true,
      symbolSize: 3,
      connectNulls: false,
      data: s.points.map((p) =>
        kind === 'tps'
          ? p.out_tps_milli === null || p.out_tps_milli === undefined
            ? null
            : p.out_tps_milli / 1000
          : kind === 'success'
          ? p.success_rate_ppm === null
            ? null
            : p.success_rate_ppm / 10_000
          : p.ttft_p50_ms === null
            ? null
            : p.ttft_p50_ms / 1000,
      ),
    })),
  }
}
const successOpt = computed(() => chartOption('success'))
const ttftOpt = computed(() => chartOption('ttft'))
const tpsOpt = computed(() => chartOption('tps'))
const hasPoints = computed(() => !!data.value?.series.some((s) => hasAnySample(s.points)))
const probeNote = computed(() => !!data.value?.series.some((s) => hasProbePoint(s.points)))

const TRIGGER = VERIFY_TRIGGER_LABEL
const VERDICT: Record<string, { label: string; color: string }> = {
  pass: { label: '通过', color: 'green' },
  gray: { label: '待复核', color: 'orange' },
  fail: { label: '未通过', color: 'red' },
}
</script>

<template>
  <div class="mt">
    <div class="mt__bar">
      <a-radio-group v-model="range" type="button" size="small">
        <a-radio value="24h">近 24 小时</a-radio>
        <a-radio value="7d">近 7 天</a-radio>
      </a-radio-group>
      <a-select
        v-model="selected"
        :options="options"
        multiple
        allow-clear
        :max-tag-count="2"
        :limit="20"
        placeholder="全部挂牌（最多对比 20 个）"
        class="mt__pick"
        size="small"
      />
    </div>

    <a-alert v-if="error" type="error" class="mt__err">
      {{ error }}
      <template #action><a-button size="mini" @click="(loadedKey = ''), load()">重试</a-button></template>
    </a-alert>

    <a-spin :loading="loading" class="mt__spin">
      <template v-if="data && data.series.length">
        <p v-if="!hasPoints" class="mt__muted">所选时间段内暂无调用样本；样本数不足时不显示成功率和延迟。</p>
        <p v-else-if="probeNote" class="mt__muted">买家请求较少的时段，成功率与首字延迟用平台探测的结果（存活探测与例行抽检）；输出吞吐只按买家请求计算。</p>
        <div class="mt__charts">
          <div class="mt__chart">
            <div class="mt__chart-title">成功率</div>
            <VChart :option="successOpt" autoresize class="mt__canvas" />
          </div>
          <div class="mt__chart">
            <div class="mt__chart-title">首字延迟（P50）</div>
            <VChart :option="ttftOpt" autoresize class="mt__canvas" />
          </div>
          <div class="mt__chart">
            <div class="mt__chart-title">
              输出吞吐（token/s）
              <a-tooltip :content="TPS_HELP" mini><icon-question-circle class="mt__q" /></a-tooltip>
            </div>
            <VChart :option="tpsOpt" autoresize class="mt__canvas" />
          </div>
        </div>
      </template>
      <EmptyState v-else-if="data" compact title="暂无在售挂牌的指标" />

      <div class="st-section-title mt__sec">验真与抽检记录</div>
      <a-table :data="data?.verifications ?? []" :pagination="{ pageSize: 10, size: 'small' }" size="small" :bordered="false">
        <template #empty><EmptyState compact title="所选时间段内没有验真与抽检记录" /></template>
        <template #columns>
          <a-table-column title="时间" :width="170">
            <template #cell="{ record }"><span class="st-num">{{ formatTime(record.started_at) }}</span></template>
          </a-table-column>
          <a-table-column title="卖家">
            <template #cell="{ record }">{{ record.asset_name }} <span class="st-num mt__muted">{{ record.short_code }}</span></template>
          </a-table-column>
          <a-table-column title="检测" :width="120">
            <template #cell="{ record }">{{ TRIGGER[record.trigger] ?? record.trigger }}</template>
          </a-table-column>
          <a-table-column title="结果" :width="100">
            <template #cell="{ record }">
              <a-tag v-if="record.verdict" size="small" class="st-tag" :class="`st-tag--${VERDICT[record.verdict]?.color ?? 'gray'}`">
                {{ VERDICT[record.verdict]?.label ?? record.verdict }}
              </a-tag>
              <a-tag v-else size="small" class="st-tag st-tag--orange">进行中</a-tag>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-spin>
  </div>
</template>

<style scoped>
.mt__bar { display: flex; gap: 12px; align-items: center; flex-wrap: wrap; margin-bottom: 12px; }
:deep(.mt__pick) { width: 360px; max-width: 100%; }
.mt__err { margin-bottom: 12px; }
.mt__spin { display: block; }
.mt__charts { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.mt__chart { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 10px 12px; }
.mt__chart-title { font-size: 13px; font-weight: 600; margin-bottom: 4px; display: flex; align-items: center; gap: 4px; }
.mt__q { color: var(--st-text-4); cursor: help; }
.mt__canvas { height: 240px; }
.mt__muted { font-size: 12px; color: var(--st-text-3); }
.mt__sec { margin-top: 20px; }
@media (max-width: 1100px) {
  .mt__charts { grid-template-columns: 1fr; }
}
</style>
