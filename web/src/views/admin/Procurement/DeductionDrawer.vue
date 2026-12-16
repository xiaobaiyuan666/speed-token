<script setup lang="ts">
/**
 * 扣款单详情与操作：计算依据、证据、申辩、生效分摊（预付 / 应付 / 追偿应收）、追偿台账、供应商追偿概况。
 * 操作（后端同样校验角色与状态）：
 *   财务：复核（多人发起或系统转人工的例外）、申辩裁定（已申辩）、
 *         撤销（已通知供应商、还没申辩）、以暂挂收入抵扣 / 以履约保证金抵扣 / 追偿收款登记（已生效且有未收回的追偿应收）
 *   运营：撤回（只限自己发起、还没通知供应商的；之后由财务裁定撤销）
 * 多人模式超审批线须超管审批，通知供应商后申辩期满未申辩的由系统自动生效。
 * 暂挂：供应商有未结追偿应收时，其开放市场应结收入按金额自动暂挂（hold_flags = po_recovery），收回后自动解除；
 * 财务可把已过账的暂挂收入直接抵扣追偿，一位财务操作即生效、写审计。
 * 逾期：追偿过了付款期限仍未收回 → 标「已逾期」，系统每天自动抵扣（暂挂收入 → 已结束采购单的保证金），
 * 台账备注「逾期自动抵扣」、操作人为系统；未收回前供应商不能发起结算申请、不能转入余额。逾期前财务照样可以手工抵扣。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  approveDeduction,
  decideDeduction,
  getDeduction,
  getRecoverySummary,
  offsetDeduction,
  registerDeductionReceipt,
  reviewDeduction,
  withdrawDeduction,
  type PODeduction,
  type RecoverySummary,
} from '@/api/admin/procurement'
import type { AdminUploadedFile } from '@/api/admin/files'
import { formatTime } from '@/utils/format'
import { fourEyesText, humanNote, toastErr } from '../admin2/helpers'
import LabelTag from '../admin2/LabelTag.vue'
import FileLink from '../admin2/FileLink.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import AdminUpload from '../admin2/AdminUpload.vue'
import { deductionDecision } from './approvals'
import DecideModal from './DecideModal.vue'
import { breachText, DED_RULE, DED_RULE_SYSTEM, DED_STATUS, microsToYuanInput, ppmPct, RECOVERY_KIND, yuanFenToMicros } from './labels'

const props = defineProps<{ visible: boolean; deductionId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [] }>()
const admin = useAdminSessionStore()
const router = useRouter()
const isOps = computed(() => admin.hasRole(['ops']))
const isFinance = computed(() => admin.hasRole(['finance']))

const d = ref<PODeduction | null>(null)
const summary = ref<RecoverySummary | null>(null)
function openRefundBatch() {
  if (!d.value) return
  emit('update:visible', false)
  router.push({ path: `/admin/procurement/orders/${d.value.purchase_order_id}`, query: { tab: 'payments' } })
}
const loading = ref(false)

async function load() {
  const id = props.deductionId
  if (!id) return
  loading.value = true
  if (d.value?.id !== id) d.value = null
  summary.value = null
  try {
    const result = await getDeduction(id)
    if (id !== props.deductionId) return
    d.value = result
    if (result.supplier?.id) {
      const data = await getRecoverySummary(result.supplier.id, { silent: true }).catch(() => null)
      if (id === props.deductionId) summary.value = data
    }
  } catch {
    if (id === props.deductionId) d.value = null
  } finally {
    if (id === props.deductionId) loading.value = false
  }
}
watch(
  () => [props.visible, props.deductionId],
  () => {
    if (props.visible) load()
  },
  { immediate: true },
)

function after(x: PODeduction, msg: string) {
  Message.success(msg)
  d.value = { ...x, recovery: x.recovery ?? d.value?.recovery }
  emit('changed')
  load()
}

const st = computed(() => d.value?.status ?? '')
const outstanding = computed(() => d.value?.outstanding_micros ?? 0)
const mine = computed(() => !!d.value?.created_by && d.value.created_by === admin.staff?.id)
const decision = computed(() => d.value && deductionDecision(admin, d.value))
const can = computed(() => ({
  review: !!decision.value,
  decide: isFinance.value && !admin.blockedBySelf(d.value?.created_by) && (st.value === 'appealed' || st.value === 'notified'),
  withdraw: isOps.value && st.value === 'pending_review' && mine.value,
  recover: isFinance.value && st.value === 'effective' && outstanding.value > 0,
}))

// ---- 确认 ----
const dv = ref(false)
function openDecide() {
  dv.value = true
}
async function doDecide(approve: boolean, note: string) {
  if (!d.value || !decision.value || d.value.id !== props.deductionId) return
  const fn = decision.value === 'approve' ? approveDeduction : reviewDeduction
  try {
    const x = await fn(d.value.id, { approve, note }, { silent: true })
    after(x, approve ? (x.status === 'pending_super' ? '已复核，待超管审批' : '已通过，已通知供应商（申辩期内）') : '已驳回')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 撤回 ----
const wv = ref(false)
async function doWithdraw(reason: string) {
  if (!d.value) return
  try {
    after(await withdrawDeduction(d.value.id, { reason }, { silent: true }), '已撤回')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 裁定 ----
const jv = ref(false)
const jf = reactive({ decision: 'uphold' as 'uphold' | 'amend' | 'withdraw', amount: '', note: '' })
const jerr = reactive({ amount: '', note: '' })
const jLoading = ref(false)
function openJudge() {
  Object.assign(jf, { decision: st.value === 'notified' ? 'withdraw' : 'uphold', amount: '', note: '' })
  Object.assign(jerr, { amount: '', note: '' })
  jv.value = true
}
async function doJudge() {
  if (!d.value) return false
  jerr.amount = ''
  jerr.note = jf.note.trim() ? '' : '请写裁定理由（供应商可见）'
  let amt: number | undefined
  if (jf.decision === 'amend') {
    const m = yuanFenToMicros(jf.amount)
    if (!m) jerr.amount = '请填改后的金额，精确到分'
    else if (m >= d.value.amount_micros) jerr.amount = '改后金额要小于原金额'
    else amt = m
  }
  if (jerr.amount || jerr.note) return false
  jLoading.value = true
  try {
    const x = await decideDeduction(d.value.id, { decision: jf.decision, amount_micros: amt, note: jf.note.trim() }, { silent: true })
    after(x, jf.decision === 'withdraw' ? '已撤销' : '已裁定，扣款生效')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    jLoading.value = false
  }
}

// ---- 抵扣（暂挂 / 保证金）----
const ov = ref(false)
const of = reactive({ source: 'hold' as 'hold' | 'deposit', amount: '', note: '' })
const oerr = ref('')
const oLoading = ref(false)
function openOffset(source: 'hold' | 'deposit') {
  Object.assign(of, { source, amount: '', note: '' })
  oerr.value = ''
  ov.value = true
}
const offsetMax = computed(() => {
  const s = summary.value
  const cap = of.source === 'hold' ? s?.held_posted_micros ?? 0 : Math.min(s?.deposit_held_micros ?? 0, s?.seller_deposit_micros ?? 0)
  return Math.min(cap, outstanding.value)
})
async function doOffset() {
  if (!d.value) return false
  oerr.value = ''
  let amt: number | undefined
  if (of.amount !== '') {
    const m = yuanFenToMicros(of.amount)
    if (!m) {
      oerr.value = '金额格式不对，精确到分'
      return false
    }
    amt = m
  }
  oLoading.value = true
  try {
    const x = await offsetDeduction(d.value.id, { source: of.source, amount_micros: amt, note: of.note.trim() || undefined }, { silent: true })
    after(x, of.source === 'hold' ? '已用暂挂收入抵扣追偿' : '已用履约保证金抵扣追偿')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    oLoading.value = false
  }
}

// ---- 追偿收款 ----
const rv = ref(false)
const rf = reactive({ amount: '', bank_ref: '', paid_on: '', note: '' })
const rfiles = ref<AdminUploadedFile[]>([])
const rerr = reactive<Record<string, string>>({})
const rLoading = ref(false)
function openReceipt() {
  Object.assign(rf, { amount: microsToYuanInput(outstanding.value), bank_ref: '', paid_on: dayjs().format('YYYY-MM-DD'), note: '' })
  rfiles.value = []
  Object.keys(rerr).forEach((k) => delete rerr[k])
  rv.value = true
}
async function doReceipt() {
  if (!d.value) return false
  Object.keys(rerr).forEach((k) => delete rerr[k])
  const m = yuanFenToMicros(rf.amount)
  if (!m) rerr.amount = '请填到账金额，精确到分'
  else if (m > outstanding.value) rerr.amount = '不能超过未收回的追偿应收'
  if (!rf.bank_ref.trim()) rerr.bank_ref = '请填银行流水号'
  if (!rf.paid_on) rerr.paid_on = '请选到账日期'
  if (Object.keys(rerr).length) return false
  rLoading.value = true
  try {
    const x = await registerDeductionReceipt(
      d.value.id,
      { amount_micros: m!, bank_ref: rf.bank_ref.trim(), paid_on: rf.paid_on, voucher_key: rfiles.value[0]?.key, note: rf.note.trim() || undefined },
      { silent: true },
    )
    after(x, fourEyesText('已登记追偿收款，超过复核线的批次待另一名财务复核', '已登记追偿收款'))
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    rLoading.value = false
  }
}

const isSystem = computed(() => !!d.value && DED_RULE_SYSTEM.has(d.value.rule))
const overdue = computed(() => !!d.value?.overdue_at && (d.value?.outstanding_micros ?? 0) > 0)
const evFiles = computed(() => (Array.isArray(d.value?.evidence?.files) ? (d.value!.evidence!.files as string[]) : []))
const t = (v: string | null | undefined) => formatTime(v, 'YYYY-MM-DD HH:mm')
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      扣款单 {{ d?.deduction_no ?? '' }}
      <LabelTag v-if="d" :map="DED_STATUS" :value="d.status" class="dd-ml" />
      <a-tag v-if="d?.auto" size="small" class="st-tag st-tag--blue dd-ml">系统自动生成</a-tag>
      <a-tag v-if="overdue" size="small" class="st-tag st-tag--red dd-ml">已逾期</a-tag>
    </template>
    <a-spin :loading="loading" class="dd-spin">
      <template v-if="d">
        <div class="dd-actions">
          <a-button v-if="can.review" type="primary" size="small" @click="openDecide()">{{ decision === 'approve' ? '超管审批' : admin.singleAdmin ? '财务确认' : '财务复核' }}</a-button>
          <a-button v-if="can.decide" :type="st === 'appealed' ? 'primary' : 'secondary'" size="small" @click="openJudge">{{ st === 'appealed' ? '申辩裁定' : '撤销扣款' }}</a-button>
          <a-button v-if="can.recover" size="small" @click="openOffset('hold')">以暂挂收入抵扣</a-button>
          <a-button v-if="can.recover" size="small" @click="openOffset('deposit')">以保证金抵扣</a-button>
          <a-button v-if="can.recover" size="small" @click="openReceipt">登记追偿收款</a-button>
          <a-button v-if="can.withdraw" size="small" status="danger" @click="wv = true">撤回</a-button>
        </div>
        <a-alert v-if="overdue" type="error" class="dd-gap">
          已逾期，未收回 <Money :value="d.outstanding_micros" :tooltip="false" />（付款期限 {{ t(d.pay_due_at) }}）。系统每日自动抵扣（暂挂收入、已结束采购单的保证金），结清前供应商暂停结算与转入余额。
        </a-alert>
        <a-alert v-else-if="d.status === 'effective' && d.outstanding_micros > 0 && d.pay_due_at" class="dd-gap">
          付款期限 {{ t(d.pay_due_at) }}；到期仍未收回的会自动抵扣并限制供应商结算。
        </a-alert>
        <a-alert v-if="d.status === 'notified'" class="dd-gap">
          申辩期至 {{ t(d.appeal_deadline) }}（{{ dayjs(d.appeal_deadline).isAfter(dayjs()) ? `剩余 ${dayjs(d.appeal_deadline).diff(dayjs(), 'hour')} 小时` : '已到期' }}），期满未申辩自动生效（未开启自动生效时需手动确认），到期前 24 小时提醒供应商。
        </a-alert>
        <a-alert v-if="d.status === 'appealed'" type="warning" class="dd-gap">
          供应商 {{ t(d.appealed_at) }} 申辩：{{ d.appeal_reason }}
          <div v-if="d.appeal_files?.length"><FileLink :file-keys="d.appeal_files" text="申辩材料" /></div>
        </a-alert>

        <a-descriptions :column="2" size="medium" bordered class="dd-gap">
          <a-descriptions-item label="采购单"><span class="st-num">{{ d.po_no }}</span></a-descriptions-item>
          <a-descriptions-item label="供应商">{{ d.supplier?.display_name ?? '—' }}</a-descriptions-item>
          <a-descriptions-item label="规则">{{ DED_RULE[d.rule] ?? d.rule }}</a-descriptions-item>
          <a-descriptions-item label="认定时段"><span class="st-num">{{ t(d.period_from) }} ~ {{ t(d.period_to) }}</span></a-descriptions-item>
          <a-descriptions-item label="计算金额"><Money :value="d.calc_amount_micros" /></a-descriptions-item>
          <a-descriptions-item label="扣款金额"><Money :value="d.amount_micros" /></a-descriptions-item>
          <a-descriptions-item label="原因" :span="2">{{ d.reason }}</a-descriptions-item>
          <a-descriptions-item v-if="d.source_report_id" label="来源验真报告" :span="2"><span class="st-num">{{ d.source_report_id }}</span></a-descriptions-item>
          <a-descriptions-item v-if="d.statement_id" label="来源采购对账单" :span="2">
            <span class="st-num">{{ d.statement_no ?? d.statement_id }}</span>
            <span class="dd-s">（对账单净额为负，确认时转为追偿应收；不计入扣款合计，不走申辩）</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="d.refund_payment_id" label="来源退还批次" :span="2">
            <a-link @click="openRefundBatch">去采购单付款记录查看</a-link>
            <span class="dd-s">（退还未用预付过了到账期限仍未到账，转为追偿应收；不计入扣款合计，不走申辩）</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="d.pay_due_at" label="付款期限"><span class="st-num">{{ t(d.pay_due_at) }}</span></a-descriptions-item>
          <a-descriptions-item v-if="d.overdue_at" label="标为逾期"><span class="st-num">{{ t(d.overdue_at) }}</span></a-descriptions-item>
        </a-descriptions>

        <div v-if="d.basis && !isSystem" class="dd-box dd-gap">
          <div class="dd-h">计算依据</div>
          <div class="dd-kv"><span>时段采购成本（基数）</span><Money :value="d.basis.base_cost_micros" trim /><span class="dd-s">{{ d.basis.base_records }} 条用量</span></div>
          <div class="dd-kv"><span>比例</span><b class="st-num">{{ ppmPct(d.basis.ratio_ppm) }}</b>
            <span v-if="d.basis.availability_steps !== undefined" class="dd-s">低于目标 {{ d.basis.availability_steps }} 档</span>
            <span v-if="d.basis.response_breached?.length" class="dd-s">{{ breachText(d.basis.response_breached) }}</span>
          </div>
          <div class="dd-s">{{ d.basis.explain }}</div>
        </div>

        <div v-if="!isSystem" class="dd-box dd-gap">
          <div class="dd-h">证据</div>
          <div class="dd-pre">{{ d.evidence?.text || '—' }}</div>
          <FileLink v-if="evFiles.length" :file-keys="evFiles" text="附件" />
        </div>

        <div class="dd-box dd-gap">
          <div class="dd-h">审批与裁定</div>
          <template v-if="admin.singleAdmin">
            <div class="dd-s">经办 {{ d.created_by ? d.created_by_name || '—' : '系统' }} · {{ t(d.approved_at || d.reviewed_at || d.created_at) }}{{ humanNote(d.review_note) ? `：${humanNote(d.review_note)}` : '' }}</div>
            <div v-if="d.decided_at" class="dd-s">裁定 · {{ t(d.decided_at) }}{{ d.decision_note ? `：${d.decision_note}` : '' }}</div>
          </template>
          <template v-else>
            <div class="dd-s">发起 {{ d.created_by ? d.created_by_name || '—' : '系统' }} · {{ t(d.created_at) }}</div>
            <div v-if="d.reviewed_by" class="dd-s">财务复核 {{ d.reviewed_by_name || '—' }} · {{ t(d.reviewed_at) }}{{ humanNote(d.review_note) ? `：${humanNote(d.review_note)}` : '' }}</div>
            <div v-if="d.needs_super" class="dd-s">超管审批 {{ d.approved_by ? `${d.approved_by_name || '—'} · ${t(d.approved_at)}` : '待审批' }}</div>
            <div v-if="d.decided_at" class="dd-s">裁定 {{ d.decided_by_name || '—' }} · {{ t(d.decided_at) }}{{ d.decision_note ? `：${d.decision_note}` : '' }}</div>
          </template>
          <div v-if="d.accepted" class="dd-s">供应商已确认扣款</div>
          <div v-if="d.effective_at" class="dd-s st-num">生效 {{ t(d.effective_at) }}</div>
        </div>

        <div v-if="d.status === 'effective'" class="dd-box dd-gap">
          <div class="dd-h">生效分摊（预付余额 → 冲抵应付 → 追偿应收）</div>
          <div class="dd-grid">
            <div><div class="dd-s">从预付余额扣</div><Money :value="d.from_prepay_micros" /></div>
            <div><div class="dd-s">冲抵平台应付</div><Money :value="d.from_payable_micros" /></div>
            <div><div class="dd-s">记追偿应收</div><Money :value="d.to_receivable_micros" /></div>
            <div>
              <div class="dd-s">已收回 / 未收回</div><Money :value="d.recovered_micros - (d.withdrawn_micros ?? 0)" /> / <Money :value="d.outstanding_micros" />
              <div v-if="d.withdrawn_micros" class="dd-s">对账单重出撤回 <Money :value="d.withdrawn_micros" :tooltip="false" />（已撤回，不计入收回金额）</div>
            </div>
          </div>
          <div class="dd-s dd-gap2">抵扣金额计入预付余额，已暂停的采购单不会自动恢复。</div>
        </div>

        <div v-if="summary" class="dd-box dd-gap">
          <div class="dd-h">供应商追偿与暂挂概况</div>
          <div class="dd-grid">
            <div><div class="dd-s">未结追偿应收（全部采购单）</div><Money :value="summary.outstanding_micros" /></div>
            <div><div class="dd-s">开放市场暂挂收入</div><Money :value="summary.held_micros" /></div>
            <div><div class="dd-s">其中已过账、可抵扣</div><Money :value="summary.held_posted_micros" /></div>
            <div><div class="dd-s">采购保证金在平台 / 保证金科目余额</div><Money :value="summary.deposit_held_micros" /> / <Money :value="summary.seller_deposit_micros" /></div>
          </div>
          <div class="dd-s dd-gap2">存在未结追偿应收时，供应商开放市场应结收入将按金额自动暂挂，收回或抵扣后自动解除。</div>
        </div>


        <div v-if="d.recovery?.length" class="dd-gap">
          <div class="dd-h">追偿台账</div>
          <a-table row-key="created_at" :data="d.recovery" :pagination="false" size="small">
            <template #columns>
              <a-table-column title="时间" :width="150"><template #cell="{ record }"><span class="st-num">{{ t(record.created_at) }}</span></template></a-table-column>
              <a-table-column title="类型" :width="170"><template #cell="{ record }">{{ RECOVERY_KIND[record.kind] ?? record.kind }}</template></a-table-column>
              <a-table-column title="金额" :width="130" align="right"><template #cell="{ record }"><Money :value="record.amount_micros" signed /></template></a-table-column>
              <a-table-column title="说明"><template #cell="{ record }"><span class="dd-s">{{ record.note || record.ref_id || '—' }}</span></template></a-table-column>
            </template>
          </a-table>
        </div>
      </template>
    </a-spin>

    <DecideModal
      v-model:visible="dv"
      :title="decision === 'approve' ? '超管审批扣款' : '财务确认扣款'"
      :tip="decision === 'approve' || admin.singleAdmin ? '通过后通知供应商，进入申辩期，期满未申辩自动生效。' : '复核通过后，超过审批线的扣款由超管审批，其余直接通知供应商。'"
      reject-text="驳回"
      :submit="doDecide"
    />
    <ReasonModal v-model:visible="wv" title="撤回扣款单" tip="只能撤回自己发起、财务还没复核的扣款单；复核之后请由财务裁定撤销。" label="撤回原因" danger :submit="doWithdraw" />

    <a-modal :mask-closable="false" v-model:visible="jv" :title="st === 'appealed' ? '申辩裁定' : '撤销扣款'" :width="560" :ok-loading="jLoading" :on-before-ok="doJudge" unmount-on-close>
      <a-alert class="dd-gap">{{ fourEyesText('裁定人不能是发起人。', '') }}维持或改金额即生效，依次从预付余额、应付款中抵扣，不足部分转为追偿；撤销则不扣款。供应商未申辩的只能撤销。</a-alert>
      <a-form layout="vertical" :model="jf">
        <a-form-item label="结论" required>
          <a-radio-group v-model="jf.decision" type="button">
            <a-radio value="uphold" :disabled="st !== 'appealed'">维持原金额</a-radio>
            <a-radio value="amend" :disabled="st !== 'appealed'">改金额</a-radio>
            <a-radio value="withdraw">{{ st === 'appealed' ? '申辩成立，撤销' : '撤销' }}</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item v-if="jf.decision === 'amend'" label="改后金额（元）" required :validate-status="jerr.amount ? 'error' : undefined" :help="jerr.amount || `原金额 ¥${microsToYuanInput(d?.amount_micros)}`">
          <a-input v-model="jf.amount" placeholder="精确到分" />
        </a-form-item>
        <a-form-item label="裁定理由（供应商可见）" required :validate-status="jerr.note ? 'error' : undefined" :help="jerr.note || undefined">
          <a-textarea v-model="jf.note" :max-length="1000" :auto-size="{ minRows: 3, maxRows: 6 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal :mask-closable="false" v-model:visible="ov" :title="of.source === 'hold' ? '以暂挂收入抵扣追偿' : '以履约保证金抵扣追偿'" :width="520" :ok-loading="oLoading" :on-before-ok="doOffset" unmount-on-close>
      <a-alert class="dd-gap">
        <template v-if="of.source === 'hold'">将供应商已入账的暂挂收入用于抵扣追偿，立即生效。</template>
        <template v-else>从这张采购单收取的履约保证金里抵扣（保证金科目与开放市场共用，以科目实际余额为限）。</template>
        本次最多可抵 <Money :value="offsetMax" />（未收回 <Money :value="outstanding" />）。
      </a-alert>
      <a-form layout="vertical" :model="of">
        <a-form-item label="抵扣金额（元）" :validate-status="oerr ? 'error' : undefined" :help="oerr || '不填 = 能抵的最大额'">
          <a-input v-model="of.amount" placeholder="精确到分" />
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="of.note" :max-length="500" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal :mask-closable="false" v-model:visible="rv" title="登记追偿收款" :width="560" ok-text="确认已到账" :ok-loading="rLoading" :on-before-ok="doReceipt" unmount-on-close>
      <a-alert class="dd-gap">供应商把扣款付回平台。系统生成一笔「追偿收款」付款批次并登记；{{ fourEyesText('单笔超过复核线须由另一名财务在审批中心复核后生效。', '') }}</a-alert>
      <a-form layout="vertical" :model="rf">
        <a-form-item label="到账金额（元）" required :validate-status="rerr.amount ? 'error' : undefined" :help="rerr.amount || undefined">
          <a-input v-model="rf.amount" />
        </a-form-item>
        <a-form-item label="银行流水号" required :validate-status="rerr.bank_ref ? 'error' : undefined" :help="rerr.bank_ref || undefined">
          <a-input v-model="rf.bank_ref" :max-length="128" />
        </a-form-item>
        <a-form-item label="到账日期" required :validate-status="rerr.paid_on ? 'error' : undefined" :help="rerr.paid_on || undefined">
          <a-date-picker v-model="rf.paid_on" value-format="YYYY-MM-DD" style="width: 100%" />
        </a-form-item>
        <a-form-item label="银行回单（选填）">
          <AdminUpload v-model="rfiles" purpose="payout_voucher" />
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="rf.note" :max-length="500" />
        </a-form-item>
      </a-form>
    </a-modal>
  </a-drawer>
</template>

<style scoped>
.dd-spin { display: block; }
.dd-ml { margin-left: 8px; }
.dd-gap { margin-bottom: 12px; }
.dd-gap2 { margin-top: 8px; }
.dd-actions { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; }
.dd-actions:empty { display: none; }
.dd-box { background: var(--st-bg-page); border-radius: var(--st-radius-input); padding: 10px 12px; display: flex; flex-direction: column; gap: 4px; }
.dd-h { font-size: 13px; font-weight: 600; color: var(--st-text-1); margin-bottom: 4px; }
.dd-kv { display: flex; gap: 10px; align-items: baseline; font-size: 13px; color: var(--st-text-2); }
.dd-kv b { color: var(--st-text-1); }
.dd-s { font-size: 12px; color: var(--st-text-3); }
.dd-pre { white-space: pre-wrap; font-size: 13px; }
.dd-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px 16px; font-size: 13px; }
</style>
