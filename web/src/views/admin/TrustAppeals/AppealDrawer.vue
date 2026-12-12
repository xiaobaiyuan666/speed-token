<script setup lang="ts">
/**
 * 申诉详情抽屉。五块：申诉内容与证据、被申诉的指标、近 30 天原始数据与抽检记录、该卖家其他申诉、处理时间线。
 * 申诉提交即由系统受理；处理中的申诉在这里「出结论」（结论 + 理由；更正时标注说明、剔除时段、剔除指标、立即重算），一次生效。
 * 历史记录中的「待受理」「待复核」已由迁移转为处理中。
 */
import EmptyState from '@/components/EmptyState.vue'
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import CopyText from '@/components/CopyText.vue'
import GradeTag from '@/components/GradeTag.vue'
import { concludeAppeal, getAdminAppeal, type AdminAppealDetail, type ConcludeAppealReq } from '@/api/admin/trust'
import type { AppealDecision, AppealProposal, TrustMetric } from '@/api/trust'
import AutoTag from '@/components/AutoTag.vue'
import { formatNumber, formatTime } from '@/utils/format'
import {
  APPEAL_DECISION,
  APPEAL_EVENT,
  APPEAL_PERIOD_DEFAULT,
  APPEAL_TARGET_LABEL,
  CRITERION_LABEL,
  GROUP_LABEL,
  PERIOD_CRITERIA,
  deviationText,
  gradeLabel,
  metricLabel,
  metricText,
  successPct,
  unitValue,
} from '@/utils/trust'
import FileLink from '../admin2/FileLink.vue'
import { toastErr } from '../admin2/helpers'
import { TRIGGER_LABEL, VERDICT_LABEL } from '../Reviews/helpers'
import CriteriaTable from '../SellerGrades/CriteriaTable.vue'
import { ADMIN_APPEAL_STATUS, TARGET_GROUP } from './labels'

const props = defineProps<{ visible: boolean; appealId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: []; open: [string] }>()

const d = ref<AdminAppealDetail | null>(null)
const loading = ref(false)
const loadError = ref(false)

async function load() {
  if (!props.appealId) return
  loading.value = true
  try {
    d.value = await getAdminAppeal(props.appealId)
    resetForm()
    loadError.value = false
  } catch {
    d.value = null
    loadError.value = true
  } finally {
    loading.value = false
  }
}
watch(
  () => [props.visible, props.appealId],
  () => {
    if (props.visible && props.appealId) load()
  },
  { immediate: true },
)

const a = computed(() => d.value?.appeal ?? null)
const group = computed(() => (a.value ? TARGET_GROUP[a.value.target] : undefined))
/** 报告里这一组的指标（形如 TrustMetric 的字段） */
const groupMetrics = computed(() => {
  const g = group.value
  const rep = d.value?.report as unknown as Record<string, unknown> | null
  if (!g || !rep || !rep[g] || typeof rep[g] !== 'object') return [] as { key: string; m: TrustMetric }[]
  return Object.entries(rep[g] as Record<string, unknown>)
    .filter(([, v]) => v && typeof v === 'object' && 'sample_n' in (v as object) && 'unit' in (v as object))
    .map(([key, v]) => ({ key, m: v as TrustMetric }))
})
const groupDeviations = computed(() => (d.value?.report?.deviations ?? []).filter((x) => x.group === group.value))

/* ---------- 操作 ---------- */
const busy = ref(false)
const form = reactive<{ decision: AppealDecision; reason: string; publicNote: string; range: string[]; criteria: string[]; recompute: boolean }>({
  decision: 'maintain',
  reason: '',
  publicNote: '',
  range: [],
  criteria: [],
  recompute: true,
})
const note = ref('')
function resetForm() {
  // 没有人工填过时，用系统预填的草案
  fillForm(a.value?.proposal ?? a.value?.system_draft?.proposal ?? null)
  note.value = ''
}
/** 采用系统草案：只是填进表单，仍要确认提交 */
function useDraft() {
  if (a.value?.system_draft) fillForm(a.value.system_draft.proposal)
}
function fillForm(p: AppealProposal | null) {
  Object.assign(form, {
    decision: p?.decision ?? 'maintain',
    reason: p?.reason ?? '',
    publicNote: p?.public_note ?? '',
    range: p?.exclude_from && p?.exclude_to ? [dayjs(p.exclude_from).format('YYYY-MM-DD HH:mm'), dayjs(p.exclude_to).format('YYYY-MM-DD HH:mm')] : [],
    criteria: p?.exclude_criteria?.length ? [...p.exclude_criteria] : [...(APPEAL_PERIOD_DEFAULT[a.value?.target ?? ''] ?? [])],
    recompute: p ? p.recompute : true,
  })
}
const FAULT_KIND: Record<string, string> = { egress: '平台出口网络故障', engine_sync: '平台服务同步故障', probe_budget: '平台检测暂停', reconcile: '平台对账延迟' }
const periodAllowed = computed(() => !!a.value && (a.value.target === 'grade' || (APPEAL_PERIOD_DEFAULT[a.value.target] ?? []).length > 0))
const criteriaOpts = computed(() => {
  if (!a.value) return []
  const keys = a.value.target === 'grade' ? [...PERIOD_CRITERIA] : APPEAL_PERIOD_DEFAULT[a.value.target] ?? []
  return keys.map((k) => ({ value: k, label: CRITERION_LABEL[k] ?? k }))
})
const disabledDate = (cur: Date) => dayjs(cur).isAfter(dayjs()) || dayjs(cur).isBefore(dayjs().subtract(30, 'day').startOf('day'))

async function run(fn: () => Promise<unknown>, ok: string) {
  busy.value = true
  try {
    await fn()
    Message.success(ok)
    emit('changed')
    await load()
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = false
  }
}
function doConclude() {
  if (!a.value) return
  const reason = form.reason.trim()
  if (reason.length < 5) return Message.warning('结论理由至少 5 个字')
  const body: ConcludeAppealReq = { decision: form.decision, reason, recompute: false }
  if (note.value.trim()) body.note = note.value.trim()
  if (form.decision === 'correct') {
    const pub = form.publicNote.trim()
    if (pub.length < 5) return Message.warning('更正时须填写说明（至少 5 个字）')
    body.public_note = pub
    body.recompute = form.recompute
    if (form.range.length === 2 && form.range[0] && form.range[1]) {
      const f = dayjs(form.range[0])
      const to = dayjs(form.range[1])
      if (to.diff(f, 'hour', true) > 168) return Message.warning('剔除时段最长 7 天')
      body.exclude_from = f.toISOString()
      body.exclude_to = to.toISOString()
      body.exclude_criteria = [...form.criteria]
      if (a.value.target === 'grade' && !form.criteria.length) return Message.warning('等级类申诉设置剔除时段时须选择剔除指标')
    }
  }
  const id = a.value.id
  Modal.confirm({
    title: `确认结论：${APPEAL_DECISION[form.decision].label}`,
    content: '确认后结论立即生效并通知卖家。',
    onOk: () => run(() => concludeAppeal(id, body), '结论已生效'),
  })
}

const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')
function evText(e: { action: string; data?: Record<string, unknown> | null }) {
  const base = APPEAL_EVENT[e.action] ?? e.action
  const dec = typeof e.data?.decision === 'string' ? APPEAL_DECISION[e.data.decision]?.label : ''
  if (e.action === 'propose' && dec) return `${base}：${dec}`
  if (e.action === 'conclude' && dec) return `${base}：${dec}`
  if (e.action === 'recompute' && typeof e.data?.grade === 'string') return `${base}：生效等级「${gradeLabel(e.data.grade)}」`
  return base
}
const critNames = (list: string[] | null | undefined, target?: string) =>
  (list?.length ? list : APPEAL_PERIOD_DEFAULT[target ?? ''] ?? []).map((k) => CRITERION_LABEL[k] ?? k).join('、')
const periodText = (f?: string | null, to?: string | null) => (f && to ? `${t(f)} ～ ${t(to)}` : '')
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(960px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <span v-if="a">申诉 {{ a.appeal_no }}</span>
      <span v-else>申诉</span>
    </template>
    <a-spin :loading="loading" class="ad-spin">
      <template v-if="d && a">
        <!-- 1 申诉内容 -->
        <div class="ad-head">
          <span :class="`ad-st is-${ADMIN_APPEAL_STATUS[a.status]?.tone ?? 'info'}`">{{ ADMIN_APPEAL_STATUS[a.status]?.label ?? a.status }}</span>
          <a-tag v-if="a.overdue" size="small" class="st-tag st-tag--red">超期</a-tag>
          <a-tag v-else-if="a.due_soon" size="small" class="st-tag st-tag--orange">即将超时</a-tag>
          <span>对象：{{ APPEAL_TARGET_LABEL[a.target] ?? a.target }}</span>
          <a v-if="a.short_code" :href="`/trust/${a.short_code}`" target="_blank" rel="noopener" class="ad-code">{{ a.short_code }} 公开报告</a>
          <span class="ad-muted">卖家 {{ a.seller_name || a.seller_id }}</span><CopyText v-if="a.seller_id" :text="a.seller_id" />
        </div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="small" bordered class="ad-block">
          <a-descriptions-item label="提交时间">{{ t(a.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="处理期限">{{ t(a.reply_deadline) }}（5 个工作日）</a-descriptions-item>
          <a-descriptions-item label="卖家说明" :span="2"><div class="ad-pre">{{ a.statement }}</div></a-descriptions-item>
          <a-descriptions-item label="证据文件" :span="2">
            <FileLink :file-keys="a.evidence_keys" text="证据" />
          </a-descriptions-item>
        </a-descriptions>

        <!-- 结论（已结） -->
        <a-alert v-if="a.decided_at" :type="a.status === 'corrected' ? 'success' : 'info'" class="ad-block">
          <div>结论：{{ ADMIN_APPEAL_STATUS[a.status]?.label }}（{{ t(a.decided_at) }}，{{ a.reviewer_name || '系统' }}）</div>
          <div>理由：{{ a.decision_basis }}</div>
          <div v-if="a.public_note">{{ a.short_code ? '公示的更正说明' : '标注说明' }}：{{ a.public_note }}</div>
          <div v-if="a.exclude_from">剔除时段：{{ periodText(a.exclude_from, a.exclude_to) }}（{{ critNames(a.exclude_criteria) }}）</div>
          <div v-if="a.exclude_until">{{ t(a.exclude_until) }} 之前的数据不计入等级</div>
          <div v-if="a.recomputed_at">已于 {{ t(a.recomputed_at) }} 重算该卖家等级</div>
          <div v-if="a.review_note">内部备注：{{ a.review_note }}</div>
        </a-alert>

        <!-- 2 被申诉的指标 -->
        <div class="ad-sec">被申诉的指标</div>
        <template v-if="a.target !== 'grade' && a.target !== 'dispute'">
          <div v-if="!d.report" class="ad-muted">该挂牌已不在售或暂停，没有当前报告。</div>
          <template v-else>
            <div class="ad-muted">该挂牌当前可信报告「{{ GROUP_LABEL[group ?? ''] ?? group }}」组（{{ t(d.report.computed_at) }}）</div>
            <a-table :data="groupMetrics" row-key="key" :pagination="false" size="small" class="ad-block" :scroll="{ x: 560 }">
              <template #columns>
                <a-table-column title="指标"><template #cell="{ record }">{{ metricLabel(group ?? '', record.key) }}</template></a-table-column>
                <a-table-column title="当前" align="right"><template #cell="{ record }">{{ metricText(record.m) }}</template></a-table-column>
                <a-table-column title="样本" align="right"><template #cell="{ record }">{{ formatNumber(record.m.sample_n) }}</template></a-table-column>
                <a-table-column title="参考值 / 异常阈值" align="right"><template #cell="{ record }">{{ record.m.baseline !== null && record.m.baseline !== undefined ? unitValue(record.m.baseline, record.m.unit) : '—' }}</template></a-table-column>
                <a-table-column title="异常标记"><template #cell="{ record }"><span :class="{ 'ad-bad': record.m.flagged }">{{ record.m.flagged ? '已标记' : '—' }}</span></template></a-table-column>
              </template>
            </a-table>
            <ul v-if="groupDeviations.length" class="ad-list">
              <li v-for="(x, i) in groupDeviations" :key="i" class="ad-bad">{{ deviationText(x) }}</li>
            </ul>
          </template>
        </template>
        <template v-if="d.grade && (a.target === 'grade' || a.target === 'dispute' || ['authenticity', 'metering', 'stability'].includes(a.target))">
          <div class="ad-muted ad-gline">
            卖家当前等级 <GradeTag :badge="{ grade: d.grade.grade, is_new: d.grade.is_new, computed_at: d.grade.computed_at, manual: !!d.grade.override }" :tip="false" />
            （{{ d.grade.grade_day }}；公式结果 {{ gradeLabel(d.grade.formula_grade ?? d.grade.grade) }}）
          </div>
          <CriteriaTable :criteria="d.grade.criteria" />
        </template>

        <!-- 3 原始数据 -->
        <div class="ad-sec">近 30 天原始数据（{{ a.short_code ? `挂牌 ${a.short_code}` : '该卖家全部挂牌' }}）</div>
        <a-table :data="d.daily.slice().reverse()" row-key="day" :pagination="{ pageSize: 10, simple: true }" size="small" :scroll="{ x: 720 }">
          <template #columns>
            <a-table-column title="日期" data-index="day" :width="100" />
            <a-table-column title="请求" align="right"><template #cell="{ record }">{{ formatNumber(record.requests) }}</template></a-table-column>
            <a-table-column title="成功" align="right"><template #cell="{ record }">{{ formatNumber(record.success) }}</template></a-table-column>
            <a-table-column title="限流次数" align="right"><template #cell="{ record }">{{ formatNumber(record.err_429) }}</template></a-table-column>
            <a-table-column title="成功率" align="right"><template #cell="{ record }">{{ successPct(record.success_rate_ppm) }}</template></a-table-column>
            <a-table-column title="计量核对 / 一致" align="right"><template #cell="{ record }">{{ formatNumber(record.meter_judged) }} / {{ formatNumber(record.meter_consistent) }}</template></a-table-column>
            <a-table-column title="抽检 / 通过" align="right"><template #cell="{ record }">{{ record.checks }} / {{ record.checks_passed }}</template></a-table-column>
          </template>
        </a-table>
        <div v-if="d.checks.length" class="ad-sub">验真与抽检记录</div>
        <ul v-if="d.checks.length" class="ad-list">
          <li v-for="c in d.checks.slice(0, 20)" :key="c.report_id">
            {{ t(c.finished_at) }} · {{ TRIGGER_LABEL[c.trigger] ?? c.trigger }} · {{ c.short_code }} ·
            <span :class="{ 'ad-bad': c.verdict === 'fail' }">{{ (c.verdict && VERDICT_LABEL[c.verdict]?.label) || c.verdict || '—' }}{{ c.approved ? '（人工放行）' : '' }}</span>
          </li>
        </ul>

        <!-- 4 其他申诉 -->
        <template v-if="d.others.length">
          <div class="ad-sec">该卖家的其他申诉</div>
          <ul class="ad-list">
            <li v-for="o in d.others" :key="o.id">
              <a-link @click="emit('open', o.id)">{{ o.appeal_no }}</a-link>
              · {{ APPEAL_TARGET_LABEL[o.target] ?? o.target }}{{ o.short_code ? ` ${o.short_code}` : '' }} · {{ ADMIN_APPEAL_STATUS[o.status]?.label ?? o.status }}
              <span class="ad-muted">{{ o.decided_at ? `结论 ${t(o.decided_at)}` : `提交 ${t(o.created_at)}` }}</span>
            </li>
          </ul>
        </template>

        <!-- 5 时间线 -->
        <div class="ad-sec">处理时间线</div>
        <a-timeline class="ad-block">
          <a-timeline-item v-for="(e, i) in a.events ?? []" :key="i" :label="t(e.at)">
            <div>{{ evText(e) }} <span class="ad-muted">{{ e.actor }}</span></div>
            <div v-if="e.note" class="ad-muted ad-pre">{{ e.note }}</div>
            <div v-if="e.action === 'propose' && e.data?.public_note" class="ad-muted">标注说明：{{ e.data.public_note }}</div>
            <div v-if="e.data?.exclude_from" class="ad-muted">剔除时段：{{ periodText(e.data.exclude_from as string, e.data.exclude_to as string) }}</div>
          </a-timeline-item>
        </a-timeline>

        <!-- 操作 -->
        <div v-if="a.status === 'processing'" class="ad-act ad-act--col">
          <div class="ad-sec">出结论</div>
          <a-alert v-if="a.repeat" type="warning">该卖家 7 天内申诉已超过 3 条，请留意是否反复申诉。</a-alert>
          <div v-if="a.system_draft" class="ad-draft">
            <div class="ad-draft-h">
              <AutoTag text="系统草案" label="申诉提交即受理并预填结论草案" />
              <span>建议：{{ APPEAL_DECISION[a.system_draft.proposal.decision]?.label }}</span>
              <a-button size="mini" @click="useDraft">采用草案</a-button>
            </div>
            <div class="ad-muted">{{ a.system_draft.proposal.reason }}</div>
            <ul v-if="a.system_draft.faults?.length" class="ad-faults">
              <li v-for="(f, i) in a.system_draft.faults" :key="i">
                {{ FAULT_KIND[f.kind] ?? f.kind }}：{{ periodText(f.from, f.to) }}（{{ f.count }} 条，影响{{ CRITERION_LABEL[f.criterion] ?? f.criterion }}）
              </li>
            </ul>
            <div class="ad-muted">系统草案仅供参考，请核对证据后确认。</div>
          </div>
          <a-form :model="form" layout="vertical">
            <a-form-item label="结论" required>
              <a-radio-group v-model="form.decision" direction="vertical">
                <a-radio v-for="(v, k) in APPEAL_DECISION" :key="k" :value="k">
                  {{ v.label }} <span class="ad-muted">— {{ v.help }}</span>
                </a-radio>
              </a-radio-group>
            </a-form-item>
            <a-form-item label="结论理由" extra="卖家可见" required>
              <a-textarea v-model="form.reason" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" />
            </a-form-item>
            <template v-if="form.decision === 'correct'">
              <a-form-item :label="a.short_code ? '公示说明' : '标注说明'" :extra="a.short_code ? '在公开报告页公示 90 天，请勿包含交易双方身份' : '仅卖家可见'" required>
                <a-textarea v-model="form.publicNote" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }" />
              </a-form-item>
              <template v-if="periodAllowed">
                <a-form-item label="剔除时段" extra="选填，限近 30 天，最长 7 天">
                  <a-range-picker v-model="form.range" show-time format="YYYY-MM-DD HH:mm" :disabled-date="disabledDate" style="width: 100%; max-width: 420px" />
                </a-form-item>
                <a-form-item v-if="form.range.length === 2" label="剔除指标" :extra="a.target === 'grade' ? '剔除该卖家全部挂牌在该时段的数据' : '仅剔除该挂牌在该时段的数据'">
                  <a-checkbox-group v-model="form.criteria" :options="criteriaOpts" />
                </a-form-item>
              </template>
              <div v-else class="ad-muted">该类申诉不涉及等级计算</div>
              <a-form-item>
                <a-checkbox v-model="form.recompute">结论生效后立即更新卖家等级</a-checkbox>
              </a-form-item>
            </template>
          </a-form>
          <a-textarea v-model="note" placeholder="内部备注（选填，卖家不可见）" :max-length="1000" :auto-size="{ minRows: 2, maxRows: 4 }" />
          <div><a-button type="primary" :loading="busy" @click="doConclude">确认结论</a-button></div>
        </div>
      </template>
      <EmptyState v-if="!d && loadError && !loading" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState>
    </a-spin>
  </a-drawer>
</template>

<style scoped>
.ad-draft { border: 1px dashed var(--st-border); border-radius: 6px; padding: 8px 12px; margin-bottom: 12px; font-size: 13px; }
.ad-draft-h { display: flex; align-items: center; gap: 8px; margin-bottom: 4px; flex-wrap: wrap; }
.ad-faults { margin: 4px 0; padding-left: 18px; font-size: 12px; }
.ad-spin { display: block; min-height: 200px; }
.ad-head { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; margin-bottom: 12px; font-size: 13px; }
.ad-st { font-weight: 600; }
.ad-st.is-warning { color: var(--st-warning); }
.ad-st.is-success { color: var(--st-success); }
.ad-st.is-danger { color: var(--st-danger); }
.ad-st.is-info { color: var(--st-text-2); }
.ad-code { font-family: var(--st-mono); font-size: 12px; color: var(--st-primary); }
.ad-block { margin-bottom: 12px; }
.ad-sec { font-weight: 600; margin: 16px 0 8px; font-size: 14px; }
.ad-sub { font-size: 13px; color: var(--st-text-2); margin: 10px 0 4px; }
.ad-muted { font-size: 12px; color: var(--st-text-3); }
.ad-gline { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; margin-bottom: 6px; }
.ad-pre { white-space: pre-wrap; word-break: break-word; }
.ad-bad { color: var(--st-danger); }
.ad-list { margin: 0 0 12px; padding-left: 18px; font-size: 13px; line-height: 22px; }
.ad-act { display: flex; gap: 8px; align-items: center; margin-top: 16px; padding-top: 12px; border-top: 1px solid var(--st-table-line); }
.ad-act--col { flex-direction: column; align-items: stretch; }
</style>
