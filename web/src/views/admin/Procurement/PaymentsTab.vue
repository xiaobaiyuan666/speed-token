<script setup lang="ts">
/**
 * 收付台账：待登记批次、待复核登记、登记失败、已完成（凭证）、计划中（分批预付未到触发线、追加预付待审批）。
 * 类型：预付（平台付给供应商）、退还未用预付（供应商付回平台）、结清应付（后付、超额、穿透）。
 * 登记、复核、登记失败由财务操作；多人模式下单笔超过复核线的登记须另一名财务复核。
 * 第二步加：收取履约保证金（供应商 → 平台，未到账不能登记预付）、退还履约保证金（单子关闭且没有欠款后系统生成）、
 * 追偿收款（供应商把质量扣款付回平台，由扣款单「登记追偿收款」生成）。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  approvePOTopUp,
  reviewPOPayment,
  failPOPayment,
  getPurchaseOrder,
  listPOPayments,
  type POPayment,
  type POPaymentKind,
  type POPaymentStatus,
  type PayoutSnapshot,
} from '@/api/admin/procurement'
import { formatTime } from '@/utils/format'
import { toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import FileLink from '../admin2/FileLink.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import RegisterPaymentModal from './RegisterPaymentModal.vue'
import DeductionDrawer from './DeductionDrawer.vue'
import DecideModal from './DecideModal.vue'
import { paymentDecision } from './approvals'
import { PAY_INCOMING, PAY_KIND2, paymentStatusMap } from './labels'

const props = defineProps<{ poId?: string; initialKind?: string; todo?: 'payment' | 'topup' }>()
const emit = defineEmits<{ changed: [] }>()
const router = useRouter()
const admin = useAdminSessionStore()
const isFinance = computed(() => admin.hasRole(['finance']))

const route = useRoute()
const status = route.query.tab === 'payments' && (route.query.status === 'pending_review' || route.query.status === 'planned') ? route.query.status : 'due'
const filters = reactive({ status: (props.poId ? '' : status) as POPaymentStatus | '', kind: (props.initialKind ?? '') as POPaymentKind | '' })
const list = usePaged<POPayment>((pq) =>
  listPOPayments({ ...pq, todo: props.todo, status: props.todo ? undefined : filters.status || undefined, kind: filters.kind || undefined, po_id: props.poId || undefined }),
)
function search() {
  list.reload()
}
function refresh() {
  list.load(props.todo && list.pager.current > 1 && list.items.value.length === 1 ? list.pager.current - 1 : list.pager.current)
  emit('changed')
}

const reviewing = ref<POPayment | null>(null)
const decisionOpen = ref(false)
const isTopUp = computed(() => reviewing.value?.top_up_pending === true)
const reviewingIncoming = computed(() => PAY_INCOMING.has(reviewing.value?.kind ?? ''))
const reviewTip = computed(() => {
  if (isTopUp.value) return '通过后增加预付总额并生成待付款批次，实际付款仍须另行登记。'
  if (reviewingIncoming.value) return '请核对平台收款账户的到账金额、银行流水号、日期与回单。'
  return '请对照网银记录，核实金额、银行流水号、日期与回单。'
})
function openReview(record: POPayment) {
  reviewing.value = record
  decisionOpen.value = true
}
async function decidePayment(approve: boolean, note: string) {
  const payment = reviewing.value
  if (!payment) return
  const action = paymentDecision(admin, payment)
  if (!action) return
  const fn = action === 'topup' ? approvePOTopUp : reviewPOPayment
  try {
    const result = await fn(payment.id, { approve, note }, { silent: true })
    if (action === 'topup') Message.success(approve ? '追加预付已通过，待登记付款' : '追加预付已驳回')
    else Message.success(approve ? '复核通过，登记已生效' : result.status === 'canceled' ? '登记已驳回，批次已取消' : '登记已驳回，待重新登记')
    refresh()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// 逾期转成的追偿单：直接在这里打开，登记补付的款或手工抵扣
const dedId = ref<string | null>(null)
const dedVisible = ref(false)
function openDeduction(id: string) {
  dedId.value = id
  dedVisible.value = true
}

const current = ref<POPayment | null>(null)
const payout = ref<PayoutSnapshot | null>(null)
const regVisible = ref(false)
const failVisible = ref(false)
async function openRegister(r: POPayment) {
  current.value = r
  payout.value = null
  regVisible.value = true
  if (PAY_INCOMING.has(r.kind)) return
  try {
    payout.value = (await getPurchaseOrder(r.purchase_order_id, { silent: true })).payout_account
  } catch {
    payout.value = null
  }
}
function openFail(r: POPayment) {
  current.value = r
  failVisible.value = true
}
async function doFail(reason: string) {
  if (!current.value) return
  try {
    await failPOPayment(current.value.id, { reason }, { silent: true })
    Message.success('已登记失败，可修正后重新登记')
    refresh()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
const canRegister = (r: POPayment) => isFinance.value && (r.status === 'due' || r.status === 'failed') && !r.top_up_pending
const canFail = (r: POPayment) => isFinance.value && (r.status === 'due' || r.status === 'pending_review')

// 从「确认发票」成功提示的「去登记付款」进来（?register=付款批次 ID）：直接打开登记弹窗，金额与收款账户已带好
async function openFromQuery() {
  if (props.todo || props.poId) return
  const want = typeof route.query.register === 'string' ? route.query.register : ''
  if (!want) return
  let hit = list.items.value.find((x) => x.id === want)
  if (!hit) {
    try {
      hit = (await listPOPayments({ status: 'due', page_size: 100 }, { silent: true })).items.find((x) => x.id === want)
    } catch {
      hit = undefined
    }
  }
  if (hit && isFinance.value) void openRegister(hit)
  else if (!hit) Message.info('该批次已不在待登记列表中，请核对当前状态')
}
onMounted(async () => {
  await list.reload()
  await openFromQuery()
})
watch(
  () => route.query.register,
  (v, old) => {
    if (v && v !== old) {
      list.reload()
      void openFromQuery()
    }
  },
)
defineExpose({ refresh: () => list.load() })
</script>

<template>
  <div>
    <a-form v-if="todo !== 'topup'" :model="filters" layout="inline" class="pt-filter">
      <a-form-item v-if="!todo" label="状态">
        <a-radio-group v-model="filters.status" type="button" @change="search">
          <a-radio value="due">{{ filters.kind ? paymentStatusMap(filters.kind).due.label : '待登记' }}</a-radio>
          <a-radio value="pending_review">待复核</a-radio>
          <a-radio value="failed">登记失败</a-radio>
          <a-radio value="done">已完成</a-radio>
          <a-radio value="planned">计划中</a-radio>
          <a-radio value="">全部</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item label="类型">
        <a-select v-model="filters.kind" allow-clear placeholder="全部" style="width: 150px" @change="search">
          <a-option value="prepay">预付</a-option>
          <a-option value="refund">退还未用预付</a-option>
          <a-option value="payable_settle">结清应付</a-option>
          <a-option value="deposit_in">收取履约保证金</a-option>
          <a-option value="deposit_refund">退还履约保证金</a-option>
          <a-option value="recovery">追偿收款</a-option>
        </a-select>
      </a-form-item>
    </a-form>
    <a-table size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1420 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty>
        <a-empty :description="list.error.value ? '加载失败，请重试' : '没有记录'" />
      </template>
      <template #columns>
        <a-table-column v-if="!poId" title="采购单" :width="200">
          <template #cell="{ record }"><a-link @click="router.push(`/admin/procurement/orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link></template>
        </a-table-column>
        <a-table-column title="批次" :width="170">
          <template #cell="{ record }">
            {{ PAY_KIND2[record.kind] ?? record.kind }} 第 {{ record.batch_no }} 批
            <a-tag v-if="record.top_up" size="small" class="st-tag st-tag--blue">追加</a-tag>
            <div class="pt-s">{{ PAY_INCOMING.has(record.kind) ? '供应商 → 平台' : '平台 → 供应商' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="金额" :width="130" align="right"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
        <a-table-column title="状态" :width="150">
          <template #cell="{ record }">
            <LabelTag :map="paymentStatusMap(record.kind)" :value="record.status" />
            <div v-if="record.top_up_pending" class="pt-s">{{ record.top_up_super ? '追加预付待超管审批' : '追加预付待审批' }}</div>
            <div v-if="record.fail_reason" class="pt-warn">{{ record.fail_reason }}</div>
            <div v-if="record.overdue_deduction_id" class="pt-warn">
              逾期未到账，已转追偿 <a-link @click="openDeduction(record.overdue_deduction_id)">查看追偿单</a-link>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="应付日 / 到账期限" :width="130">
          <template #cell="{ record }">
            {{ formatTime(record.due_at, 'YYYY-MM-DD') }}
            <!-- 退还未用预付的到账期限，过期仍未到账转追偿 -->
            <div v-if="record.deadline_at" :class="['due', 'failed'].includes(record.status) && dayjs(record.deadline_at).isBefore(dayjs()) ? 'pt-warn' : 'pt-s'">
              期限 {{ formatTime(record.deadline_at, 'MM-DD HH:mm') }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="银行流水号 / 日期" :width="200">
          <template #cell="{ record }">
            <span class="st-num">{{ record.bank_ref || '—' }}</span>
            <div class="pt-s">{{ record.paid_on || '' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="回单" :width="80"><template #cell="{ record }"><FileLink :file-key="record.voucher_key" /></template></a-table-column>
        <a-table-column title="登记 / 复核" :width="220">
          <template #cell="{ record }">
            <div v-if="record.top_up && !admin.singleAdmin" class="pt-s">申请 {{ record.requested_by_name || '—' }} · {{ formatTime(record.created_at, 'MM-DD HH:mm') }}</div>
            <div v-if="record.registered_by" class="pt-s">登记<template v-if="!admin.singleAdmin"> {{ record.registered_by_name || '—' }}</template> · {{ formatTime(record.registered_at, 'MM-DD HH:mm') }}</div>
            <div v-if="record.reviewed_by" class="pt-s">复核<template v-if="!admin.singleAdmin"> {{ record.reviewed_by_name || '—' }}</template> · {{ formatTime(record.reviewed_at, 'MM-DD HH:mm') }}</div>
            <span v-if="!record.top_up && !record.registered_by && !record.reviewed_by" class="pt-s">—</span>
          </template>
        </a-table-column>
        <a-table-column title="备注" :width="180"><template #cell="{ record }"><span class="pt-s">{{ record.note || '—' }}</span></template></a-table-column>
        <a-table-column title="操作" :width="174" fixed="right">
          <template #cell="{ record }">
            <a-space>
              <a-link v-if="paymentDecision(admin, record)" @click="openReview(record)">{{ record.top_up_pending ? '审批追加' : '复核登记' }}</a-link>
              <a-link v-if="canRegister(record)" @click="openRegister(record)">{{ PAY_INCOMING.has(record.kind) ? '登记到账' : '登记付款' }}</a-link>
              <a-link v-if="!todo && canFail(record)" status="danger" @click="openFail(record)">登记失败</a-link>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <RegisterPaymentModal v-model:visible="regVisible" :payment="current" :payout="payout" @done="refresh" />
    <DecideModal v-model:visible="decisionOpen" :title="isTopUp ? '追加预付审批' : reviewingIncoming ? '到账登记复核' : '付款登记复核'"
      :tip="reviewTip"
      :required-note-length="reviewing?.top_up_related ? 5 : 0" reject-text="驳回" :submit="decidePayment">
      <a-descriptions v-if="reviewing" :column="1" size="small" bordered class="pt-filter">
        <a-descriptions-item label="批次">{{ reviewing.po_no }} · {{ PAY_KIND2[reviewing.kind] }} 第 {{ reviewing.batch_no }} 批</a-descriptions-item>
        <a-descriptions-item label="金额"><Money :value="reviewing.amount_micros" /></a-descriptions-item>
        <template v-if="isTopUp">
          <a-descriptions-item label="预付总额" v-if="reviewing.prepay_total_micros != null">
            <Money :value="reviewing.prepay_total_micros" /> → <Money :value="reviewing.prepay_total_micros + reviewing.amount_micros" />
          </a-descriptions-item>
          <a-descriptions-item label="申请人">{{ reviewing.requested_by_name || '—' }}</a-descriptions-item>
          <a-descriptions-item v-if="reviewing.top_up_related" label="关联核对">命中关联，请写明追加预付的理由，至少 5 个字。</a-descriptions-item>
        </template>
        <template v-else>
          <a-descriptions-item label="登记人">{{ reviewing.registered_by_name || '—' }}</a-descriptions-item>
          <a-descriptions-item label="银行流水号">{{ reviewing.bank_ref || '—' }} · {{ reviewing.paid_on }}</a-descriptions-item>
          <a-descriptions-item label="回单"><FileLink :file-key="reviewing.voucher_key" /></a-descriptions-item>
        </template>
        <a-descriptions-item label="说明">{{ reviewing.note || '—' }}</a-descriptions-item>
      </a-descriptions>
    </DecideModal>
    <ReasonModal
      v-model:visible="failVisible"
      title="登记失败"
      :tip="PAY_INCOMING.has(current?.kind ?? '') ? '如款项未到账或被退回，请填写原因。核实后可重新登记到账。' : '付错账户、退票等。登记失败后该批次可修正后重新登记；已生效的付款不能在这里撤销。'"
      label="失败原因"
      danger
      :submit="doFail"
    />
    <DeductionDrawer v-model:visible="dedVisible" :deduction-id="dedId" @changed="refresh" />
  </div>
</template>

<style scoped>
.pt-filter { margin-bottom: 12px; }
.pt-s { font-size: 12px; color: var(--st-text-3); }
.pt-warn { font-size: 12px; color: var(--st-danger); }
</style>
