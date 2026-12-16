<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import type { QualityIssue, QualityPeriod, RecentQuality } from '@/api/console/sell-reports'
import { formatLatency, formatNumber, formatPpm, formatTime } from '@/utils/format'
import { issueText, recentLabel, recentWindows } from './links'

const props = defineProps<{ recent: RecentQuality; listingId: string; min: number }>()
const route = useRoute()
const windows = computed(() => recentWindows(props.recent.until))
const periods = computed(() => [
  { name: '近 1 小时', data: props.recent.current, hours: windows.value?.current },
  { name: '前 1 小时', data: props.recent.previous, hours: windows.value?.previous },
  { name: '基准 24h', data: props.recent.baseline, hours: null },
])
const advice: Record<QualityIssue, string> = {
  interrupted: '有已计费请求在返回 200 后断流。查明细核对结束状态与上游超时。',
  failure: '按时段查失败状态码，核对上游服务、模型权限和密钥。',
  throttle: '核对上游每分钟请求和用量上限，按可用额度调整挂牌限额。',
  latency: '对比同时段的输入长度与首字耗时，排查上游排队或线路延迟。',
}
function sampleHint(p: QualityPeriod) {
  if (p.requests === 0) return '无请求'
  if (p.requests < props.min) return '样本不足'
  if (p.requests === p.limited) return '全部限流'
  if (p.requests - p.limited < props.min) return '排除限流后样本不足'
  return ''
}
const headline = computed(() => recentLabel(props.recent) || sampleHint(props.recent.current) || '未触发提醒')
const logs = (until: string) => ({
  path: '/sell/quality',
  query: { tab: 'logs', listing_id: props.listingId, hour_until: until, scope: route.query.scope, dispute: route.query.dispute },
})
</script>

<template>
  <details class="recent" :open="recent.status !== 'quiet'">
    <summary>
      <strong>近期质量</strong>
      <span :class="'recent__' + recent.status">{{ headline }}</span>
      <span class="recent__time">截至 {{ formatTime(recent.until, 'MM-DD HH:mm') }}</span>
    </summary>
    <div class="recent__body">
      <div class="recent__tips">
        <div v-if="recent.previous_issues.length">
          前 1 小时出现{{ issueText(recent.previous_issues) }}。
          <template v-if="recent.ongoing?.length">近 1 小时仍未恢复。</template>
          <template v-if="recent.status === 'watch'">近 1 小时{{ sampleHint(recent.current) || (recent.previous_issues.includes('interrupted') && (recent.current.streams ?? 0) < min ? '流式样本不足' : '缺少可比数据') }}，还不能确认恢复。</template>
          <template v-else-if="recent.status === 'improved'">近 1 小时已不再触发提醒，流量档位单独判定。</template>
        </div>
        <div v-for="issue in recent.issues" :key="issue" class="recent__tip">{{ advice[issue] }}</div>
        <div v-if="recent.status === 'quiet'">
          <template v-if="sampleHint(recent.current)">{{ sampleHint(recent.current) }}，本时段暂不能判断整体质量。</template>
          <template v-else>本时段未触发提醒。样本少于 {{ min }} 个时不展示成功率和首字延迟。</template>
        </div>
        <div v-if="windows" class="recent__range">
          <span>近 1 小时　{{ formatTime(windows.current.from, 'HH:mm') }} – {{ formatTime(windows.current.to, 'HH:mm') }}</span>
          <span>前 1 小时　{{ formatTime(windows.previous.from, 'HH:mm') }} – {{ formatTime(windows.previous.to, 'HH:mm') }}</span>
        </div>
      </div>
      <table>
        <thead>
          <tr>
            <th>时段</th>
            <th v-for="period in periods" :key="period.name">{{ period.name }}</th>
          </tr>
        </thead>
        <tbody>
          <tr>
            <td>有效请求</td>
            <td v-for="{ name, data } in periods" :key="name">
              {{ formatNumber(data.requests) }}
              <small v-if="sampleHint(data)">{{ sampleHint(data) }}</small>
            </td>
          </tr>
          <tr>
            <td>成功率</td>
            <td v-for="{ name, data } in periods" :key="name">{{ formatPpm(data.success_rate_ppm) }}</td>
          </tr>
          <tr>
            <td>失败次数</td>
            <td v-for="{ name, data } in periods" :key="name">{{ formatNumber(data.failed) }}</td>
          </tr>
          <tr>
            <td>429 限流</td>
            <td v-for="{ name, data } in periods" :key="name">{{ formatNumber(data.limited) }}</td>
          </tr>
          <tr v-if="periods.some(p => p.data.interrupted)">
            <td>断流 / 流式</td>
            <td v-for="{ name, data } in periods" :key="name">
              {{ formatNumber(data.interrupted || 0) }} / {{ data.streams == null ? '—' : formatNumber(data.streams) }}
            </td>
          </tr>
          <tr v-if="periods.some(p => p.data.disconnected)">
            <td>未扣费断开</td>
            <td v-for="{ name, data } in periods" :key="name">{{ formatNumber(data.disconnected || 0) }}</td>
          </tr>
          <tr>
            <td>首字延迟</td>
            <td v-for="{ name, data } in periods" :key="name">{{ formatLatency(data.ttft_ms) }}</td>
          </tr>
          <tr v-if="windows">
            <td>成交明细</td>
            <td v-for="{ name, hours } in periods" :key="name">
              <router-link v-if="hours" :to="logs(hours.to)" :aria-label="'查看' + name + '调用'">查明细</router-link>
              <span v-else>—</span>
            </td>
          </tr>
        </tbody>
      </table>
      <details class="recent__rules">
        <summary>提醒依据与统计时间</summary>
        <p v-if="windows">
          近 1 小时从 {{ formatTime(windows.current.from, 'MM-DD HH:mm') }} 开始，前 1 小时从 {{ formatTime(windows.previous.from, 'MM-DD HH:mm') }} 开始。
          基准为这两个时段之前的 24 小时。只统计完整的 5 分钟，和流量档位的滚动窗口可能不同。
        </p>
        <p>每段至少 {{ min }} 个有效请求。成功率低于 95%，或 429 达到 2 次且占比至少 5%，或首字延迟比自身基准增加至少 50% 且增加至少 0.5 秒时提醒。</p>
        <p>连续两小时的同一项提醒，按失败率、限流占比、首字耗时或断流占比对比加重与缓解。两个时段都达到样本门槛才比较。断流以已计费、返回 200 的流式请求为分母，排除客户端断开与内容拦截。</p>
        <p>已计费断流指返回 200 后记录到错误的流式调用，排除客户端断开与内容拦截，逐笔提示，不改变挂牌档位。</p>
        <p>未扣费的客户端断开单列，不算挂牌失败。失败次数和成功率排除 429，排除后样本不足不比较成功率。首字为每 5 分钟 P50 按请求数加权的均值。仅在有首字数据的时间桶累计成功数达标后展示。缺少时延或基准时不比较首字。提醒仅供排查。</p>
      </details>
    </div>
  </details>
</template>

<style scoped>
.recent { border-radius: 8px; border: 1px solid var(--st-table-line); padding: 10px 14px; }
summary { cursor: pointer; }
strong { margin-right: 10px; color: var(--st-text-1); }
.recent__time { color: var(--st-text-3); font-size: 12px; margin-left: 10px; white-space: nowrap; }
.recent__attention { color: var(--st-warning); font-weight: 600; }
.recent__improved { color: var(--st-success); }
.recent__body { display: grid; gap: 4px; margin-top: 8px; }
.recent__range { display: flex; gap: 4px 12px; flex-wrap: wrap; color: var(--st-text-3); font-size: 12px; margin-top: 8px; }
.recent__tip { padding-left: 12px; position: relative; }
.recent__tip::before { content: '·'; position: absolute; left: 1px; color: var(--st-text-3); }
table { border-collapse: collapse; width: 100%; table-layout: fixed; margin: 4px 0; font-size: 12px; font-variant-numeric: tabular-nums; }
td, th { padding: 4px 8px; text-align: right; }
th { font-weight: 500; color: var(--st-text-2); background: var(--color-fill-1); }
td:first-child, th:first-child { text-align: left; }
td:nth-child(2) { color: var(--st-text-1); font-weight: 600; }
small, .recent__rules { font-weight: 400; font-size: 12px; color: var(--st-text-3); }
small { margin-left: 6px; }
p { margin: 4px 0; }
a { color: rgb(var(--primary-6)); }
@media (min-width: 960px) {
  .recent__body { grid-template-columns: minmax(280px, 2fr) minmax(0, 3fr); column-gap: 28px; align-content: start; }
  .recent__tips { padding-top: 8px; }
  .recent__tip { margin-bottom: 8px; }
  .recent__rules { grid-column: 1 / -1; }
}
@media (max-width: 600px) {
  .recent { padding: 10px 8px; }
  .recent__time { display: block; margin: 2px 0 0 14px; }
  td, th { padding: 4px 0; }
  small { display: block; margin: 0; }
}
</style>
