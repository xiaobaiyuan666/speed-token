<script setup lang="ts">
/**
 * 供应商入驻（照百度词元所「申报 → 平台审核 → 签约」）：运营、财务、超管。
 * 页签：待初审 / 待复核（多人模式）/ 全部申请 / 已入驻供应商，支持工作台直达。
 * 处理目标 3 个工作日，超过的整行浅红并标「已超 3 个工作日」，不会自动处理。
 * 通过后在详情里「生成采购单草稿」，进入现有采购单审批流（平台采购 → 采购单）。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import PageHeader from '@/components/PageHeader.vue'
import CopyText from '@/components/CopyText.vue'
import { listAdminSupplierApps, listSupplierProfiles, type SupplierAppBrief, type SupplierProfile } from '@/api/admin/suppliers'
import { formatTime } from '@/utils/format'
import { APP_KIND, APP_STATUS, APP_STATUS_MAP, SUPPLIER_TYPE_TEXT, TERMS_TEXT } from '@/utils/supplier'
import type { POPaymentTerms } from '@/api/console/sell-purchase-orders'
import { countOf, usePaged } from './admin2/usePaged'
import LabelTag from './admin2/LabelTag.vue'
import AppDrawer from './Suppliers/AppDrawer.vue'
import { useDrawerId } from '@/utils/drawer-id'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

type Tab = 'initial' | 'review' | 'all' | 'profiles'
const admin = useAdminSessionStore()
const todos = useAdminTodosStore()
const canReview = computed(() => !admin.singleAdmin && admin.hasRole(['finance']))
const route = useRoute()
const router = useRouter()
function fromQuery(): Tab {
  const key = route.query.tab
  if (key === 'review' && canReview.value) return key
  return key === 'all' || key === 'profiles' ? key : 'initial'
}
const tab = ref<Tab>(fromQuery())
watch(fromQuery, (next) => {
  if (tab.value === next) return
  tab.value = next
  reload()
})
const filters = reactive({ q: '', status: '' })
const counts = reactive<{ initial: number | null; review: number | null }>({ initial: null, review: null })

const apps = usePaged<SupplierAppBrief>((pq) =>
  listAdminSupplierApps({
    ...pq,
    todo: tab.value === 'initial' || tab.value === 'review' ? tab.value : undefined,
    status: tab.value === 'all' && filters.status ? (filters.status as SupplierAppBrief['status']) : undefined,
    q: filters.q.trim() || undefined,
  }),
)
const profiles = usePaged<SupplierProfile>((pq) => listSupplierProfiles(pq))

async function loadCounts() {
  const count = (todo: 'initial' | 'review') => countOf(() => listAdminSupplierApps({ todo, page_size: 1 }, { silent: true }))
  const [i, r] = await Promise.all([count('initial'), canReview.value ? count('review') : null])
  Object.assign(counts, { initial: i, review: r })
}
function reload() {
  if (tab.value === 'profiles') profiles.reload()
  else apps.reload()
}
function onTab() {
  router.replace({ query: { ...route.query, tab: tab.value, id: undefined } })
  reload()
}
const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(id: string) {
  currentId.value = id
  drawer.value = true
}
// 链接直达 ?id=sap_…（旧链接 ?open= 同样认）：抽屉按编号自己取详情
useDrawerId({ visible: () => drawer.value, id: () => currentId.value, open, prefixes: ['sap_'] })
function onChanged() {
  void todos.load()
  reload()
  loadCounts()
}
const statusOpts = Object.entries(APP_STATUS)
  .filter(([k]) => k !== 'draft')
  .map(([value, v]) => ({ value, label: v.label }))
const termsText = (xs: POPaymentTerms[]) => xs.map((x) => TERMS_TEXT[x]).join('、') || '—'

onMounted(() => {
  reload()
  loadCounts()
})
/** 整行点开详情 */
const appRowClick = useRowClick((r: any) => open(r.app_id))
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r.id), { rowClass: (r: any) => (r.overdue ? 'sx-row--late' : '') })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const appsQuery = useAutoQuery({ instant: () => [filters.status], text: () => [filters.q], run: () => apps.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="卖家申请成为平台供应商的审核。" help="核对资质、报价、付款与开票信息；通过后系统起草采购单草稿。" />
    <div class="st-card">
      <div class="sx-quick">
        <a-tabs v-model:active-key="tab" type="rounded" class="st-status-tabs" @change="onTab">
          <a-tab-pane key="initial"><template #title>待初审<TabCount :count="counts.initial" /></template></a-tab-pane>
          <a-tab-pane v-if="canReview" key="review"><template #title>待复核<TabCount :count="counts.review" /></template></a-tab-pane>
          <a-tab-pane key="all" title="全部申请" />
          <a-tab-pane key="profiles" title="已入驻供应商" />
        </a-tabs>
      </div>
      <template v-if="tab !== 'profiles'">
        <a-form :model="filters" layout="inline" class="sx-filter" @submit="appsQuery.flush()" @keydown.enter="appsQuery.flush()">
          <a-form-item label="搜索"><a-input v-model="filters.q" allow-clear placeholder="申请编号、企业名称" style="width: 220px" /></a-form-item>
          <a-form-item v-if="tab === 'all'" label="状态"><a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 140px" /></a-form-item>
        </a-form>
        <a-table size="small"
          row-key="id"
          :data="apps.items.value"
          :loading="apps.loading.value"
          :pagination="apps.pager"
          :scroll="{ x: 1100 }"
          :row-class="rowClick.rowClass"
          @row-click="rowClick.onRowClick"
          @page-change="apps.onPageChange"
          @page-size-change="apps.onPageSizeChange"
        >
          <template #empty>
            <div class="sx-empty">
              <template v-if="apps.error.value">加载失败，<a-link @click="apps.load()">重试</a-link></template>
              <template v-else>没有申请</template>
            </div>
          </template>
          <template #columns>
            <a-table-column title="编号" :width="200"><template #cell="{ record }"><CopyText :text="record.app_no" /></template></a-table-column>
            <a-table-column title="企业 / 账号" :width="220">
              <template #cell="{ record }">
                <div>{{ record.company_name || record.supplier.display_name }}</div>
                <div class="sx-sub">{{ record.supplier.id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="类型" :width="90"><template #cell="{ record }">{{ APP_KIND[record.kind as 'onboard'] }}</template></a-table-column>
            <a-table-column title="模型"><template #cell="{ record }">{{ record.models.join('、') || '—' }}</template></a-table-column>
            <a-table-column title="付款方式" :width="170"><template #cell="{ record }">{{ termsText(record.payment_terms) }}</template></a-table-column>
            <a-table-column title="状态" :width="150">
              <template #cell="{ record }">
                <LabelTag :map="APP_STATUS_MAP" :value="record.status" />
                <a-tag v-if="record.overdue" size="small" class="st-tag st-tag--red sx-tag">超 3 个工作日</a-tag>
                <div v-if="record.return_count" class="sx-sub">退回过 {{ record.return_count }} 次</div>
              </template>
            </a-table-column>
            <a-table-column title="提交时间" :width="170"><template #cell="{ record }">{{ formatTime(record.submitted_at) }}</template></a-table-column>
            <a-table-column title="" :width="80" fixed="right">
              <template #cell="{ record }"><a-link @click="open(record.id)">{{ record.status === 'pending_initial' ? '初审' : record.status === 'pending_review' ? '复核' : '查看' }}</a-link></template>
            </a-table-column>
          </template>
        </a-table>
      </template>
      <a-table :row-class="appRowClick.rowClass" @row-click="appRowClick.onRowClick" size="small"
        v-else
        row-key="user_id"
        :data="profiles.items.value"
        :loading="profiles.loading.value"
        :pagination="profiles.pager"
        :scroll="{ x: 1000 }"
        @page-change="profiles.onPageChange"
        @page-size-change="profiles.onPageSizeChange"
      >
        <template #empty>
          <div class="sx-empty">
            <template v-if="profiles.error.value">加载失败，<a-link @click="profiles.load()">重试</a-link></template>
            <template v-else>还没有入驻的供应商</template>
          </div>
        </template>
        <template #columns>
          <a-table-column title="企业 / 账号" :width="240">
            <template #cell="{ record }"><div>{{ record.company_name || record.supplier.display_name }}</div><div class="sx-sub">{{ record.user_id }}</div></template>
          </a-table-column>
          <a-table-column title="类型" :width="90"><template #cell="{ record }">{{ SUPPLIER_TYPE_TEXT[record.supplier_type as 'vendor'] }}</template></a-table-column>
          <a-table-column title="模型"><template #cell="{ record }">{{ record.models.join('、') || '—' }}</template></a-table-column>
          <a-table-column title="付款方式" :width="170"><template #cell="{ record }">{{ termsText(record.payment_terms) }}</template></a-table-column>
          <a-table-column title="税率" :width="70"><template #cell="{ record }">{{ record.tax_rate_ppm / 10_000 }}%</template></a-table-column>
          <a-table-column title="档案" :width="150"><template #cell="{ record }">第 {{ record.version }} 版<div class="sx-sub">{{ formatTime(record.approved_at) }}</div></template></a-table-column>
          <a-table-column title="进行中采购单" :width="110"><template #cell="{ record }">{{ record.open_purchase_orders }}</template></a-table-column>
          <a-table-column title="" :width="120" fixed="right">
            <template #cell="{ record }"><a-link @click="open(record.app_id)">查看 / 生成采购单</a-link></template>
          </a-table-column>
        </template>
      </a-table>
    </div>
    <AppDrawer v-model:visible="drawer" :app-id="currentId" @changed="onChanged" />
  </div>
</template>

<style scoped>
.sx-quick { margin-bottom: 12px; }
.sx-filter { margin-bottom: 12px; }
.sx-sub { font-size: 12px; color: var(--st-text-3); }
.sx-tag { margin-left: 4px; }
.sx-empty { padding: 24px; color: var(--st-text-3); text-align: center; }
:deep(.sx-row--late) td { background: rgb(var(--danger-1)) !important; }
</style>
