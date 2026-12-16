<script setup lang="ts">
/**
 * 采购单详情（运营、财务、超管）：/admin/procurement/orders/:id。
 * 看板：预付余额、已抵扣、应付、销售额与毛利、可用天数；近 30 天消耗曲线；基本信息与审批记录；采购行与关联的平台采购挂牌；
 * 状态时间线、付款记录（可登记）、预付台账。
 * 操作按角色与状态出现（后端同样校验）：
 *   运营：编辑 / 提交、取消、追加预付、发起售价调整
 *   财务：采购单复核、超额开关、新建应付结清批次、登记付款与复核
 *   超管：升级审批、终止（剩余预付退还）
 * 第二步：
 *   页签「扣款与追偿」（发起扣款、复核、裁定、抵扣、收款）、「保证金」（要求 / 到账 / 抵扣 / 退还与相关付款批次）、「对账单与发票」（后付、允许超额的单子）；
 *   供应商卖家等级与提示（观察：预付上限按系数、到期不顺延；暂停：挂牌已暂停、提示发起终止）；
 *   建议终止、下一批按等级系数暂缓、保证金未到账的提示；采购行显示参考价折扣定价与锁定的参考价快照；结构化扣款规则。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import {
  approvePurchaseOrder,
  reviewPurchaseOrder,
  cancelPurchaseOrder,
  createPayableSettlement,
  getPOPrecheck,
  getPurchaseOrder2,
  listPurchaseOrderLedger,
  requestPrepayTopUp2,
  setPurchaseOrderOverage,
  submitPurchaseOrder2,
  terminatePurchaseOrder,
  type Checklist,
  type PODetail2,
  type POItem,
  type POItem2,
  type POLedgerRow,
} from '@/api/admin/procurement'
import { formatDate, formatNumber, formatTime } from '@/utils/format'
import { errMsg, toastErr, up } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import LabelTag from './admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import ConsumptionChart from './Procurement/ConsumptionChart.vue'
import CostDrawer from './Procurement/CostDrawer.vue'
import { readPurchaseFocus } from './Procurement/costs'
import ChecklistPanel from './Procurement/ChecklistPanel.vue'
import DecideModal from './Procurement/DecideModal.vue'
import { orderDecision } from './Procurement/approvals'
import PaymentsTab from './Procurement/PaymentsTab.vue'
import SalePriceModal from './Procurement/SalePriceModal.vue'
import DeductionsPanel from './Procurement/DeductionsPanel.vue'
import StatementsPanel from './Procurement/StatementsPanel.vue'
import SupplierGrade from './Procurement/SupplierGrade.vue'
import {
  DATA_REGION,
  DATA_RETENTION,
  discountText,
  eventLabel2,
  GRADE_HINT,
  LEDGER_KIND2,
  ppmPct,
  PAYMENT_TERMS,
  PO_STATUS,
  poStatusLabel,
  prices4Full,
  prices4Text,
  SUPPLIER_TYPE,
  UNUSED_POLICY,
  yuanFenToMicros,
} from './Procurement/labels'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()
const todos = useAdminTodosStore()
const id = computed(() => String(route.params.id))
const po = ref<PODetail2 | null>(null)
const loading = ref(false)

async function load() {
  const target = id.value
  loading.value = true
  try {
    const result = await getPurchaseOrder2(target)
    if (target === id.value) po.value = result
  } catch {
    // http 层已提示
  } finally {
    if (target === id.value) loading.value = false
  }
}
onMounted(async () => {
  await load()
  // 编辑页「保存并提交」跳过来时直接打开提交确认
  if (route.query.submit === '1' && po.value?.status === 'draft') {
    router.replace({ query: { ...route.query, submit: undefined } })
    void openSubmit()
  }
})
watch(id, () => {
  po.value = null
  submitVisible.value = false
  decisionOpen.value = false
  void load()
})

const isOps = computed(() => admin.hasRole(['ops']))
const isFinance = computed(() => admin.hasRole(['finance']))
const isSuper = computed(() => admin.role === 'super')
const st = computed(() => po.value?.status ?? '')
const isPrepay = computed(() => po.value?.payment_terms !== 'postpay_monthly')
const ended = computed(() => ['settling', 'closed', 'terminated', 'canceled'].includes(st.value))
const running = computed(() => ['going_live', 'active', 'exhausted'].includes(st.value))

const can = computed(() => {
  const p = po.value
  if (!p) return {} as Record<string, boolean>
  return {
    edit: isOps.value && p.status === 'draft',
    submit: isOps.value && p.status === 'draft',
    cancel: isOps.value && ['draft', 'approving', 'supplier_confirming', 'paying'].includes(p.status) && p.prepay_paid_micros === 0,
    terminate: isSuper.value && ['paying', 'going_live', 'active', 'exhausted'].includes(p.status),
    topUp: isOps.value && isPrepay.value && running.value,
    overage: isFinance.value && isPrepay.value && !ended.value && p.status !== 'draft',
    payable: isFinance.value && p.payable_balance_micros > 0 && !p.quality?.statement_scope, // 对账单范围内只按对账单付款
    salePrice: isOps.value && p.status !== 'draft' && !ended.value,
  }
})

function done(msg: string) {
  Message.success(msg)
  load()
  payRef.value?.refresh()
}

// ---- 提交与分级审批 ----
// 先跑系统预检：有黄 / 红项列出来，勾选「已知悉」才能提交（红项后端照样拦）；命中关联或有售价下限豁免要写提交说明（至少 5 个字，记进时间线）
const RELATED_VIA: Record<string, string> = { phone: '手机号相同', identity: '身份证号相同', user: '本人平台账号', account: '账户相同', device: '设备相同', uscc: '信用代码相同', manual: '人工确认' }
const relatedVia = (v: string[]) => (v.length ? v.map((x) => RELATED_VIA[x] || x).join('、') : '同组成员')
const submitVisible = ref(false)
const precheck = ref<Checklist | null>(null)
const precheckLoading = ref(false)
const submitForm = reactive({ ack: false, note: '' })
const submitErr = reactive({ ack: '', note: '' })
const submitLoading = ref(false)
const warnItems = computed(() => (precheck.value?.items ?? []).filter((x) => x.status === 'warn' || x.status === 'fail'))
const hasOverride = computed(() => (po.value?.items ?? []).some((it) => it.sale_floor_override))
const relatedWarn = computed(() => (precheck.value?.items ?? []).some((x) => x.key === 'related' && x.status !== 'pass'))
const needsNote = computed(() => admin.singleAdmin && (hasOverride.value || relatedWarn.value || !!po.value?.related_hit))
const decision = computed(() => po.value && orderDecision(admin, po.value))
const decisionOpen = ref(false)
const decisionTitle = computed(() => decision.value === 'approve' ? '超管审批' : '财务复核')
const submitTitle = computed(() => admin.singleAdmin ? '提交并发给供应商' : '提交财务复核')
const returnTo = computed(() => route.query.from === 'review' || route.query.from === 'approve'
  ? { tab: 'approvals', sub: route.query.from } : { tab: 'orders' })
async function openDecision() {
  if (!decision.value || precheckLoading.value) return
  const target = id.value
  precheckLoading.value = true
  try {
    const result = await getPOPrecheck(target, { silent: true })
    if (target !== id.value) return
    const block = result.items?.find(x => x.status === 'fail' && (x.key === 'related' || x.key === 'separation'))
    if (block) {
      Message.warning(block.detail)
      return
    }
    precheck.value = result
    decisionOpen.value = true
  } catch (e) {
    toastErr(e)
  } finally {
    precheckLoading.value = false
  }
}
async function decideOrder(approve: boolean, note: string) {
  if (!decision.value || !po.value || po.value.id !== id.value) return
  const fn = decision.value === 'approve' ? approvePurchaseOrder : reviewPurchaseOrder
  try {
    const result = await fn(po.value.id, { approve, note }, { silent: true })
    if (result.id === id.value) po.value = result
    void todos.load()
    Message.success(!approve ? '已退回草稿' : result.status === 'approving' ? '已复核，待超管审批' : '已通过，已发给供应商确认签署')
  } catch (e) {
    toastErr(e)
    throw e
  }
}
async function openSubmit() {
  submitForm.ack = false
  submitForm.note = ''
  submitErr.ack = ''
  submitErr.note = ''
  precheck.value = null
  submitVisible.value = true
  precheckLoading.value = true
  try {
    const target = id.value
    const result = await getPOPrecheck(target, { silent: true })
    if (target === id.value) precheck.value = result
  } catch (e) {
    toastErr(e)
    submitVisible.value = false
  } finally {
    precheckLoading.value = false
  }
}
async function doSubmit() {
  if (precheckLoading.value || submitLoading.value) return false
  submitErr.ack = admin.singleAdmin && warnItems.value.length && !submitForm.ack ? '请先核对黄 / 红项并勾选「已知悉」' : ''
  submitErr.note = needsNote.value && [...submitForm.note.trim()].length < 5 ? '命中关联或有售价下限豁免，请写明继续采购的理由（至少 5 个字）' : ''
  if (submitErr.ack || submitErr.note) return false
  submitLoading.value = true
  try {
    const d = await submitPurchaseOrder2(id.value, { note: submitForm.note.trim() || undefined, confirm: submitForm.ack }, { silent: true })
    if (d.id === id.value) po.value = d
    void todos.load()
    Message.success(d.status === 'supplier_confirming' ? '已提交，已发给供应商确认签署' : d.needs_super ? '已提交，待财务复核后再经超管审批' : '已提交，待财务复核')
    return true
  } catch (e) {
    // 服务端复查预检时多出了黄 / 红项：刷新清单，让发起人看完勾选后再提交
    if (errMsg(e).includes('系统预检')) {
      try {
        precheck.value = await getPOPrecheck(id.value, { silent: true })
        submitForm.ack = false
        submitErr.ack = '预检项目有变化，请重新核对后勾选「已知悉」'
        return false
      } catch {
        /* 拉不到清单就走通用提示 */
      }
    }
    toastErr(e)
    return false
  } finally {
    submitLoading.value = false
  }
}

// ---- 取消 / 终止 ----
const cancelVisible = ref(false)
const terminateVisible = ref(false)
async function doCancel(reason: string) {
  try {
    po.value = (await cancelPurchaseOrder(id.value, { reason }, { silent: true })) as PODetail2
    Message.success('已取消')
  } catch (e) {
    toastErr(e)
    throw e
  }
}
async function doTerminate(reason: string) {
  try {
    po.value = (await terminatePurchaseOrder(id.value, { reason }, { silent: true })) as PODetail2
    done('已终止：平台采购挂牌下架，剩余预付生成退还批次')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 超额 ----
function toggleOverage() {
  const p = po.value
  if (!p) return
  const next = !p.overage_allowed
  Modal.confirm({
    title: next ? '改为允许超额' : '改为不允许超额',
    content: next
      ? p.quality.statement_scope
        ? '预付用完后平台采购挂牌继续卖，超出部分按采购价记应付、按月出采购对账单。已用完暂停的会立即恢复。'
        : '预付用完后平台采购挂牌继续卖，超出部分按采购价记应付。从现在起这张单按月出采购对账单（现有应付记第一张的期初，不补以前的月份），之后应付只按对账单付款、不能再直接结清，关掉超额也一样。已用完暂停的会立即恢复。'
      : '预付余额到 0 时平台采购挂牌自动暂停。当前余额已为 0 的会立即暂停。已出的应付仍按采购对账单付款。',
    onOk: async () => {
      try {
        po.value = (await setPurchaseOrderOverage(id.value, { allowed: next }, { silent: true })) as PODetail2
        Message.success('已修改')
      } catch (e) {
        toastErr(e)
      }
    },
  })
}

// ---- 追加预付 / 应付结清 ----
const amountVisible = ref(false)
const amountMode = ref<'topup' | 'payable'>('topup')
const amountForm = reactive({ amount: '', note: '' })
const amountErr = reactive({ amount: '', note: '' })
const amountLoading = ref(false)
function openAmount(mode: 'topup' | 'payable') {
  amountMode.value = mode
  amountForm.amount = ''
  amountForm.note = ''
  amountErr.amount = ''
  amountErr.note = ''
  amountVisible.value = true
}
async function submitAmount() {
  const v = yuanFenToMicros(amountForm.amount)
  amountErr.amount = v ? '' : '请填写金额，精确到分'
  amountErr.note = amountMode.value === 'topup' && !amountForm.note.trim() ? '请写明追加原因' : ''
  if (amountErr.amount || amountErr.note) return false
  amountLoading.value = true
  try {
    if (amountMode.value === 'topup') {
      po.value = await requestPrepayTopUp2(id.value, { amount_micros: v!, reason: amountForm.note.trim() }, { silent: true })
      done(admin.singleAdmin ? '已追加预付，已生成待付款批次' : '已申请追加预付，待审批')
    } else {
      po.value = (await createPayableSettlement(id.value, { amount_micros: v!, note: amountForm.note.trim() }, { silent: true })) as PODetail2
      done('已新建应付结清批次，请在付款记录里登记付款')
    }
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    amountLoading.value = false
  }
}

// ---- 售价 ----
const priceItem = ref<POItem | null>(null)
const priceVisible = ref(false)
function openPrice(it: POItem) {
  priceItem.value = it
  priceVisible.value = true
}

// ---- 台账 ----
// 从扣款单抽屉「去采购单付款记录查看」等处带 ?tab= 进来时直接打开那个页签
const tab = ref(['payments', 'deductions'].includes(String(route.query.tab ?? '')) ? String(route.query.tab) : 'timeline')
const ledger = usePaged<POLedgerRow>((pq) => listPurchaseOrderLedger(id.value, pq))
const ledgerArea = ref<HTMLElement>()
const costFocus = computed(() => readPurchaseFocus(route.query))
function closeCosts() {
  return router.replace({ query: { ...route.query, costs: undefined, usage_id: undefined, request_time: undefined } })
}
async function showLedger() {
  await closeCosts()
  if (tab.value === 'ledger') void ledger.reload()
  else tab.value = 'ledger'
  await nextTick()
  ledgerArea.value?.scrollIntoView({ block: 'start' })
}
watch(tab, (t) => {
  if (t === 'ledger') ledger.reload()
})
const showStatements = computed(() => !!po.value && (po.value.quality.statement_scope || po.value.quality.open_statements > 0))
const showDeposit = computed(() => !!po.value && (po.value.deposit.required_micros > 0 || po.value.deposit.received_micros > 0))
const rules = computed(() => po.value?.quality_rules ?? null)
const item2 = (r: unknown) => r as POItem2
const payRef = ref<InstanceType<typeof PaymentsTab> | null>(null)

const marginRate = computed(() => {
  const p = po.value
  if (!p || !p.sale_gross_micros) return null
  return ((p.gross_margin_micros ?? 0) / p.sale_gross_micros) * 100
})
const payout = computed(() => po.value?.payout_account)
const data = computed(() => po.value?.data_terms ?? null)
const events = computed(() => [...(po.value?.events ?? [])].reverse())
</script>

<template>
  <div class="st-page">
    <PageHeader :title="po ? `采购单 ${po.po_no}` : '采购单详情'" :breadcrumb="['平台采购', '采购单详情']">
      <template #title-extra>
        <LabelTag v-if="po" :map="PO_STATUS" :value="po.status" />
        <span v-if="po?.grade" class="pd-s pd-ml">供应商等级</span>
        <SupplierGrade v-if="po?.grade" :grade="po.grade.supplier_grade.grade" :is-new="po.grade.supplier_grade.is_new" :changed-at="po.grade.supplier_grade.changed_at" class="pd-ml" />
      </template>
      <template #extra>
        <a-button @click="router.push({ path: '/admin/procurement', query: returnTo })">返回列表</a-button>
        <template v-if="po">
          <a-button v-if="can.edit" @click="router.push(`/admin/procurement/orders/${po.id}/edit`)">编辑</a-button>
          <a-button v-if="can.submit" type="primary" @click="openSubmit">{{ submitTitle }}</a-button>
          <a-button v-if="decision" type="primary" :loading="precheckLoading" @click="openDecision">{{ decisionTitle }}</a-button>
          <a-button v-if="can.topUp" @click="openAmount('topup')">追加预付</a-button>
          <a-button v-if="can.payable" @click="openAmount('payable')">结清应付</a-button>
          <a-button v-if="can.overage" @click="toggleOverage">{{ po.overage_allowed ? '改为不允许超额' : '改为允许超额' }}</a-button>
          <a-button v-if="can.cancel" status="danger" @click="cancelVisible = true">取消</a-button>
          <a-button v-if="can.terminate" status="danger" @click="terminateVisible = true">终止</a-button>
        </template>
      </template>
    </PageHeader>

    <a-spin :loading="loading" class="pd-spin">
      <template v-if="po">
        <div class="pd-alerts">
          <a-alert v-if="po.invariant_failed_at" type="error">
            {{ formatTime(po.invariant_failed_at) }} 每日对账核对不一致，已生成风控事件，请财务核查。
          </a-alert>
          <a-alert v-if="po.low_balance_alerted_at && ['active', 'exhausted'].includes(po.status)" type="warning">
            预付余额低于提醒线（<Money :value="po.low_balance_alert_micros" />），请决定续批、追加预付或关单。
          </a-alert>
          <a-alert v-if="po.status === 'draft' && po.return_reason" type="warning">退回草稿：{{ po.return_reason }}</a-alert>
          <a-alert v-if="po.related_hit" type="error">
            关联拦截：{{ po.related_hit.note }}<span v-if="po.related_hit.staff.length">（{{ po.related_hit.staff.map((x) => `${x.name}：${relatedVia(x.via)}`).join('；') }}）</span>。
            {{ admin.singleAdmin ? '提交时须写明继续采购的理由。' : '超管审批时须写明继续采购的理由，与供应商存在关联关系的人员不可复核或审批。' }}
            <router-link :to="{ path: '/admin/account-links' }">查看关联账户</router-link>
          </a-alert>
          <a-alert v-if="po.supplier_app" type="info">
            由新供应商入驻申请 <router-link :to="{ path: '/admin/suppliers', query: { tab: 'all', id: po.supplier_app.id } }">{{ po.supplier_app.app_no }}</router-link>
            生成（来源「新供应商入驻」）。新供应商首单预付受上限限制，草稿里的价格、预留量按申请预填，请核对后提交。{{ po.agreement_note }}。
          </a-alert>
          <a-alert v-if="po.status === 'supplier_confirming'">等待供应商在卖家中心确认签署，截止 {{ formatTime(po.confirm_deadline) }}，逾期自动取消。</a-alert>
          <a-alert v-if="po.status === 'exhausted'" type="warning">预付已用完，平台采购挂牌已暂停。登记下一批付款、追加预付或改为允许超额后自动恢复。</a-alert>
          <a-alert v-if="po.supplier_reject_reason" type="warning">供应商拒绝：{{ po.supplier_reject_reason }}</a-alert>
          <a-alert v-if="po.cancel_reason">已取消：{{ po.cancel_reason }}</a-alert>
          <a-alert v-if="po.terminate_reason" type="warning">已终止：{{ po.terminate_reason }}</a-alert>
          <a-alert v-if="po.grade?.supplier_grade.grade === 'suspended' && !ended" type="error">
            供应商卖家等级为「暂停」：平台采购挂牌已暂停、预付上限为 0。{{ admin.singleAdmin ? '请发起终止' : '请超管发起终止' }}（剩余预付退还，未结扣款继续追偿）。
          </a-alert>
          <a-alert v-else-if="po.grade?.supplier_grade.grade === 'watch' && !ended" type="warning">
            供应商卖家等级为「观察」：预付上限按 ×{{ (po.grade.prepay_cap_factor_ppm / 1e6).toFixed(1) }} 计，到期不自动顺延、直接结清。
          </a-alert>
          <a-alert v-if="po.terminate_suggested_at && !ended" type="warning">
            {{ formatTime(po.terminate_suggested_at) }} 系统建议终止：{{ po.terminate_suggest_reason }}。{{ admin.singleAdmin ? '可发起终止。' : '是否终止由超管决定。' }}
          </a-alert>
          <a-alert v-if="po.tranche_held_at && !ended" type="warning">
            下一批预付按供应商等级系数暂不转待付款（{{ formatTime(po.tranche_held_at) }}）：未消耗预付已到等级上限。等级恢复或消耗下降后自动转待付款。
          </a-alert>
          <a-alert v-if="po.deposit.pending && !ended" type="warning">
            要求履约保证金 <Money :value="po.deposit.required_micros" />，已到账 <Money :value="po.deposit.received_micros" />；保证金未到账前不能登记预付、不能上线。请财务在「保证金」页签登记到账。
          </a-alert>
          <a-alert v-if="po.quality.recovery_outstanding_micros > 0">
            本单有未收回的追偿应收 <Money :value="po.quality.recovery_outstanding_micros" />：供应商开放市场应结收入已按金额暂挂，收回或抵扣后自动解除。
          </a-alert>
        </div>

        <div class="pd-stats">
          <div class="st-stat-card">
            <div class="st-stat-card__label">{{ isPrepay ? '预付余额' : '应付余额' }}</div>
            <div class="st-stat-card__value"><Money :value="isPrepay ? po.prepay_balance_micros : po.payable_balance_micros" trim /></div>
            <div class="st-stat-card__foot">
              <template v-if="isPrepay">已付 <Money :value="po.prepay_paid_micros" /> / 总额 <Money :value="po.prepay_total_micros" /></template>
              <template v-else>累计应付 <Money :value="po.payable_total_micros" trim /></template>
            </div>
          </div>
          <div class="st-stat-card">
            <div class="st-stat-card__label">采购成本合计
              <a-link v-if="isFinance" class="pd-ml" @click="router.replace({ query: { ...route.query, costs: '1' } })">核对成本</a-link>
            </div>
            <div class="st-stat-card__value"><Money :value="po.cost_total_micros" trim /></div>
            <div class="st-stat-card__foot">预付抵扣 <Money :value="po.consumed_micros" trim /> + 累计应付 <Money :value="po.payable_total_micros" trim /></div>
          </div>
          <div class="st-stat-card">
            <div class="st-stat-card__label">销售额 / 毛利</div>
            <div class="st-stat-card__value"><Money :value="po.gross_margin_micros" trim /></div>
            <div class="st-stat-card__foot">
              销售额 <Money :value="po.sale_gross_micros" trim /> · 毛利率 {{ marginRate === null ? '—' : `${marginRate.toFixed(1)}%` }}
            </div>
          </div>
          <div class="st-stat-card">
            <div class="st-stat-card__label">{{ isPrepay ? '按近 7 天可用天数' : '近 7 天日均采购成本' }}</div>
            <div class="st-stat-card__value">
              <template v-if="isPrepay">{{ po.days_left === null ? '—' : `${formatNumber(po.days_left)} 天` }}</template>
              <Money v-else :value="po.daily_avg_7d_micros" />
            </div>
            <div class="st-stat-card__foot">
              <template v-if="isPrepay">日均 <Money :value="po.daily_avg_7d_micros" /></template>
              <template v-else>后付月结</template>
              <template v-if="po.payable_balance_micros > 0 && isPrepay"> · 应付余额 <Money :value="po.payable_balance_micros" trim /></template>
            </div>
          </div>
        </div>

        <div class="st-card">
          <h3 class="st-section-title">近 30 天消耗</h3>
          <ConsumptionChart :daily="po.daily" />
          <div class="pd-s">已退还 <Money :value="po.refunded_micros" /> · 已作废 <Money :value="po.forfeited_micros" /> · 超额使用累计 <Money :value="po.overshoot_total_micros" /> · 到账抵扣应付 <Money :value="po.payable_offset_micros" /> · 应付已结清 <Money :value="po.payable_settled_micros" /> · 已生效质量扣款 <Money :value="po.quality.deduction_total_micros" /></div>
        </div>

        <div class="st-card">
          <h3 class="st-section-title">采购行与平台采购挂牌</h3>
          <a-table size="small" row-key="id" :data="po.items" :pagination="false" :scroll="{ x: 1500 }">
            <template #columns>
              <a-table-column title="模型 / 来源挂牌" :width="220" fixed="left">
                <template #cell="{ record }">
                  <div class="pd-b">{{ record.model_code }}</div>
                  <div class="pd-s st-num">@{{ record.source_short_code }} · {{ record.asset_name }}</div>
                </template>
              </a-table-column>
              <a-table-column title="采购价（入 / 出）" :width="190" align="right">
                <template #cell="{ record }">
                  <a-tooltip :content="prices4Full(record.cost)"><span class="st-num">{{ prices4Text(record.cost) }}</span></a-tooltip>
                  <template v-if="item2(record).price_mode === 'ref_discount'">
                    <div class="pd-s">{{ discountText(item2(record).discount_ppm) }}</div>
                    <a-tooltip :content="`锁定参考价：${prices4Full(item2(record).ref_snapshot)}`">
                      <div class="pd-s">{{ item2(record).ref_locked_at ? `${formatTime(item2(record).ref_locked_at, 'YYYY-MM-DD HH:mm')} 锁定` : '草稿按当前参考价试算，提交时锁定' }}</div>
                    </a-tooltip>
                  </template>
                </template>
              </a-table-column>
              <a-table-column title="售价（入 / 出）" :width="200" align="right">
                <template #cell="{ record }">
                  <a-tooltip :content="prices4Full(record.sale)"><span class="st-num">{{ prices4Text(record.sale) }}</span></a-tooltip>
                  <div v-if="record.scheduled_sale" class="pd-s">{{ formatTime(record.scheduled_sale_effective_from, 'MM-DD HH:mm') }} 起 {{ prices4Text(record.scheduled_sale) }}</div>
                  <div v-if="record.sale_floor_override" class="pd-s">已豁免售价下限</div>
                  <div v-if="record.pending_sale_price_id" class="pd-warn">有待复核的调价</div>
                </template>
              </a-table-column>
              <a-table-column title="供应商开放挂牌价" :width="140" align="right">
                <template #cell="{ record }"><span class="st-num">{{ prices4Text(record.open_price) }}</span></template>
              </a-table-column>
              <a-table-column title="预留 RPM / TPM" :width="150" align="right">
                <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.reserved_rpm) }} / {{ formatNumber(record.reserved_tpm) }}</span></template>
              </a-table-column>
              <a-table-column title="独家" :width="70"><template #cell="{ record }">{{ record.exclusive ? '是' : '否' }}</template></a-table-column>
              <a-table-column title="平台采购挂牌" :width="220">
                <template #cell="{ record }">
                  <template v-if="record.platform_listing_id">
                    <CopyText :text="record.platform_short_code" />
                    <div><StatusTag kind="listing" :value="up(record.platform_listing_status)" /></div>
                  </template>
                  <span v-else class="pd-s">{{ ['going_live', 'paying', 'supplier_confirming', 'approving', 'draft'].includes(po.status) ? '上线时生成' : '—' }}</span>
                </template>
              </a-table-column>
              <a-table-column v-if="can.salePrice" title="操作" :width="90" fixed="right">
                <template #cell="{ record }">
                  <a-link v-if="can.salePrice && !record.pending_sale_price_id" @click="openPrice(record)">调价</a-link>
                </template>
              </a-table-column>
            </template>
          </a-table>
        </div>

        <div class="st-card">
          <h3 class="st-section-title">基本信息</h3>
          <a-descriptions :column="{ xs: 1, md: 2, xl: 3 }" size="medium" class="pd-desc">
            <a-descriptions-item label="采购单号"><CopyText :text="po.po_no" /></a-descriptions-item>
            <a-descriptions-item label="供应商">{{ po.supplier.display_name }} <span class="pd-s st-num">{{ po.supplier.id }}</span></a-descriptions-item>
            <a-descriptions-item label="供应商类型">{{ SUPPLIER_TYPE[po.supplier_type] }}</a-descriptions-item>
            <a-descriptions-item label="付款方式">{{ PAYMENT_TERMS[po.payment_terms] }}</a-descriptions-item>
            <a-descriptions-item v-if="isPrepay" label="预付总额"><Money :value="po.prepay_total_micros" /></a-descriptions-item>
            <a-descriptions-item v-if="po.payment_terms === 'prepay_tranche'" label="分批">
              每批 <Money :value="po.tranche_amount_micros" />，消耗到 {{ po.tranche_trigger_ppm / 10_000 }}% 生成下一批
            </a-descriptions-item>
            <a-descriptions-item v-if="isPrepay" label="最低剩余提醒线"><Money :value="po.low_balance_alert_micros" /></a-descriptions-item>
            <a-descriptions-item v-if="isPrepay" label="预付用完后">{{ po.overage_allowed ? '允许超额（记应付）' : '自动暂停' }}</a-descriptions-item>
            <a-descriptions-item label="有效期">
              <span class="st-num">{{ formatDate(po.valid_from) }} ~ {{ formatTime(po.valid_to, 'YYYY-MM-DD HH:mm') }}</span>
            </a-descriptions-item>
            <a-descriptions-item label="到期没用完">
              {{ UNUSED_POLICY[po.unused_policy] }}<template v-if="po.unused_policy === 'extend_then_refund'">（{{ po.extend_days }} 天{{ po.extended_at ? `，已于 ${formatDate(po.extended_at)} 顺延` : '' }}）</template>
            </a-descriptions-item>
            <a-descriptions-item label="收款账户">
              <template v-if="payout?.holder_name">{{ payout.holder_name }} · {{ payout.bank_name }} ****{{ payout.account_no_tail }}</template>
              <span v-else class="pd-s">审批通过时确定</span>
            </a-descriptions-item>
            <a-descriptions-item label="协议">
              <template v-if="po.agreement">《平台采购协议》{{ po.agreement.version }} · {{ formatTime(po.supplier_confirmed_at) }} 签署</template>
              <span v-else class="pd-s">供应商确认时签署</span>
            </a-descriptions-item>
            <a-descriptions-item label="买家端展示供货方">
              <template v-if="po.supplier_confirmed_at">{{ po.display_consent ? `同意（${po.display_name || po.supplier.display_name}）` : '不同意' }}</template>
              <span v-else class="pd-s">供应商确认时选择</span>
            </a-descriptions-item>
            <a-descriptions-item v-if="admin.singleAdmin" label="经办">
              <span class="pd-s">{{ po.system_drafted ? '系统' : po.created_by_name || '—' }} · {{ formatTime(po.approved_at || po.reviewed_at || po.created_at, 'YYYY-MM-DD HH:mm') }}</span>
            </a-descriptions-item>
            <template v-else>
              <a-descriptions-item label="发起">
                <span class="pd-s">{{ po.system_drafted ? '系统' : po.created_by_name || '—' }} · {{ formatTime(po.created_at, 'YYYY-MM-DD HH:mm') }}</span>
              </a-descriptions-item>
              <a-descriptions-item label="财务复核">
                <span v-if="po.reviewed_by" class="pd-s">{{ po.reviewed_by_name || '—' }} · {{ formatTime(po.reviewed_at, 'YYYY-MM-DD HH:mm') }}</span>
                <span v-else class="pd-s">—</span>
              </a-descriptions-item>
              <a-descriptions-item label="超管审批">
                <span v-if="po.approved_by" class="pd-s">{{ po.approved_by_name || '—' }} · {{ formatTime(po.approved_at, 'YYYY-MM-DD HH:mm') }}</span>
                <span v-else class="pd-s">{{ po.needs_super ? '需要' : '不需要' }}</span>
              </a-descriptions-item>
            </template>
            <a-descriptions-item label="数据条款">
              <template v-if="data">
                {{ DATA_RETENTION[data.retention ?? 'none'] ?? data.retention }}<template v-if="data.retention_days">（{{ data.retention_days }} 天）</template>
                · {{ data.training ? '用于训练' : '不用于训练' }} · {{ DATA_REGION[data.region ?? ''] ?? '地域未填' }}
                <template v-if="data.note"> · {{ data.note }}</template>
              </template>
              <span v-else>—</span>
            </a-descriptions-item>
            <a-descriptions-item label="内部备注">{{ po.remark || '—' }}</a-descriptions-item>
            <a-descriptions-item label="履约保证金">
              <template v-if="po.deposit.required_micros > 0">
                要求 <Money :value="po.deposit.required_micros" /> · 到账 <Money :value="po.deposit.received_micros" />
                <span v-if="po.deposit.pending" class="pd-warn">（未收齐）</span>
              </template>
              <span v-else>不要求</span>
            </a-descriptions-item>
            <a-descriptions-item v-if="po.grade" label="预付上限等级系数">
              ×{{ (po.grade.prepay_cap_factor_ppm / 1e6).toFixed(1) }}
              <span class="pd-s">{{ GRADE_HINT[po.grade.supplier_grade.grade] }}</span>
            </a-descriptions-item>
          </a-descriptions>
          <div class="pd-label">质量条款</div>
          <pre class="pd-pre">{{ po.quality_terms || '—' }}</pre>
          <div class="pd-label">扣款规则</div>
          <div class="pd-s">扣款金额 = 认定时段采购成本 × 扣款比例</div>
          <div class="pd-rules">
            <div v-if="rules?.availability">
              <b>可用性不达标</b>：目标 {{ ppmPct(rules.availability.target_ppm) }}，每低 {{ ppmPct(rules.availability.step_ppm) }} 扣 {{ ppmPct(rules.availability.deduct_ppm_per_step) }}，最多 {{ ppmPct(rules.availability.cap_ppm) }}
            </div>
            <div v-if="rules?.response">
              <b>故障响应超时</b>：响应 {{ rules.response.respond_hours }} 小时 / 方案 {{ rules.response.plan_hours }} 小时 / 修复 {{ rules.response.fix_hours }} 小时，超时分别扣故障前 {{ rules.response.window_days }} 天采购成本的
              {{ ppmPct(rules.response.respond_ppm) }} / {{ ppmPct(rules.response.plan_ppm) }} / {{ ppmPct(rules.response.fix_ppm) }}，可叠加
            </div>
            <div v-if="rules?.substitution">
              <b>掉包 / 降级</b>：认定时段采购成本全额扣回{{ rules.substitution.penalty_ppm ? `，另加罚 ${ppmPct(rules.substitution.penalty_ppm)}` : '' }}；情节严重或 90 天内两次故障超时，系统标「建议终止」
            </div>
            <div v-if="!rules?.availability && !rules?.response && !rules?.substitution" class="pd-s">按系统默认规则</div>
          </div>
        </div>

        <div ref="ledgerArea" class="st-card" style="scroll-margin-top: 80px">
          <a-tabs v-model:active-key="tab">
            <a-tab-pane key="timeline" title="状态时间线">
              <a-timeline class="pd-tl">
                <a-timeline-item v-for="(e, i) in events" :key="i" :label="formatTime(e.created_at)">
                  <div class="pd-b">
                    {{ eventLabel2(e.action) }}
                    <span v-if="e.to_status" class="pd-s">→ {{ poStatusLabel(e.to_status) }}</span>
                  </div>
                  <div v-if="e.note" class="pd-s">{{ e.note }}</div>
                  <div class="pd-s">{{ e.actor_type === 'system' ? '系统' : e.actor_type === 'user' ? '供应商' : e.actor_name || '—' }}</div>
                </a-timeline-item>
              </a-timeline>
            </a-tab-pane>
            <a-tab-pane key="payments" title="付款与退款记录">
              <PaymentsTab ref="payRef" :po-id="po.id" @changed="load" />
            </a-tab-pane>
            <a-tab-pane key="deductions">
              <template #title>扣款与追偿 <TabCount :count="po.quality.open_deductions" /></template>
              <DeductionsPanel :po="po" @changed="load" />
            </a-tab-pane>
            <a-tab-pane v-if="showDeposit" key="deposit" title="保证金">
              <div class="pd-depo">
                <div><div class="pd-s">要求</div><Money :value="po.deposit.required_micros" /></div>
                <div><div class="pd-s">已到账</div><Money :value="po.deposit.received_micros" /></div>
                <div><div class="pd-s">抵扣追偿</div><Money :value="po.deposit.used_micros" /></div>
                <div><div class="pd-s">已退还</div><Money :value="po.deposit.refunded_micros" /></div>
                <div><div class="pd-s">保证金余额</div><Money :value="po.deposit.held_micros" /></div>
              </div>
              <div class="pd-s pd-gap">
                全额预付超过 5 万元或采购中转类挂牌时，须缴纳预付额一定比例（默认 20%）的履约保证金，到账后方可登记预付。
              </div>
              <PaymentsTab :po-id="po.id" initial-kind="deposit_in" @changed="load" />
            </a-tab-pane>
            <a-tab-pane v-if="showStatements" key="statements" title="对账单与发票">
              <StatementsPanel :po-id="po.id" @changed="load" />
            </a-tab-pane>
            <a-tab-pane key="ledger" title="预付台账">
              <a-alert v-if="ledger.error.value" type="error">台账加载失败 <a-link @click="ledger.reload">重试</a-link></a-alert>
              <a-table size="small"
                row-key="id"
                :data="ledger.items.value"
                :loading="ledger.loading.value"
                :pagination="ledger.pager"
                :scroll="{ x: 1100 }"
                @page-change="ledger.onPageChange"
                @page-size-change="ledger.onPageSizeChange"
              >
                <template #columns>
                  <a-table-column title="时间" :width="210"><template #cell="{ record }"><span class="st-num pd-ledger-time">{{ formatTime(record.created_at) }}</span></template></a-table-column>
                  <a-table-column title="类型" :width="160"><template #cell="{ record }">{{ LEDGER_KIND2[record.kind] ?? record.kind }}</template></a-table-column>
                  <a-table-column title="余额变动" :width="140" align="right"><template #cell="{ record }"><Money :value="record.amount_micros" signed detail /></template></a-table-column>
                  <a-table-column title="变动后余额" :width="140" align="right"><template #cell="{ record }"><Money :value="record.balance_after_micros" detail /></template></a-table-column>
                  <a-table-column title="应付变动" :width="140" align="right"><template #cell="{ record }"><Money :value="record.payable_delta_micros" signed detail /></template></a-table-column>
                  <a-table-column title="变动后应付" :width="140" align="right"><template #cell="{ record }"><Money :value="record.payable_after_micros" detail /></template></a-table-column>
                  <a-table-column title="调用笔数" :width="90" align="right"><template #cell="{ record }">{{ record.records || '—' }}</template></a-table-column>
                  <a-table-column title="说明" :width="200"><template #cell="{ record }"><span class="pd-s">{{ record.note || record.ref_id || '—' }}</span></template></a-table-column>
                </template>
              </a-table>
            </a-tab-pane>
          </a-tabs>
        </div>
      </template>
    </a-spin>

    <CostDrawer v-if="po && isFinance && route.query.costs === '1'" :key="route.fullPath"
      :order="po.id" :order-no="po.po_no" :focus="costFocus" @close="closeCosts" @ledger="showLedger" />

    <DecideModal v-model:visible="decisionOpen" :title="`${decisionTitle} · ${po?.po_no}`"
      :approve-text="precheck?.all_pass ? '按预检通过' : '通过'" :default-note="precheck?.all_pass ? precheck.suggest_note : undefined"
      :tip="decision === 'review' && (po?.needs_super || relatedWarn) ? '复核通过后转超管审批。' : '通过后发给供应商确认签署，退回后由运营修改草稿。'"
      :required-note-length="decision === 'approve' && (po?.related_hit || relatedWarn) ? 5 : 0" :submit="decideOrder">
      <ChecklistPanel :list="precheck" title="审批预检" />
      <a-alert v-if="decision === 'approve' && (po?.related_hit || relatedWarn)" type="warning" class="pd-gap">命中关联，请写明继续采购的理由，至少 5 个字。</a-alert>
    </DecideModal>
    <a-modal :mask-closable="false" v-model:visible="submitVisible" :title="`${submitTitle} · ${po?.po_no ?? ''}`" :width="640" ok-text="确认提交" :ok-loading="submitLoading" :on-before-ok="doSubmit" unmount-on-close>
      <a-alert class="pd-gap">{{ admin.singleAdmin ? '系统核对通过后直接发给供应商确认签署。' : '财务复核后，超过审批线、命中关联或豁免售价下限的采购单还需超管审批。' }}</a-alert>
      <ChecklistPanel :list="precheck" :loading="precheckLoading" title="系统预检" />
      <a-form layout="vertical" :model="submitForm" class="pd-gap-t">
        <a-form-item v-if="admin.singleAdmin && warnItems.length" :validate-status="submitErr.ack ? 'error' : undefined" :help="submitErr.ack || undefined">
          <a-checkbox v-model="submitForm.ack">已知悉以上 {{ warnItems.length }} 项提示，确认继续提交</a-checkbox>
        </a-form-item>
        <a-form-item label="提交说明" :required="needsNote" :validate-status="submitErr.note ? 'error' : undefined" :help="submitErr.note || (needsNote ? '命中关联或有售价下限豁免：写明继续采购的理由，至少 5 个字' : '选填，记入时间线')">
          <a-textarea v-model="submitForm.note" :max-length="500" :auto-size="{ minRows: 2, maxRows: 4 }" />
        </a-form-item>
      </a-form>
    </a-modal>
    <ReasonModal
      v-model:visible="cancelVisible"
      title="取消采购单"
      tip="只能取消尚未付过预付款的采购单；已发给供应商的会通知供应商。"
      label="取消原因"
      danger
      :submit="doCancel"
    />
    <ReasonModal
      v-model:visible="terminateVisible"
      title="终止采购单"
      tip="供应商严重违约、账号封禁或双方协商终止。终止后平台采购挂牌下架、预留量释放、独家暂停的开放挂牌恢复，剩余预付生成「退还未用预付」批次，财务登记到账后关单。"
      label="终止原因"
      danger
      :submit="doTerminate"
    />
    <a-modal :mask-closable="false"
      v-model:visible="amountVisible"
      :title="amountMode === 'topup' ? '追加预付' : '结清应付'"
      :width="520"
      :ok-loading="amountLoading"
      :on-before-ok="submitAmount"
      unmount-on-close
    >
      <a-alert class="pd-gap">
        <template v-if="amountMode === 'topup'">{{ admin.singleAdmin ? '提交即生成待付款批次' : '运营申请，财务审批，超过审批线或命中关联由超管审批。通过后生成待付款批次' }}，预付总额相应增加，仍受供应商未消耗预付上限约束；供应商与发起人存在关联时原因至少 5 个字。</template>
        <template v-else>新建一笔「结清应付」待付款批次（金额不超过应付余额 <Money :value="po?.payable_balance_micros" />，含已建未付的批次），之后在付款记录里登记付款。</template>
      </a-alert>
      <a-form layout="vertical" :model="amountForm">
        <a-form-item label="金额（元）" required :validate-status="amountErr.amount ? 'error' : undefined" :help="amountErr.amount || undefined">
          <a-input v-model="amountForm.amount" placeholder="精确到分" />
        </a-form-item>
        <a-form-item :label="amountMode === 'topup' ? '原因' : '备注'" :required="amountMode === 'topup'" :validate-status="amountErr.note ? 'error' : undefined" :help="amountErr.note || undefined">
          <a-textarea v-model="amountForm.note" :max-length="500" :auto-size="{ minRows: 2, maxRows: 4 }" />
        </a-form-item>
      </a-form>
    </a-modal>
    <SalePriceModal v-model:visible="priceVisible" :po-id="id" :po-no="po?.po_no" :item="priceItem" @done="done('已提交调价')" />
  </div>
</template>

<style scoped>
.pd-ledger-time { white-space: nowrap; }
.pd-spin { display: flex; flex-direction: column; gap: 16px; }
.pd-spin > :deep(*) { margin-bottom: 0; }
.pd-alerts { display: flex; flex-direction: column; gap: 8px; }
.pd-alerts:empty { display: none; }
.pd-stats { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 16px; }
@media (max-width: 1199px) { .pd-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
.pd-s { font-size: 12px; color: var(--st-text-3); }
.pd-b { font-weight: 500; }
.pd-warn { font-size: 12px; color: var(--st-warning); }
.pd-label { font-size: 13px; color: var(--st-text-3); margin: 12px 0 4px; }
.pd-pre { margin: 0; white-space: pre-wrap; font-family: inherit; font-size: 13px; color: var(--st-text-1); background: var(--st-bg-page); padding: 10px 12px; border-radius: var(--st-radius-input); }
.pd-tl { padding: 8px 0 0 8px; }
.pd-gap { margin-bottom: 12px; }
.pd-gap-t { margin-top: 12px; }
.pd-desc :deep(.arco-descriptions-item-label) { color: var(--st-text-3); }
.pd-ml { margin-left: 8px; }
.pd-rules { display: flex; flex-direction: column; gap: 4px; font-size: 13px; color: var(--st-text-2); background: var(--st-bg-page); padding: 10px 12px; border-radius: var(--st-radius-input); }
.pd-depo { display: flex; flex-wrap: wrap; gap: 12px 32px; padding: 10px 12px; background: var(--st-bg-page); border-radius: var(--st-radius-input); font-size: 13px; margin-bottom: 8px; }
</style>
