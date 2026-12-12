<script setup lang="ts">
/**
 * 页签「质量概况」：按挂牌列出各窗口请求样本、成功率、首字延迟、错误码分布、计量偏差（超容差占比与 7 天偏差均值）、路由档位与最近验真；
 * 顶部是近 7 / 30 天的请求量与成功率趋势（GET /sell/revenue?group_by=day）。
 */
import { computed, ref, watch } from 'vue'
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
import { formatFromNow, formatLatency, formatNumber, formatPpm, formatTokensShort } from '@/utils/format'
import { daysAgo, errMsg, upper, ymd } from '../Statements/helpers'
import { TIER_LABEL, TRIGGER_LABEL, VERDICT_TAG, WINDOW_LABEL, formatMeterBias, meterBiasWarn } from './labels'

use([CanvasRenderer, BarChart, LineChart, GridComponent, LegendComponent, TooltipComponent])

const props = defineProps<{ data: QualityResp | null; loading: boolean; error: string }>()
const emit = defineEmits<{ (e: 'reload'): void; (e: 'goto', tab: 'verify' | 'logs', listingId: string): void }>()

const items = computed(() => props.data?.items ?? [])
const m = (it: QualityItem, w: string): WindowMetrics | undefined => it.metrics.find((x) => x.window === w)

const tierCount = computed(() => {
  const c: Record<string, number> = { normal: 0, degraded: 0, fallback: 0 }
  for (const it of items.value) c[it.quality_tier] = (c[it.quality_tier] ?? 0) + 1
  return c
})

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

async function loadTrend() {
  trendLoading.value = true
  trendError.value = ''
  try {
    trend.value = await getRevenue({ from: daysAgo(trendDays.value - 1), to: ymd(new Date()), group_by: 'day' }, { silent: true })
  } catch (e) {
    trendError.value = errMsg(e, '趋势加载失败')
  } finally {
    trendLoading.value = false
  }
}
watch(trendDays, loadTrend, { immediate: true })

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

// ---- 展开行 ----
const WINDOWS = ['5m', '1h', '24h', '7d', '30d']
const expanded = ref<string[]>([])
</script>

<template>
  <div class="qo">
    <div class="qo-cards">
      <div class="st-stat-card">
        <div class="st-stat-card__label">挂牌数（不含草稿、已下架）</div>
        <div class="st-stat-card__value">{{ data ? items.length : '—' }}</div>
        <div class="st-stat-card__foot">样本数低于 {{ data?.min_samples ?? '—' }} 的指标显示「—」</div>
      </div>
      <div class="st-stat-card">
        <div class="st-stat-card__label">质量档位（近 1 小时）</div>
        <div class="st-stat-card__value qo-tiers">
          <span v-for="(t, k) in TIER_LABEL" :key="k" class="qo-tier"><i class="qo-dot" :style="{ background: t.color }" />{{ t.label }} {{ tierCount[k] ?? 0 }}</span>
        </div>
        <div class="st-stat-card__foot">降权、备用的挂牌分配流量较少</div>
      </div>
      <div class="st-stat-card">
        <div class="st-stat-card__label">近 {{ trendDays }} 天请求数</div>
        <div class="st-stat-card__value">{{ trend ? formatNumber(trend.summary.req_n) : '—' }}</div>
        <div class="st-stat-card__foot">含验真与抽检调用</div>
      </div>
      <div class="st-stat-card">
        <div class="st-stat-card__label">近 {{ trendDays }} 天成功率</div>
        <div class="st-stat-card__value">{{ trend ? formatPpm(trend.summary.success_rate_ppm) : '—' }}</div>
        <div class="st-stat-card__foot">成功 {{ trend ? formatNumber(trend.summary.success_n) : '—' }} 次</div>
      </div>
    </div>

    <div class="st-card qo-trend">
      <div class="qo-trend__head">
        <div class="st-section-title">趋势</div>
        <a-radio-group v-model="trendDays" type="button" size="small">
          <a-radio :value="7">近 7 天</a-radio>
          <a-radio :value="30">近 30 天</a-radio>
        </a-radio-group>
      </div>
      <a-spin :loading="trendLoading" class="qo-trend__body">
        <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
        <EmptyState v-else-if="trend && !hasTrend" compact title="这段时间没有调用" description="挂牌被调用后，这里按日显示请求量和成功率" />
        <v-chart v-else-if="trend" class="qo-chart" :option="chartOption" autoresize />
      </a-spin>
    </div>

    <div class="st-card">
      <div class="qo-trend__head">
        <div class="st-section-title">各挂牌质量</div>
        <a-button size="small" @click="emit('reload')"><template #icon><icon-refresh /></template>刷新</a-button>
      </div>
      <a-alert v-if="error" type="error" class="qo-alert">{{ error }} <a-link @click="emit('reload')">重试</a-link></a-alert>
      <a-table
        v-model:expanded-keys="expanded"
        :data="items"
        :loading="loading"
        row-key="listing_id"
        :pagination="false"
        :scroll="{ x: 1690 }"
        :expandable="{ width: 36 }"
      >
        <template #empty>
          <EmptyState title="还没有在售的挂牌" description="上架并通过验真后，这里显示各挂牌的成功率、延迟和计量偏差" compact>
            <a-button type="primary" @click="$router.push('/sell/new')">上架资产</a-button>
          </EmptyState>
        </template>
        <template #columns>
          <a-table-column title="挂牌" :width="230" fixed="left">
            <template #cell="{ record }">
              <div class="qo-name">{{ record.asset_name }} / {{ record.model_code }}</div>
              <div class="qo-sub"><CopyText :text="record.short_code" /> <SourceTag :source="record.source_tag" /></div>
            </template>
          </a-table-column>
          <!-- 关键指标前移：1280 宽时一屏内先看到 24h 成功率和首字延迟；样本数并进成功率下方 -->
          <a-table-column title="24h 成功率" align="right" :width="150">
            <template #cell="{ record }">
              <span class="st-num" :class="{ 'qo-bad': srWorse(record) }">{{ formatPpm(m(record, '24h')?.success_rate_ppm) }}</span>
              <div class="qo-sub">样本 {{ formatNumber(m(record, '24h')?.sample_n ?? 0) }}<template v-if="srDiff(record)"> · {{ srDiff(record) }}</template></div>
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
              流量档位 <a-tooltip content="按近 1 小时成功率分为正常 / 降权 / 备用（仅在其他挂牌不可用时接收请求）"><icon-question-circle class="qo-q" /></a-tooltip>
            </template>
            <template #cell="{ record }">
              <span class="qo-tier"><i class="qo-dot" :style="{ background: (TIER_LABEL[record.quality_tier] ?? TIER_LABEL.normal).color }" />{{ (TIER_LABEL[record.quality_tier] ?? TIER_LABEL.normal).label }}</span>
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
              <span v-if="!record.errors_24h.length" class="qo-sub">无失败</span>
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
                <a-link @click="emit('goto', 'verify', record.listing_id)">验真记录</a-link>
                <a-link @click="emit('goto', 'logs', record.listing_id)">卖出明细</a-link>
              </a-space>
            </template>
          </a-table-column>
        </template>
        <template #expand-row="{ record }">
          <div class="qo-expand">
            <table class="qo-win">
              <thead>
                <tr>
                  <th>窗口</th>
                  <th>样本数</th>
                  <th>成功率</th>
                  <th>首字延迟（P50）</th>
                  <th>429 占比</th>
                  <th>估算计费占比</th>
                  <th>计量偏差超容差</th>
                  <th>成交 tokens</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="w in WINDOWS" :key="w">
                  <td>{{ WINDOW_LABEL[w] }}</td>
                  <td class="st-num">{{ formatNumber(m(record, w)?.sample_n ?? 0) }}</td>
                  <td class="st-num">{{ formatPpm(m(record, w)?.success_rate_ppm) }}</td>
                  <td class="st-num">{{ formatLatency(m(record, w)?.ttft_p50_ms) }}</td>
                  <td class="st-num">{{ formatPpm(m(record, w)?.rate_429_ppm) }}</td>
                  <td class="st-num">{{ formatPpm(m(record, w)?.estimated_usage_ratio_ppm) }}</td>
                  <td class="st-num">{{ formatPpm(m(record, w)?.meter_dev_ratio_ppm) }}</td>
                  <td class="st-num">{{ formatTokensShort(m(record, w)?.volume_tokens ?? 0) }}</td>
                </tr>
              </tbody>
            </table>
            <div class="qo-expand__side">
              <div>
                同模型在售挂牌 24 小时中位数（{{ record.model_median_24h.listings }} 个挂牌参与）：成功率 {{ formatPpm(record.model_median_24h.success_rate_ppm) }}，首字延迟 {{ formatLatency(record.model_median_24h.ttft_p50_ms) }}
              </div>
              <div v-if="record.meter_bias_7d">
                近 {{ record.meter_bias_7d.window_days }} 天计量偏差均值（按平台计数加权）：输入 {{ formatMeterBias(record.meter_bias_7d.in_ppm) }}（{{ formatNumber(record.meter_bias_7d.in_samples) }} 条），输出 {{ formatMeterBias(record.meter_bias_7d.out_ppm) }}（{{ formatNumber(record.meter_bias_7d.out_samples) }} 条）；样本少于 {{ data?.min_samples ?? '—' }} 条不出数
              </div>
              <div v-if="record.errors_24h.length">
                24 小时失败分布：
                <span v-for="e in record.errors_24h" :key="String(e.status_code)" class="st-num qo-err">{{ e.status_code ?? '无响应' }} × {{ e.count }}</span>
              </div>
            </div>
          </div>
        </template>
      </a-table>
    </div>
  </div>
</template>

<style scoped>
.qo { display: flex; flex-direction: column; gap: 16px; }
.qo-cards { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 16px; }
.qo-tiers { font-size: 14px; display: flex; gap: 12px; font-family: inherit; }
.qo-tier { display: inline-flex; align-items: center; gap: 6px; }
.qo-dot { width: 8px; height: 8px; border-radius: 50%; display: inline-block; }
.qo-trend__head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 12px; }
.qo-trend__head .st-section-title { margin-bottom: 0; }
.qo-trend__body { display: block; min-height: 120px; }
.qo-chart { height: 240px; width: 100%; }
.qo-alert { margin-bottom: 12px; }
.qo-name { font-weight: 600; }
.qo-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; display: flex; gap: 6px; align-items: center; justify-content: inherit; }
.qo-bad { color: var(--st-warning); }
.qo-q { color: var(--st-text-3); cursor: help; }
.qo-expand { display: flex; flex-direction: column; gap: 10px; padding: 4px 0; }
.qo-win { border-collapse: collapse; width: 100%; font-size: 12px; }
.qo-win th, .qo-win td { padding: 6px 10px; text-align: right; border-bottom: 1px solid var(--st-table-line); }
.qo-win th:first-child, .qo-win td:first-child { text-align: left; }
.qo-win th { color: var(--st-text-3); font-weight: 600; }
.qo-expand__side { font-size: 12px; color: var(--st-text-2); display: flex; flex-direction: column; gap: 4px; }
.qo-err { margin-right: 10px; }
</style>
