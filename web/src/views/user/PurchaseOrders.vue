<script setup lang="ts">
/**
 * 卖家中心「平台采购单」列表。
 * 平台按采购价向你集中采购容量、以「SpeedToken 自营」名义转售。页签：待确认 / 执行中 / 已关闭；点单号进详情（逐行看价格与条款、签署或拒绝）。
 * 接口：GET /api/console/sell/purchase-orders?tab=pending|active|closed
 */
import { onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import SellProcurementNav from './SellProcurementNav.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listSellerPOs, type POTab, type SellerPOSummary } from '@/api/console/sell-purchase-orders'
import { formatDate, formatTime } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import { PO_STATUS, TERMS_LABEL } from './PurchaseOrders/labels'

const route = useRoute()
const router = useRouter()

const TABS: { key: POTab; title: string }[] = [
  { key: 'pending', title: '待确认' },
  { key: 'active', title: '执行中' },
  { key: 'closed', title: '已关闭' },
]
const EMPTY_TEXT: Record<POTab, { title: string; desc: string }> = {
  pending: { title: '没有待确认的采购单', desc: '平台向你发起采购后会发站内信提醒，7 天内确认，逾期自动取消' },
  active: { title: '没有执行中的采购单', desc: '你签署后平台付预付款（后付月结直接上线），平台采购挂牌上线后开始履约' },
  closed: { title: '没有已关闭的采购单', desc: '到期结清、终止或取消的采购单在这里' },
}

const initTab = TABS.some((t) => t.key === route.query.tab) ? (route.query.tab as POTab) : 'pending'
const tab = ref<POTab>(initTab)
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const loadError = ref('')
const items = ref<SellerPOSummary[]>([])
const total = ref(0)
/** 待确认数（页签角标） */
const pendingCount = ref(0)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listSellerPOs({ tab: tab.value, page: page.page, page_size: page.pageSize }, { silent: true })
    items.value = r.items ?? []
    total.value = r.total
    if (tab.value === 'pending') pendingCount.value = r.total
  } catch (e) {
    loadError.value = errMsg(e, '采购单加载失败')
  } finally {
    loading.value = false
  }
}

async function loadPendingCount() {
  if (tab.value === 'pending') return
  try {
    const r = await listSellerPOs({ tab: 'pending', page_size: 1 }, { silent: true })
    pendingCount.value = r.total
  } catch {
    /* 角标读不到不影响列表 */
  }
}

watch(tab, (t) => {
  page.page = 1
  void router.replace({ query: { ...route.query, tab: t } })
  void load()
})

function open(r: SellerPOSummary) {
  void router.push(`/sell/purchase-orders/${r.id}`)
}

/** 确认期限剩余（待确认时） */
function deadlineText(d: string | null): string {
  if (!d) return ''
  const ms = new Date(d).getTime() - Date.now()
  if (ms <= 0) return '已超过确认期限'
  const h = Math.floor(ms / 3_600_000)
  return h >= 24 ? `剩 ${Math.floor(h / 24)} 天 ${h % 24} 小时` : `剩 ${Math.max(h, 0)} 小时`
}

onMounted(() => {
  void load()
  void loadPendingCount()
})
</script>

<template>
  <div class="st-page">
    <PageHeader description="平台按约定的采购价向你集中采购容量，以「SpeedToken 自营」名义转售；你的开放挂牌照常经营（独家采购期间同资产同模型的开放挂牌暂停）。" />
    <SellProcurementNav />

    <div class="po-intro">
      <div class="po-intro__row"><span class="po-intro__k">结算方式</span><span>按平台计量用量 × 采购价从预付款抵扣，超出部分计入平台应付并按约定付款，不收取平台服务费，不计入卖出收入。</span></div>
      <div class="po-intro__row"><span class="po-intro__k">容量分配</span><span>采购单预留的 RPM / TPM 从同一资产的开放挂牌中划出，「我的挂牌」仍显示声明值。</span></div>
      <div class="po-intro__row"><span class="po-intro__k">到期处理</span><span>未用完部分按采购单约定处理，默认顺延 30 天，再次到期后退还剩余预付款。</span></div>
    </div>

    <div class="st-card po-card">
      <a-tabs v-model:active-key="tab">
        <a-tab-pane v-for="t in TABS" :key="t.key">
          <template #title>
            {{ t.title }}<a-badge v-if="t.key === 'pending' && pendingCount > 0" :count="pendingCount" class="po-badge" />
          </template>
        </a-tab-pane>
      </a-tabs>
      <a-alert v-if="loadError" type="error" class="po-alert">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <a-table
        :data="items"
        :loading="loading"
        row-key="id"
        :scroll="{ x: 1200 }"
        :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, showPageSize: true, hideOnSinglePage: total <= page.pageSize }"
        @page-change="(p: number) => { page.page = p; load() }"
        @page-size-change="(s: number) => { page.pageSize = s; page.page = 1; load() }"
      >
        <template #empty>
          <EmptyState compact :title="EMPTY_TEXT[tab].title" :description="EMPTY_TEXT[tab].desc" />
        </template>
        <template #columns>
          <a-table-column title="采购单号" :width="190">
            <template #cell="{ record }"><a-link class="st-num" @click="open(record)">{{ record.po_no }}</a-link></template>
          </a-table-column>
          <a-table-column title="模型" :width="200">
            <template #cell="{ record }">
              <div class="po-models">
                <span v-for="m in record.models" :key="m" class="po-model st-num">{{ m }}</span>
              </div>
            </template>
          </a-table-column>
          <a-table-column title="付款方式" :width="100">
            <template #cell="{ record }">{{ TERMS_LABEL[record.payment_terms as keyof typeof TERMS_LABEL] ?? record.payment_terms }}</template>
          </a-table-column>
          <a-table-column title="预付总额" align="right" :width="120">
            <template #cell="{ record }">
              <span v-if="record.payment_terms === 'postpay_monthly'" class="po-muted">—</span>
              <Money v-else :value="record.prepay_total_micros" />
            </template>
          </a-table-column>
          <a-table-column title="已收预付" align="right" :width="120">
            <template #cell="{ record }"><Money :value="record.prepay_paid_micros" /></template>
          </a-table-column>
          <a-table-column title="已履约" align="right" :width="120">
            <template #cell="{ record }"><Money :value="record.fulfilled_micros" /></template>
          </a-table-column>
          <a-table-column title="剩余预付" align="right" :width="120">
            <template #cell="{ record }"><Money :value="record.prepay_balance_micros" /></template>
          </a-table-column>
          <a-table-column title="平台应付未付" align="right" :width="120">
            <template #cell="{ record }">
              <Money v-if="record.payable_balance_micros" :value="record.payable_balance_micros" />
              <span v-else class="po-muted">—</span>
            </template>
          </a-table-column>
          <a-table-column title="有效期" :width="200">
            <template #cell="{ record }"><span class="st-num">{{ formatDate(record.valid_from) }} ~ {{ formatDate(record.valid_to) }}</span></template>
          </a-table-column>
          <a-table-column title="状态" :width="150">
            <template #cell="{ record }">
              <a-tag size="small" :class="['st-tag', `st-tag--${PO_STATUS[record.status as keyof typeof PO_STATUS]?.tone ?? 'gray'}`]">
                {{ PO_STATUS[record.status as keyof typeof PO_STATUS]?.label ?? record.status }}
              </a-tag>
              <div v-if="record.status === 'supplier_confirming' && record.confirm_deadline" class="po-sub" :title="formatTime(record.confirm_deadline)">
                {{ deadlineText(record.confirm_deadline) }}
              </div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="110" fixed="right">
            <template #cell="{ record }">
              <a-link @click="open(record)">{{ record.status === 'supplier_confirming' ? '查看并确认' : '查看' }}</a-link>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>
  </div>
</template>

<style scoped>
.po-intro {
  background: var(--st-primary-light);
  border: 1px solid #d9ecff;
  border-radius: var(--st-radius-card);
  padding: 14px 20px;
  font-size: 13px;
  color: var(--st-text-2);
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.po-intro__row { display: flex; gap: 12px; line-height: 22px; }
.po-intro__k { flex: none; width: 72px; font-weight: 600; color: var(--st-text-1); }
.po-card { padding-top: 8px; }
.po-badge { margin-left: 6px; }
.po-alert { margin-bottom: 12px; }
.po-models { display: flex; flex-wrap: wrap; gap: 4px; }
.po-model { font-size: 12px; background: var(--st-info-light); padding: 0 6px; border-radius: 3px; line-height: 20px; }
.po-muted { color: var(--st-text-3); }
.po-sub { font-size: 12px; color: var(--st-warning); margin-top: 2px; }
</style>
