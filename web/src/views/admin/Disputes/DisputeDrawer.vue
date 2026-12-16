<script setup lang="ts">
/**
 * 争议详情与裁决抽屉。平台不存正文，证据以元数据为主。
 * 裁决：必须勾选至少一项证据才能退款，没有证据项时只能驳回；必填理由。待裁决超期只标红，不自动判。
 * 初筛（待初筛）：元数据正常且买家没有材料的直接驳回（不通知卖家）；能直接证明误计费的全额退款；其余通知卖家回应。
 * 超管处理复核申请：每笔争议只复核一次。财务只读。
 * 顶部「系统判断」（初筛结果，一键采纳预填裁决）；「证据卡」（元数据对比、同时段巡检与复测、建议结论与金额）；
 * 卖家同意退款；系统自动退款被卖家申请复核时，超管可选「平台赔付卖家」。
 * 双方材料显示文件名与大小（后台预览）；「处理时间线」按后端 dispute_events 排，含只给管理端的初筛转人工原因、加跑抽检、超期升级与处理人。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { appealDecideDispute, decideDispute, getAdminDispute, type AdminDispute, type EvidenceRef } from '@/api/admin/disputes'
import { useAdminSessionStore } from '@/stores/admin-session'
import { adminCallLink, adminEntriesLink } from '@/utils/trade-links'
import { formatTime, formatNumber, microToYuanTrim, formatMoneyTrim } from '@/utils/format'
import { DISPUTE_REASON, EVIDENCE_REF, fourEyesText, meterStateLabel, toastErr, up, yuanInputToMicros } from '../admin2/helpers'
import FileLink from '../admin2/FileLink.vue'
import { successPct } from '@/utils/trust'
import { awaitingBuyer, buildTimeline, disputeProgress, formatSize, type Dot, type DisputeMaterial } from '@/utils/dispute-timeline'
import { useDisputeClock } from '@/composables/dispute-clock'

const props = defineProps<{
  visible: boolean
  disputeId: string | null
  gradeSource?: { sellerId: string; status: AdminDispute['status']; impact: string }
}>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [AdminDispute] }>()

const session = useAdminSessionStore()
const canDecide = computed(() => !props.gradeSource && session.hasRole(['ops']))
const isSuper = computed(() => !props.gradeSource && session.role === 'super')

const d = ref<AdminDispute | null>(null)
const loading = ref(false)

const DOT_VAR: Record<Dot, string> = { green: '--st-success', orange: '--st-warning', gray: '--st-text-4', red: '--st-danger', blue: '--st-primary' }
const now = useDisputeClock()
const progress = computed(() => d.value && disputeProgress(d.value, 'admin', now.value))
const timeline = computed(() => (d.value ? buildTimeline(d.value, 'admin', { now: new Date(now.value), reasonLabel: DISPUTE_REASON, refLabel: EVIDENCE_REF, fmtTime: (t) => formatTime(t) }) : []))
/** 材料：后端给了 buyer_materials / seller_materials 用它们（文件名、大小）；旧接口只有对象键时退回 FileLink */
const buyerMaterials = computed<DisputeMaterial[] | null>(() => d.value?.buyer_materials ?? null)
const sellerMaterials = computed<DisputeMaterial[] | null>(() => d.value?.seller_materials ?? null)

const refundable = computed(() => (d.value?.items ?? []).reduce((s, it) => s + (it.amount_micros - it.refunded_micros), 0))
const evidenceItems = computed(() => d.value?.platform_evidence?.items ?? [])
const decidable = computed(() => d.value?.status === 'open' || d.value?.status === 'arbitrating')
const appealPending = computed(() => !!d.value && (!!d.value.buyer_appeal || !!d.value.seller_appeal) && !d.value.appeal_decided_at)

type Decision = 'forward' | 'reject' | 'partial_refund' | 'full_refund'
const decisionOpts = computed<{ value: Decision; label: string }[]>(() =>
  d.value?.status === 'open'
    ? [
        { value: 'forward', label: '通知卖家回应' },
        { value: 'reject', label: '驳回' },
        { value: 'full_refund', label: '全额退款' },
      ]
    : [
        { value: 'reject', label: '驳回' },
        { value: 'partial_refund', label: '部分退款' },
        { value: 'full_refund', label: '全额退款' },
      ],
)
const form = reactive({ decision: 'reject' as Decision, refs: [] as EvidenceRef[], amount: '', basis: '' })
const errors = reactive<Record<string, string>>({})
const submitting = ref(false)

const appeal = reactive({ decision: 'maintain' as 'maintain' | 'partial_refund' | 'full_refund' | 'compensate_seller', refs: [] as EvidenceRef[], amount: '', conclusion: '' })
const appealErrors = reactive<Record<string, string>>({})
const appealing = ref(false)

function resetForms() {
  Object.assign(form, { decision: 'reject', refs: [], amount: '', basis: '' })
  Object.assign(appeal, { decision: 'maintain', refs: [], amount: '', conclusion: '' })
  Object.keys(errors).forEach((k) => delete errors[k])
  Object.keys(appealErrors).forEach((k) => delete appealErrors[k])
}
watch(
  () => d.value?.status,
  (s) => {
    form.decision = s === 'open' ? 'forward' : 'reject'
  },
)

/* ---- 系统判断与证据卡 ---- */
const ANOMALY: Record<string, string> = {
  status_error: '状态码 ≥ 400 却计费',
  client_disconnected: '客户端断开',
  stream_interrupted: '流式中断',
  output_blocked: '输出检查中止',
  response_error: '响应异常',
  duplicate: '重复计费',
  token_mismatch: '计费 token 超出平台计数',
  token_mismatch_estimate: '计费与估算不符',
}
const SUGGEST: Record<string, string> = { full_refund: '全额退款', partial_refund: '部分退款', reject: '驳回', forward: '转卖家回应', review: '需复测' }
const ACTION: Record<string, string> = {
  auto_refund: '系统已自动全额退款',
  auto_reject: '系统已自动驳回',
  forward: '系统已转卖家回应',
  arbitrate: '系统已转平台裁决', // 平台自营卖家：不转卖家回应，直接待裁决
  manual: '人工处理',
}
const suggestion = computed(() => d.value?.evidence_card ?? d.value?.auto_triage ?? null)
// 系统自动退款（初筛小额误计费、卖家未回应按调用记录退款）被卖家申请复核的，可选平台赔付卖家
const canAutoRefundComp = computed(
  () => ['dispute.auto_refund', 'dispute.no_reply_default'].includes(d.value?.auto_rule ?? '') && !!d.value?.seller_appeal && !d.value?.seller_compensation_micros,
)
const offerWaiting = computed(() => awaitingBuyer(d.value))
/** 一键采纳：把系统建议填进裁决表单（运营核对后提交） */
function adopt() {
  const sg = suggestion.value
  if (!sg || !d.value) return
  const allowed = decisionOpts.value.map((o) => o.value)
  let dec = sg.suggest as Decision
  if (dec === 'partial_refund' && !allowed.includes('partial_refund')) dec = 'forward'
  if (!allowed.includes(dec)) {
    Message.info('该建议需复测后裁决')
    return
  }
  form.decision = dec
  form.refs = [...(sg.suggest_refs ?? [])] as EvidenceRef[]
  form.amount = dec === 'partial_refund' ? microToYuanTrim(sg.suggest_amount_micros, false) : ''
  form.basis = sg.suggest_basis
  Message.success('已按系统建议预填，核对后提交')
}
const verdictText = (v: string | null) => (v === 'pass' ? '通过' : v === 'fail' ? '未通过' : v === 'gray' ? '存疑' : '—')

const refsText = (refs: string[] | null) => (refs ?? []).map((r) => EVIDENCE_REF[r] ?? r).join('、') || '—'
const isRefund = computed(() => form.decision === 'partial_refund' || form.decision === 'full_refund')

function submitDecide() {
  const cur = d.value
  if (!cur) return
  Object.keys(errors).forEach((k) => delete errors[k])
  if (!form.basis.trim()) errors.basis = '请填写裁决理由'
  if (isRefund.value && !form.refs.length) errors.refs = '退款裁决必须勾选至少一项证据；没有证据只能驳回'
  let amount: number | undefined
  if (form.decision === 'partial_refund') {
    const m = yuanInputToMicros(form.amount)
    if (m === null || m <= 0) errors.amount = '请填写部分退款金额（元）'
    else if (m >= refundable.value) errors.amount = '部分退款金额必须小于可退金额，全额退款请选「全额退款」'
    else amount = m
  }
  if (Object.keys(errors).length) return
  const label = decisionOpts.value.find((o) => o.value === form.decision)?.label ?? ''
  Modal.confirm({
    title: `确认裁决：${label}`,
    content:
      form.decision === 'forward'
        ? '将通知卖家在期限内回应。'
        : isRefund.value
          ? `退款 ${formatMoneyTrim(form.decision === 'full_refund' ? refundable.value : amount)} 将退回买家原支付来源，并生成对应冲正。买卖双方都能看到裁决理由。`
          : fourEyesText('驳回后买卖双方都能看到裁决理由；任一方可在期限内申请超管复核一次。', '驳回后买卖双方都能看到裁决理由；任一方可在期限内申请复核一次。'),
    okText: '确认裁决',
    onBeforeOk: async () => {
      submitting.value = true
      try {
        const r = await decideDispute(cur.id, { decision: form.decision, basis: form.basis.trim(), evidence_refs: form.refs, refund_amount_micros: amount }, { silent: true })
        Message.success('已裁决')
        d.value = r
        emit('changed', r)
        return true
      } catch (e) {
        toastErr(e)
        return false
      } finally {
        submitting.value = false
      }
    },
  })
}

function submitAppeal() {
  const cur = d.value
  if (!cur) return
  Object.keys(appealErrors).forEach((k) => delete appealErrors[k])
  if (!appeal.conclusion.trim()) appealErrors.conclusion = '请填写复核结论'
  const refund = appeal.decision === 'partial_refund' || appeal.decision === 'full_refund'
  if (refund && !appeal.refs.length && !(cur.evidence_refs ?? []).length) appealErrors.refs = '改为退款必须勾选至少一项证据'
  let amount: number | undefined
  if (appeal.decision === 'partial_refund') {
    const m = yuanInputToMicros(appeal.amount)
    if (m === null || m <= 0) appealErrors.amount = '请填写本次追加退款金额（元）'
    else amount = m
  }
  if (Object.keys(appealErrors).length) return
  Modal.confirm({
    title: '确认复核结论',
    content: '每笔争议只复核一次，提交后不可更改。',
    okText: '确认',
    onBeforeOk: async () => {
      appealing.value = true
      try {
        const r = await appealDecideDispute(
          cur.id,
          { conclusion: appeal.conclusion.trim(), decision: appeal.decision, refund_amount_micros: amount, evidence_refs: appeal.refs.length ? appeal.refs : undefined },
          { silent: true },
        )
        Message.success('复核已完成')
        d.value = r
        emit('changed', r)
        return true
      } catch (e) {
        toastErr(e)
        return false
      } finally {
        appealing.value = false
      }
    },
  })
}
watch(
  () => [props.visible, props.disputeId, props.gradeSource?.sellerId],
  async (_, __, cleanup) => {
    if (!props.visible || !props.disputeId) return
    const request = new AbortController()
    cleanup(() => request.abort())
    d.value = null
    loading.value = true
    resetForms()
    try {
      const result = await getAdminDispute(props.disputeId, { signal: request.signal })
      if (request.signal.aborted || result.id !== props.disputeId) return
      if (!props.gradeSource || props.gradeSource.sellerId === result.seller_id) d.value = result
    } catch {
      if (!request.signal.aborted) d.value = null
    } finally {
      if (!request.signal.aborted) loading.value = false
    }
  },
  { immediate: true },
)
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="dd-title">
        <a-link v-if="gradeSource" @click="emit('update:visible', false)">返回评级</a-link>
        争议 <span v-if="d" class="st-num">{{ d.dispute_no }}</span>
        <a-tag v-if="progress?.badge" size="small" class="st-tag st-tag--orange">{{ progress.badge }}</a-tag>
        <StatusTag v-else-if="d" kind="dispute" :value="up(d.status)" />
        <a-tag v-if="progress?.overdue" size="small" class="st-tag st-tag--red">待裁决超期</a-tag>
      </div>
    </template>
    <a-spin :loading="loading" class="dd-spin">
      <template v-if="d">
        <a-alert v-if="gradeSource && gradeSource.status !== d.status" type="warning" class="dd-alert">
          结案结果已有变化，请重新打开卖家等级查看最新评定。
        </a-alert>
        <div v-else-if="gradeSource" class="dd-sub dd-alert">实时评定 · {{ gradeSource.impact }}</div>
        <div v-else class="dd-sub dd-alert">证据以调用记录为准（不含请求与响应内容）</div>
        <div v-if="!gradeSource && progress?.deadline" class="dd-alert">
          {{ progress.note }} · {{ formatTime(progress.deadline) }} {{ progress.expired ? '已截止' : '截止' }}
        </div>
        <div v-else-if="!gradeSource && progress?.reminder" class="dd-alert">
          {{ d.escalated_at ? '已标记超期' : progress.overdue ? '已到超期提醒时间' : progress.note }} · {{ formatTime(d.escalated_at || progress.reminder) }}，不自动裁决
        </div>
        <div v-else-if="!gradeSource && appealPending" class="dd-alert">等待超级管理员复核</div>

        <template v-if="d.decided_at">
          <div class="st-section-title">裁决结果</div>
          <a-descriptions :column="2" size="small" bordered>
            <a-descriptions-item label="结果"><StatusTag kind="dispute" :value="up(d.status)" /></a-descriptions-item>
            <a-descriptions-item label="退款金额"><Money :value="d.refund_amount_micros" trim /></a-descriptions-item>
            <a-descriptions-item label="依据证据" :span="2">{{ refsText(d.evidence_refs) }}</a-descriptions-item>
            <a-descriptions-item label="理由" :span="2">{{ d.decision_basis }}</a-descriptions-item>
            <a-descriptions-item v-if="session.singleAdmin" label="裁决时间" :span="2">{{ formatTime(d.decided_at) }}</a-descriptions-item>
            <a-descriptions-item v-else label="裁决人 / 时间" :span="2">{{ d.arbiter_name || '平台' }} · {{ formatTime(d.decided_at) }}</a-descriptions-item>
          </a-descriptions>
        </template>

        <!-- 系统判断 -->
        <div v-if="suggestion && !gradeSource" class="dd-sys">
          <div class="dd-sys__head">
            <b>{{ d.decided_at ? '系统建议（仅供回查）' : '系统建议' }}</b>
            <a-tag size="small" class="st-tag st-tag--blue">建议：{{ SUGGEST[suggestion.suggest] ?? suggestion.suggest }}</a-tag>
            <span v-if="suggestion.suggest_amount_micros" class="st-num">{{ formatMoneyTrim(suggestion.suggest_amount_micros) }}</span>
            <!-- 这是初筛当时做的动作（历史），不随后续进度变；加「初筛」前缀，免得卖家已回应还以为「刚转给卖家」 -->
            <a-tag v-if="d.auto_triage" size="small" class="st-tag st-tag--gray">初筛：{{ (ACTION[d.auto_triage.action] ?? d.auto_triage.action).replace(/^系统已/, '') }}</a-tag>
            <a-button v-if="decidable && canDecide && !offerWaiting" size="mini" type="primary" class="dd-sys__btn" @click="adopt">采纳建议</a-button>
          </div>
          <div class="dd-sys__basis">{{ suggestion.suggest_basis }}</div>
          <div v-if="d.auto_triage?.manual_reasons?.length" class="dd-sub">未自动处理：{{ d.auto_triage.manual_reasons.join('；') }}</div>
          <div v-for="it in (d.auto_triage?.items ?? []).filter((x) => x.anomalies.length)" :key="it.request_id" class="dd-sub">
            <span class="st-num">{{ it.request_id }}</span>：{{ it.anomalies.map((a) => ANOMALY[a] ?? a).join('、') }} — {{ it.detail }}
          </div>
        </div>

        <template v-if="d.evidence_card">
          <div class="st-section-title">证据卡</div>
          <a-descriptions :column="1" size="small" bordered>
            <a-descriptions-item label="同时段验真与抽检">
              <span v-if="!d.evidence_card.patrol.length">请求前后 24 小时没有验真或抽检</span>
              <div v-for="r in d.evidence_card.patrol" :key="r.report_id" class="dd-sub">{{ formatTime(r.finished_at) }} · {{ r.trigger }} · {{ verdictText(r.verdict) }}</div>
            </a-descriptions-item>
            <a-descriptions-item label="争议复测">
              <span v-if="!d.evidence_card.retests.length">—</span>
              <div v-for="r in d.evidence_card.retests" :key="r.report_id" class="dd-sub">{{ formatTime(r.finished_at) }} · 模型一致性抽检 · {{ verdictText(r.verdict) }}</div>
            </a-descriptions-item>
            <a-descriptions-item label="请求前后 1 小时成功率">
              <span v-for="x in d.evidence_card.success" :key="x.listing_id" class="dd-sub">{{ x.requests }} 次请求，成功率 {{ successPct(x.success_rate_ppm) }}　</span>
            </a-descriptions-item>
            <a-descriptions-item label="卖家回应">{{ d.evidence_card.seller_no_reply ? '逾期未回应' : d.seller_reply ? '已回应' : '—' }}</a-descriptions-item>
          </a-descriptions>
        </template>

        <a-alert v-if="d.seller_offer" :type="offerWaiting ? 'warning' : 'info'" class="dd-alert">
          卖家同意{{ d.seller_offer.kind === 'full' ? '全额' : '部分' }}退款 {{ formatMoneyTrim(d.seller_offer.amount_micros) }}
          <template v-if="d.seller_offer.manual_reason">（{{ d.seller_offer.manual_reason }}）</template>
          <template v-else-if="offerWaiting">，已先退回。{{ progress?.expired ? '确认期已过，等待自动结案' : '等待买家确认，逾期视为接受' }}</template>
          <template v-else-if="d.seller_offer.buyer_response === 'contest'">，已先退回；买家不接受，请裁决剩余部分</template>
        </a-alert>
        <a-alert v-if="d.seller_compensation_micros" type="success" class="dd-alert">系统自动退款经复核认定不该退，平台已赔付卖家 {{ formatMoneyTrim(d.seller_compensation_micros) }}（营业外支出—赔付）。</a-alert>

        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="原因">{{ DISPUTE_REASON[d.reason] ?? d.reason }}</a-descriptions-item>
          <a-descriptions-item label="争议金额"><Money :value="d.amount_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="买家">
            <span v-if="d.buyer_name" class="dd-name">{{ d.buyer_name }}</span><CopyText v-if="d.buyer_id" :text="d.buyer_id" />
          </a-descriptions-item>
          <a-descriptions-item label="卖家">
            <span v-if="d.seller_admin_name" class="dd-name">{{ d.seller_admin_name }}</span><CopyText :text="d.seller_id" />
          </a-descriptions-item>
          <a-descriptions-item label="提交时间">{{ formatTime(d.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="卖家回应期限">{{ formatTime(d.seller_reply_deadline) }}</a-descriptions-item>
        </a-descriptions>

        <div class="st-section-title">双方陈述</div>
        <div class="dd-stmt">
          <div class="dd-stmt__who">买家</div>
          <div>{{ d.buyer_statement || '（未填写）' }}</div>
          <div v-if="buyerMaterials?.length" class="dd-files">材料：<template v-for="f in buyerMaterials" :key="f.key"><a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" class="dd-file"><icon-file /> {{ f.name }} <span class="dd-sub">{{ formatSize(f.size) }}</span></a><span v-else class="dd-sub">{{ f.name }}（文件不可用）</span></template></div>
          <div v-else-if="!buyerMaterials && d.buyer_evidence_keys?.length" class="dd-files">材料：<FileLink v-for="(k, i) in d.buyer_evidence_keys" :key="k" :file-key="k" :text="`材料 ${i + 1}`" /></div>
        </div>
        <div class="dd-stmt">
          <div class="dd-stmt__who">卖家</div>
          <div>{{ d.seller_reply || (d.status === 'seller_reply' ? '等待卖家回应' : '（未回应）') }}</div>
          <div v-if="sellerMaterials?.length" class="dd-files">材料：<template v-for="f in sellerMaterials" :key="f.key"><a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" class="dd-file"><icon-file /> {{ f.name }} <span class="dd-sub">{{ formatSize(f.size) }}</span></a><span v-else class="dd-sub">{{ f.name }}（文件不可用）</span></template></div>
          <div v-else-if="!sellerMaterials && d.seller_evidence_keys?.length" class="dd-files">材料：<FileLink v-for="(k, i) in d.seller_evidence_keys" :key="k" :file-key="k" :text="`材料 ${i + 1}`" /></div>
        </div>
        <div class="dd-hint">双方都能在争议详情里查看对方提交的材料。</div>

        <template v-if="timeline.length">
          <div class="st-section-title">处理时间线</div>
          <a-timeline class="dd-tl">
            <a-timeline-item v-for="(s, i) in timeline" :key="i" :dot-color="`var(${DOT_VAR[s.dot]})`">
              <div class="dd-tl__title" :class="{ 'is-pending': s.state === 'pending' }">
                {{ s.title }}<span v-if="s.at" class="dd-sub dd-tl__at">{{ s.approx ? '约 ' : '' }}{{ formatTime(s.at) }}</span>
              </div>
              <div v-for="(l, j) in s.lines" :key="j" class="dd-tl__line"><span v-if="l.k" class="dd-sub dd-tl__k">{{ l.k }}</span>{{ l.v }}</div>
              <div v-if="s.files.length" class="dd-files">
                <template v-for="f in s.files" :key="f.key"><a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" class="dd-file"><icon-file /> {{ f.name }}</a><span v-else class="dd-sub">{{ f.name }}</span></template>
              </div>
            </a-timeline-item>
          </a-timeline>
        </template>

        <div class="st-section-title">调用记录（{{ formatTime(d.platform_evidence?.collected_at) }} 采集）</div>
        <a-table :data="evidenceItems" row-key="request_id" size="small" :pagination="false" :scroll="{ x: 1040 }">
          <template #columns>
            <a-table-column title="请求 ID" :width="190"><template #cell="{ record }"><CopyText :text="record.request_id" /></template></a-table-column>
            <a-table-column title="计费输入 / 输出" :width="130"><template #cell="{ record }">{{ formatNumber(record.in_tokens) }} / {{ formatNumber(record.out_tokens) }}</template></a-table-column>
            <a-table-column title="上游输入 / 输出" :width="130"><template #cell="{ record }">{{ formatNumber(record.upstream_in_tokens) }} / {{ formatNumber(record.upstream_out_tokens) }}</template></a-table-column>
            <a-table-column title="平台计数输入 / 输出" :width="140"><template #cell="{ record }">{{ formatNumber(record.meter_in) }} / {{ formatNumber(record.meter_out) }}</template></a-table-column>
            <a-table-column title="计量" :width="150"><template #cell="{ record }">{{ meterStateLabel(record.meter_state) }}</template></a-table-column>
            <a-table-column title="状态码" :width="70"><template #cell="{ record }">{{ record.status_code ?? '—' }}</template></a-table-column>
            <a-table-column title="耗时 / 首字" :width="120"><template #cell="{ record }">{{ record.duration_ms ?? '—' }} / {{ record.ttft_ms ?? '—' }} ms</template></a-table-column>
            <a-table-column title="费用" align="right" :width="110"><template #cell="{ record }"><Money :value="record.buyer_cost_micros" detail /></template></a-table-column>
          </template>
        </a-table>

        <div class="st-section-title">涉及请求</div>
        <a-table :data="d.items ?? []" row-key="request_id" size="small" :pagination="false">
          <template #columns>
            <a-table-column title="请求 ID"><template #cell="{ record }"><div class="dd-mono">{{ record.request_id }}</div>
              <div class="dd-links">
                <router-link :to="adminCallLink(record.request_id, record.request_time)" target="_blank" rel="noopener">调用详情</router-link>
                <router-link v-if="record.entry_id && session.hasRole(['finance'])" :to="adminEntriesLink(record.request_id)" target="_blank" rel="noopener">分账与冲正</router-link>
              </div></template></a-table-column>
            <a-table-column title="模型" data-index="model_code" />
            <a-table-column title="时间"><template #cell="{ record }">{{ formatTime(record.request_time) }}</template></a-table-column>
            <a-table-column title="金额" align="right"><template #cell="{ record }"><Money :value="record.amount_micros" detail /></template></a-table-column>
            <a-table-column title="已退" align="right"><template #cell="{ record }"><Money :value="record.refunded_micros" detail /></template></a-table-column>
          </template>
        </a-table>
        <div v-if="!gradeSource" class="dd-sum">可退金额 <Money :value="refundable" trim /></div>

        <template v-if="d.buyer_appeal || d.seller_appeal">
          <div class="st-section-title">复核申请</div>
          <div v-if="d.buyer_appeal" class="dd-stmt"><div class="dd-stmt__who">买家 · {{ formatTime(d.buyer_appeal.at) }}</div>{{ d.buyer_appeal.reason }}</div>
          <div v-if="d.seller_appeal" class="dd-stmt"><div class="dd-stmt__who">卖家 · {{ formatTime(d.seller_appeal.at) }}</div>{{ d.seller_appeal.reason }}</div>
          <div v-if="d.appeal_decided_at" class="dd-stmt"><div class="dd-stmt__who">{{ fourEyesText('超管复核', '复核') }} · {{ formatTime(d.appeal_decided_at) }}</div>{{ d.appeal_decision }}</div>
        </template>

        <!-- 裁决表单 -->
        <template v-if="decidable && canDecide && !offerWaiting">
          <div class="st-section-title">{{ d.status === 'open' ? '初筛' : '裁决' }}</div>
          <a-form layout="vertical" :model="form" class="dd-form">
            <a-form-item label="结果" required>
              <a-radio-group v-model="form.decision" type="button">
                <a-radio v-for="o in decisionOpts" :key="o.value" :value="o.value">{{ o.label }}</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-form-item v-if="form.decision !== 'forward'" label="所依据的证据" :required="isRefund" :validate-status="errors.refs ? 'error' : undefined" :help="errors.refs || '没有证据项时只能驳回'">
              <a-checkbox-group v-model="form.refs">
                <a-checkbox v-for="(label, k) in EVIDENCE_REF" :key="k" :value="k">{{ label }}</a-checkbox>
              </a-checkbox-group>
            </a-form-item>
            <a-form-item v-if="form.decision === 'partial_refund'" label="退款金额（元）" required :validate-status="errors.amount ? 'error' : undefined" :help="errors.amount || `须小于可退金额 ${formatMoneyTrim(refundable)}`">
              <a-input v-model="form.amount" placeholder="0.00" style="width: 200px"><template #prefix>¥</template></a-input>
            </a-form-item>
            <a-form-item label="理由" required :validate-status="errors.basis ? 'error' : undefined" :help="errors.basis || '买卖双方都能看到'">
              <a-textarea v-model="form.basis" :max-length="1000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" />
            </a-form-item>
            <div class="dd-btns"><a-button type="primary" :loading="submitting" @click="submitDecide">提交裁决</a-button></div>
          </a-form>
        </template>
        <a-alert v-else-if="!gradeSource && decidable && !canDecide" type="info" class="dd-alert">当前角色无裁决权限</a-alert>

        <!-- 超管复核 -->
        <template v-if="appealPending && isSuper">
          <div class="st-section-title">处理复核申请</div>
          <a-form layout="vertical" :model="appeal" class="dd-form">
            <a-form-item label="复核结果" required>
              <a-radio-group v-model="appeal.decision" type="button">
                <a-radio value="maintain">维持原裁决</a-radio>
                <a-radio value="partial_refund" :disabled="d.status === 'full_refund'">追加部分退款</a-radio>
                <a-radio value="full_refund" :disabled="d.status === 'full_refund'">改为全额退款</a-radio>
                <a-radio v-if="canAutoRefundComp" value="compensate_seller">不该退，平台赔付卖家</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-alert v-if="appeal.decision === 'compensate_seller'" type="warning" class="dd-alert">退给买家的钱不追回；卖家被冲减的收入由平台赔付补回（结算明细「赔付」，进下一期对账单）。</a-alert>
            <a-form-item v-if="appeal.decision === 'partial_refund' || appeal.decision === 'full_refund'" label="所依据的证据" :validate-status="appealErrors.refs ? 'error' : undefined" :help="appealErrors.refs || '不勾选则沿用原裁决的证据项'">
              <a-checkbox-group v-model="appeal.refs">
                <a-checkbox v-for="(label, k) in EVIDENCE_REF" :key="k" :value="k">{{ label }}</a-checkbox>
              </a-checkbox-group>
            </a-form-item>
            <a-form-item v-if="appeal.decision === 'partial_refund'" label="本次追加退款（元）" required :validate-status="appealErrors.amount ? 'error' : undefined" :help="appealErrors.amount || undefined">
              <a-input v-model="appeal.amount" placeholder="0.00" style="width: 200px"><template #prefix>¥</template></a-input>
            </a-form-item>
            <a-form-item label="复核结论" required :validate-status="appealErrors.conclusion ? 'error' : undefined" :help="appealErrors.conclusion || undefined">
              <a-textarea v-model="appeal.conclusion" :max-length="1000" :auto-size="{ minRows: 3 }" />
            </a-form-item>
            <div class="dd-btns"><a-button type="primary" :loading="appealing" @click="submitAppeal">提交复核结论</a-button></div>
          </a-form>
        </template>
      </template>
      <div v-else-if="!loading" class="dd-empty">争议不存在或加载失败</div>
    </a-spin>
  </a-drawer>
</template>

<style scoped>
.dd-links { display: flex; flex-wrap: wrap; gap: 4px 12px; margin-top: 4px; }
.dd-links a { color: rgb(var(--primary-6)); }
.dd-links a:hover { text-decoration: underline; }
.dd-title { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; overflow-wrap: anywhere; }
.dd-spin { display: block; min-height: 200px; }
.dd-alert { margin-bottom: 12px; }
.dd-stmt { background: var(--st-bg-page); border-radius: 6px; padding: 10px 12px; margin-bottom: 8px; line-height: 1.7; white-space: pre-wrap; }
.dd-stmt__who { font-size: 12px; color: var(--st-text-3); }
.dd-files { display: flex; flex-wrap: wrap; gap: 4px 12px; font-size: 12px; margin-top: 4px; }
.dd-file { color: var(--st-primary); text-decoration: none; word-break: break-all; }
.dd-hint { font-size: 12px; color: var(--st-text-3); margin-bottom: 4px; }
.dd-tl { margin-top: 4px; }
.dd-tl__title { font-size: 13px; font-weight: 600; color: var(--st-text-1); }
.dd-tl__title.is-pending { color: var(--st-warning); }
.dd-tl__at { font-weight: 400; margin-left: 8px; }
.dd-tl__line { font-size: 13px; color: var(--st-text-2); margin-top: 2px; line-height: 20px; white-space: pre-wrap; word-break: break-word; }
.dd-tl__k { display: inline-block; width: 48px; }
.dd-mono { font-size: 12px; }
.dd-sum { text-align: right; margin-top: 8px; font-weight: 600; }
.dd-form { border: 1px solid var(--st-table-line); border-radius: 8px; padding: 12px 16px; }
.dd-btns { display: flex; justify-content: flex-end; }
.dd-empty { color: var(--st-text-3); text-align: center; padding: 40px 0; }
.st-section-title { margin-top: 16px; }
.dd-name { margin-right: 8px; }
.dd-sys { border: 1px solid var(--st-primary-light, #bedaff); background: var(--st-bg-page); border-radius: 8px; padding: 10px 12px; margin-bottom: 12px; }
.dd-sys__head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.dd-sys__btn { margin-left: auto; }
.dd-sys__basis { margin: 6px 0 4px; line-height: 1.6; }
.dd-sub { font-size: 12px; color: var(--st-text-3); }
</style>
