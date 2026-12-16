<script setup lang="ts">
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import { useSessionStore } from '@/stores/session'
import type { QualityItem } from '@/api/console/sell-reports'
import { isSelfOperated } from '@/utils/self-operated'
import { formatFromNow, formatLatency, formatNumber, formatPpm, formatTokensShort } from '@/utils/format'
import { formatMeterBias, TIER_LABEL, TRIGGER_LABEL, VERDICT_TAG, WINDOW_LABEL } from './labels'
import StreamReview from '@/components/StreamReview.vue'
import RecentQuality from './RecentQuality.vue'
import ListingDelivery from './ListingDelivery.vue'
import { appealLink, assetLink, reportLink, failureWindow, inScope } from './links'

const props = defineProps<{ item: QualityItem; min: number; at: string }>()
const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const asset = computed(() => assetLink(props.item))
const report = computed(() => reportLink(props.item))
const appeal = computed(() => appealLink(props.item, isSelfOperated(session.account)))
const thin = computed(() => inScope(props.item, 'thin', props.min))
const failures = computed(() => props.item.errors_24h.filter(e => e.count > 0))
const windows = computed(() => Object.keys(WINDOW_LABEL).map(w => ({ key: w, metric: props.item.metrics.find(m => m.window === w) })))
const hour = computed(() => props.item.metrics.find(m => m.window === '1h'))
const day = computed(() => props.item.metrics.find(m => m.window === '24h'))
const verify = computed(() => props.item.verification)
const logs = computed(() => ({
  path: '/sell/quality',
  query: { tab: 'logs', listing_id: props.item.listing_id, scope: route.query.scope, dispute: route.query.dispute },
}))
</script>

<template>
  <section class="lq">
    <div class="lq__line">
      <strong>{{ item.model_code }}@{{ item.short_code }}</strong>
      <StatusTag kind="listing" :value="item.status.toUpperCase()" :pause-reason="item.pause_reason" />
      <SourceTag :source="item.source_tag" />
      <span class="lq__muted">{{ item.asset_name }}</span>
    </div>
    <div v-if="item.status === 'listed'" class="lq__line">
      <span :style="{ color: TIER_LABEL[item.quality_tier]?.color }">流量档位 · {{ TIER_LABEL[item.quality_tier]?.label ?? '—' }}</span>
      <span v-if="item.route_tier === 'fallback'">已配置为备用，仅在其他报价不可用时接单</span>
      <span v-else-if="hour && hour.success_rate_ppm != null">近 1 小时成功率（按计费） {{ formatPpm(hour.success_rate_ppm) }} · {{ formatNumber(hour.sample_n) }} 个样本</span>
      <span v-else class="lq__muted">近 1 小时暂无可展示的成功率</span>
    </div>
    <div v-if="!day" class="lq__muted">24 小时指标待更新。</div>
    <div v-else-if="day.sample_n === 0" class="lq__muted">近 24 小时没有有效请求。</div>
    <div v-else-if="thin">近 24 小时样本不足<template v-if="day">（{{ formatNumber(day.sample_n) }} / {{ formatNumber(min) }}）</template>，暂不比较成功率和首字延迟。</div>
    <StreamReview v-if="item.stream_warning" :listing-id="item.listing_id" :evidence="item.stream_warning" seller />
    <ListingDelivery :key="item.listing_id" :item="item" />
    <RecentQuality v-if="item.recent" :key="item.listing_id" :recent="item.recent" :min="min" :listing-id="item.listing_id" />
    <div v-if="failures.length" class="lq__line">
      <span>24 小时失败记录</span>
      <span v-for="e in failures" :key="String(e.status_code)" class="st-num">{{ e.status_code ?? '无响应' }} × {{ formatNumber(e.count) }}</span>
      <router-link v-if="failureWindow(at)" :to="{ path: logs.path, query: { ...logs.query, failed_at: at } }">查看失败调用</router-link>
    </div>
    <div class="lq__line">
      <span v-if="verify">{{ TRIGGER_LABEL[verify.trigger] ?? verify.trigger }} · {{ VERDICT_TAG[verify.verdict]?.label ?? '—' }} · {{ formatFromNow(verify.finished_at) }}</span>
      <router-link :to="{ path: logs.path, query: { ...logs.query, tab: 'verify' } }">验真记录</router-link>
      <router-link :to="logs">成交明细</router-link>
    </div>
    <div class="lq__line">
      <a-button v-if="asset" type="primary" size="small" @click="router.push(asset)">{{ item.status === 'paused' ? '处理暂停' : item.status === 'listed' ? '管理与自测' : '管理挂牌' }}</a-button>
      <router-link v-if="report" :to="report">公开可信报告</router-link>
      <router-link v-if="appeal" :to="appeal">对报告申诉</router-link>
    </div>
    <div class="lq__scroll">
      <table>
        <thead><tr>
          <th>窗口</th><th>样本</th><th>成功率</th><th>首字延迟（P50）</th><th>429 占比</th><th>估算计费占比</th><th>计量偏差超容差</th><th>成交 Token</th>
        </tr></thead>
        <tbody>
          <tr v-for="{ key, metric } in windows" :key="key">
            <td>{{ WINDOW_LABEL[key] }}</td>
            <td>{{ formatNumber(metric?.sample_n) }}</td>
            <td>{{ formatPpm(metric?.success_rate_ppm) }}</td>
            <td>{{ formatLatency(metric?.ttft_p50_ms) }}</td>
            <td>{{ formatPpm(metric?.rate_429_ppm) }}</td>
            <td>{{ formatPpm(metric?.estimated_usage_ratio_ppm) }}</td>
            <td>{{ formatPpm(metric?.meter_dev_ratio_ppm) }}</td>
            <td>{{ metric ? formatTokensShort(metric.volume_tokens) : '—' }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <div v-if="item.model_median_24h.listings" class="lq__muted">
      同模型在售挂牌 24 小时中位数（{{ item.model_median_24h.listings }} 个挂牌）　成功率 {{ formatPpm(item.model_median_24h.success_rate_ppm) }} · 首字延迟 {{ formatLatency(item.model_median_24h.ttft_p50_ms) }}
    </div>
    <div v-if="item.meter_bias_7d" class="lq__muted">
      近 {{ item.meter_bias_7d.window_days }} 天计量偏差均值（按平台计数加权）　输入 {{ formatMeterBias(item.meter_bias_7d.in_ppm) }}（{{ formatNumber(item.meter_bias_7d.in_samples) }} 条） · 输出 {{ formatMeterBias(item.meter_bias_7d.out_ppm) }}（{{ formatNumber(item.meter_bias_7d.out_samples) }} 条）
    </div>
  </section>
</template>

<style scoped>
.lq { display: grid; grid-template-columns: minmax(0, 1fr); gap: 12px; font-size: 13px; color: var(--st-text-2); line-height: 1.6; overflow-wrap: anywhere; }
.lq strong { font-size: 16px; color: var(--st-text-1); }
.lq__line { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 14px; }
.lq__line a { color: rgb(var(--primary-6)); }
.lq__line a:hover { text-decoration: underline; }
.lq__muted { font-size: 12px; color: var(--st-text-3); }
.lq__scroll { overflow-x: auto; }
table { border-collapse: collapse; width: 100%; white-space: nowrap; font-size: 12px; font-variant-numeric: tabular-nums; }
th, td { padding: 8px; text-align: right; border-bottom: 1px solid var(--st-table-line); }
th:first-child, td:first-child { text-align: left; }
th { color: var(--st-text-3); background: var(--color-fill-1); font-weight: 500; }
</style>
