<script setup lang="ts">
/**
 * 违约认定（风控菜单）：卖家质量违约的立案、取证、披露、申诉、复测、结论与超管复核。
 * 页签（地址栏 ?tab=，待办直达）：conclude 待出结论（已申诉，或已披露且申诉已截止；cases_to_conclude 落点）、
 * active 进行中、all 全部（可按状态筛）。?id=cas_… 直接打开详情。
 * 运营立案、取证、出结论；超管出结论或单管理员模式下出结论即结案，「待复核」页签删除（多名员工时运营出的结论仍在抽屉里由超管复核）。
 * 财务看不到本页（接口只给运营、超管）。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import UserPicker from '@/components/UserPicker.vue'
import StatusTag from '@/components/StatusTag.vue'
import { listAdminCases, type CaseDTO, type CaseListItem, type CaseStatus } from '@/api/admin/cases'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import { formatTime } from '@/utils/format'
import { CASE_RESULT_LABEL, CASE_STATUS, deadlineText } from '@/utils/cases'
import { useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import { fourEyesText, up } from './admin2/helpers'
import LabelTag from './admin2/LabelTag.vue'
import { countOf, usePaged } from './admin2/usePaged'
import CaseDrawer from './Cases/CaseDrawer.vue'
import CreateCaseModal from './Cases/CreateCaseModal.vue'
import ListingPicker from '@/components/ListingPicker.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const todos = useAdminTodosStore()
const isSuper = computed(() => session.role === 'super')

const TABS = ['conclude', 'active', 'all'] as const
type Tab = (typeof TABS)[number]
const tab = useQueryTab<Tab>(TABS, () => 'conclude', { clear: ['id'] })
const filters = reactive({ status: '' as CaseStatus | '', listing_id: '', seller_id: '' })
const counts = reactive<Record<string, number | null>>({ conclude: null })

const list = usePaged<CaseListItem>((pq) =>
  listAdminCases({
    ...pq,
    queue: tab.value === 'conclude' ? tab.value : undefined,
    active: tab.value === 'active' ? 1 : undefined,
    status: tab.value === 'all' ? filters.status || undefined : undefined,
    listing_id: filters.listing_id.trim() || undefined,
    seller_id: filters.seller_id.trim() || undefined,
  }),
)
const statusOpts = (Object.keys(CASE_STATUS) as CaseStatus[]).map((value) => ({ value, label: CASE_STATUS[value].label }))

async function loadCounts() {
  counts.conclude = await countOf(() => listAdminCases({ queue: 'conclude', page_size: 1 }, { silent: true }))
}
function reset() {
  Object.assign(filters, { status: '', listing_id: '', seller_id: '' })
  list.reload()
  listQuery.sync()
}

const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(id: string) {
  currentId.value = id
  drawer.value = true
}
// 链接直达 ?id=cas_…：打开时写进地址栏、关闭时去掉
useDrawerId({ visible: () => drawer.value, id: () => currentId.value, open, prefixes: ['cas_'] })
function onChanged(_c: CaseDTO) {
  list.load()
  loadCounts()
  void todos.load()
}
const createVisible = ref(false)
function onCreated(c: CaseDTO) {
  onChanged(c)
  open(c.id)
}

/** 列表「下一步」：这一行在等谁 */
function nextStep(r: CaseListItem): string {
  switch (r.status) {
    case 'draft':
      return '整理证据包后披露'
    case 'disclosed':
      return r.appeal_open ? `申诉期中 · ${deadlineText(r.appeal_deadline)}` : '申诉已截止，可出结论'
    case 'appealed':
      return r.request_retest && !r.retest_done ? '待登记复测结果' : '可出结论'
    case 'concluded':
      return fourEyesText('待其他管理员复核', '待复核')
    default:
      return ''
  }
}
function opText(r: CaseListItem): string {
  if (isSuper.value && r.status === 'concluded') return '复核'
  if (session.hasRole(['ops']) && (r.status === 'draft' || r.status === 'appealed' || (r.status === 'disclosed' && !r.appeal_open))) return '处理'
  return '查看'
}

onMounted(() => {
  list.reload()
  loadCounts()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r.id))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.status, filters.listing_id, filters.seller_id], run: () => list.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="卖家质量违约的认定：取证、披露、申诉、复测与结论。" help="立案后涉事时段成交明细暂挂；证据披露后卖家有 5 个工作日申诉期，可申请复测；认定成立即结案，对证据覆盖的明细全额冲正。">
      <template v-if="session.hasRole(['ops'])" #extra>
        <a-button type="primary" @click="createVisible = true">发起违约认定</a-button>
      </template>
    </PageHeader>

    <div class="st-card">
      <div class="cs-quick">
        <a-tabs v-model:active-key="tab" type="rounded" class="st-status-tabs" @change="list.reload()">
          <a-tab-pane key="conclude"><template #title>待出结论<TabCount :count="counts.conclude" /></template></a-tab-pane>
          <a-tab-pane key="active" title="进行中" />
          <a-tab-pane key="all" title="全部" />
        </a-tabs>
      </div>
      <a-form :model="filters" layout="inline" class="cs-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item v-if="tab === 'all'" label="状态">
          <a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 140px" />
        </a-form-item>
        <a-form-item label="挂牌"><ListingPicker v-model="filters.listing_id" width="220px" /></a-form-item>
        <a-form-item label="卖家"><UserPicker v-model="filters.seller_id" query-key="seller_id" /></a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
        row-key="id"
        :data="list.items.value"
        :loading="list.loading.value"
        :pagination="list.pager"
        :scroll="{ x: 1180 }"
        @page-change="list.onPageChange"
        @page-size-change="list.onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="编号 / 类别" :width="190">
            <template #cell="{ record }">
              <div class="st-num">{{ record.id }}</div>
              <a-tag size="small" class="st-tag st-tag--red">{{ record.kind_label }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="挂牌" :width="200">
            <template #cell="{ record }">
              <div>{{ record.listing.name }}</div>
              <div class="cs-sub"><span class="st-num">{{ record.listing.model_code }}</span><span v-if="record.listing.short_code"> · {{ record.listing.short_code }}</span> <StatusTag kind="listing" :value="up(record.listing.status)" /></div>
            </template>
          </a-table-column>
          <a-table-column title="卖家" :width="150">
            <template #cell="{ record }"><div :title="record.seller_id">{{ record.seller_name || record.seller_id }}</div></template>
          </a-table-column>
          <a-table-column title="涉事时段" :width="170">
            <template #cell="{ record }">
              <div class="cs-sub">{{ formatTime(record.period_from, 'YYYY-MM-DD HH:mm') }}</div>
              <div class="cs-sub">~ {{ formatTime(record.period_to, 'YYYY-MM-DD HH:mm') }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="200">
            <template #cell="{ record }">
              <LabelTag :map="CASE_STATUS" :value="record.status" />
              <a-tag v-if="record.request_retest" size="small" class="st-tag cs-tag" :class="record.retest_done ? 'st-tag--gray' : 'st-tag--orange'">{{ record.retest_done ? '已复测' : '要求复测' }}</a-tag>
              <a-tag v-if="record.result" size="small" class="st-tag cs-tag" :class="record.result === 'upheld' ? 'st-tag--red' : 'st-tag--green'">{{ CASE_RESULT_LABEL[record.result as 'upheld' | 'dismissed'] }}</a-tag>
              <div class="cs-sub">{{ nextStep(record) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="立案时间" :width="140">
            <template #cell="{ record }"><span class="st-num">{{ formatTime(record.opened_at, 'MM-DD HH:mm') }}</span></template>
          </a-table-column>
          <a-table-column title="操作" :width="90" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="open(record.id)">{{ opText(record) }}</a-button>
            </template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
          <EmptyState v-else :title="tab === 'conclude' ? '没有待出结论的违约认定' : '没有违约认定'" compact />
        </template>
      </a-table>
    </div>
    <CaseDrawer v-model:visible="drawer" :case-id="currentId" @changed="onChanged" />
    <CreateCaseModal v-model:visible="createVisible" @created="onCreated" />
  </div>
</template>

<style scoped>
.cs-quick { margin-bottom: 12px; }
.cs-filter { margin-bottom: 12px; row-gap: 8px; }
.cs-sub { font-size: 12px; color: var(--st-text-3); }
.cs-tag { margin-left: 4px; }
</style>
