<script setup lang="ts">
/**
 * 验真报告（审核抽屉「验真报告」、2.5 七个检测组）：7 行检测组 + 可展开证据。
 * 模型身份组展开为逐题结果表；计量与计费组展开为样本对照与全链路计费核对。
 * 结论存疑且未复核时显示「复核通过 / 复核不通过」操作条（复核意见必填、写审计）。
 */
import { computed, ref } from 'vue'
import type { AdminVerification, VerifyCheck, VerifyGroup } from '@/api/admin/reviews'
import Money from '@/components/Money.vue'
import { formatTime, formatMs, formatNumber } from '@/utils/format'
import { CHECK_NAME, CHECK_STATUS, TRIGGER_LABEL, VERDICT_LABEL, ppmPct } from './helpers'
import { OVERHEAD_BEARER_LABEL } from '@/utils/overhead'
import { CAP_LABELS } from '@/utils/caps'
import { proxyText } from '@/utils/proxy'
import type { ProxyScheme } from '@/api/types'

const props = defineProps<{
  report: AdminVerification | null
  loading?: boolean
  /** 可以点「重新验真」 */
  canRerun?: boolean
  rerunning?: boolean
}>()
const emit = defineEmits<{ (e: 'rerun'): void; (e: 'decide', d: 'approve' | 'reject'): void }>()

const expanded = ref<string[]>([])
const groups = computed(() => props.report?.groups ?? [])
const verdict = computed(() => (props.report?.verdict ? VERDICT_LABEL[props.report.verdict] : null))
/** 报告里的系统说明（官方直连那条上面单独显示）：如 buyer 挂牌实测没有附加提示词、按纯净计费展示 */
const extraNotes = computed(() => (props.report?.notes ?? []).filter((n) => !n.startsWith('官方直连')))
const needDecision = computed(() => props.report?.state === 'finished' && props.report?.verdict === 'gray' && !props.report?.decision)

/** 指标键的中文名；没登记的不显示 */
const METRIC_LABEL: Record<string, string> = {
  https: '使用 HTTPS',
  redirect_followed: '跟随重定向',
  resolved_ip_count: '解析 IP 数',
  same_host_other_sellers: '同域名其他账号',
  via_proxy: '经卖家出站代理',
  compared: '比对样本',
  mismatched: '不一致',
  asked: '题数',
  correct: '答对',
  score_ppm: '得分',
  score_min_ppm: '合格下限',
  responses: '响应数',
  contact_or_ad_hits: '广告 / 联系方式命中',
  foreign_self_identification: '自报为其他产品',
  checked: '核对',
  ttft_p50_ms: '首字延迟（中位数）',
  tokens_per_sec_p50: '输出速度（中位数，token/秒）',
  outlier_ratio_ppm: '偏离倍数',
  calls: '调用次数',
  empty: '空 ID',
  distinct: '不同 ID',
  duplicates: '重复 ID',
  engine_micros: '实际计费',
  expected_micros: '按挂牌价应为',
  missing_engine_cost: '缺少计费记录',
  samples: '样本数',
  in_deviation_ppm: '输入平均偏差',
  out_deviation_ppm: '输出平均偏差',
  tolerance_in_ppm: '输入容差',
  tolerance_out_ppm: '输出容差',
  baselined_samples: '有参考值的样本',
  abs_floor: '绝对容差下限',
  overhead_input_tokens: '附加量上限（计费扣减用）',
  overhead_median: '附加量中位数（比价用）',
  overhead_min: '附加量最小',
  overhead_max: '附加量最大',
  overhead_samples: '附加量样本数',
  overhead_prompts: '测试提示词条数',
  overhead_prompt_values: '各提示词附加量',
  overhead_extra_calls: '附加量测试请求数',
  overhead_reference: '平台计数（最短请求）',
  overhead_baseline: '附加量标准值（上限）',
  overhead_unstable: '附加量不固定',
  overhead_cache_hit_ppm: '附加部分缓存命中',
  overhead_other_samples: '补充观测样本',
  overhead_other_min: '补充观测最小',
  overhead_other_median: '补充观测中位数',
  overhead_other_max: '补充观测最大',
  overhead_bearer: '承担方式',
  overhead_bearer_effective: '按此方式展示',
  overhead_deducted: '已扣除附加量',
  overhead_tokens: '扣减用附加量',
  rate_429_ppm: '限流响应比例',
  rpm_declared: '声明每分钟请求数',
  declared_rpm: '声明每分钟请求数',
  target_rpm: '目标每分钟请求数',
  declared_context: '声明上下文长度',
  target_tokens: '目标 token 数',
  input_tokens: '输入 token',
  platform_in: '平台计数输入',
  upstream_in: '上游输入',
  tol_in_ppm: '输入容差',
  deviation_ppm: '偏差',
  chunks: '流式分片数',
  done_marker: '结束标记',
  has_usage: '返回用量',
  no_usage: '未返回用量',
  status_code: '状态码',
  dimension: '向量维度',
  first_dimension: '首个向量维度',
  vectors: '向量数',
  results: '结果数',
  top_n: '返回条数',
  recalled: '召回数',
  exact_match_top: '首位命中',
  overhead_cache_hit_ppm_warm: '附加部分缓存命中（预热后）',
  overhead_increased: '附加提示词增加',
  overhead_rebaseline: '标准值已更新',
  declared: '声明能力',
  failed_declared: '未通过的声明能力',
  ...CAP_LABELS,
}
/** 字符串取值的中文（能力实测结果、能力名） */
const VALUE_LABEL: Record<string, string> = { pass: '通过', fail: '未通过', unknown: '未测出', ...CAP_LABELS }
/** 验真未出结论时的平台侧原因（未登记的不显示） */
const ERROR_REASON: Record<string, string> = { channel_unavailable: '验真通道不可用', token_budget: '超出单次验真用量上限', timeout: '检测超时' }
const errorReason = computed(() => ERROR_REASON[props.report?.error_code ?? ''] ?? '')

function metricText(k: string, v: unknown): string {
  if (v === null || v === undefined) return '—'
  if (typeof v === 'boolean') return v ? '是' : '否'
  if ((k === 'overhead_bearer' || k === 'overhead_bearer_effective') && (v === 'seller' || v === 'buyer')) return OVERHEAD_BEARER_LABEL[v]
  if (typeof v === 'number') {
    if (k === 'overhead_cache_hit_ppm') return ppmPct(v)
    if (k.endsWith('_ppm')) return k === 'outlier_ratio_ppm' ? `${(v / 1_000_000).toFixed(2)} 倍` : (v > 0 && k.includes('deviation') ? '+' : '') + ppmPct(v)
    if (k.endsWith('_ms')) return formatMs(v)
    return formatNumber(v)
  }
  if (Array.isArray(v)) {
    if (v.every((x) => typeof x === 'number')) return v.map((x) => formatNumber(x)).join(' / ')
    return v.map((x) => (typeof x === 'string' ? VALUE_LABEL[x] ?? '' : '')).filter(Boolean).join('、') || '—'
  }
  if (typeof v === 'object') {
    return Object.entries(v as Record<string, unknown>)
      .filter(([kk]) => METRIC_LABEL[kk])
      .map(([kk, vv]) => `${METRIC_LABEL[kk]}：${metricText(kk, vv)}`)
      .join('，') || '—'
  }
  return VALUE_LABEL[String(v)] ?? String(v)
}

function metrics(c: VerifyCheck | VerifyGroup): [string, string][] {
  return Object.entries(c.metrics ?? {})
    .filter(([k, v]) => METRIC_LABEL[k] && (!k.endsWith('_micros') || typeof v !== 'number'))
    .map(([k, v]) => [METRIC_LABEL[k], metricText(k, v)])
}

/** 模型身份：逐题结果（V5 分词、V6 题集） */
interface QuestionRow { code: string; kind: string; ref: string; expected: string; actual: string; match: boolean | null }
function identityRows(g: VerifyGroup): QuestionRow[] {
  const out: QuestionRow[] = []
  for (const c of g.checks ?? []) {
    if (!Array.isArray(c.detail)) continue
    for (const d of c.detail as Record<string, unknown>[]) {
      if (d.kind === 'tokenizer') {
        out.push({ code: c.code, kind: '分词特征', ref: String(d.ref ?? ''), expected: `输入 ${d.expected_in ?? '—'} tokens`, actual: `输入 ${d.upstream_in ?? '—'} tokens`, match: d.match as boolean })
      } else if (d.kind === 'question_set') {
        out.push({ code: c.code, kind: '能力题集', ref: String(d.ref ?? ''), expected: String(d.expected ?? '—'), actual: String(d.actual_excerpt ?? '—'), match: d.match as boolean })
      } else {
        out.push({ code: c.code, kind: CHECK_NAME[c.code] ?? '', ref: String(d.ref ?? ''), expected: String(d.expected ?? '—'), actual: String(d.actual ?? d.actual_excerpt ?? '—'), match: (d.match as boolean) ?? null })
      }
    }
  }
  return out
}
function identityHit(g: VerifyGroup) {
  const rows = identityRows(g)
  return { total: rows.length, hit: rows.filter((r) => r.match).length }
}

/** 计量与计费：V4 样本、V11 全链路计费 */
function meterSamples(g: VerifyGroup) {
  const c = g.checks?.find((x) => x.code === 'V4')
  return Array.isArray(c?.detail) ? (c!.detail as Record<string, number | string>[]) : []
}
function meterSummary(g: VerifyGroup) {
  return g.checks?.find((x) => x.code === 'V4')?.metrics ?? {}
}
/** V17 附加提示词实测 */
function overheadCheck(g: VerifyGroup) {
  return g.checks?.find((x) => x.code === 'V17') ?? null
}
function engineCost(g: VerifyGroup) {
  const m = g.checks?.find((x) => x.code === 'V11')?.metrics
  if (!m) return null
  return { engine: m.engine_micros as number, expected: m.expected_micros as number, mismatched: (m.mismatched as number) ?? 0, checked: (m.checked as number) ?? 0 }
}
function dev(ppm: unknown) {
  if (typeof ppm !== 'number') return '—'
  return (ppm > 0 ? '+' : '') + ppmPct(ppm)
}
function resolvedIps(g: VerifyGroup): string {
  const d = g.checks?.find((x) => x.code === 'V0-2')?.detail as { resolved_ips?: string[] } | undefined
  return d?.resolved_ips?.length ? d.resolved_ips.join('、') : ''
}
/** V0-2 里卖家出站代理的准入结果（不含凭证）：「SOCKS5 · host:port · 已配置账号，解析到 x、y，通过」 */
const PROXY_RESULT: Record<string, string> = { pass: '通过', proxy_invalid: '格式不合规', proxy_forbidden: '指向内网或保留地址', proxy_unresolvable: '无法解析' }
function proxyCheck(g: VerifyGroup): string {
  const d = (g.checks?.find((x) => x.code === 'V0-2')?.detail as { proxy?: Record<string, unknown> } | undefined)?.proxy
  if (!d) return ''
  const ips = Array.isArray(d.resolved_ips) && d.resolved_ips.length ? `，解析到 ${(d.resolved_ips as string[]).join('、')}` : ''
  const v = { scheme: d.scheme as ProxyScheme, host: String(d.host ?? ''), port: Number(d.port ?? 0), auth_configured: !!d.auth_configured }
  return `${proxyText(v)}${ips}，${PROXY_RESULT[String(d.result)] ?? String(d.result ?? '')}`
}
function toggle(code: string) {
  expanded.value = expanded.value.includes(code) ? expanded.value.filter((c) => c !== code) : [...expanded.value, code]
}
</script>

<template>
  <div class="vr">
    <div class="st-section-title vr-head">
      <span>验真报告</span>
      <span class="vr-head__meta">
        <template v-if="report">
          <a-tag v-if="verdict" size="small" :class="['st-tag', `st-tag--${verdict.color}`]">{{ verdict.label }}</a-tag>
          <span>{{ TRIGGER_LABEL[report.trigger] ?? report.trigger }}</span>
          <span>检测时间 {{ formatTime(report.finished_at ?? report.started_at ?? report.created_at, 'YYYY-MM-DD HH:mm') }}</span>
        </template>
        <a-button v-if="canRerun" size="small" :loading="rerunning" @click="emit('rerun')">重新验真</a-button>
      </span>
    </div>

    <a-spin :loading="loading" class="vr-body">
      <div v-if="!report && !loading" class="vr-empty">还没有已完成的验真报告</div>
      <template v-else-if="report">
        <a-alert v-if="report.state === 'queued' || report.state === 'running'" type="info" class="vr-alert">
          验真进行中（{{ report.progress.done }} / {{ report.progress.total }} 组），完成后自动刷新
        </a-alert>
        <a-alert v-if="report.state === 'error'" type="warning" class="vr-alert">验真未完成{{ errorReason ? `（${errorReason}）` : '' }}，请重新验真。</a-alert>
        <div v-if="report.official" class="vr-note">官方直连，模型一致性检测按抽样执行</div>
        <div v-for="n in extraNotes" :key="n" class="vr-note">{{ n }}</div>

        <table class="vr-table">
          <thead>
            <tr><th style="width: 56px">状态</th><th style="width: 96px">检测组</th><th>结果</th><th style="width: 72px; text-align: right">耗时</th><th style="width: 64px">证据</th></tr>
          </thead>
          <tbody>
            <template v-for="g in groups" :key="g.code">
              <tr v-if="g.code === 'identity'" class="vr-heuristic">
                <td colspan="5">本项结论仅作人工复核参考。</td>
              </tr>
              <tr :class="{ 'is-gray': g.status === 'gray', 'is-fail': g.status === 'fail' }">
                <td>
                  <span :class="['vr-icon', `vr-icon--${CHECK_STATUS[g.status]?.color ?? 'gray'}`]" :title="CHECK_STATUS[g.status]?.label">{{ CHECK_STATUS[g.status]?.icon ?? '?' }}</span>
                </td>
                <td class="vr-name">{{ g.name }}</td>
                <td>
                  <div>{{ g.summary }}<span v-if="g.retested" class="vr-sub">（已加测）</span></div>
                  <div v-if="g.reason_text && g.status !== 'pass'" class="vr-sub">{{ g.reason_text }}</div>
                  <div v-if="g.suggestion" class="vr-sub">建议：{{ g.suggestion }}</div>
                </td>
                <td class="st-num" style="text-align: right">{{ g.duration_ms ? (g.duration_ms / 1000).toFixed(1) + 's' : '—' }}</td>
                <td>
                  <a-link v-if="g.checks?.length" @click="toggle(g.code)">{{ expanded.includes(g.code) ? '收起' : '展开' }}</a-link>
                </td>
              </tr>
              <tr v-if="expanded.includes(g.code)" class="vr-evidence">
                <td colspan="5">
                  <!-- 模型身份 -->
                  <template v-if="g.code === 'identity'">
                    <div class="vr-ev-line">
                      结论：<b>{{ CHECK_STATUS[g.status]?.label }}</b>
                      <span v-if="identityHit(g).total">　检测题数 {{ identityHit(g).total }}，符合 {{ identityHit(g).hit }} 题</span>
                      <a-tooltip :content="`基准版本：${report.baseline_version ?? '—'}；题集版本：${report.question_set_version ?? '—'}`"><icon-question-circle class="vr-sub" /></a-tooltip>
                    </div>
                    <div v-if="report.suspicion_score !== null && report.suspicion_score !== undefined" class="vr-ev-line">异常评分：{{ report.suspicion_score }}</div>
                    <a-table :data="identityRows(g)" :pagination="false" size="mini" :bordered="false" class="vr-sub-table">
                      <template #columns>
                        <a-table-column title="题型" data-index="kind" :width="90" />
                        <a-table-column title="题目" data-index="ref" :width="110"><template #cell="{ record }"><span class="st-num">{{ record.ref }}</span></template></a-table-column>
                        <a-table-column title="期望特征" data-index="expected" ellipsis tooltip />
                        <a-table-column title="实际表现" data-index="actual" ellipsis tooltip />
                        <a-table-column title="是否符合" :width="80">
                          <template #cell="{ record }">
                            <span v-if="record.match === null">—</span>
                            <span v-else :class="record.match ? 'vr-ok' : 'vr-bad'">{{ record.match ? '符合' : '不符合' }}</span>
                          </template>
                        </a-table-column>
                      </template>
                    </a-table>
                  </template>
                  <!-- 计量与计费 -->
                  <template v-else-if="g.code === 'metering'">
                    <div class="vr-ev-line">
                      {{ meterSamples(g).length }} 组样本；平均偏差：输入 {{ dev(meterSummary(g).in_deviation_ppm) }}，输出 {{ dev(meterSummary(g).out_deviation_ppm) }}
                      （容差输入 {{ ppmPct(meterSummary(g).tolerance_in_ppm as number) }}、输出 {{ ppmPct(meterSummary(g).tolerance_out_ppm as number) }}）
                    </div>
                    <div v-if="overheadCheck(g)" class="vr-ev-line">
                      <span :class="['vr-icon', 'vr-icon--sm', `vr-icon--${CHECK_STATUS[overheadCheck(g)!.status]?.color ?? 'gray'}`]">{{ CHECK_STATUS[overheadCheck(g)!.status]?.icon }}</span>
                      附加提示词实测：{{ metrics(overheadCheck(g)!).map(([k, v]) => `${k} ${v}`).join('，') || CHECK_STATUS[overheadCheck(g)!.status]?.label }}
                    </div>
                    <a-table v-if="meterSamples(g).length" :data="meterSamples(g)" :pagination="false" size="mini" :bordered="false" class="vr-sub-table">
                      <template #columns>
                        <a-table-column title="样本" data-index="ref" :width="80" />
                        <a-table-column title="上游上报 输入 / 输出" align="right"><template #cell="{ record }"><span class="st-num">{{ record.in_upstream }} / {{ record.out_upstream }}</span></template></a-table-column>
                        <a-table-column title="扣除附加" align="right"><template #cell="{ record }"><span class="st-num">{{ record.overhead_deducted ? formatNumber(Number(record.overhead_deducted)) : '—' }}</span></template></a-table-column>
                        <a-table-column title="平台计数 输入 / 输出" align="right"><template #cell="{ record }"><span class="st-num">{{ record.in_platform }} / {{ record.out_platform }}</span></template></a-table-column>
                        <a-table-column title="官方参考 输入" align="right"><template #cell="{ record }"><span class="st-num">{{ record.in_reference ?? '—' }}</span></template></a-table-column>
                        <a-table-column title="偏差 输入 / 输出" align="right"><template #cell="{ record }"><span class="st-num">{{ dev(record.in_deviation_ppm) }} / {{ dev(record.out_deviation_ppm) }}</span></template></a-table-column>
                      </template>
                    </a-table>
                    <div v-if="engineCost(g)" class="vr-ev-line">
                      全链路计费核对：落账 <Money :value="engineCost(g)!.engine" trim />，按挂牌价应为 <Money :value="engineCost(g)!.expected" trim />
                      <span :class="engineCost(g)!.mismatched ? 'vr-bad' : 'vr-ok'">{{ engineCost(g)!.mismatched ? `✕ ${engineCost(g)!.mismatched} 笔不一致` : '✓' }}</span>
                    </div>
                    <div v-for="c in (g.checks ?? []).filter((x) => x.code === 'V12')" :key="c.code" class="vr-ev-line">
                      响应 ID 唯一性：{{ metrics(c).map(([k, v]) => `${k} ${v}`).join('，') }}
                    </div>
                  </template>
                  <!-- 其他组：逐项指标 -->
                  <div v-for="c in g.code === 'identity' || g.code === 'metering' ? [] : g.checks" :key="c.code" class="vr-check">
                    <span :class="['vr-icon', 'vr-icon--sm', `vr-icon--${CHECK_STATUS[c.status]?.color ?? 'gray'}`]">{{ CHECK_STATUS[c.status]?.icon }}</span>
                    <span class="vr-check__name">{{ CHECK_NAME[c.code] ?? '' }}</span>
                    <span class="vr-check__metrics">{{ metrics(c).map(([k, v]) => `${k}：${v}`).join('　') || CHECK_STATUS[c.status]?.label }}</span>
                    <span v-if="c.code === 'V0-2' && resolvedIps(g)" class="vr-check__metrics">解析到：{{ resolvedIps(g) }}</span>
                    <span v-if="c.code === 'V0-2' && proxyCheck(g)" class="vr-check__metrics">出站代理：{{ proxyCheck(g) }}</span>
                  </div>
                  <details v-if="g.round1?.length" class="vr-round1">
                    <summary>首轮结果（加测前）</summary>
                    <div v-for="c in g.round1" :key="'r1' + c.code" class="vr-check">
                      <span :class="['vr-icon', 'vr-icon--sm', `vr-icon--${CHECK_STATUS[c.status]?.color ?? 'gray'}`]">{{ CHECK_STATUS[c.status]?.icon }}</span>
                      <span class="vr-check__name">{{ CHECK_NAME[c.code] ?? '' }}</span>
                      <span class="vr-check__metrics">{{ metrics(c).map(([k, v]) => `${k}：${v}`).join('　') }}</span>
                    </div>
                  </details>
                </td>
              </tr>
            </template>
          </tbody>
        </table>

        <div v-if="report.decision" class="vr-decision" :class="report.decision === 'approved' ? 'is-ok' : 'is-bad'">
          存疑复核结论：{{ report.decision === 'approved' ? '通过' : '不通过' }}（{{ formatTime(report.decided_at, 'MM-DD HH:mm') }}）——{{ report.decision_note }}
        </div>
        <div v-else-if="needDecision" class="vr-decision is-pending">
          <span>模型一致性检测结论存疑，请查看逐题结果后复核。</span>
          <span class="vr-decision__ops">
            <a-button size="small" @click="emit('decide', 'reject')">复核不通过</a-button>
            <a-button size="small" type="primary" @click="emit('decide', 'approve')">复核通过</a-button>
          </span>
        </div>
        <div class="vr-foot">本次检测：{{ report.probe_calls }} 次调用，{{ formatNumber(report.tokens_used) }} tokens，费用 <Money :value="report.cost_micros" trim />（平台承担）</div>
      </template>
    </a-spin>
  </div>
</template>

<style scoped>
.vr-head { display: flex; justify-content: space-between; align-items: center; }
.vr-head__meta { display: inline-flex; gap: 10px; align-items: center; font-size: 12px; font-weight: 400; color: var(--st-text-3); }
.vr-body { display: block; }
.vr-empty { padding: 24px 0; text-align: center; color: var(--st-text-3); font-size: 13px; }
.vr-alert { margin-bottom: 8px; }
.vr-note { font-size: 12px; color: var(--st-primary-active); margin-bottom: 6px; }
.vr-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.vr-table th { text-align: left; font-weight: 600; padding: 7px 8px; border-bottom: 1px solid var(--st-table-line); color: var(--st-text-1); }
.vr-table td { padding: 7px 8px; border-bottom: 1px solid var(--st-table-line); vertical-align: top; color: var(--st-text-1); }
.vr-table tr.is-gray td { background: var(--st-warning-light); }
.vr-table tr.is-fail td { background: var(--st-danger-light); }
.vr-heuristic td { font-size: 12px; color: var(--st-text-3); background: var(--st-bg-page); border-bottom: none; padding: 4px 8px; }
.vr-name { font-weight: 600; }
.vr-sub { font-size: 12px; color: var(--st-text-3); }
.vr-icon { display: inline-flex; width: 20px; height: 20px; border-radius: 50%; align-items: center; justify-content: center; font-size: 12px; font-weight: 600; }
.vr-icon--sm { width: 16px; height: 16px; font-size: 10px; }
.vr-icon--green { background: var(--st-success-light); color: var(--st-success); }
.vr-icon--orange { background: var(--st-warning-light); color: var(--st-warning); }
.vr-icon--red { background: var(--st-danger-light); color: var(--st-danger); }
.vr-icon--gray { background: var(--st-info-light); color: var(--st-text-3); }
.vr-icon--blue { background: var(--st-primary-light); color: var(--st-primary-active); }
.vr-evidence td { background: var(--st-bg-page); }
.vr-ev-line { font-size: 12px; color: var(--st-text-2); margin: 2px 0 6px; }
.vr-sub-table { margin-bottom: 8px; }
.vr-ok { color: var(--st-success); }
.vr-bad { color: var(--st-danger); }
.vr-check { display: flex; gap: 8px; align-items: baseline; font-size: 12px; padding: 3px 0; flex-wrap: wrap; }
.vr-check__name { font-family: var(--st-mono); color: var(--st-text-1); min-width: 120px; }
.vr-check__metrics { color: var(--st-text-3); }
.vr-round1 { margin-top: 6px; font-size: 12px; color: var(--st-text-3); }
.vr-round1 summary { cursor: pointer; }
.vr-decision { margin-top: 10px; padding: 8px 12px; border-radius: 4px; font-size: 13px; display: flex; justify-content: space-between; gap: 12px; align-items: center; }
.vr-decision.is-ok { background: var(--st-success-light); color: var(--st-success); }
.vr-decision.is-bad { background: var(--st-danger-light); color: var(--st-danger); }
.vr-decision.is-pending { background: var(--st-warning-light); color: var(--st-warning); }
.vr-decision__ops { display: inline-flex; gap: 8px; flex-shrink: 0; }
.vr-foot { margin-top: 8px; font-size: 11px; color: var(--st-text-3); }
</style>
