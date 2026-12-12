<script setup lang="ts">
/**
 * 用量统计图：按天的消费金额（柱）+ 请求数（线），右侧按模型的消费占比 TOP 5。
 * 数据：GET /api/console/buy/usage?group_by=day|model（按北京时间自然日聚合，约 5 分钟一更新），随时间、模型、Key、挂牌筛选联动。
 */
import { computed, ref, watch } from 'vue'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { BarChart, LineChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'
import Money from '@/components/Money.vue'
import { getUsage, type UsageItem } from '@/api/console/usage'
import { formatMoney, formatNumber, formatTokensShort } from '@/utils/format'
import { errMsg } from './util'
import { tagQuery } from './tags'

use([BarChart, LineChart, GridComponent, LegendComponent, TooltipComponent, CanvasRenderer])

// tag：用量标签筛选值（UNTAGGED = 只看没打标签的），换成接口的 tag / untagged
// projectId：项目筛选（prj_… 或 none = 未分组）
const props = defineProps<{ from: string; to: string; model?: string; keyId?: string; listingId?: string; tag?: string; projectId?: string; reloadToken: number; recentRequests?: number }>()

const days = ref<UsageItem[]>([])
const models = ref<UsageItem[]>([])
const loading = ref(false)
const err = ref('')

async function load() {
  loading.value = true
  err.value = ''
  try {
    const q = { from: props.from, to: props.to, model: props.model || undefined, key: props.keyId || undefined, listing_id: props.listingId || undefined, ...tagQuery(props.tag), project_id: props.projectId || undefined }
    const [d, m] = await Promise.all([getUsage({ ...q, group_by: 'day' }, { silent: true }), getUsage({ ...q, group_by: 'model' }, { silent: true })])
    days.value = d.items ?? []
    models.value = (m.items ?? []).filter((x) => x.req_n > 0).slice(0, 5)
  } catch (e) {
    err.value = errMsg(e, '统计图加载失败')
  } finally {
    loading.value = false
  }
}

watch(() => [props.from, props.to, props.model, props.keyId, props.listingId, props.tag, props.projectId, props.reloadToken], load, { immediate: true })

function cssVar(name: string, fallback: string) {
  const v = typeof document !== 'undefined' ? getComputedStyle(document.body).getPropertyValue(name).trim() : ''
  return v || fallback
}

const option = computed(() => {
  const primary = cssVar('--st-primary', '#409EFF')
  const success = cssVar('--st-success', '#67A943')
  const text3 = cssVar('--st-text-3', '#656B75')
  const line = cssVar('--st-table-line', '#F0F0F0')
  const x = days.value.map((d) => (d.day ?? '').slice(5))
  return {
    color: [primary, success],
    // 图例居中、绘图区下移：原来图例在左上角，和左轴单位「元」叠在一起（手机上尤其明显）
    grid: { left: 8, right: 8, top: 48, bottom: 4, containLabel: true },
    legend: { top: 0, left: 'center', itemWidth: 12, itemHeight: 8, textStyle: { color: text3, fontSize: 12 } },
    tooltip: {
      trigger: 'axis',
      formatter: (ps: { dataIndex: number }[]) => {
        const it = days.value[ps[0]?.dataIndex ?? 0]
        if (!it) return ''
        return [
          it.day,
          `消费金额　${formatMoney(it.cost_micros, 6)}`,
          `请求数　　${formatNumber(it.req_n)}`,
          `Token 　　${formatTokensShort(it.total_tokens)}`,
        ].join('<br/>')
      },
    },
    xAxis: { type: 'category', data: x, axisLine: { lineStyle: { color: line } }, axisLabel: { color: text3, fontSize: 11 }, axisTick: { show: false } },
    yAxis: [
      { type: 'value', name: '元', nameTextStyle: { color: text3, fontSize: 11 }, axisLabel: { color: text3, fontSize: 11 }, splitLine: { lineStyle: { color: line } } },
      { type: 'value', name: '请求', nameTextStyle: { color: text3, fontSize: 11 }, axisLabel: { color: text3, fontSize: 11 }, splitLine: { show: false }, minInterval: 1 },
    ],
    series: [
      { name: '消费金额', type: 'bar', barMaxWidth: 24, data: days.value.map((d) => d.cost_micros / 1_000_000) },
      { name: '请求数', type: 'line', yAxisIndex: 1, smooth: true, symbolSize: 5, data: days.value.map((d) => d.req_n) },
    ],
  }
})

const empty = computed(() => !loading.value && !err.value && days.value.every((d) => d.req_n === 0))
</script>

<template>
  <div class="st-card uc">
    <div class="st-section-title">用量趋势</div>
    <a-alert v-if="err" type="error">
      {{ err }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin v-else :loading="loading" class="uc__body st-m-stack">
      <div class="uc__chart">
        <div v-if="empty" class="uc__empty">{{ (recentRequests ?? 0) > 0 ? '刚才的调用约 5 分钟后计入走势，明细见下方列表' : '所选时间内还没有调用' }}</div>
        <VChart v-else :option="option" autoresize class="uc__v" />
      </div>
      <div class="uc__side">
        <div class="uc__side-title">按模型消费 TOP 5</div>
        <div v-if="!models.length" class="uc__muted">—</div>
        <div v-for="m in models" :key="m.model_code" class="uc__row">
          <div class="uc__row-top">
            <span class="st-num uc__model">{{ m.model_code }}</span>
            <Money :value="m.cost_micros" />
          </div>
          <a-progress :percent="(m.share_ppm ?? 0) / 1_000_000" :show-text="false" size="small" />
          <div class="uc__muted">{{ formatNumber(m.req_n) }} 次 · {{ formatTokensShort(m.total_tokens) }} tokens</div>
        </div>
      </div>
    </a-spin>
    <div class="uc__foot">按自然日（北京时间）统计，数据每 5 分钟更新。</div>
  </div>
</template>

<style scoped>
.uc__body { display: flex; gap: 24px; width: 100%; }
.uc__chart { flex: 1; min-width: 0; height: 240px; }
.uc__v { height: 240px; width: 100%; }
.uc__empty { height: 100%; display: flex; align-items: center; justify-content: center; color: var(--st-text-3); font-size: 13px; }
.uc__side { width: 260px; flex: none; display: flex; flex-direction: column; gap: 10px; }
.uc__side-title { font-size: 12px; color: var(--st-text-3); }
.uc__row-top { display: flex; justify-content: space-between; font-size: 13px; }
.uc__model { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.uc__muted { font-size: 11px; color: var(--st-text-3); }
.uc__foot { margin-top: 8px; font-size: 11px; color: var(--st-text-3); }
</style>
