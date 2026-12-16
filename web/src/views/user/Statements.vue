<script setup lang="ts">
/**
 * 收入与结算（原「卖出收入」并入本页，/sell/income 重定向到这里）。
 * 顶部「收入进度」展示待结算、可用与两种收入去向，使用钱包的卖出收入科目。
 * 页签 3 个：收入明细（原收入流水：成交入账 / 按科目，?view=ledger）、结算与转入记录（原「结算申请」「转入记录」两个页签合成一个，按方式切换）、对账单。
 *   另有转入余额弹窗、发起结算申请弹窗；收款账户只在「卖家资料 › 收款账户」管理，页头按钮与结算申请弹窗里的「管理收款账户」跳过去。
 * 入口参数：?action=transfer 打开转入弹窗、?action=request 打开结算申请弹窗；?tab=flow|payouts|statements，
 *   老参数照旧可用：?tab=requests → 结算与转入记录·结算到银行，?tab=transfers → 结算与转入记录·转入余额；带 ?statement= 默认落在对账单、带 ?invoice= 默认落在结算申请。
 * 个人卖家（individual_settlement_enabled = false）：「发起结算申请」置灰并说明，突出「转入余额」「整单转入余额」。
 * 「申请结算」「转入余额」的置灰原因打开页面就读（GET /sell/settle-precheck、钱包 income.transfer.blocked_reason），
 * 不再点了才被拒；有欠款或平台采购逾期款时顶部红色横幅（金额、期限、自动抵扣说明、平台对公账户、去查看并结清）。
 * 待办直达：?tab=requests&invoice=sr_… 打开该申请的上传发票弹窗。
 * 平台自营（utils/self-operated.ts）：不显示「收款账户」「申请结算」、对账单页签与「结算到银行」，不写结算周期；
 * 旧地址 ?tab=statements / ?tab=requests / ?action=request 照常打开，在原位置说明「自营身份不适用」。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import { useSessionStore } from '@/stores/session'
import { kycTypeNum } from '@/utils/status'
import {
  getSettlePrecheck,
  listLedger,
  listSettlementRequests,
  listStatements,
  type SellerBalances,
  type SettlePrecheck,
  type SettlementRequest,
} from '@/api/console/sell-statements'
import { listPayoutAccounts, type PayoutAccount } from '@/api/console/payout'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import { listIncomeTransfers, type WalletIncome } from '@/api/console/wallet'
import CopyText from '@/components/CopyText.vue'
import { formatTime } from '@/utils/format'
import IncomeFlowTab from './Statements/IncomeFlowTab.vue'
import StatementsTab from './Statements/StatementsTab.vue'
import RequestsTab from './Statements/RequestsTab.vue'
import CreateRequestModal from './Statements/CreateRequestModal.vue'
import TransferModal from './Wallet/TransferModal.vue'
import TransfersTab from './Statements/TransfersTab.vue'
import MoneyPath from './Statements/MoneyPath.vue'
import { initialTab, parseTab, type PayoutKind, type TabKey } from './Statements/tabs'
import LedgerTab from './Statements/LedgerTab.vue'
import { isSelfOperated, SELF_OP_HINT, SELF_OP_NA } from '@/utils/self-operated'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const accountExtra = computed(() => (session.account ?? {}) as unknown as { sell_status?: string; sell_frozen_reason?: string | null })
/** 结算参数（GET /sell/eligibility）：读不到时按默认值（个人不能结算、最低 ¥100、每月 10 日） */
const eligibility = ref<SellEligibility | null>(null)
const kycIndividual = computed(() => (kycTypeNum(eligibility.value?.kyc_type) || session.kycLevel) === 1)
/** 个人卖家且平台未开放个人结算：不能发起结算申请 */
const individual = computed(() => kycIndividual.value && !eligibility.value?.individual_settlement_enabled)
const statementDay = computed(() => eligibility.value?.statement_day ?? 10)
const settleMinMicros = computed(() => eligibility.value?.settle_min_micros ?? null)
const frozen = computed(() => accountExtra.value.sell_status === 'frozen')
/** 平台自营：/me 的 self_operated，读不到时看 eligibility */
const selfOp = computed(() => isSelfOperated(session.account) || eligibility.value?.self_operated === true)

// ---- 汇总 ----
const summaryLoading = ref(false)
const summaryError = ref(false)
const balances = ref<SellerBalances | null>(null)
const income = ref<WalletIncome | null>(null)
const cashMicros = ref<number | null>(null)
const activeRequests = ref<SettlementRequest[]>([])
const settledPeriods = ref<number | null>(null)
const transferCount = ref<number | null>(null)
const payouts = ref<PayoutAccount[]>([])
const payoutsLoaded = ref(false)
const precheck = ref<SettlePrecheck | null>(null)

async function loadSummary() {
  summaryLoading.value = true
  summaryError.value = false
  const tasks = [
    listLedger({ page_size: 1 }, { silent: true }).then((r) => (balances.value = r.balances)),
    session.fetchWallet().then((w) => { // 与顶栏同一份余额
      income.value = w.income
      cashMicros.value = w.cash_micros ?? null
    }),
    listSettlementRequests({ page_size: 50 }, { silent: true }).then((r) => {
      activeRequests.value = (r.items ?? []).filter((x) => ['invoice_pending', 'reviewing', 'approved', 'failed'].includes(x.status))
    }),
    listStatements({ status: 'paid', page_size: 100 }, { silent: true }).then((r) => {
      settledPeriods.value = (r.items ?? []).filter((s) => s.paid_via === 'settlement').length
    }),
    listIncomeTransfers({ page_size: 1 }, { silent: true }).then((r) => (transferCount.value = r.total)),
    listPayoutAccounts({ silent: true }).then((r) => {
      payouts.value = r.items ?? []
      payoutsLoaded.value = true
    }),
    getEligibility({ silent: true }).then((e) => (eligibility.value = e)),
    getSettlePrecheck({ silent: true }).then((p) => (precheck.value = p)),
    // 有没有能申请的对账单（已锁定、未申请），没有时「申请结算」置灰说明，不再点进去才看到空表单
    listStatements({ status: 'locked', page_size: 100 }, { silent: true }).then((r) => {
      requestableCount.value = (r.items ?? []).filter((x) => x.can_request).length
    }),
  ]
  const res = await Promise.allSettled(tasks)
  summaryError.value = res.slice(0, 2).some((r) => r.status === 'rejected')
  summaryLoading.value = false
}

const holdDays = computed(() => income.value?.hold_days ?? 8)
const hasUsablePayout = computed(() => payouts.value.some((p) => p.usable))

/** 可申请结算的对账单数（已锁定、未申请）；没读到为 null，不据此置灰 */
const requestableCount = ref<number | null>(null)
const INDIVIDUAL_TEXT = '个人卖家暂不支持提现到银行卡，卖出收入可转入余额在平台消费'
/** 「发起结算申请」置灰原因（空 = 可用）：与后端发起时同一套检查 */
const requestBlocked = computed(() => {
  if (selfOp.value) return `${SELF_OP_NA}：${SELF_OP_HINT.settlement}`
  if (individual.value) return INDIVIDUAL_TEXT
  if (frozen.value) return `卖出能力已冻结，暂不能发起结算申请${accountExtra.value.sell_frozen_reason ? '：' + accountExtra.value.sell_frozen_reason : ''}`
  if (precheck.value && !precheck.value.can_request) return precheck.value.blocked_reason ?? '暂不能发起结算申请'
  if (requestableCount.value === 0) return `还没有可申请的对账单：每月 ${statementDay.value} 日出上月对账单，你确认、财务锁定后即可申请；平时可用收入可先转入余额`
  if (payoutsLoaded.value && !hasUsablePayout.value) return '没有已验证且不在冷却期内的收款账户，请先添加并完成核验'
  return ''
})
/** 「转入余额」置灰原因：后端 income.transfer.blocked_reason（欠款、采购逾期、冻结、认定程序等） */
const transferBlocked = computed(() => (frozen.value ? '卖出能力已冻结，暂不能转入余额' : income.value?.transfer?.blocked_reason || ''))
/** 置灰原因里能「去查看并结清」的：欠款去收入流水，采购逾期去扣款单 */
const blockCode = computed(() => (precheck.value && !precheck.value.can_request ? precheck.value.blocked_code : null))
const settleLink = computed(() => {
  const p = precheck.value
  if (!p) return ''
  if (p.po_overdue_micros > 0) return p.po_overdue.length === 1 ? `/sell/po-deductions/${p.po_overdue[0].deduction_id}` : '/sell/po-deductions?tab=effective'
  return ''
})
function goSettle() {
  if (settleLink.value) void router.push(settleLink.value)
  else tab.value = 'flow'
}
/** 红色横幅：有欠款或采购逾期款 */
const arrears = computed(() => !!precheck.value && (precheck.value.debt_micros > 0 || precheck.value.po_overdue_micros > 0))
const openInvoiceId = computed(() => (typeof route.query.invoice === 'string' ? route.query.invoice : null))

// ---- 页签 ----
const initial = initialTab(route.query)
const tab = ref<TabKey>(initial.tab)
/** 结算与转入记录里看哪种：结算到银行 / 转入余额 */
const payoutKind = ref<PayoutKind>(initial.kind)
/** 地址栏里的 tab：结算与转入记录写成 requests / transfers（parseTab 认得），刷新或复制链接能还原方式（核对） */
const urlTab = (t: TabKey) => (t === 'payouts' ? payoutKind.value : t)
watch(tab, (t) => {
  void router.replace({ query: { ...route.query, tab: urlTab(t), statement: undefined, view: t === 'flow' ? route.query.view : undefined } })
})
watch(payoutKind, (k) => {
  if (tab.value === 'payouts' && route.query.tab !== k) void router.replace({ query: { ...route.query, tab: k } })
})
/** 收入流水的两种看法：成交入账（按入账批次）/ 按科目（原「收入科目流水」） */
const flowView = ref<'batches' | 'ledger'>(route.query.view === 'ledger' ? 'ledger' : 'batches')
watch(flowView, (v) => void router.replace({ query: { ...route.query, view: v === 'ledger' ? 'ledger' : undefined } }))
// 对账单进度条「去上传发票」改地址栏，这里跟着切页签
watch(
  () => route.query.tab,
  (t) => {
    const p = parseTab(t)
    if (!p) return
    if (p.kind) payoutKind.value = p.kind
    if (p.tab !== tab.value) tab.value = p.tab
  },
)
function showPayouts(kind: PayoutKind) {
  payoutKind.value = kind
  tab.value = 'payouts'
}
const openStatementId = ref<string | null>(typeof route.query.statement === 'string' ? route.query.statement : null)

const flowRef = ref<InstanceType<typeof IncomeFlowTab>>()
const stmtRef = ref<InstanceType<typeof StatementsTab>>()
const reqRef = ref<InstanceType<typeof RequestsTab>>()
const transfersRef = ref<InstanceType<typeof TransfersTab>>()
const ledgerRef = ref<InstanceType<typeof LedgerTab>>()

function openStatement(id: string) {
  tab.value = 'statements'
  openStatementId.value = null
  // 下一帧再设，保证同一个 id 也能再次打开
  setTimeout(() => (openStatementId.value = id))
}

function refreshAll() {
  void loadSummary()
  stmtRef.value?.reload()
  reqRef.value?.reload()
  flowRef.value?.reload()
  transfersRef.value?.reload()
  ledgerRef.value?.reload()
  void session.refreshWallet()
}

// ---- 弹窗 ----
const transferVisible = ref(false)
const requestVisible = ref(false)
const requestPreselect = ref<string[]>([])

function openRequest(ids: string[] = []) {
  if (selfOp.value || individual.value || frozen.value) return
  requestPreselect.value = ids
  requestVisible.value = true
}

/** 收款账户只在「卖家资料 › 收款账户」一处管理，这里改成跳转 */
const PAYOUT_PAGE = '/sell/profile?tab=payout'
function onManagePayout() {
  requestVisible.value = false
  void router.push(PAYOUT_PAGE)
}

function openTransfer() {
  if (!transferBlocked.value) transferVisible.value = true
}

onMounted(async () => {
  await loadSummary()
  // 旧链接 /wallet?action=transfer、/sell/income?action=transfer、卖家概览「转入余额」
  if (route.query.action === 'transfer' || route.query.action === 'request') {
    // 有置灰原因时不静默失败：提示原因（与按钮悬停同一句话）
    const blocked = route.query.action === 'transfer' ? transferBlocked.value : requestBlocked.value
    if (blocked) Message.warning(blocked)
    else if (route.query.action === 'transfer') openTransfer()
    else openRequest()
    const q = { ...route.query }
    delete q.action
    void router.replace({ query: q })
  }
})
</script>

<template>
  <div class="st-page">
    <PageHeader title="收入与结算" description="核对每笔成交、冲正和应结金额，查看对账单与收入去向。">
      <template #extra>
        <!-- 转入余额、申请结算两个按钮在下方「收入进度」的「可用」里 -->
        <a-button v-if="!selfOp" @click="router.push(PAYOUT_PAGE)">收款账户</a-button>
        <a-button v-if="blockCode === 'debt' || blockCode === 'po_overdue'" type="text" status="danger" @click="goSettle">去查看并结清</a-button>
      </template>
    </PageHeader>

    <div v-if="arrears && precheck" class="sm-arrears" role="alert">
      <div class="sm-arrears__title">
        有未结清的款项，结清前不能发起结算申请、不能转入余额
        <a-button size="mini" status="danger" @click="goSettle">去查看并结清</a-button>
      </div>
      <div v-if="precheck.debt_micros > 0">
        欠款 <Money :value="precheck.debt_micros" />（冲正扣回超出收入的部分）：系统会从你之后的卖出收入里自动抵扣，抵扣完自动恢复。
      </div>
      <template v-if="precheck.po_overdue_micros > 0">
        <div>
          平台采购逾期未付 <Money :value="precheck.po_overdue_micros" />：系统会从你的开放市场待结算收入和已结束采购单的保证金里自动抵扣；
          想尽快恢复，可以直接付到平台对公账户（付款时备注扣款单号）。
        </div>
        <ul class="sm-arrears__list">
          <li v-for="d in precheck.po_overdue" :key="d.deduction_id">
            扣款单 <a-link @click="router.push(`/sell/po-deductions/${d.deduction_id}`)">{{ d.deduction_no }}</a-link>（采购单 {{ d.po_no }}）
            未付 <Money :value="d.outstanding_micros" /><template v-if="d.pending_review_micros > 0">（另有已登记付款 <Money :value="d.pending_review_micros" /> 等财务复核）</template>，付款期限 {{ d.pay_due_at ?? '—' }}，{{ formatTime(d.overdue_at) }} 起逾期
          </li>
        </ul>
        <div v-if="precheck.payee" class="sm-arrears__payee">
          平台对公账户：户名 <CopyText :text="precheck.payee.name" :mono="false" />　开户行 <CopyText :text="precheck.payee.bank" :mono="false" />　账号
          <CopyText :text="precheck.payee.account" />
        </div>
        <div v-else class="sm-arrears__payee">平台对公账户请通过消息中心向平台财务索取。</div>
      </template>
    </div>
    <a-alert v-if="individual" type="info" class="sm-alert">
      {{ INDIVIDUAL_TEXT }}。卖出收入可以随时
      <a-link @click="transferVisible = true">转入余额</a-link>，已锁定的对账单可以「整单转入余额」；对账单的确认、提异议照常。
    </a-alert>
    <a-alert v-if="summaryError" type="error" class="sm-alert">汇总数据加载失败 <a-link @click="loadSummary">重试</a-link></a-alert>

    <a-spin :loading="summaryLoading && !balances" class="sm-cards-wrap">
      <MoneyPath
        :balances="balances"
        :hold-days="holdDays"
        :individual="individual"
        :transfer-blocked="transferBlocked"
        :request-blocked="requestBlocked"
        :active-request-no="activeRequests[0]?.request_no ?? ''"
        :active-request-count="activeRequests.length"
        :self-operated="selfOp"
        @transfer="openTransfer"
        @request="openRequest()"
        @requests="showPayouts('requests')"
        @transfers="showPayouts('transfers')"
      />
      <div v-if="!individual && !selfOp" class="sm-path-note">
        每月 {{ statementDay }} 日出具上月对账单，确认并锁定后可申请结算。
        <template v-if="kycIndividual">个人卖家无需开票。</template>
        <template v-else>企业卖家可在申请时或提交后上传发票。</template>
        <a-tooltip :content="`月末卖出约 15–25 天到账，月初卖出约 45–55 天（按观察期 ${holdDays} 天估算）`"><icon-question-circle style="color: var(--st-text-3); cursor: help" /></a-tooltip>
        <span v-if="settledPeriods !== null">已结算 {{ settledPeriods }} 期</span><span v-if="transferCount !== null"> · 已转入 {{ transferCount }} 笔</span>
      </div>
    </a-spin>
    <a-alert v-if="!arrears && (balances?.debt_micros ?? 0) > 0" type="warning" class="sm-alert">
      当前有欠款 <Money :value="balances?.debt_micros ?? 0" />（冲正扣回超出收入的部分），欠款抵扣前不能发起结算申请或转入余额。
    </a-alert>

    <div class="st-card sm-tabs">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="flow" title="收入明细">
          <a-radio-group v-model="flowView" type="button" size="small" class="sm-flow-view">
            <a-radio value="batches">成交入账</a-radio>
            <a-radio value="ledger">按科目</a-radio>
          </a-radio-group>
          <IncomeFlowTab v-if="flowView === 'batches'" ref="flowRef" @open-statement="openStatement" />
          <LedgerTab v-else ref="ledgerRef" @go="(t) => (t === 'requests' || t === 'transfers' ? showPayouts(t) : (tab = t as TabKey))" />
        </a-tab-pane>
        <a-tab-pane key="payouts" :title="selfOp ? '转入记录' : '结算与转入记录'">
          <a-radio-group v-if="!selfOp || payoutKind === 'requests'" v-model="payoutKind" type="button" size="small" class="sm-flow-view">
            <a-radio value="transfers">转入余额</a-radio>
            <a-radio value="requests">结算到银行</a-radio>
          </a-radio-group>
          <TransfersTab v-if="payoutKind === 'transfers'" ref="transfersRef" :transfer-blocked="transferBlocked" @transfer="openTransfer" />
          <a-result v-else-if="selfOp" status="info" :title="SELF_OP_NA" :subtitle="SELF_OP_HINT.settlement" class="sm-na" />
          <RequestsTab v-else ref="reqRef" :open-invoice-id="openInvoiceId" @changed="refreshAll" @open-statement="openStatement" />
        </a-tab-pane>
        <a-tab-pane v-if="!selfOp || tab === 'statements'" key="statements" title="对账单">
          <a-result v-if="selfOp" status="info" :title="SELF_OP_NA" :subtitle="SELF_OP_HINT.statements" class="sm-na" />
          <StatementsTab v-else ref="stmtRef" :individual="individual" :open-id="openStatementId" @changed="loadSummary" @request="openRequest" />
        </a-tab-pane>
      </a-tabs>
    </div>

    <div v-if="!selfOp" class="sm-foot">
      <template v-if="!kycIndividual">企业卖家按月对账、开票后由平台对公打款。</template>卖出收入转入余额后只能用于本平台消费，不可退款、不可再结算。
    </div>

    <TransferModal v-model:visible="transferVisible" :income="income" :cash-micros="cashMicros" @done="refreshAll" />
    <CreateRequestModal v-if="!selfOp && !individual" v-model:visible="requestVisible" :personal="kycIndividual" :preselect="requestPreselect" :settle-min-micros="settleMinMicros" @done="refreshAll" @manage-payout="onManagePayout" />
  </div>
</template>

<style scoped>
.sm-arrears { border: 1px solid var(--st-danger, #f53f3f); background: var(--st-danger-light, #ffece8); border-radius: var(--st-radius-card); padding: 12px 16px; font-size: 13px; color: var(--st-text-1); display: flex; flex-direction: column; gap: 6px; }
.sm-arrears__title { display: flex; align-items: center; gap: 12px; font-weight: 600; color: var(--st-danger, #f53f3f); }
.sm-arrears__list { margin: 0; padding-left: 18px; }
.sm-arrears__payee { font-size: 12px; color: var(--st-text-2); }
.sm-alert { margin: 0; }
.sm-cards-wrap { display: block; }
.sm-path-note { margin-top: 8px; font-size: 12px; color: var(--st-text-3); }
.sm-tabs { padding-top: 4px; }
.sm-flow-view { margin-bottom: 12px; }
.sm-na { padding: 24px 0; }
.sm-foot { font-size: 12px; color: var(--st-text-3); text-align: center; padding: 4px 0 8px; }
</style>
