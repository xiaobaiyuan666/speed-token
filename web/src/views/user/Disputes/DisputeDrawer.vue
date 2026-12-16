<script setup lang="ts">
/**
 * 争议详情抽屉：时间线（买家提交 → 平台初筛 → 卖家回应 → 平台裁决，含理由、证据项和退款金额）、
 * 涉及的请求、平台采集的元数据；操作：撤回（买家，未终结）、补充材料（买家，裁决前，POST …/evidence，状态不变）、
 * 回应（卖家，期限内一次）、申请复核（裁决后期限内各一次）。
 * 卖家回应可选「同意全额 / 部分退款」直接结案；买家对卖家部分退款表态；被系统自动驳回的 7 天内可补证据重提一次。
 * 时间线按后端 dispute_events 排（utils/dispute-timeline）；双方材料带文件名、大小与预览，买家能看卖家的材料、卖家能看买家的（按争议当事人鉴权下载）。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  appealMyDispute,
  appealReceivedDispute,
  addDisputeEvidence,
  createDispute,
  respondDisputeOffer,
  DISPUTE_REASON_LABEL,
  disputeTagValue,
  EVIDENCE_REF_LABEL,
  getMyDispute,
  getReceivedDispute,
  replyDispute,
  withdrawDispute,
  type Dispute,
} from '@/api/console/disputes'
import type { UploadedFile } from '@/api/console/files'
import { formatTime, formatTokens, yuanToMicro } from '@/utils/format'
import { buildTimeline, disputeProgress, formatSize, timeLeft, type Dot, type TimelineStep } from '@/utils/dispute-timeline'
import { useDisputeClock } from '@/composables/dispute-clock'
import TradeItem from './TradeItem.vue'
import EvidenceUpload from './EvidenceUpload.vue'
import { replySuccessText } from './reply-message'
import { errMsg } from '../Usage/util'

const props = defineProps<{
  visible: boolean
  /** buyer：我发起的；seller：我收到的 */
  side: 'buyer' | 'seller'
  /** 列表里的那一行（打开后再读单条详情，读失败时用它兜底） */
  dispute: Dispute | null
  sellerName?: string | null
  canSell: boolean
}>()
const emit = defineEmits<{
  'update:visible': [v: boolean]
  changed: [d: Dispute]
}>()

const d = ref<Dispute | null>(null)
const loading = ref(false)

// 快速切换不同争议时，只显示最后一次请求的结果。
let revision = 0
const detailFailed = ref(false)
async function refresh(id: string) {
  const current = ++revision
  loading.value = true
  detailFailed.value = false
  try {
    const next = props.side === 'buyer' ? await getMyDispute(id, { silent: true }) : await getReceivedDispute(id, { silent: true })
    if (current === revision) d.value = next
  } catch {
    if (current === revision) detailFailed.value = true
  } finally {
    if (current === revision) loading.value = false
  }
}

const isBuyer = computed(() => props.side === 'buyer')
const now = useDisputeClock()
const progress = computed(() => d.value && disputeProgress(d.value, props.side, now.value, props.canSell))
const canWithdraw = computed(() => progress.value?.canWithdraw)
/** 裁决前（未终结）可补充材料，最多 5 次（后端限制） */
const canSupplement = computed(() => canWithdraw.value && (d.value?.buyer_supplements?.length ?? 0) < 5)
const canReply = computed(() => progress.value?.canReply)

const DOT_VAR = { green: '--st-success', orange: '--st-warning', gray: '--st-text-4', red: '--st-danger', blue: '--st-primary' } as const
const dotColor = (c?: Dot) => (c ? `var(${DOT_VAR[c]})` : undefined)

/** 时间线按后端事件排（utils/dispute-timeline），材料带文件名与预览，双方都能看对方的材料 */
const steps = computed<TimelineStep[]>(() =>
  d.value
    ? buildTimeline(d.value, props.side, { now: new Date(now.value), reasonLabel: DISPUTE_REASON_LABEL, refLabel: EVIDENCE_REF_LABEL, fmtTime: (t) => formatTime(t) })
    : [],
)

interface EvRow {
  request_id: string
  in_tokens?: number
  out_tokens?: number
  meter_in?: number | null
  meter_out?: number | null
  status_code?: number | null
  duration_ms?: number | null
  usage_source?: string
}
const evidenceRows = computed<EvRow[]>(() => {
  const items = (d.value?.platform_evidence as { items?: EvRow[] } | undefined)?.items
  return Array.isArray(items) ? items : []
})

/* ---------------- 操作 ---------------- */

const acting = ref(false)

function doWithdraw() {
  const x = d.value
  if (!x) return
  Modal.warning({
    title: '撤回这笔争议？',
    content: '撤回后争议结束，相关请求的结算暂挂随之解除。之后仍可在争议期内重新发起。',
    hideCancel: false,
    okText: '撤回',
    cancelText: '取消',
    onBeforeOk: async () => {
      try {
        const nd = await withdrawDispute(x.id, { silent: true })
        d.value = nd
        emit('changed', nd)
        Message.success('已撤回')
        return true
      } catch (e) {
        const m = errMsg(e, '撤回失败，请重试')
        if (m) Message.error(m)
        return false
      }
    },
  })
}

const supplementOpen = ref(false)
const supplement = reactive({ text: '', files: [] as UploadedFile[], err: '' })
function openSupplement() {
  supplement.text = ''
  supplement.files = []
  supplement.err = ''
  supplementOpen.value = true
}
async function submitSupplement() {
  const x = d.value
  if (!x) return
  const t = supplement.text.trim()
  supplement.err = !t && !supplement.files.length ? '请填写补充说明或上传文件' : [...t].length > 2000 ? '最多 2000 字' : ''
  if (supplement.err) return
  acting.value = true
  try {
    const nd = await addDisputeEvidence(x.id, { note: t || undefined, evidence_keys: supplement.files.map((f) => f.key) }, { silent: true })
    d.value = nd
    emit('changed', nd)
    supplementOpen.value = false
    Message.success('已补充材料')
  } catch (e) {
    const m = errMsg(e, '提交失败，请重试')
    if (m) Message.error(m)
  } finally {
    acting.value = false
  }
}

const replyOpen = ref(false)
const reply = reactive({ text: '', files: [] as UploadedFile[], err: '', decision: 'contest' as 'contest' | 'agree_full' | 'agree_partial', amount: '' })
function openReply() {
  Object.assign(reply, { text: '', files: [], err: '', decision: 'contest', amount: '' })
  replyOpen.value = true
}
const refundableLeft = computed(() => (d.value?.items ?? []).reduce((s, it) => s + (it.amount_micros - it.refunded_micros), 0))

/* 买家对卖家部分退款表态 */
const offerWaiting = computed(() => progress.value?.canConfirm)
function doOffer(accept: boolean) {
  const x = d.value
  if (!x) return
  Modal.confirm({
    title: accept ? '接受卖家的部分退款并结案？' : '不接受，请平台裁决？',
    content: accept ? '结案后争议结束，已退回的金额不变。' : '已退回的部分不收回，剩余部分由平台按证据裁决。',
    okText: accept ? '接受并结案' : '请平台裁决',
    onBeforeOk: async () => {
      try {
        const nd = await respondDisputeOffer(x.id, accept, { silent: true })
        d.value = nd
        emit('changed', nd)
        Message.success(accept ? '已结案' : '已转平台裁决')
        return true
      } catch (e) {
        const m = errMsg(e, '提交失败，请重试')
        if (m) Message.error(m)
        return false
      }
    },
  })
}

/* 被系统自动驳回后补证据重提 */
const resubmitOpen = ref(false)
const resubmit = reactive({ text: '', files: [] as UploadedFile[], err: '' })
function openResubmit() {
  Object.assign(resubmit, { text: '', files: [], err: '' })
  resubmitOpen.value = true
}
async function submitResubmit() {
  const x = d.value
  if (!x) return
  const t = resubmit.text.trim()
  resubmit.err = !t && !resubmit.files.length ? '请补充说明或上传请求与响应样本' : ''
  if (resubmit.err) return
  acting.value = true
  try {
    const nd = await createDispute(
      { request_ids: x.items.map((i) => i.request_id), reason: x.reason, statement: t, evidence_keys: resubmit.files.map((f) => f.key), resubmit_of: x.id },
      { silent: true },
    )
    resubmitOpen.value = false
    Message.success('已重新提交，新争议号 ' + nd.dispute_no)
    emit('changed', nd)
    d.value = nd
  } catch (e) {
    const m = errMsg(e, '提交失败，请重试')
    if (m) Message.error(m)
  } finally {
    acting.value = false
  }
}
async function submitReply() {
  const x = d.value
  if (!x) return
  const t = reply.text.trim()
  let amount: number | undefined
  reply.err = reply.decision === 'contest' && !t ? '请填写回应内容' : [...t].length > 2000 ? '最多 2000 字' : ''
  if (!reply.err && reply.decision === 'agree_partial') {
    const raw = reply.amount.trim()
    const m = yuanToMicro(raw.startsWith('.') ? '0' + raw : raw)
    amount = Number(m)
    if (!Number.isSafeInteger(amount) || amount <= 0) reply.err = '请填写正数金额，最多 6 位小数（元）'
    else if (amount >= refundableLeft.value) reply.err = '部分退款金额要小于可退金额，全额请选「同意全额退款」'
  }
  if (reply.err) return
  acting.value = true
  try {
    const nd = await replyDispute(x.id, { reply: t, evidence_keys: reply.files.map((f) => f.key), decision: reply.decision, refund_amount_micros: amount }, { silent: true })
    if (d.value?.id !== x.id) return
    d.value = { ...nd, items: nd.items ?? x.items }
    void refresh(nd.id)
    emit('changed', d.value)
    replyOpen.value = false
    Message.success(replySuccessText(reply.decision, nd))
  } catch (e) {
    const m = errMsg(e, '提交失败，请重试')
    if (m) Message.error(m)
  } finally {
    acting.value = false
  }
}

const appealOpen = ref(false)
const appeal = reactive({ text: '', err: '' })
function openAppeal() {
  appeal.text = ''
  appeal.err = ''
  appealOpen.value = true
}
async function submitAppeal() {
  const x = d.value
  if (!x) return
  const t = appeal.text.trim()
  appeal.err = !t ? '请填写申请复核的理由' : [...t].length > 2000 ? '最多 2000 字' : ''
  if (appeal.err) return
  acting.value = true
  try {
    const nd = isBuyer.value ? await appealMyDispute(x.id, t, { silent: true }) : await appealReceivedDispute(x.id, t, { silent: true })
    d.value = nd
    emit('changed', nd)
    if (!isBuyer.value) void refresh(nd.id)
    appealOpen.value = false
    Message.success('复核申请已提交，处理结果将通过站内信通知')
  } catch (e) {
    const m = errMsg(e, '提交失败，请重试')
    if (m) Message.error(m)
  } finally {
    acting.value = false
  }
}

const editing = computed(() => replyOpen.value || supplementOpen.value || appealOpen.value || resubmitOpen.value)
const showFooter = computed(() => editing.value || (!loading.value && !detailFailed.value &&
  (canWithdraw.value || canReply.value || progress.value?.canAppeal || progress.value?.canResubmit)))

watch(
  () => [props.visible, props.dispute?.id, props.side] as const,
  ([v]) => {
    revision++
    if (!v || !props.dispute) return
    d.value = props.dispute
    replyOpen.value = false
    appealOpen.value = false
    resubmitOpen.value = false
    supplementOpen.value = false
    void refresh(props.dispute.id)
  },
  { immediate: true },
)
</script>

<template>
  <a-drawer :visible="visible" width="min(560px, 100vw)" :footer="showFooter" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      争议详情
      <a-link v-if="d && !editing" :loading="loading" @click="refresh(d.id)">刷新</a-link>
    </template>
    <a-spin :loading="loading" class="dd">
      <template v-if="d && progress">
        <a-alert v-if="detailFailed" type="warning">当前为列表记录，详情暂时无法加载。<a-link @click="refresh(d.id)">重试</a-link></a-alert>
        <div class="dd__head">
          <div class="dd__no">
            <CopyText :text="d.dispute_no" />
            <a-tag v-if="progress.badge" size="small" class="st-tag st-tag--orange">{{ progress.badge }}</a-tag>
            <StatusTag v-else kind="dispute" :value="disputeTagValue(d.status)" />
            <a-tag v-if="d.escalated_at && !progress.badge && ['open', 'arbitrating'].includes(d.status)" size="small" class="st-tag st-tag--red">处理超期</a-tag>
            <a-tag v-if="progress.pending || d.appeal_decided_at" size="small" class="st-tag st-tag--blue">{{ progress.note }}</a-tag>
            <a-tag v-if="d.auto_decided" size="small" class="st-tag st-tag--gray">系统自动</a-tag>
          </div>
          <div class="dd__kv">
            <span>争议金额 <Money :value="d.amount_micros" detail /></span>
            <span v-if="d.refund_amount_micros">已退款 <Money :value="d.refund_amount_micros" detail class="dd__refund" /></span>
            <span v-if="isBuyer && sellerName">卖家 {{ sellerName }}</span>
          </div>
          <div v-if="progress.deadline" class="dd__deadline">
            <span>{{ progress.note }}</span>
            <span>{{ formatTime(progress.deadline) }} {{ progress.expired ? '已截止' : '截止' }}</span>
          </div>
          <div v-if="offerWaiting" class="dd__hint">已退部分会保留。接受即结案，不接受可请平台裁决其余金额。逾期未确认视为接受。</div>
          <div v-else-if="d.status === 'arbitrating' && d.seller_offer?.buyer_response === 'contest'" class="dd__hint">已退部分会保留，其余金额由平台裁决。</div>
          <div v-else-if="d.refund_amount_micros && isBuyer" class="dd__hint">退款已原路退回，可在资金流水中查看。</div>
          <div v-if="progress.canAppeal" class="dd__hint">申请复核 · {{ timeLeft(d.appeal_deadline, now) }} · {{ formatTime(d.appeal_deadline) }} 截止</div>
          <div v-if="progress.canResubmit" class="dd__hint">补证重提 · {{ timeLeft(d.resubmit_deadline, now) }} · {{ formatTime(d.resubmit_deadline) }} 截止</div>
          <div v-if="!isBuyer && progress.canAppeal && ['dispute.auto_refund', 'dispute.no_reply_default'].includes(d.auto_rule ?? '')" class="dd__hint">如复核认定不应退款，平台可赔付被冲减的卖家收入。</div>
        </div>

        <div class="dd__sec-title">处理进度</div>
        <a-timeline class="dd__tl">
          <a-timeline-item v-for="(s, i) in steps" :key="i" :dot-color="dotColor(s.dot)">
            <div class="dd__step-title" :class="{ 'is-pending': s.state === 'pending' }">
              {{ s.title }}
              <span v-if="s.at" class="dd__at">{{ s.approx ? '约 ' : '' }}{{ formatTime(s.at, 'MM-DD HH:mm') }}</span>
            </div>
            <div v-for="(l, j) in s.lines" :key="j" class="dd__line">
              <span v-if="l.k" class="dd__k">{{ l.k }}</span><span class="dd__v">{{ l.v }}</span>
            </div>
            <div v-if="s.files.length" class="dd__files">
              <template v-for="f in s.files" :key="f.key">
                <a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" :title="f.name">
                  <icon-file /> {{ f.name }}<span v-if="f.size" class="dd__size">{{ formatSize(f.size) }}</span>
                </a>
                <span v-else :title="f.key">{{ f.name }}（文件不可用）</span>
              </template>
            </div>
          </a-timeline-item>
        </a-timeline>

        <template v-if="replyOpen">
          <div class="dd__sec-title">回应争议</div>
          <div class="dd__form">
            <div class="dd__hint">每笔争议只能回应一次，期限 {{ formatTime(d.seller_reply_deadline) }}。你看不到买家身份，平台也不保存请求正文，请提供上游调用记录、计量截图等材料；提交的材料买家和平台都能看到。</div>
            <a-radio-group v-model="reply.decision" type="button">
              <a-radio value="contest">不同意</a-radio>
              <a-radio value="agree_full">全额退款</a-radio>
              <a-radio value="agree_partial">部分退款</a-radio>
            </a-radio-group>
            <div v-if="reply.decision === 'agree_full'" class="dd__hint">通过核验后按可退金额 <Money :value="refundableLeft" trim /> 退回买家并结案，从你的收入里冲减。需人工核查时由平台裁决。</div>
            <div v-if="reply.decision === 'agree_partial'" class="dd__hint">通过核验后先退回同意的金额，买家 48 小时内可接受结案或请平台裁决，不表态视为接受。需人工核查时由平台裁决。</div>
            <a-input v-if="reply.decision === 'agree_partial'" v-model="reply.amount" placeholder="同意退款金额（元）" style="width: 220px"><template #prefix>¥</template></a-input>
            <a-textarea v-model="reply.text" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 8 }" placeholder="说明情况，例如：上游计数正常，附调用记录" />
            <div v-if="reply.err" class="dd__err">{{ reply.err }}</div>
            <EvidenceUpload v-model="reply.files" />
          </div>
        </template>

        <template v-if="supplementOpen">
          <div class="dd__sec-title">补充材料</div>
          <div class="dd__form">
            <div class="dd__hint">裁决前可补充说明或材料（每笔最多 5 次），争议状态和处理期限不变。平台不保存请求正文（内容安全命中的加密留存不作争议证据），请提供调用记录、截图等；材料卖家和平台都能看到。</div>
            <a-textarea v-model="supplement.text" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="补充说明（可选，与文件至少填一项）" />
            <div v-if="supplement.err" class="dd__err">{{ supplement.err }}</div>
            <EvidenceUpload v-model="supplement.files" />
          </div>
        </template>

        <template v-if="resubmitOpen">
          <div class="dd__sec-title">补充证据重新提交</div>
          <div class="dd__form">
            <div class="dd__hint">对同一批请求重新提交一次，不受原 7 天发起期限限制。请附上请求与响应样本或调用记录。</div>
            <a-textarea v-model="resubmit.text" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="说明问题（与文件至少一项）" />
            <div v-if="resubmit.err" class="dd__err">{{ resubmit.err }}</div>
            <EvidenceUpload v-model="resubmit.files" />
          </div>
        </template>

        <template v-if="appealOpen">
          <div class="dd__sec-title">申请复核</div>
          <div class="dd__form">
            <div class="dd__hint">每方只能申请一次。复核只能维持或提高退款，已退的不追回。</div>
            <a-textarea v-model="appeal.text" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="写明不服裁决的理由（必填）" />
            <div v-if="appeal.err" class="dd__err">{{ appeal.err }}</div>
          </div>
        </template>

        <div class="dd__sec-title">涉及的请求（{{ d.items.length }}）</div>
        <TradeItem v-for="item in d.items" :key="item.request_id" :item="item" :buyer="isBuyer" :dispute-id="d.id" />

        <template v-if="evidenceRows.length">
          <div class="dd__sec-title">平台采集的元数据</div>
          <div class="dd__hint">证据以计量、状态码、耗时等元数据为主。「平台计数」为平台独立计量结果，用于与上游数据核对。</div>
          <table class="dd__table">
            <thead><tr><th>请求 ID</th><th class="r">上游输入 / 输出</th><th class="r">平台计数</th><th class="r">状态</th><th class="r">耗时</th></tr></thead>
            <tbody>
              <tr v-for="e in evidenceRows" :key="e.request_id">
                <td class="st-num">{{ e.request_id.slice(0, 16) }}</td>
                <td class="r st-num">{{ formatTokens(e.in_tokens) }} / {{ formatTokens(e.out_tokens) }}</td>
                <td class="r st-num">{{ formatTokens(e.meter_in) }} / {{ formatTokens(e.meter_out) }}</td>
                <td class="r st-num">{{ e.status_code ?? '—' }}</td>
                <td class="r st-num">{{ e.duration_ms != null ? `${e.duration_ms} ms` : '—' }}</td>
              </tr>
            </tbody>
          </table>
        </template>
      </template>
    </a-spin>

    <template #footer>
      <div class="dd__foot">
        <template v-if="replyOpen">
          <a-button @click="replyOpen = false">取消</a-button>
          <a-button type="primary" :loading="acting" :disabled="!canReply" @click="submitReply">{{ canReply ? '提交回应' : '暂不能回应' }}</a-button>
        </template>
        <template v-else-if="supplementOpen">
          <a-button @click="supplementOpen = false">取消</a-button>
          <a-button type="primary" :loading="acting" :disabled="!canSupplement" @click="submitSupplement">提交补充</a-button>
        </template>
        <template v-else-if="resubmitOpen">
          <a-button @click="resubmitOpen = false">取消</a-button>
          <a-button type="primary" :loading="acting" :disabled="!progress?.canResubmit" @click="submitResubmit">{{ progress?.canResubmit ? '重新提交' : '重提已截止' }}</a-button>
        </template>
        <template v-else-if="appealOpen">
          <a-button @click="appealOpen = false">取消</a-button>
          <a-button type="primary" :loading="acting" :disabled="!progress?.canAppeal" @click="submitAppeal">{{ progress?.canAppeal ? '提交复核申请' : '复核已截止' }}</a-button>
        </template>
        <template v-else>
          <a-button v-if="canWithdraw" @click="doWithdraw">撤回</a-button>
          <a-tooltip v-if="canWithdraw && !canSupplement" content="每笔争议最多补充 5 次材料">
            <a-button disabled>补充材料</a-button>
          </a-tooltip>
          <a-button v-if="canSupplement" @click="openSupplement">补充材料</a-button>
          <a-button v-if="canReply" type="primary" @click="openReply">回应</a-button>
          <template v-if="offerWaiting">
            <a-button @click="doOffer(false)">不接受，请平台裁决</a-button>
            <a-button type="primary" @click="doOffer(true)">接受并结案</a-button>
          </template>
          <a-button v-if="progress?.canResubmit" @click="openResubmit">补充证据并重新提交</a-button>
          <a-button v-if="progress?.canAppeal" type="primary" @click="openAppeal">{{ d?.auto_decided ? '申请人工复核' : '申请复核' }}</a-button>
        </template>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.dd { width: 100%; display: block; }
.dd__head { background: var(--st-info-light); border-radius: 5px; padding: 12px 14px; margin-bottom: 18px; display: flex; flex-direction: column; gap: 6px; }
.dd__no { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-weight: 500; }
.dd__kv { display: flex; gap: 16px; flex-wrap: wrap; font-size: 13px; color: var(--st-text-2); }
.dd__refund { color: var(--st-success); }
.dd__hint { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.dd__sec-title { font-size: 14px; font-weight: 600; border-left: 3px solid var(--st-primary-fill); padding-left: 10px; margin: 4px 0 12px; color: var(--st-text-1); }
.dd__tl { margin-bottom: 12px; }
.dd__step-title { font-size: 13px; font-weight: 600; color: var(--st-text-1); }
.dd__step-title.is-pending { color: var(--st-warning); }
.dd__at { font-weight: 400; font-size: 12px; color: var(--st-text-3); margin-left: 8px; }
.dd__line { display: flex; gap: 8px; font-size: 13px; color: var(--st-text-2); margin-top: 4px; line-height: 20px; }
.dd__k { flex: none; width: 48px; color: var(--st-text-3); }
.dd__v { white-space: pre-wrap; word-break: break-word; }
.dd__files { display: flex; flex-wrap: wrap; gap: 4px 12px; font-size: 12px; margin-top: 4px; }
.dd__files a { color: var(--st-primary); text-decoration: none; word-break: break-all; }
.dd__size { color: var(--st-text-3); margin-left: 4px; }
.dd__form { display: flex; flex-direction: column; gap: 8px; margin-bottom: 18px; }
.dd__err { font-size: 12px; color: var(--st-danger); }
.dd__table { width: 100%; border-collapse: collapse; font-size: 12px; margin-bottom: 18px; }
.dd__table th { text-align: left; font-weight: 600; color: var(--st-text-2); padding: 6px; border-bottom: 1px solid var(--st-table-line); }
.dd__table td { padding: 6px; border-bottom: 1px solid var(--st-table-line); }
.dd__table .r { text-align: right; }
.dd__deadline { display: flex; flex-wrap: wrap; gap: 0 10px; font-size: 13px; line-height: 1.6; font-variant-numeric: tabular-nums; }
.dd__foot { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }
@media (max-width: 520px) {
  .dd__foot :deep(.arco-btn) { height: auto; min-height: 32px; white-space: normal; padding: 4px 10px; }
  .dd__table { overflow-wrap: anywhere; table-layout: fixed; }
  .dd__form :deep(.arco-radio-group) { display: flex; flex-wrap: wrap; }
  .dd__form :deep(.arco-radio-button) { padding: 0 6px; }
}
</style>
