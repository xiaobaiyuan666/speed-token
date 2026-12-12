<script setup lang="ts">
/**
 * 卖家中心「采购对账单」列表。
 * 后付月结与允许超出预付的平台采购单，每月 3 日（北京时间）出上一月的对账单；确认期 7 天，逾期视为确认。
 * 与开放市场的「收入与结算」是两种单据：这里是平台向你采购的应付，不含平台服务费。
 * 接口：GET /api/console/sell/po-statements?status=&po_id=&period=
 */
import { onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import SellProcurementNav from './SellProcurementNav.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listSellerStatements, type POStatementStatus, type SellerPOStatement } from '@/api/console/sell-purchase-orders'
import { formatTime } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import { leftText, STATEMENT_STATUS } from './PurchaseOrders/labels'

const route = useRoute()
const router = useRouter()

type Tab = 'pending_confirm' | 'to_invoice' | 'all'
const TABS: { key: Tab; title: string }[] = [
  { key: 'pending_confirm', title: '待确认' },
  // 已确认、等供应商开票的对账单放卖家待办（接口按 status=confirmed 过滤）
  { key: 'to_invoice', title: '待开票' },
  { key: 'all', title: '全部' },
]
const initTab = TABS.some((t) => t.key === route.query.tab) ? (route.query.tab as Tab) : 'pending_confirm'
const tab = ref<Tab>(initTab)
const poId = typeof route.query.po_id === 'string' ? route.query.po_id : undefined
/** 筛选提示用采购单号（链接带 po_no；没带时取返回的第一行），不显示内部 ID */
const poNo = ref(typeof route.query.po_no === 'string' ? route.query.po_no : '')
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const loadError = ref('')
const items = ref<SellerPOStatement[]>([])
const total = ref(0)
const pendingCount = ref(0)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const status: POStatementStatus | undefined =
      tab.value === 'all' ? undefined : tab.value === 'to_invoice' ? 'confirmed' : tab.value
    const r = await listSellerStatements({ status, po_id: poId, page: page.page, page_size: page.pageSize }, { silent: true })
    items.value = r.items ?? []
    if (poId && !poNo.value && items.value.length) poNo.value = items.value[0].po_no
    total.value = r.total
    if (tab.value === 'pending_confirm') pendingCount.value = r.total
  } catch (e) {
    loadError.value = errMsg(e, '对账单加载失败')
  } finally {
    loading.value = false
  }
}
async function loadPending() {
  if (tab.value === 'pending_confirm') return
  try {
    pendingCount.value = (await listSellerStatements({ status: 'pending_confirm', po_id: poId, page_size: 1 }, { silent: true })).total
  } catch {
    /* 角标读不到不影响列表 */
  }
}
watch(tab, (t) => {
  page.page = 1
  void router.replace({ query: { ...route.query, tab: t } })
  void load()
})
onMounted(() => {
  void load()
  void loadPending()
})
const open = (r: SellerPOStatement) => void router.push(`/sell/po-statements/${r.id}`)
</script>

<template>
  <div class="st-page">
    <PageHeader description="后付月结与允许超出预付的平台采购单，每月 3 日出上一个月（北京时间）的采购对账单。7 天内确认或提异议，逾期视为确认；确认后你开增值税专票，平台登记后付款。" />
    <SellProcurementNav />
    <a-alert v-if="poId" type="info" class="pl-gap">当前筛选：采购单 {{ poNo || '（指定）' }}<a-link @click="router.push('/sell/po-statements')">查看全部</a-link></a-alert>
    <div class="st-card pl-card">
      <a-tabs v-model:active-key="tab">
        <a-tab-pane v-for="t in TABS" :key="t.key">
          <template #title>{{ t.title }}<a-badge v-if="t.key === 'pending_confirm' && pendingCount > 0" :count="pendingCount" class="pl-badge" /></template>
        </a-tab-pane>
      </a-tabs>
      <a-alert v-if="loadError" type="error" class="pl-gap">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <a-table
        :data="items"
        :loading="loading"
        row-key="id"
        :scroll="{ x: 1100 }"
        :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, hideOnSinglePage: total <= page.pageSize }"
        @page-change="(p: number) => { page.page = p; load() }"
      >
        <template #empty><EmptyState compact title="没有采购对账单" description="后付或允许超出预付的采购单，有应付变动的月份才出单" /></template>
        <template #columns>
          <a-table-column title="对账单号" :width="190">
            <template #cell="{ record }"><a-link class="st-num" @click="open(record)">{{ record.statement_no }}</a-link></template>
          </a-table-column>
          <a-table-column title="采购单" :width="180">
            <template #cell="{ record }"><a-link class="st-num" @click="router.push(`/sell/purchase-orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link></template>
          </a-table-column>
          <a-table-column title="月份" :width="120">
            <template #cell="{ record }">
              <span class="st-num">{{ record.period }}</span>
              <a-tag v-if="record.is_final" size="small" color="purple" style="margin-left: 6px">期末对账单</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="采购成本" align="right" :width="120"><template #cell="{ record }"><Money :value="record.cost_micros" /></template></a-table-column>
          <a-table-column title="扣款" align="right" :width="110">
            <template #cell="{ record }"><Money v-if="record.deductions_micros" :value="-record.deductions_micros" signed /><span v-else class="pl-muted">—</span></template>
          </a-table-column>
          <a-table-column title="应付净额" align="right" :width="120"><template #cell="{ record }"><Money :value="record.net_payable_micros" /></template></a-table-column>
          <a-table-column title="状态" :width="170">
            <template #cell="{ record }">
              <a-tag size="small" :class="['st-tag', `st-tag--${STATEMENT_STATUS[record.status as keyof typeof STATEMENT_STATUS]?.tone ?? 'gray'}`]">
                {{ STATEMENT_STATUS[record.status as keyof typeof STATEMENT_STATUS]?.label ?? record.status }}
              </a-tag>
              <div v-if="record.status === 'pending_confirm' && leftText(record.confirm_deadline)" class="pl-sub" :title="formatTime(record.confirm_deadline)">
                {{ leftText(record.confirm_deadline) }}，逾期视为确认
              </div>
              <div v-else-if="record.auto_confirmed" class="pl-muted pl-small">逾期确认</div>
            </template>
          </a-table-column>
          <a-table-column title="发票" :width="160">
            <template #cell="{ record }"><span v-if="record.invoice_no" class="st-num">{{ record.invoice_no }}</span><span v-else class="pl-muted">未登记</span></template>
          </a-table-column>
          <a-table-column title="操作" :width="110" fixed="right">
            <template #cell="{ record }"><a-link @click="open(record)">{{ record.status === 'pending_confirm' ? '核对确认' : '查看' }}</a-link></template>
          </a-table-column>
        </template>
      </a-table>
    </div>
  </div>
</template>

<style scoped>
.pl-card { padding-top: 8px; }
.pl-badge { margin-left: 6px; }
.pl-gap { margin-bottom: 12px; }
.pl-muted { color: var(--st-text-3); }
.pl-small { font-size: 12px; margin-top: 2px; }
.pl-sub { font-size: 12px; color: var(--st-warning); margin-top: 2px; }
</style>
