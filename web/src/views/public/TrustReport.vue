<script setup lang="ts">
/**
 * 挂牌可信报告（路由 /trust/:shortCode，游客可看）。
 * 数据：GET /api/market/listings/{short}/trust-report（报告）+ GET /api/market/trust-methodology（规则编码的中文说明，读不到只显示编码说明的兜底）。
 * 口径：只出客观数字、计算方法与申诉入口，不写评语；样本不足显示「样本不足」不出数字；上架验真结果是「基线」，近 7 天实测与抽检对比基线，偏差项标出并写明规则。
 * 平台采购挂牌：asset_name 已是平台展示名，供货方只在同意展示时出现，本页不另取资产名。
 * 查看者是该卖家（mine）时显示「申诉」，进卖家中心「我的等级 · 我的申诉」并带上挂牌；自营挂牌不显示。
 */
import { OVERVIEW_STATE_TEXT, trustOverview } from '@/utils/trust-overview'
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconExclamationCircle, IconInfoCircle } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import SourceTag from '@/components/SourceTag.vue'
import SellerRecord from './ModelDetail/SellerRecord.vue'
import GradeTag from '@/components/GradeTag.vue'
import KeyCheckPanel from '@/components/KeyCheckPanel.vue'
import { CAP_KEYS, CAP_LABELS, capStateText, capStateColor, formatTokenCount, ttftPromiseText } from '@/utils/caps'
import { supplierLine } from '@/api/market'
import { GROUP_NOTE_HELP, GROUP_NOTE_LABEL, SELLER_GROUP_TITLE, buyerPauseText, sellerGroupLabel } from '@/utils/seller-group'
import { getMethodology, getTrustReport, type Methodology, type TrustDeviation, type TrustMetric, type TrustReport } from '@/api/trust'
import { isApiError } from '@/api/errors'
import { formatTime, formatNumber } from '@/utils/format'
import { VERIFY_STATUS } from '@/utils/status'
import {
  CAPACITY_VERDICT,
  capCategoryText,
  EMPTY,
  GROUP_LABEL,
  INSUFFICIENT,
  checkStatusText,
  deviationText,
  fillParams,
  metricText,
  ppmPct,
  unitValue,
  VERIFY_TRIGGER_LABEL,
} from '@/utils/trust'

const route = useRoute()
const router = useRouter()
const short = computed(() => String(route.params.shortCode ?? ''))

const rep = ref<TrustReport | null>(null)
/** 能力与承诺：三项能力的核实状态 + 上下文 / 最大输出 / 首字延迟的「承诺 vs 实测」 */
// 首屏五项概览
const overview = computed(() => (rep.value ? trustOverview(rep.value) : []))
function jump(anchor: string) {
  document.getElementById(`tr-${anchor}`)?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
const capsRows = computed(() => {
  const c = rep.value?.caps
  if (!c) return []
  return CAP_KEYS.map((k) => ({
    key: k,
    label: CAP_LABELS[k],
    state: c.capabilities[k],
    declared: c.capabilities.declared?.[k] ?? false,
  }))
})
const method = ref<Methodology | null>(null)
const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')

let loadID = 0
async function load() {
  const id = ++loadID
  loading.value = true
  notFound.value = false
  loadError.value = ''
  rep.value = null
  const m = method.value ? Promise.resolve(method.value) : getMethodology({ silent: true }).catch(() => null)
  try {
    const [r, mm] = await Promise.all([getTrustReport(short.value, { silent: true }), m])
    if (id !== loadID) return
    rep.value = r
    method.value = mm
  } catch (e) {
    if (id !== loadID) return
    if (isApiError(e) && e.status === 404) notFound.value = true
    else loadError.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    if (id === loadID) loading.value = false
  }
}
watch(short, () => short.value && load(), { immediate: true })

const TRIGGER = VERIFY_TRIGGER_LABEL
const VERDICT: Record<string, string> = { pass: '通过', fail: '未通过', gray: '待复核' }
const COUNT_METHOD: Record<string, string> = { tokenizer: '分词器计数', ratio: '按字符估算' }

const allParams = computed<Record<string, number>>(() => ({
  ...(method.value?.grade_rules ?? {}),
  ...((rep.value?.params ?? method.value?.params ?? {}) as unknown as Record<string, number>),
  metering_mismatch_warn_ppm: rep.value?.meter_mismatch_warn_ppm ?? 20_000,
}))
function ruleText(code?: string | null): string {
  if (!code) return ''
  const t = method.value?.rules?.[code]
  return t ? fillParams(t, allParams.value) : code
}

const deviations = computed(() => rep.value?.deviations ?? [])
const notes = computed(() => rep.value?.notes ?? [])
const corrections = computed(() => rep.value?.appeals?.corrections ?? [])
function flaggedIn(group: string) {
  return deviations.value.filter((d) => d.group === group).length
}
function correctionsOf(group: string) {
  return corrections.value.filter((c) => c.target === group)
}

interface Row {
  label: string
  value: string
  baseline?: string
  sample?: string
  flagged?: boolean
  rule?: string
  muted?: boolean
}
function mRow(label: string, m: TrustMetric | null | undefined, sampleUnit = ''): Row {
  if (!m) return { label, value: EMPTY }
  return {
    label,
    value: metricText(m),
    baseline: m.baseline !== null && m.baseline !== undefined ? unitValue(m.baseline, m.unit) : undefined,
    sample: m.sample_n ? `${formatNumber(m.sample_n)}${sampleUnit}` : m.insufficient ? '0' : undefined,
    flagged: m.flagged,
    rule: m.flagged ? ruleText(m.flag_rule) : undefined,
    muted: m.insufficient,
  }
}
function timeText(t: string | null | undefined) {
  return t ? formatTime(t, 'YYYY-MM-DD HH:mm') : EMPTY
}

const authRows = computed<Row[]>(() => {
  const a = rep.value?.authenticity
  if (!a) return []
  const rows: Row[] = [
    { label: '验真状态', value: VERIFY_STATUS[a.verify_status as keyof typeof VERIFY_STATUS]?.label ?? (a.verify_status === 'none' ? '未验真' : a.verify_status) },
    mRow(`模型身份通过率（${a.window_days} 天）`, a.identity_pass, ' 次'),
    mRow(`验真与抽检通过率（${a.window_days} 天）`, a.verify_pass, ' 次'),
    {
      label: '最近一次例行抽检',
      value: a.last_sample_at ? `${timeText(a.last_sample_at)} · ${VERDICT[a.last_sample_verdict ?? ''] ?? EMPTY}` : '近期没有',
      sample: a.sampling_count ? `${a.sampling_passed}/${a.sampling_count} 通过` : undefined,
    },
    { label: '最近一次完整验真', value: timeText(a.last_full_verify_at) },
    { label: '模型身份（参照值）', value: a.fingerprint_exempt ? '官方直连，无需身份检测' : checkStatusText(a.baseline_identity_status) },
  ]
  // 能力抽测（固定题集）正确率与分题型
  const cap = a.capability
  if (cap) {
    const row = mRow(`能力抽测正确率（${a.window_days} 天）`, cap.correct, ' 题')
    if (row.baseline) row.baseline = `同模型最高 ${row.baseline}`
    rows.splice(3, 0, row)
    const cats = capCategoryText(cap.by_category)
    if (cats) rows.splice(4, 0, { label: '能力抽测 · 分题型（答对 / 作答）', value: cats, muted: cap.correct.insufficient })
  }
  if (a.identity_pending_n) rows.push({ label: '待人工复核', value: `${a.identity_pending_n} 次（不计入通过率）`, muted: true })
  return rows
})

const meterRows = computed<Row[]>(() => {
  const m = rep.value?.metering
  if (!m) return []
  const probe = (x: typeof m.last_probe) =>
    x ? `${checkStatusText(x.status)}（输入 ${devText(x.in_deviation_ppm)}，输出 ${devText(x.out_deviation_ppm)}）` : undefined
  const lp = m.last_probe
  const rows: Row[] = [
    { label: '计数方法', value: `${COUNT_METHOD[m.count_method] ?? m.count_method}${m.record_only ? ' · 只记录、不判定' : ''}`, muted: m.record_only },
    mRow('与平台计数一致（7 天）', m.consistency_7d, ' 条'),
    mRow('与平台计数一致（30 天）', m.consistency_30d, ' 条'),
    { label: '7 天无法判定 / 已改判', value: `${formatNumber(m.unverifiable_7d_n)} / ${formatNumber(m.rebilled_7d_n)} 条`, muted: true },
    {
      label: `计量检测${lp?.at ? `（${timeText(lp.at)}）` : ''}`,
      value: probe(lp) ?? '暂无',
      baseline: probe(m.baseline),
      flagged: deviations.value.some((d) => d.group === 'metering' && d.metric === 'last_probe'),
      rule: deviations.value.some((d) => d.group === 'metering' && d.metric === 'last_probe') ? ruleText('meter_probe_failed') : undefined,
    },
  ]
  return rows
})
function devText(ppm: number | null | undefined) {
  if (ppm === null || ppm === undefined) return EMPTY
  return `${ppm > 0 ? '多报' : ppm < 0 ? '少报' : '偏差'} ${ppmPct(Math.abs(ppm))}`
}

const stabRows = computed<Row[]>(() => {
  const s = rep.value?.stability
  if (!s) return []
  const rows: Row[] = [
    mRow('成功率', s.success_rate, ' 次'),
    mRow('限流错误比例', s.rate_429, ' 次'),
    mRow('首字延迟 P95（全部）', s.ttft_p95, ' 次'),
    ...(s.ttft_p95_short_input ? [mRow('首字延迟 P95（短输入）', s.ttft_p95_short_input, ' 次')] : []),
    mRow('总时延 P95', s.latency_p95, ' 次'),
    mRow('超时率', s.timeout_rate, ' 次'),
    mRow('输出吞吐', s.out_tps, ' 次'),
  ]
  // 输出质量（近 7 天买家请求）
  if (s.tool_ok) rows.push(mRow('工具调用正确率', s.tool_ok, ' 个工具调用'))
  if (s.json_ok) rows.push(mRow('结构化输出正确率', s.json_ok, ' 次'))
  if (s.cache_hit) rows.push(mRow('缓存命中率', s.cache_hit, ' 次'))
  // 近 7 天平台探测；买家流量不足时靠它说明现在能不能用、多快
  if (s.probe) {
    rows.push(mRow('平台探测成功率（近 7 天）', s.probe.success_rate, ' 次探测'))
    rows.push(mRow('平台探测首字延迟 P50（近 7 天，流式）', s.probe.ttft_p50, ' 次探测'))
  }
  // 只因上游当时不可用而没完成的验真 / 抽检：不进真实性通过率，在这里如实列出次数
  const down = rep.value?.authenticity.upstream_unavailable_n ?? 0
  if (down > 0) rows.push({ label: `验真 / 抽检时上游不可用（${rep.value?.authenticity.window_days ?? 30} 天）`, value: `${down} 次`, muted: true })
  if (s.last_probe) rows.push(mRow(`抽检首字 P95（${timeText(s.last_probe.at)}）`, s.last_probe.ttft_p95))
  return rows
})

const capRows = computed<Row[]>(() => {
  const c = rep.value?.capacity
  if (!c) return []
  const ach = (p: number | null) => (p === null || p === undefined ? '' : `，达声明 ${ppmPct(p, 0)}`)
  const pr = mRow('实测每分钟最多请求数（峰值 RPM）', c.peak_rpm, ' 个 5 分钟')
  if (!c.peak_rpm.insufficient && c.peak_rpm.value !== null) pr.value += ach(c.rpm_achieved_ppm)
  const pt = mRow('实测每分钟最多 token 数（峰值 TPM）', c.peak_tpm, ' 个 5 分钟')
  if (!c.peak_tpm.insufficient && c.peak_tpm.value !== null) pt.value += ach(c.tpm_achieved_ppm)
  const rows: Row[] = [
    { label: '声明的每分钟请求数 / token 数（RPM / TPM）', value: `${c.declared_rpm ? unitValue(c.declared_rpm, 'rpm') : '未声明'} / ${c.declared_tpm ? unitValue(c.declared_tpm, 'tpm') : '未声明'}` },
    pr,
    pt,
    mRow('限流错误比例', c.rate_429, ' 次'),
  ]
  if (c.probe_status)
    rows.push({
      label: '限速检测（参照值）',
      value: `${checkStatusText(c.probe_status)}${c.probe_target_rpm ? `，按 ${unitValue(c.probe_target_rpm, 'rpm')}` : ''}${c.probe_429_ppm !== null ? `，429 ${ppmPct(c.probe_429_ppm)}` : ''}`,
    })
  return rows
})

const ohRows = computed<Row[]>(() => {
  const o = rep.value?.overhead
  if (!o) return []
  const tk = (v: number | null) => unitValue(v, 'tokens')
  const rows: Row[] = [
    { label: '承担方式', value: o.bearer === 'buyer' ? '计入买家费用' : '平台扣除、不计费' },
    {
      label: '实测区间（最小 / 中位 / 最大）',
      value: o.max_tokens ? `${tk(o.min_tokens)} / ${tk(o.median_tokens)} / ${tk(o.max_tokens)}${o.unstable ? ' · 不固定' : ''}` : '实测中',
      baseline: o.baseline_max_tokens ? `上限 ${tk(o.baseline_max_tokens)}` : undefined,
    },
    { ...mRow(`上次复测上限${o.measured_at ? `（${timeText(o.measured_at)}）` : ''}`, o.last_measured) },
    {
      ...mRow('近 7 天流量中位数', o.traffic_median, ' 次'),
      value: o.traffic_median.insufficient ? INSUFFICIENT : `${metricText(o.traffic_median)}（P90 ${tk(o.traffic_p90)}，最大 ${tk(o.traffic_max)}）`,
    },
  ]
  if (o.live_n) rows.push({ label: '例行检测范围', value: `${tk(o.live_min)} ～ ${tk(o.live_max)}`, sample: `${o.live_n} 次` })
  return rows
})

const groups = computed(() => {
  const list: { key: string; title: string; sub: string; rows: Row[] }[] = [
    { key: 'authenticity', title: '真实性', sub: `近 ${rep.value?.authenticity.window_days ?? 30} 天验真与抽检`, rows: authRows.value },
    { key: 'metering', title: '计量诚实度', sub: '上游报的 token 与平台自己数的比', rows: meterRows.value },
    { key: 'stability', title: '稳定', sub: `近 ${rep.value?.window_days ?? 7} 天真实流量；流量不足时看平台探测`, rows: stabRows.value },
    { key: 'capacity', title: '容量', sub: `声明值与近 ${rep.value?.window_days ?? 7} 天实测`, rows: capRows.value },
  ]
  if (rep.value?.overhead) list.push({ key: 'overhead', title: '附加提示词', sub: '中转站附加的系统提示词等，平台实测', rows: ohRows.value })
  return list
})

const baselineMetrics = computed(() => {
  const b = rep.value?.baseline?.metrics
  if (!b) return []
  const out: { label: string; value: string }[] = []
  if (b.ttft_p95_ms !== null) out.push({ label: '首字 P95', value: unitValue(b.ttft_p95_ms, 'ms') })
  if (b.non_stream_p95_ms !== null) out.push({ label: '非流式 P95', value: unitValue(b.non_stream_p95_ms, 'ms') })
  if (b.tokens_per_sec !== null) out.push({ label: '吞吐', value: unitValue(b.tokens_per_sec, 'tps') })
  if (b.meter_status) out.push({ label: '计量检测', value: checkStatusText(b.meter_status) })
  if (b.rate_limit_status) out.push({ label: '限速检测', value: checkStatusText(b.rate_limit_status) })
  if (b.overhead_max_tokens !== null) out.push({ label: '附加量上限', value: unitValue(b.overhead_max_tokens, 'tokens') })
  if (b.identity_status) out.push({ label: '模型身份', value: checkStatusText(b.identity_status) })
  return out
})

function devLine(d: TrustDeviation) {
  return deviationText(d)
}

const title = computed(() => (rep.value ? `${rep.value.model_code}@${rep.value.short_code}` : short.value))
// 面包屑与返回链接用「模型 / 全部模型」（原「交易大厅」，路径仍是 /hall）
const crumbs = computed(() => ['模型', rep.value?.model_code ?? '可信报告', '可信报告'])

function goBuy() {
  if (rep.value) router.push({ path: `/hall/${encodeURIComponent(rep.value.model_code)}`, query: { listing: rep.value.short_code } })
}
function goAppeal() {
  if (rep.value) router.push({ path: '/sell/grade', query: { tab: 'appeals', listing: rep.value.listing_id, short: rep.value.short_code } })
}
</script>

<template>
  <div class="st-page tr">
    <PageHeader :title="`可信报告 · ${title}`" :breadcrumb="crumbs" description="平台实测与统计的客观指标：真实性、计量准确性、稳定性、容量。样本不足的项不显示数值。">
      <template #extra>
        <a-button @click="router.push('/trust/methodology')">方法说明</a-button>
        <!-- 自营挂牌（平台自己的托管账号）不对自己的报告申诉 -->
        <a-button v-if="rep?.mine && !rep.self_operated" @click="goAppeal">对报告申诉</a-button>
        <a-button v-if="rep && rep.status === 'listed' && !rep.mine" type="primary" @click="goBuy">接入</a-button>
      </template>
    </PageHeader>

    <a-skeleton v-if="loading" animation class="st-card"><a-skeleton-line :rows="8" /></a-skeleton>

    <div v-else-if="notFound" class="st-card">
      <EmptyState title="挂牌不存在或已下架" :description="`没有找到短码「${short}」的在售或暂停挂牌。`">
        <a-button type="primary" @click="router.push('/hall')">全部模型</a-button>
      </EmptyState>
    </div>

    <div v-else-if="loadError" class="st-card">
      <EmptyState title="加载失败" :description="loadError"><a-button type="primary" @click="load">重试</a-button></EmptyState>
    </div>

    <template v-else-if="rep">
      <!-- 挂牌与卖家 -->
      <div class="st-card tr__head">
        <div class="tr__head-main">
          <div class="tr__name">{{ rep.asset_name }}</div>
          <div class="tr__tags">
            <SourceTag :source="rep.source_tag" :self-operated="rep.self_operated" :mine="rep.mine" />
            <GradeTag :badge="rep.seller_grade" />
            <a-tag v-if="rep.status === 'paused'" size="small" color="orangered">{{ buyerPauseText(rep.status, rep.pause_reason) }}</a-tag>
          </div>
          <div class="tr__meta">
            <span>{{ rep.group_name ? SELLER_GROUP_TITLE : '卖家' }}：
              <router-link v-if="rep.seller_ref && rep.status === 'listed'" :to="{ name: 'seller-storefront', params: { sellerRef: rep.seller_ref } }" title="查看卖家店铺">{{ sellerGroupLabel(rep) }}</router-link>
              <template v-else>{{ sellerGroupLabel(rep) }}</template>
            </span>
            <span v-if="rep.self_operated && rep.supplier">{{ supplierLine(rep.supplier) }}</span>
            <span>模型：<router-link :to="`/hall/${encodeURIComponent(rep.model_code)}`">{{ rep.model_display_name || rep.model_code }}</router-link></span>
            <span>短码：{{ rep.short_code }}</span>
            <span>上架：{{ timeText(rep.listed_at) }}</span>
          </div>
          <div v-if="rep.group_note" class="tr__group-note">
            <a-tooltip :content="GROUP_NOTE_HELP" mini><span class="tr__group-note-label">{{ GROUP_NOTE_LABEL }}</span></a-tooltip>
            <span class="tr__group-note-text">{{ rep.group_note }}</span>
          </div>
        </div>
        <div class="tr__head-side">
          <div class="tr__computed">统计于 {{ timeText(rep.computed_at) }}（5 分钟更新）</div>
          <div class="tr__computed">买家请求不足 {{ rep.min_samples }} 次时隐藏成功率</div>
        </div>
        <SellerRecord class="tr__record" :record="rep.seller_record" :grade="rep.seller_grade" />
      </div>

      <!-- 五项概览（把下面各组已有的结论摆到最前面，不做综合打分） -->
      <div class="st-card tr__ov">
        <button v-for="o in overview" :key="o.key" type="button" class="tr__ov-item" :class="`is-${o.state}`" @click="jump(o.anchor)">
          <span class="tr__ov-label">{{ o.label }}</span>
          <span class="tr__ov-state"><i class="tr__ov-dot" />{{ OVERVIEW_STATE_TEXT[o.state] }}</span>
          <span class="tr__ov-text">{{ o.text }}</span>
        </button>
      </div>

      <!-- 基线 -->
      <div class="st-card tr__baseline">
        <div class="tr__bl-title">参照值</div>
        <template v-if="rep.baseline">
          <div class="tr__bl-sub">由 {{ rep.baseline.report_count }} 份上架 / 变更验真报告合并，最近更新 {{ timeText(rep.baseline.established_at) }}</div>
          <div class="tr__bl-items">
            <span v-for="b in baselineMetrics" :key="b.label" class="tr__bl-item"><i>{{ b.label }}</i>{{ b.value }}</span>
          </div>
        </template>
        <div v-else class="tr__bl-sub">暂无参照值（上架验真通过后生成）。</div>
      </div>

      <!-- 能力与承诺 -->
      <div v-if="rep.caps" id="tr-caps" class="st-card tr__caps">
        <div class="tr__bl-title">能力与承诺</div>
        <div class="tr__bl-sub">
          能力由平台验真实测核实（工具调用、图片输入、JSON 模式）。请求用到某项能力时：优先在核实支持的挂牌里选；该模型没有核实支持的挂牌时，才用未声明 / 待核实的挂牌；核实不支持的挂牌一律不选。上下文与最大输出是卖家承诺值，平台不单独实测，但路由时照此执行（装不下本次请求的挂牌不选）。
          <template v-if="rep.caps.capabilities.verified_at">最近核实 {{ timeText(rep.caps.capabilities.verified_at) }}。</template>
          <template v-else>尚未核实。</template>
        </div>
        <div class="tr__caps-row">
          <span v-for="r in capsRows" :key="r.key" class="tr__bl-item">
            <i>{{ r.label }}</i>
            <a-tag size="small" :color="capStateColor(r.state)">{{ capStateText(r.state) }}</a-tag>
            <span v-if="r.declared && r.state !== 'declared'" class="tr__rule">（卖家声明）</span>
          </span>
        </div>
        <div class="tr__bl-items">
          <span class="tr__bl-item"><i>承诺上下文</i>{{ rep.caps.promise.context_length ? formatTokenCount(rep.caps.promise.context_length) + ' token' : '未承诺' }}</span>
          <span class="tr__bl-item"><i>承诺最大输出</i>{{ rep.caps.promise.max_output ? formatTokenCount(rep.caps.promise.max_output) + ' token' : '未承诺' }}</span>
          <span class="tr__bl-item" :class="{ 'is-flag': rep.caps.promise.ttft_p50_ms.status === 'missed' }"><i>首字延迟 P50</i>{{ ttftPromiseText(rep.caps.promise.ttft_p50_ms, rep.caps.promise.ttft_source) }}</span>
        </div>
      </div>

      <!-- 偏差项与信息项 -->
      <div v-if="deviations.length || notes.length || corrections.length" class="st-card tr__devs">
        <div v-if="deviations.length" class="tr__dev-block">
          <div class="tr__dev-title is-flag"><IconExclamationCircle /> 偏差项 {{ deviations.length }} 项</div>
          <ul class="tr__ul">
            <li v-for="(d, i) in deviations" :key="'d' + i">
              <b>{{ GROUP_LABEL[d.group] ?? d.group }}</b> · {{ devLine(d) }}
              <div class="tr__rule">规则：{{ ruleText(d.rule) }}</div>
            </li>
          </ul>
        </div>
        <div v-if="notes.length" class="tr__dev-block">
          <div class="tr__dev-title"><IconInfoCircle /> 说明</div>
          <ul class="tr__ul is-note">
            <li v-for="(d, i) in notes" :key="'n' + i">{{ GROUP_LABEL[d.group] ?? d.group }} · {{ ruleText(d.rule).replace(/^信息：/, '') }}</li>
          </ul>
        </div>
        <div v-if="corrections.length" class="tr__dev-block">
          <div class="tr__dev-title"><IconInfoCircle /> 平台更正说明（卖家申诉成立）</div>
          <ul class="tr__ul is-note">
            <li v-for="c in corrections" :key="c.appeal_no">{{ GROUP_LABEL[c.target] ?? c.target }} · {{ c.note }}（{{ timeText(c.decided_at) }}，{{ c.appeal_no }}）</li>
          </ul>
        </div>
      </div>

      <!-- 买家自助验证（在售、不是自己的挂牌才有意义） -->
      <div v-if="rep.status === 'listed' && !rep.mine" class="st-card tr__check">
        <KeyCheckPanel :model="`${rep.model_code}@${rep.short_code}`" />
      </div>

      <!-- 四组指标 -->
      <div class="tr__grid">
        <div v-for="g in groups" :id="`tr-${g.key}`" :key="g.key" class="st-card tr__group">
          <div class="tr__g-head">
            <span class="tr__g-title">{{ g.title }}</span>
            <span class="tr__g-sub">{{ g.sub }}</span>
            <span v-if="flaggedIn(g.key)" class="tr__g-flag">偏差 {{ flaggedIn(g.key) }}</span>
          </div>
          <div class="tr__scroll">
            <table class="tr__table">
              <thead>
                <tr><th>指标</th><th>实测</th><th>参照值</th><th class="is-r">样本</th></tr>
              </thead>
              <tbody>
                <tr v-for="r in g.rows" :key="r.label" :class="{ 'is-flag': r.flagged, 'is-muted': r.muted }">
                  <td>{{ r.label }}</td>
                  <td>
                    <span class="tr__v">{{ r.value }}</span>
                    <span v-if="r.flagged" class="tr__flag">偏差</span>
                    <div v-if="r.rule" class="tr__rule">{{ r.rule }}</div>
                  </td>
                  <td class="tr__base">{{ r.baseline ?? EMPTY }}</td>
                  <td class="is-r tr__base">{{ r.sample ?? EMPTY }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-if="g.key === 'capacity'" class="tr__verdict">
            结论：<span :class="`is-${CAPACITY_VERDICT[rep.capacity.verdict]?.tone ?? 'info'}`">{{ CAPACITY_VERDICT[rep.capacity.verdict]?.label ?? rep.capacity.verdict }}</span>
          </div>
          <div v-for="c in correctionsOf(g.key)" :key="c.appeal_no" class="tr__corr">更正说明：{{ c.note }}</div>
        </div>
      </div>

      <!-- 最近验真记录 -->
      <div class="st-card">
        <div class="st-section-title">最近 10 次验真与抽检</div>
        <div v-if="!rep.authenticity.recent_checks?.length" class="tr__empty">暂无已完成的验真记录。</div>
        <div v-else class="tr__scroll">
          <table class="tr__table">
            <thead><tr><th>完成时间</th><th>类型</th><th>结论</th></tr></thead>
            <tbody>
              <tr v-for="(c, i) in rep.authenticity.recent_checks" :key="i">
                <td>{{ timeText(c.finished_at) }}</td>
                <td>{{ TRIGGER[c.trigger] ?? c.trigger }}</td>
                <td>{{ c.verdict ? VERDICT[c.verdict] ?? c.verdict : EMPTY }}<span v-if="c.approved" class="tr__base">（经人工复核放行）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <div class="tr__foot">
        模型身份检测只用于发现明显异常，不作为真伪结论；计算口径与标注规则见
        <router-link to="/trust/methodology">方法说明</router-link>。
        卖家对报告有异议可在卖家中心申诉<span v-if="rep.appeals.open_n">（目前有 {{ rep.appeals.open_n }} 条待处理）</span>，申诉成立的会在本页公示更正说明。
      </div>
    </template>
  </div>
</template>

<style scoped>
.tr__ov { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 0; padding: 0; overflow: hidden; }
.tr__ov-item { display: flex; flex-direction: column; gap: 4px; align-items: flex-start; padding: 14px 16px; background: none; border: none; border-left: 1px solid var(--st-table-line); text-align: left; cursor: pointer; font: inherit; color: inherit; min-width: 0; }
.tr__ov-item:first-child { border-left: none; }
.tr__ov-item:hover { background: var(--color-fill-1); }
.tr__ov-label { font-size: 12px; color: var(--st-text-3); }
.tr__ov-state { display: inline-flex; align-items: center; gap: 6px; font-size: 15px; font-weight: 600; color: var(--st-text-1); }
.tr__ov-dot { width: 8px; height: 8px; border-radius: 50%; background: var(--st-text-4); flex: none; }
.tr__ov-item.is-ok .tr__ov-dot { background: var(--st-success); }
.tr__ov-item.is-flag .tr__ov-dot { background: var(--st-danger); }
.tr__ov-item.is-flag .tr__ov-state { color: var(--st-danger); }
.tr__ov-item.is-pending .tr__ov-state { color: var(--st-text-3); font-weight: 500; }
.tr__ov-text { font-size: 12px; color: var(--st-text-2); line-height: 1.5; }
@media (max-width: 900px) {
  .tr__ov { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .tr__ov-item { border-left: none; border-top: 1px solid var(--st-table-line); }
  .tr__ov-item:nth-child(-n + 2) { border-top: none; }
  .tr__ov-item:nth-child(even) { border-left: 1px solid var(--st-table-line); }
}
.tr { max-width: 1120px; width: 100%; margin: 0 auto; box-sizing: border-box; min-width: 0; }
.tr__head { display: flex; flex-wrap: wrap; gap: 12px 24px; justify-content: space-between; }
.tr__record { flex: 1 0 100%; border-top: 1px solid var(--st-table-line); padding-top: 14px; }
.tr__head-main { min-width: 0; flex: 1 1 320px; display: flex; flex-direction: column; gap: 6px; }
.tr__name { font-size: 16px; font-weight: 600; word-break: break-all; }
.tr__tags { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
.tr__meta { display: flex; flex-wrap: wrap; gap: 4px 16px; font-size: 13px; color: var(--st-text-2); }
.tr__group-note { display: flex; gap: 8px; margin-top: 4px; font-size: 12px; color: var(--st-text-3); }
.tr__group-note-label { flex: none; cursor: help; text-decoration: underline dotted; }
.tr__group-note-text { color: var(--st-text-2); word-break: break-word; white-space: pre-wrap; }
.tr__meta a, .tr__foot a { color: var(--st-primary-fill); }
.tr__head-side { font-size: 12px; color: var(--st-text-3); display: flex; flex-direction: column; gap: 4px; }
.tr__baseline { border-left: 3px solid var(--st-primary-fill); }
.tr__bl-title { font-weight: 600; margin-bottom: 4px; }
.tr__bl-sub { font-size: 13px; color: var(--st-text-2); }
.tr__bl-items { display: flex; flex-wrap: wrap; gap: 6px 16px; margin-top: 8px; font-size: 13px; }
.tr__bl-item i { font-style: normal; color: var(--st-text-3); margin-right: 4px; }
.tr__devs { display: flex; flex-direction: column; gap: 12px; }
.tr__dev-title { font-weight: 600; display: flex; align-items: center; gap: 6px; margin-bottom: 4px; }
.tr__dev-title.is-flag { color: var(--st-warning); }
.tr__ul { margin: 0; padding-left: 20px; font-size: 13px; line-height: 22px; display: flex; flex-direction: column; gap: 4px; }
.tr__ul.is-note { color: var(--st-text-2); }
.tr__rule { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.tr__grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.tr__group { min-width: 0; margin: 0; }
.tr__g-head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 10px; margin-bottom: 8px; }
.tr__g-title { font-size: 15px; font-weight: 600; }
.tr__g-sub { font-size: 12px; color: var(--st-text-3); }
.tr__g-flag { margin-left: auto; font-size: 12px; color: var(--st-warning); }
.tr__scroll { overflow-x: auto; -webkit-overflow-scrolling: touch; }
.tr__table { width: 100%; min-width: 420px; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.tr__table th, .tr__table td { border-bottom: 1px solid var(--st-table-line); padding: 6px 8px; text-align: left; vertical-align: top; }
.tr__table th { color: var(--st-text-3); font-weight: 500; white-space: nowrap; }
.tr__table .is-r { text-align: right; white-space: nowrap; }
.tr__table tr.is-flag td { background: var(--st-warning-light); }
.tr__table tr.is-muted .tr__v { color: var(--st-text-3); }
.tr__flag { margin-left: 6px; font-size: 11px; color: var(--st-warning); border: 1px solid var(--st-warning); border-radius: 3px; padding: 0 4px; }
.tr__base { color: var(--st-text-3); }
.tr__verdict { margin-top: 8px; font-size: 13px; }
.tr__verdict .is-success { color: var(--st-success); }
.tr__verdict .is-warning { color: var(--st-warning); }
.tr__verdict .is-info { color: var(--st-text-2); }
.tr__corr { margin-top: 8px; font-size: 12px; color: var(--st-text-2); background: var(--st-info-light); padding: 6px 8px; border-radius: 4px; }
.tr__empty { font-size: 13px; color: var(--st-text-3); }
.tr__foot { font-size: 12px; color: var(--st-text-3); line-height: 20px; margin-top: 4px; }
@media (max-width: 900px) {
  .tr__grid { grid-template-columns: minmax(0, 1fr); }
}
.tr__caps { margin-top: 12px; }
.tr__caps-row { display: flex; flex-wrap: wrap; gap: 8px 16px; margin: 8px 0; }
.tr__bl-item.is-flag { color: rgb(var(--danger-6)); }
.tr__check { padding: 14px 16px; margin-bottom: 16px; }
</style>
