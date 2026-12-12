<script setup lang="ts">
/**
 * 验真报告的 7 个检测组（第 3 步、「验真报告」页签共用）。
 * 卖家视图：只有结论、耗时、卖家可见指标、原因与修复建议；模型身份组只给结论（不公开探测题）。
 */
import { reactive } from 'vue'
import { IconCheckCircleFill, IconCloseCircleFill, IconExclamationCircleFill, IconLoading, IconMinusCircle } from '@arco-design/web-vue/es/icon'
import type { ReportGroup } from '@/api/console/sell-listings'
import { OVERHEAD_BEARER_LABEL } from '@/utils/overhead'

defineProps<{ groups: ReportGroup[] }>()

const STATUS_TEXT: Record<string, string> = {
  pending: '等待中',
  running: '检测中…',
  pass: '通过',
  fail: '未通过',
  gray: '存疑',
  skipped: '本次未检测',
  info: '已记录',
}

const METRIC_LABEL: Record<string, string> = {
  https: 'https',
  resolved_ip_count: '解析地址数',
  via_proxy: '经出站代理',
  status_code: '状态码',
  latency_ms: '耗时',
  has_usage: '返回用量信息',
  declared_rpm: '声明 RPM',
  target_rpm: '测试 RPM',
  sent: '发送请求',
  rate_429_ppm: '429 比例',
  ttft_ms: '首字',
  tokens_per_sec: '输出速度',
  ttft_max_ms: '首字上限',
  tools: '工具调用',
  json: 'JSON 输出',
  vision: '图片输入',
  declared_context: '声明上下文',
  target_tokens: '测试长度',
  samples: '样本',
  in_deviation_ppm: '输入偏差',
  out_deviation_ppm: '输出偏差',
  tolerance_in_ppm: '输入容差',
  tolerance_out_ppm: '输出容差',
  checked: '核对',
  mismatched: '不一致',
  // 附加提示词（V17，计量组）
  overhead_input_tokens: '实测附加提示词上限',
  overhead_min: '附加量最小',
  overhead_median: '附加量中位数',
  overhead_max: '附加量最大',
  overhead_samples: '附加量样本',
  overhead_prompts: '测试提示词',
  overhead_unstable: '附加量不固定',
  overhead_cache_hit_ppm: '附加部分缓存命中',
  overhead_bearer_effective: '按此方式计费',
  overhead_deducted: '已扣除附加量',
  calls: '调用次数',
  duplicates: '重复响应',
  empty: '空响应',
  chunks: '分片数',
  non_stream_p50_ms: '非流式耗时中位数',
  non_stream_p95_ms: '非流式耗时 P95',
  tokens_per_sec_p50: '输出速度中位数',
  ttft_p50_ms: '首字中位数',
  ttft_p95_ms: '首字 P95',
}

function fmtMetric(k: string, v: unknown): string {
  if (k === 'overhead_bearer_effective' && (v === 'seller' || v === 'buyer')) return OVERHEAD_BEARER_LABEL[v]
  if (typeof v === 'boolean') return v ? '是' : '否'
  if (typeof v === 'number') {
    if (k.endsWith('_ppm')) return `${(v / 10000).toFixed(1)}%`
    if (k.endsWith('_ms')) return `${(v / 1000).toFixed(2)}s`
    return v.toLocaleString('en-US')
  }
  return String(v ?? '—')
}

function metrics(g: ReportGroup): string {
  return Object.entries(g.metrics ?? {})
    .filter(([k]) => k !== 'redirect_followed')
    .map(([k, v]) => `${METRIC_LABEL[k] ?? k} ${fmtMetric(k, v)}`)
    .join('，')
}

/**
 * 每组先给一句话结论（卖家看得懂的几个关键数），完整指标收进「详情」。
 * 原来整行列出全部指标（含 non_stream_p50_ms 一类内部字段），卖家看不懂。
 */
function num(m: Record<string, unknown>, k: string): number | null {
  const v = m[k]
  return typeof v === 'number' ? v : null
}
function sec(ms: number): string {
  return ms < 1000 ? `${Math.round(ms)} 毫秒` : `${(ms / 1000).toFixed(1)} 秒`
}
function brief(g: ReportGroup): string {
  const m = (g.metrics ?? {}) as Record<string, unknown>
  const out: string[] = []
  switch (g.code) {
    case 'connectivity': {
      const rpm = num(m, 'target_rpm')
      const r429 = num(m, 'rate_429_ppm')
      if (rpm !== null) out.push(r429 ? `按每分钟 ${rpm} 次测试，被限流 ${(r429 / 10000).toFixed(1)}%` : `按每分钟 ${rpm} 次测试，没有被限流`)
      if (m.has_usage === false) out.push('上游不返回用量信息')
      break
    }
    case 'streaming': {
      const ttft = num(m, 'ttft_p50_ms') ?? num(m, 'ttft_ms')
      const tps = num(m, 'tokens_per_sec_p50') ?? num(m, 'tokens_per_sec')
      if (ttft !== null) out.push(`首字 ${sec(ttft)}`)
      if (tps !== null) out.push(`每秒输出约 ${Math.round(tps)} token`)
      break
    }
    case 'long_context': {
      const t = num(m, 'target_tokens')
      if (t !== null) out.push(`${t.toLocaleString('en-US')} token 长文本正常处理`)
      break
    }
    case 'metering': {
      const ci = num(m, 'in_deviation_ppm')
      const co = num(m, 'out_deviation_ppm')
      const n = num(m, 'checked')
      if (n !== null) out.push(`核对 ${n} 次用量`)
      if (ci !== null && co !== null) out.push(`输入偏差 ${(ci / 10000).toFixed(1)}%、输出偏差 ${(co / 10000).toFixed(1)}%`)
      const oh = num(m, 'overhead_input_tokens')
      if (oh) out.push(`上游每次附加约 ${oh} token 提示词`)
      break
    }
  }
  return out.join('，')
}
const open = reactive<Record<string, boolean>>({})

/** 结论类状态显示后端摘要；检测中的组若后端给了具体说明（如连通性组「限速测试进行中（约 30 秒）」）也显示它 */
function statusText(g: ReportGroup): string {
  if (g.status === 'pass' || g.status === 'fail' || g.status === 'gray') return g.summary || STATUS_TEXT[g.status]
  if (g.status === 'running' && g.summary && g.summary !== '检测中') return g.summary
  return STATUS_TEXT[g.status] ?? g.status
}

function dur(ms: number): string {
  if (!ms) return ''
  return ms < 1000 ? `${ms}ms` : `${(ms / 1000).toFixed(1)}s`
}
</script>

<template>
  <ul class="rg">
    <li v-for="g in groups" :key="g.code" class="rg__row" :class="`is-${g.status}`">
      <span class="rg__icon">
        <IconCheckCircleFill v-if="g.status === 'pass' || g.status === 'info'" class="c-ok" />
        <IconCloseCircleFill v-else-if="g.status === 'fail'" class="c-bad" />
        <IconExclamationCircleFill v-else-if="g.status === 'gray'" class="c-warn" />
        <IconLoading v-else-if="g.status === 'running'" class="c-run" />
        <IconMinusCircle v-else class="c-idle" />
      </span>
      <span class="rg__name">{{ g.name }}</span>
      <span class="rg__status">{{ statusText(g) }}</span>
      <span class="rg__dur st-num">{{ dur(g.duration_ms) }}</span>
      <span class="rg__metrics">
        {{ brief(g) }}<template v-if="g.retested">（已加测）</template>
        <a-link v-if="g.code !== 'identity' && metrics(g)" class="rg__more" @click="open[g.code] = !open[g.code]">{{ open[g.code] ? '收起' : '详情' }}</a-link>
        <span v-if="open[g.code]" class="rg__raw">{{ metrics(g) }}</span>
      </span>
      <div v-if="g.status === 'fail' || g.status === 'gray'" class="rg__fix">
        <span v-if="g.reason_text" class="rg__reason">{{ g.reason_text }}</span>
        <span v-if="g.suggestion" class="rg__suggest">修复建议：{{ g.suggestion }}</span>
      </div>
    </li>
  </ul>
</template>

<style scoped>
.rg { list-style: none; margin: 0; padding: 0; }
.rg__row { display: grid; grid-template-columns: 20px 110px 200px 60px 1fr; align-items: start; gap: 8px; padding: 6px 0; border-bottom: 1px dashed var(--st-table-line); font-size: 13px; }
.rg__row:last-child { border-bottom: 0; }
.rg__name { color: var(--st-text-1); }
.rg__status { color: var(--st-text-2); }
.is-fail .rg__status { color: var(--st-danger); }
.is-gray .rg__status { color: var(--st-warning); }
.rg__dur { color: var(--st-text-3); font-size: 12px; }
.rg__metrics { color: var(--st-text-2); font-size: 12px; }
.rg__more { font-size: 12px; margin-left: 6px; }
.rg__raw { display: block; color: var(--st-text-3); margin-top: 2px; }
.rg__fix { grid-column: 2 / -1; display: flex; flex-direction: column; gap: 2px; font-size: 12px; }
.rg__reason { color: var(--st-danger); }
.is-gray .rg__reason { color: var(--st-warning); }
.rg__suggest { color: var(--st-text-2); }
.c-ok { color: var(--st-success); }
.c-bad { color: var(--st-danger); }
.c-warn { color: var(--st-warning); }
.c-run { color: var(--st-primary); }
.c-idle { color: var(--st-text-4); }
</style>
