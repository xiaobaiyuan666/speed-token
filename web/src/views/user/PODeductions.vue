<script setup lang="ts">
/**
 * 卖家中心「平台采购扣款」列表。
 * 只列平台复核通过、已通知你的扣款单；申辩期内的排在「待处理」页签。点单号进详情申辩或确认。
 * 接口：GET /api/console/sell/po-deductions?status=&po_id=
 * 顶部逾期提示：GET /api/console/sell/po-recovery——有逾期未付的平台采购款（未用预付逾期转的追偿、逾期的质量追偿）时，
 * 说明平台会自动抵扣、结清前不能发起结算申请和转入余额；未逾期的显示最近的付款期限。
 */
import { onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import SellProcurementNav from './SellProcurementNav.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { getSellerPORecovery, listSellerDeductions, type PODeductionStatus, type SellerPODeduction, type SellerPORecovery } from '@/api/console/sell-purchase-orders'
import { formatTime } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import { DEDUCTION_RULE_LABEL, DEDUCTION_STATUS, leftText } from './PurchaseOrders/labels'

const route = useRoute()
const router = useRouter()

type Tab = 'notified' | 'appealed' | 'effective' | 'all'
const TABS: { key: Tab; title: string }[] = [
  { key: 'notified', title: '待处理（申辩期内）' },
  { key: 'appealed', title: '已申辩' },
  { key: 'effective', title: '已生效' },
  { key: 'all', title: '全部' },
]
const initTab = TABS.some((t) => t.key === route.query.tab) ? (route.query.tab as Tab) : 'notified'
const tab = ref<Tab>(initTab)
const poId = typeof route.query.po_id === 'string' ? route.query.po_id : undefined
/** 筛选提示用采购单号（链接带 po_no；没带时取返回的第一行），不显示内部 ID */
const poNo = ref(typeof route.query.po_no === 'string' ? route.query.po_no : '')
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const loadError = ref('')
const items = ref<SellerPODeduction[]>([])
const total = ref(0)
const pendingCount = ref(0)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const status = tab.value === 'all' ? undefined : (tab.value as PODeductionStatus)
    const r = await listSellerDeductions({ status, po_id: poId, page: page.page, page_size: page.pageSize }, { silent: true })
    items.value = r.items ?? []
    if (poId && !poNo.value && items.value.length) poNo.value = items.value[0].po_no
    total.value = r.total
    if (tab.value === 'notified') pendingCount.value = r.total
  } catch (e) {
    loadError.value = errMsg(e, '扣款单加载失败')
  } finally {
    loading.value = false
  }
}
async function loadPending() {
  if (tab.value === 'notified') return
  try {
    pendingCount.value = (await listSellerDeductions({ status: 'notified', po_id: poId, page_size: 1 }, { silent: true })).total
  } catch {
    /* 角标读不到不影响列表 */
  }
}
watch(tab, (t) => {
  page.page = 1
  void router.replace({ query: { ...route.query, tab: t } })
  void load()
})
const recovery = ref<SellerPORecovery | null>(null)
async function loadRecovery() {
  try {
    recovery.value = await getSellerPORecovery({ silent: true })
  } catch {
    recovery.value = null
  }
}
onMounted(() => {
  void load()
  void loadPending()
  void loadRecovery()
})
const open = (r: SellerPODeduction) => void router.push(`/sell/po-deductions/${r.id}`)
</script>

<template>
  <div class="st-page">
    <PageHeader description="平台采购单的质量扣款：平台按采购单约定的规则（可用性、故障响应、模型替换 / 降级）计算，财务复核后通知你；7 天申辩期内可申辩或确认，逾期自动生效。" />
    <SellProcurementNav />
    <a-alert v-if="recovery?.settlement_blocked" type="error" class="pl-gap">
      你有逾期未付的平台采购款 <Money :value="recovery.overdue_micros" :tooltip="false" />（{{ recovery.overdue_deductions }} 张单）。
      平台每天从你的开放市场待结算收入、已结束采购单的保证金里自动抵扣一次；结清前不能发起结算申请、不能把卖出收入转入余额。
      直接付款到平台对公账户也可以，财务登记后同样结清。
    </a-alert>
    <a-alert v-else-if="recovery && recovery.outstanding_micros > 0" type="warning" class="pl-gap">
      待你支付的平台采购款 <Money :value="recovery.outstanding_micros" :tooltip="false" />
      <template v-if="recovery.next_due_at">，最近的付款期限 {{ formatTime(recovery.next_due_at, 'YYYY-MM-DD HH:mm') }}</template>。
      逾期未付的会从开放市场收入自动抵扣，并暂停结算申请和转入余额。
    </a-alert>
    <a-alert v-if="poId" type="info" class="pl-gap">当前筛选：采购单 {{ poNo || '（指定）' }}<a-link @click="router.push('/sell/po-deductions')">查看全部</a-link></a-alert>
    <div class="st-card pl-card">
      <a-tabs v-model:active-key="tab">
        <a-tab-pane v-for="t in TABS" :key="t.key">
          <template #title>{{ t.title }}<a-badge v-if="t.key === 'notified' && pendingCount > 0" :count="pendingCount" class="pl-badge" /></template>
        </a-tab-pane>
      </a-tabs>
      <a-alert v-if="loadError" type="error" class="pl-gap">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <a-table
        :data="items"
        :loading="loading"
        row-key="id"
        :scroll="{ x: 1000 }"
        :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, hideOnSinglePage: total <= page.pageSize }"
        @page-change="(p: number) => { page.page = p; load() }"
      >
        <template #empty><EmptyState compact title="没有扣款单" description="平台通知你质量扣款时会发站内信" /></template>
        <template #columns>
          <a-table-column title="扣款单号" :width="190">
            <template #cell="{ record }"><a-link class="st-num" @click="open(record)">{{ record.deduction_no }}</a-link></template>
          </a-table-column>
          <a-table-column title="采购单" :width="180">
            <template #cell="{ record }"><a-link class="st-num" @click="router.push(`/sell/purchase-orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link></template>
          </a-table-column>
          <a-table-column title="规则" :width="130">
            <template #cell="{ record }">{{ DEDUCTION_RULE_LABEL[record.rule as keyof typeof DEDUCTION_RULE_LABEL] ?? record.rule }}</template>
          </a-table-column>
          <a-table-column title="金额" align="right" :width="120"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
          <a-table-column title="待你支付" align="right" :width="120">
            <template #cell="{ record }">
              <Money v-if="record.outstanding_micros" :value="record.outstanding_micros" />
              <span v-else class="pl-muted">—</span>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="170">
            <template #cell="{ record }">
              <a-tag size="small" :class="['st-tag', `st-tag--${DEDUCTION_STATUS[record.status as keyof typeof DEDUCTION_STATUS]?.tone ?? 'gray'}`]">
                {{ DEDUCTION_STATUS[record.status as keyof typeof DEDUCTION_STATUS]?.label ?? record.status }}
              </a-tag>
              <div v-if="record.status === 'notified' && leftText(record.appeal_deadline)" class="pl-sub" :title="formatTime(record.appeal_deadline)">
                申辩{{ leftText(record.appeal_deadline) }}
              </div>
              <div v-if="record.outstanding_micros > 0 && record.overdue_at" class="pl-err">已逾期，平台自动抵扣中</div>
              <div v-else-if="record.outstanding_micros > 0 && record.pay_due_at" class="pl-sub" :title="formatTime(record.pay_due_at)">
                付款{{ leftText(record.pay_due_at) ?? '期限已到' }}
              </div>
            </template>
          </a-table-column>
          <a-table-column title="通知时间" :width="170"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
          <a-table-column title="操作" :width="110" fixed="right">
            <template #cell="{ record }"><a-link @click="open(record)">{{ record.status === 'notified' ? '申辩 / 确认' : '查看' }}</a-link></template>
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
.pl-sub { font-size: 12px; color: var(--st-warning); margin-top: 2px; }
.pl-err { font-size: 12px; color: var(--st-danger); margin-top: 2px; }
</style>
