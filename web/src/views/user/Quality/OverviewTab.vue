<script setup lang="ts">
/**
 * 页签「质量概况」：按挂牌列出各窗口请求样本、成功率、首字延迟、错误码分布、计量偏差（超容差占比与 7 天偏差均值）、路由档位与最近验真；
 * 包含近 7 / 30 天的请求量与成功率趋势（GET /sell/revenue?group_by=day）。
 */
import { computed, ref, watch } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { useIsMobile } from '@/composables/viewport'
import ListingQuality from './ListingQuality.vue'
import { scopes, readScope, qualityLink, inScope, daySampleHint, recentLabel, recentPriority, type QualityScope } from './links'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { BarChart, LineChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import { getRevenue, type QualityItem, type QualityResp, type RevenueResp, type WindowMetrics } from '@/api/console/sell-reports'
import { formatFromNow, formatLatency, formatNumber, formatPpm } from '@/utils/format'
import { daysAgo, errMsg, upper, ymd } from '../Statements/helpers'
import { TIER_LABEL, TRIGGER_LABEL, VERDICT_TAG, formatMeterBias, meterBiasWarn } from './labels'

use([CanvasRenderer, BarChart, LineChart, GridComponent, LegendComponent, TooltipComponent])

const props = defineProps<{ data: QualityResp | null; loading: boolean; error: string; listingId?: string }>()
const emit = defineEmits<{ (e: 'reload'): void }>()

const items = computed(() => props.data?.items ?? [])
const router = useRouter()
const route = useRoute()
const mobile = useIsMobile()
const scope = computed(() => readScope(route.query.scope))
const min = computed(() => Math.max(1, props.data?.min_samples ?? 1))
const focused = computed(() => items.value.find(it => it.listing_id === props.listingId))
const scoped = (key: QualityScope) => items.value.filter(it => inScope(it, key, min.value))
const filters = computed(() => (Object.keys(scopes) as QualityScope[]).map(key => ({ key, label: scopes[key], count: scoped(key).length })))
const visibleItems = computed(() => {
  const rows = scoped(scope.value)
  if (scope.value !== 'changes') return rows
  const affected = (l: QualityItem) => l.recent ? l.recent.current.failed + l.recent.current.limited + (l.recent.current.interrupted || 0) : 0
  return rows.sort((a, b) => recentPriority(a.recent) - recentPriority(b.recent) ||
    affected(b) - affected(a))
})
const tiers = computed(() => {
  const counts: Record<string, number> = { normal: 0, degraded: 0, fallback: 0 }
  for (const item of items.value) if (item.status === 'listed') counts[item.quality_tier]++
  return counts
})
const disputeId = computed(() => typeof route.query.dispute === 'string' ? route.query.dispute : '')
const m = (it: QualityItem, w: string): WindowMetrics | undefined => it.metrics.find((x) => x.window === w)

/** 与同模型中位数的差（成功率：百分点；延迟：毫秒） */
function srDiff(it: QualityItem): string {
  const v = m(it, '24h')?.success_rate_ppm
  const med = it.model_median_24h.success_rate_ppm
  if (v === null || v === undefined || med === null || med === undefined) return ''
  const d = (v - med) / 10000
  if (Math.abs(d) < 0.05) return '与中位数持平'
  return `${d > 0 ? '高' : '低'}于中位数 ${Math.abs(d).toFixed(1)} 个百分点`
}
function ttftDiff(it: QualityItem): string {
  const v = m(it, '24h')?.ttft_p50_ms
  const med = it.model_median_24h.ttft_p50_ms
  if (v === null || v === undefined || med === null || med === undefined) return ''
  const d = v - med
  if (Math.abs(d) < 1) return '与中位数持平'
  return `${d > 0 ? '慢' : '快'}于中位数 ${formatLatency(Math.abs(d))}`
}
const srWorse = (it: QualityItem) => {
  const v = m(it, '24h')?.success_rate_ppm
  const med = it.model_median_24h.success_rate_ppm
  return v !== null && v !== undefined && med !== null && med !== undefined && v < med - 10000
}

// ---- 趋势 ----
const trendDays = ref<7 | 30>(7)
const trend = ref<RevenueResp | null>(null)
const trendError = ref('')
const trendLoading = ref(false)
let trendRun = 0

async function loadTrend() {
  const run = ++trendRun
  trendLoading.value = true
  trend.value = null
  trendError.value = ''
  try {
    const v = await getRevenue({ from: daysAgo(trendDays.value - 1), to: ymd(new Date()), group_by: 'day' }, { silent: true })
    if (run === trendRun) trend.value = v
  } catch (e) {
    if (run === trendRun) trendError.value = errMsg(e, '趋势加载失败')
  } finally {
    if (run === trendRun) trendLoading.value = false
  }
}
const showTrend = computed(() => !props.listingId && scope.value === 'all')
watch([trendDays, showTrend], ([, visible]) => {
  if (visible) void loadTrend()
}, { immediate: true })

const chartOption = computed(() => {
  const rows = trend.value?.items ?? []
  return {
    color: ['#409EFF', '#67A943'],
    tooltip: {
      trigger: 'axis',
      valueFormatter: (v: number | null) => (v === null || v === undefined ? '—' : String(v)),
    },
    legend: { data: ['请求数', '成功率'], left: 'center', top: 0, textStyle: { fontSize: 12 } },
    grid: { left: 48, right: 48, top: 40, bottom: 24 },
    xAxis: { type: 'category', data: rows.map((r) => (r.day ?? '').slice(5)), axisTick: { show: false } },
    yAxis: [
      { type: 'value', name: '请求数', minInterval: 1, splitLine: { lineStyle: { color: '#F0F0F0' } } },
      { type: 'value', name: '成功率 %', min: 0, max: 100, splitLine: { show: false } },
    ],
    series: [
      { name: '请求数', type: 'bar', barMaxWidth: 18, data: rows.map((r) => r.req_n) },
      {
        name: '成功率',
        type: 'line',
        yAxisIndex: 1,
        connectNulls: false,
        symbolSize: 6,
        data: rows.map((r) => (r.success_rate_ppm === null ? null : +(r.success_rate_ppm / 10000).toFixed(2))),
      },
    ],
  }
})
const hasTrend = computed(() => (trend.value?.items ?? []).some((r) => r.req_n > 0))

</script>

<template>
  <div class="qo">
    <div>
      <div class="qo-trend__head">
        <div v-if="listingId" class="qo-filter">
          <router-link :to="qualityLink(undefined, scope)">{{ scope === 'all' ? '查看全部挂牌' : '返回' + scopes[scope] }}</router-link>
          <router-link v-if="disputeId" :to="{ path: '/sell/disputes', query: { id: disputeId } }">返回原争议</router-link>
        </div>
        <div v-else class="qo-filter qo-scopes">
          <a-button v-for="f in filters" :key="f.key" size="small" :type="scope === f.key ? 'primary' : 'secondary'"
            :aria-pressed="scope === f.key" @click="router.replace(qualityLink(undefined, f.key))">
            {{ f.label }} {{ data ? f.count : '—' }}
          </a-button>
        </div>
        <a-button size="small" :loading="loading" @click="emit('reload')"><template #icon><icon-refresh /></template>刷新</a-button>
      </div>
      <a-alert v-if="error" type="error" class="qo-alert">{{ error }} <a-link @click="emit('reload')">重试</a-link></a-alert>
      <template v-else-if="listingId">
        <ListingQuality v-if="focused && data" :item="focused" :at="data.computed_at" :min="min" />
        <a-spin v-else-if="loading" />
        <EmptyState v-else title="暂时没有这条挂牌的质量数据" compact />
      </template>
      <template v-else>
      <div v-if="data && items.length" class="qo-note">
        <span v-if="scope === 'all'">在售档位　正常 {{ tiers.normal }} · 降权 {{ tiers.degraded }} · 备用 {{ tiers.fallback }}</span>
        <span v-if="scope === 'changes'">相邻两小时同一指标都异常时标记为持续异常。加重的挂牌排在前面。</span>
        <span v-if="scope === 'idle'">近 24 小时没有有效请求的在售挂牌。</span>
        <span v-if="scope === 'limited'">降权按近 1 小时成功率判定。备用也可能由配置决定。</span>
        <span v-if="scope === 'all' || scope === 'thin'">每个时段至少 {{ min }} 个样本才展示成功率和延迟。</span>
      </div>
      <div v-if="mobile && visibleItems.length" class="qo-list">
        <router-link v-for="item in visibleItems" :key="item.listing_id" class="qo-row" :to="qualityLink(item.listing_id, scope)">
          <strong>{{ item.model_code }}@{{ item.short_code }}</strong>
          <span v-if="item.status === 'listed'" :style="{ color: TIER_LABEL[item.quality_tier]?.color }">{{ TIER_LABEL[item.quality_tier]?.label }}</span>
          <StatusTag v-else kind="listing" :value="upper(item.status)" />
          <div class="qo-sub">{{ item.asset_name }} · 24h {{ daySampleHint(item, min) || '成功率 ' + formatPpm(m(item, '24h')?.success_rate_ppm) }}</div>
          <div v-if="recentLabel(item.recent)" class="qo-sub" :class="'qo-' + item.recent?.status">{{ recentLabel(item.recent) }}</div>
        </router-link>
      </div>
      <a-table
        v-else
        :key="scope"
        :data="visibleItems"
        :loading="loading"
        row-key="listing_id"
        :pagination="visibleItems.length > 10 ? { pageSize: 10 } : false"
        :scroll="{ x: 1690 }"
      >
        <template #empty>
          <EmptyState v-if="items.length" title="没有符合条件的挂牌" compact />
          <EmptyState v-else title="还没有在售的挂牌" description="上架并通过验真后，这里显示各挂牌的成功率、延迟和计量偏差" compact>
            <a-button type="primary" @click="$router.push('/sell/new')">上架资产</a-button>
          </EmptyState>
        </template>
        <template #columns>
          <a-table-column title="挂牌" :width="230" fixed="left">
            <template #cell="{ record }">
              <router-link class="qo-name" :to="qualityLink(record.listing_id, scope)">{{ record.asset_name }} / {{ record.model_code }}</router-link>
              <div class="qo-sub"><CopyText :text="record.short_code" /> <SourceTag :source="record.source_tag" /></div>
              <div v-if="recentLabel(record.recent)" class="qo-sub" :class="'qo-' + record.recent?.status">{{ recentLabel(record.recent) }}</div>
            </template>
          </a-table-column>
          <!-- 关键指标前移：1280 宽时一屏内先看到 24h 成功率和首字延迟；样本数并进成功率下方 -->
          <a-table-column title="24h 成功率" align="right" :width="150">
            <template #cell="{ record }">
              <span class="st-num" :class="{ 'qo-bad': srWorse(record) }">{{ formatPpm(m(record, '24h')?.success_rate_ppm) }}</span>
              <div class="qo-sub qo-samples">
                <span v-if="m(record, '24h')">样本 {{ formatNumber(m(record, '24h')?.sample_n ?? 0) }}</span>
                <span>{{ daySampleHint(record, min) || srDiff(record) }}</span>
              </div>
            </template>
          </a-table-column>
          <a-table-column title="24h 首字延迟（P50）" align="right" :width="170">
            <template #cell="{ record }">
              <span class="st-num">{{ formatLatency(m(record, '24h')?.ttft_p50_ms) }}</span>
              <div class="qo-sub">{{ ttftDiff(record) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="130">
            <template #cell="{ record }">
              <StatusTag kind="listing" :value="upper(record.status)" :pause-reason="record.pause_reason" />
            </template>
          </a-table-column>
          <a-table-column :width="110">
            <template #title>
              流量档位 <a-tooltip content="按近 1 小时成功率和备用配置划分。正常档也可能样本不足。"><icon-question-circle class="qo-q" /></a-tooltip>
            </template>
            <template #cell="{ record }">
              <span v-if="record.status === 'listed' && TIER_LABEL[record.quality_tier]" class="qo-tier"><i class="qo-dot" :style="{ background: TIER_LABEL[record.quality_tier].color }" />{{ TIER_LABEL[record.quality_tier].label }}</span>
              <span v-else>—</span>
            </template>
          </a-table-column>
          <a-table-column title="7 天成功率" align="right" :width="100">
            <template #cell="{ record }"><span class="st-num">{{ formatPpm(m(record, '7d')?.success_rate_ppm) }}</span></template>
          </a-table-column>
          <a-table-column align="right" :width="120">
            <template #title>
              计量偏差超容差 <a-tooltip content="近 24 小时上游上报用量与平台计量偏差超过容差的请求占比"><icon-question-circle class="qo-q" /></a-tooltip>
            </template>
            <template #cell="{ record }"><span class="st-num">{{ formatPpm(m(record, '24h')?.meter_dev_ratio_ppm) }}</span></template>
          </a-table-column>
          <a-table-column align="right" :width="160">
            <template #title>
              7 天计量偏差均值
              <a-tooltip content="上游上报用量相对平台计量的平均偏差（近 7 天，输入、输出分别统计），正数表示上游偏多。偏差长期超出容差将影响挂牌权重。"><icon-question-circle class="qo-q" /></a-tooltip>
            </template>
            <template #cell="{ record }">
              <template v-if="record.meter_bias_7d">
                <div class="st-num" :class="{ 'qo-bad': meterBiasWarn(record.meter_bias_7d.in_ppm) }">输入 {{ formatMeterBias(record.meter_bias_7d.in_ppm) }}</div>
                <div class="st-num" :class="{ 'qo-bad': meterBiasWarn(record.meter_bias_7d.out_ppm, 100_000) }">输出 {{ formatMeterBias(record.meter_bias_7d.out_ppm) }}</div>
              </template>
              <span v-else class="qo-sub">—</span>
            </template>
          </a-table-column>
          <a-table-column title="24h 错误码" :width="150">
            <template #cell="{ record }">
              <span v-if="!record.errors_24h.length" class="qo-sub">—</span>
              <a-space v-else wrap :size="4">
                <a-tag v-for="e in record.errors_24h.slice(0, 3)" :key="String(e.status_code)" size="small" class="st-tag st-tag--red">
                  {{ e.status_code ?? '无响应' }} × {{ e.count }}
                </a-tag>
              </a-space>
            </template>
          </a-table-column>
          <a-table-column title="最近验真" :width="150">
            <template #cell="{ record }">
              <template v-if="record.verification">
                <a-tag size="small" class="st-tag" :class="`st-tag--${(VERDICT_TAG[record.verification.verdict] ?? VERDICT_TAG.gray).color}`">
                  {{ (VERDICT_TAG[record.verification.verdict] ?? VERDICT_TAG.gray).label }}
                </a-tag>
                <div class="qo-sub">{{ TRIGGER_LABEL[record.verification.trigger] ?? record.verification.trigger }} · {{ formatFromNow(record.verification.finished_at) }}</div>
              </template>
              <span v-else class="qo-sub">暂无</span>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="180" fixed="right">
            <template #cell="{ record }">
              <a-space :size="4">
                <router-link :to="qualityLink(record.listing_id, scope)">质量详情</router-link>
                <router-link :to="{ path: '/sell/quality', query: { tab: 'logs', listing_id: record.listing_id } }">成交明细</router-link>
              </a-space>
            </template>
          </a-table-column>
        </template>
      </a-table>
      </template>
    </div>

    <div v-if="showTrend" class="st-card qo-trend">
      <div class="qo-trend__head">
        <div class="st-section-title">近 {{ trendDays }} 天趋势</div>
        <a-radio-group v-model="trendDays" type="button" size="small">
          <a-radio :value="7">近 7 天</a-radio>
          <a-radio :value="30">近 30 天</a-radio>
        </a-radio-group>
      </div>
      <div v-if="trend" class="qo-sub">请求 {{ formatNumber(trend.summary.req_n) }} 次 · 成功 {{ formatNumber(trend.summary.success_n) }} 次 · 成功率 {{ formatPpm(trend.summary.success_rate_ppm) }}</div>
      <a-spin :loading="trendLoading" class="qo-trend__body">
        <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
        <EmptyState v-else-if="trend && !hasTrend" compact title="这段时间没有调用" description="挂牌被调用后，这里按日显示请求量和成功率" />
        <v-chart v-else-if="trend" class="qo-chart" :option="chartOption" autoresize />
      </a-spin>
    </div>
  </div>
</template>

<style scoped>
.qo { display: flex; flex-direction: column; gap: 16px; }
.qo-filter { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
@media (max-width: 767px) {
  .qo-scopes { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); width: 100%; }
  .qo-scopes :deep(.arco-btn) { white-space: normal; padding: 2px 0; min-height: 32px; height: auto; font-size: 12px; }
}
.qo-filter a, .qo-name, .qo :deep(.arco-space) a { color: rgb(var(--primary-6)); }
.qo-note { display: flex; flex-wrap: wrap; gap: 6px 18px; font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.qo-list { display: grid; }
.qo-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 4px 12px; font-size: 13px; padding: 12px 0; border-bottom: 1px solid var(--st-table-line); overflow-wrap: anywhere; color: var(--st-text-1); text-decoration: none; }
.qo-row strong::after { content: ' ›'; color: rgb(var(--primary-6)); }
.qo-row .qo-sub { grid-column: 1 / -1; }
.qo-tier { display: inline-flex; align-items: center; gap: 6px; }
.qo-dot { width: 8px; height: 8px; border-radius: 50%; display: inline-block; }
.qo-trend__head { display: flex; flex-wrap: wrap; gap: 10px; justify-content: space-between; align-items: center; margin-bottom: 12px; }
.qo-trend__head .st-section-title { margin-bottom: 0; }
.qo-trend__body { display: block; min-height: 120px; }
.qo-chart { height: 240px; width: 100%; }
.qo-alert { margin-bottom: 12px; }
.qo-name { font-weight: 600; }
.qo-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; display: flex; gap: 6px; align-items: center; justify-content: inherit; }
.qo-samples { flex-wrap: wrap; gap: 0 6px; }
.qo-improved { color: var(--st-success); }
.qo-bad, .qo-attention, .qo-watch { color: var(--st-warning); }
.qo-q { color: var(--st-text-3); cursor: help; }
</style>
