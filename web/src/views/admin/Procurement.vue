<script setup lang="ts">
/**
 * 平台采购（管理端、11 角色与审批；运营、财务、超管）。
 * 页签：采购工作台（运营、超管）/ 采购单 / 付款台账 / 自营售价 / 扣款与追偿 / 对账单与发票。
 * - 审批中心和工作台共用当前员工的待办数，单管理员模式保留扣款与对账单例外。
 * - 「供应商发票」并入「对账单与发票」：对账单列表的「发票」列多一行供应商发票状态；下方子页签「供应商发票」是原来的核对列表；
 * 旧地址 ?tab=supplier-invoices 落到 ?tab=statements&sub=invoices。
 * - 原来最多 3 条提示条合并为一条可展开的提示，每条直跳筛选好的列表；数量读统一待办（GET /api/admin/todos）与采购计数。
 * 新供应商的入驻审核在单独的菜单「供应商入驻」（/admin/suppliers）。页签记在地址栏 ?tab=，从详情页返回时回到原页签。
 * 采购单编辑、详情是单独的路由（/admin/procurement/orders/new、/:id、/:id/edit），侧栏仍高亮本菜单。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import { getProcurementTodo2, type ProcurementTodo2 } from '@/api/admin/procurement'
import WorkbenchTab from './Procurement/WorkbenchTab.vue'
import OrdersTab from './Procurement/OrdersTab.vue'
import ApprovalTab from './Procurement/ApprovalTab.vue'
import { procurementQueues } from './Procurement/approvals'
import PaymentsTab from './Procurement/PaymentsTab.vue'
import SalePricesTab from './Procurement/SalePricesTab.vue'
import DeductionsPanel from './Procurement/DeductionsPanel.vue'
import StatementsPanel from './Procurement/StatementsPanel.vue'
import SupplierInvoicesPanel from './Procurement/SupplierInvoicesPanel.vue'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()
const canWorkbench = computed(() => admin.hasRole(['ops']))

const TABS = ['workbench', 'orders', 'approvals', 'payments', 'sale-prices', 'deductions', 'statements'] as const
type Tab = (typeof TABS)[number]
const defaultTab = (): Tab => (canWorkbench.value ? 'workbench' : 'orders')
function fromQuery(): Tab {
  const raw = String(route.query.tab ?? '')
  if (raw === 'supplier-invoices') return 'statements' // 旧地址：供应商发票并入对账单与发票
  const t = raw as Tab
  if (!TABS.includes(t)) return defaultTab()
  if (t === 'workbench' && !canWorkbench.value) return defaultTab()
  if (t === 'approvals' && !showApprovals.value) return 'orders'
  return t
}
const showApprovals = computed(() => admin.singleAdmin || admin.hasRole(['finance']))
const tab = ref<Tab>(fromQuery())
/** 对账单与发票的子页签：对账单 / 供应商发票 */
const stmtSub = ref<'statements' | 'invoices'>(route.query.tab === 'supplier-invoices' || route.query.sub === 'invoices' ? 'invoices' : 'statements')
if (route.query.tab === 'supplier-invoices') router.replace({ query: { ...route.query, tab: 'statements', sub: 'invoices' } })
watch(
  () => route.query.sub,
  (v) => {
    if (v === 'invoices') stmtSub.value = 'invoices'
  },
)
watch(stmtSub, (v) => {
  if (tab.value === 'statements') router.replace({ query: { ...route.query, sub: v === 'invoices' ? 'invoices' : undefined } })
})
watch(tab, (t) => {
  if (route.query.tab !== t) router.replace({ query: { tab: t } })
})
watch(
  () => route.query.tab,
  () => (tab.value = fromQuery()),
)

const todo = ref<ProcurementTodo2 | null>(null)
async function loadTodo() {
  try {
    todo.value = await getProcurementTodo2({ silent: true })
  } catch {
    todo.value = null
  }
}
const todos = useAdminTodosStore()
// 处理后同时更新工作台和本页数字。已打开的台账切回来时重新拉取，避免显示旧状态。
function refresh() {
  void loadTodo()
  void todos.load()
}
const PO_APPROVAL_TYPES = new Set([...procurementQueues.map(q => q.type), 'po_deductions_review', 'po_deductions_appealed', 'po_statements_disputed', 'po_statements_to_invoice', 'po_statements_to_pay'])
const approvalCount = computed(() => todos.items.filter((t) => PO_APPROVAL_TYPES.has(t.type)).reduce((n, t) => n + t.count, 0))
onMounted(refresh)

/** 合并后的提示条：每条一句话 + 直跳筛选好的列表 */
interface Hint {
  key: string
  text: string
  go: () => void
  warn?: boolean
  tip?: string
}
const hints = computed<Hint[]>(() => {
  const t = todo.value
  if (!t) return []
  const out: Hint[] = []
  const goTab = (k: Tab, q: Record<string, string> = {}) => () => router.replace({ query: { tab: k, ...q } })
  if (t.invariant_failed) out.push({ key: 'inv', warn: true, text: `${t.invariant_failed} 张采购单每日对账核对不一致，请财务核查`, go: () => router.push('/admin/risk?tab=events&status=pending&rule_code=po_invariant&human=false') })
  if (t.low_balance) out.push({ key: 'low', warn: true, text: `${t.low_balance} 张执行中的采购单预付余额低于提醒线`, go: goTab('orders', { status: 'active' }) })
  if (t.terminate_suggested) out.push({ key: 'term', warn: true, tip: '原因：认定掉包、90 天内两次故障超时或供应商等级暂停', text: `${t.terminate_suggested} 张采购单建议终止`, go: goTab('orders') })
  const apps = t.supplier_apps_initial ?? 0
  if (apps) out.push({ key: 'apps', text: `${apps} 张新供应商入驻申请待审核`, go: () => router.push('/admin/suppliers?tab=initial') })
  if (showApprovals.value && approvalCount.value) out.push({ key: 'appr', text: `${approvalCount.value} 件采购审批待处理`, go: goTab('approvals') })
  if (t.supplier_invoices) out.push({ key: 'sinv', text: `${t.supplier_invoices} 张供应商上传的发票待核对`, go: () => router.replace({ query: { tab: 'statements', sub: 'invoices' } }) })
  return out
})
const hintsOpen = ref(false)
const hintWarn = computed(() => hints.value.some((h) => h.warn))
</script>

<template>
  <div class="st-page">
    <PageHeader description="管理采购单、供应商签约、付款和自营挂牌。" :help="admin.singleAdmin ? '提交即发给供应商签署，付款登记后自动生成自营挂牌。' : '运营发起采购，财务复核，需超管审批的单据通过后再通知供应商签署。'">
      <template #extra>
        <a-button v-if="canWorkbench" type="primary" @click="tab = 'workbench'"><template #icon><icon-plus /></template>发起采购</a-button>
      </template>
    </PageHeader>
    <a-alert v-if="hints.length" :type="hintWarn ? 'warning' : 'info'" class="pc-hints">
      <div class="pc-hints__head">
        <span>{{ hints[0].text }}<a-tooltip v-if="hints[0].tip" :content="hints[0].tip"><icon-question-circle class="pc-hints__tip" /></a-tooltip><a-link class="pc-hints__go" @click="hints[0].go()">查看</a-link></span>
        <a-link v-if="hints.length > 1" @click="hintsOpen = !hintsOpen">{{ hintsOpen ? '收起' : `展开其余 ${hints.length - 1} 条` }}</a-link>
      </div>
      <template v-if="hintsOpen">
        <div v-for="h in hints.slice(1)" :key="h.key" class="pc-hints__line">· {{ h.text }}<a-tooltip v-if="h.tip" :content="h.tip"><icon-question-circle class="pc-hints__tip" /></a-tooltip><a-link class="pc-hints__go" @click="h.go()">查看</a-link></div>
      </template>
    </a-alert>
    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane v-if="canWorkbench" key="workbench" title="采购工作台"><WorkbenchTab /></a-tab-pane>
        <a-tab-pane key="orders" title="采购单"><OrdersTab v-if="tab === 'orders'" :key="String(route.query.status ?? '')" /></a-tab-pane>
        <a-tab-pane v-if="showApprovals" key="approvals">
          <template #title>审批中心 <TabCount :count="approvalCount" /></template>
          <ApprovalTab v-if="tab === 'approvals'" :todo="todo" @changed="refresh" />
        </a-tab-pane>
        <a-tab-pane key="payments">
          <template #title>付款台账 <TabCount :count="todo?.payments_due" /></template>
          <PaymentsTab v-if="tab === 'payments'" @changed="refresh" />
        </a-tab-pane>
        <a-tab-pane key="sale-prices">
          <template #title>自营售价</template>
          <SalePricesTab v-if="tab === 'sale-prices'" @changed="refresh" />
        </a-tab-pane>
        <a-tab-pane key="deductions">
          <template #title>
            扣款与追偿 <TabCount :count="todo?.recovery_open" />
            <a-tag v-if="todo?.overdue_recovery" size="small" class="st-tag st-tag--red pc-badge">逾期 {{ todo.overdue_recovery }}</a-tag>
          </template>
          <DeductionsPanel v-if="tab === 'deductions'" @changed="refresh" />
        </a-tab-pane>
        <a-tab-pane key="statements">
          <template #title>对账单与发票 <TabCount :count="todo?.supplier_invoices" /></template>
          <a-radio-group v-model="stmtSub" type="button" size="small" class="pc-sub">
            <a-radio value="statements">采购对账单</a-radio>
            <a-radio value="invoices">供应商发票<TabCount :count="todo?.supplier_invoices" /></a-radio>
          </a-radio-group>
          <StatementsPanel v-if="stmtSub === 'statements'" @changed="refresh" />
          <SupplierInvoicesPanel v-else @changed="refresh" />
        </a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>

<style scoped>
.pc-badge { margin-left: 4px; }
.pc-hints { margin-bottom: 12px; }
.pc-hints__head { display: flex; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.pc-hints__line { margin-top: 4px; }
.pc-hints__go { margin-left: 8px; }
.pc-hints__tip { margin-left: 4px; color: var(--st-text-3); cursor: help; vertical-align: -2px; }
.pc-sub { margin-bottom: 12px; }
</style>
