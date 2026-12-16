<script setup lang="ts">
/**
 * 争议裁决（运营、超管裁决，财务只读）。
 * 列表按状态筛选；「待复核申请」只给超管处理。地址栏 ?tab=open|seller_reply|arbitrating|appeal|escalated|all 进对应快捷页签。待裁决超期只标红提醒，不自动判任何一方胜。
 * 系统自动退款 / 自动驳回的行带「系统自动」标签；「超期已升级」页签是超管待办「争议裁决超期」的落点。
 * 用户详情「相关记录」带 ?user=usr_… 进来时落在「全部」，只看该用户作为买家或卖家的争议（筛选框显示「用户」一项，可清除）。
 */
import TabCount from '@/components/TabCount.vue'
import { listCounts } from '@/api/admin/list-counts'
import UserPicker from '@/components/UserPicker.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import { awaitingBuyer, disputeProgress } from '@/utils/dispute-timeline'
import { useDisputeClock } from '@/composables/dispute-clock'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import AutoTag from '@/components/AutoTag.vue'
import { listAdminDisputes, type AdminDispute, type AdminDisputeStatus, type DisputeReasonCode } from '@/api/admin/disputes'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { statusOptions } from '@/utils/status'
import { DISPUTE_REASON, up, waited } from './admin2/helpers'
import { queryStr, useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import { usePaged } from './admin2/usePaged'
import DisputeDrawer from './Disputes/DisputeDrawer.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
const readOnly = computed(() => !session.hasRole(['ops']))

const QUICKS = ['open', 'seller_reply', 'arbitrating', 'confirm', 'appeal', 'escalated', 'all'] as const
const now = useDisputeClock()
type Quick = (typeof QUICKS)[number]
const route = useRoute()
const qUser = queryStr(route.query.user).startsWith('usr_') ? queryStr(route.query.user) : ''
/** 从用户详情带 ?user= 进来时显示「用户」筛选（买家或卖家任一方） */
const showUserFilter = !!qUser
// 地址栏 ?tab= 进对应快捷页签（待办直达）；切换时写回地址栏。带 ?user= 且没带 tab 时落在「全部」
const quick = useQueryTab<Quick>(QUICKS, qUser ? 'all' : 'open', { clear: ['id'] })
const filters = reactive<{ status: AdminDisputeStatus | ''; reason: DisputeReasonCode | ''; buyer_id: string; seller_id: string; user_id: string; escalated: boolean }>({
  status: '',
  reason: '',
  buyer_id: '',
  seller_id: '',
  user_id: qUser,
  escalated: false,
})
const counts = reactive<Record<string, number | null>>({ open: null, arbitrating: null, appeal: null })

function quickStatus(): AdminDisputeStatus | undefined {
  if (quick.value === 'all') return filters.status || undefined
  if (quick.value === 'appeal' || quick.value === 'escalated' || quick.value === 'confirm') return undefined
  return quick.value
}
const list = usePaged<AdminDispute>((pq) =>
  listAdminDisputes({
    ...pq,
    status: quickStatus(),
    queue: quick.value === 'arbitrating' ? 'decide' : quick.value === 'confirm' ? 'confirm' : undefined,
    reason: filters.reason || undefined,
    buyer_id: filters.buyer_id.trim() || undefined,
    seller_id: filters.seller_id.trim() || undefined,
    user_id: filters.user_id.trim() || undefined,
    escalated: quick.value === 'escalated' ? 'active' : filters.escalated ? 'true' : undefined,
    appeal_pending: quick.value === 'appeal' ? 'true' : undefined,
  }),
)

const statusOpts = statusOptions('dispute').map((o) => ({ label: o.label, value: o.value.toLowerCase() }))
const reasonOpts = Object.entries(DISPUTE_REASON).map(([value, label]) => ({ value, label }))

/** 页签数字一次取齐（GET /admin/list-counts，口径同各列表） */
async function loadCounts() {
  const n = await listCounts({
    open: ['/admin/disputes', { status: 'open' }],
    arbitrating: ['/admin/disputes', { status: 'arbitrating', queue: 'decide' }],
    confirm: ['/admin/disputes', { queue: 'confirm' }],
    appeal: ['/admin/disputes', { appeal_pending: 'true' }],
  })
  Object.assign(counts, n)
}
function reset() {
  Object.assign(filters, { status: '', reason: '', buyer_id: '', seller_id: '', user_id: '', escalated: false })
  list.reload()
  listQuery.sync()
}


const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(r: AdminDispute) {
  currentId.value = r.id
  drawer.value = true
}
// 链接直达 ?id=dsp_…：抽屉按编号自己取详情
useDrawerId({
  visible: () => drawer.value,
  id: () => currentId.value,
  open: (id) => {
    currentId.value = id
    drawer.value = true
  },
  prefixes: ['dsp_'],
})
function onChanged() {
  list.load()
  loadCounts()
}
const displayRows = computed(() => list.items.value.map(d => ({
  ...d, progress: disputeProgress(d, 'admin', now.value),
})))
/** 系统自动结案的规则名（加自营直接退款、卖家未回应按调用记录退款） */
const AUTO_RULE_LABEL: Record<string, string> = {
  'dispute.auto_refund': '小额误计费自动退款',
  'dispute.auto_reject': '无异常争议自动驳回',
  'dispute.self_operated_refund': '自营商品按调用记录退款',
  'dispute.no_reply_default': '卖家未回应按调用记录退款',
}
const hasAppeal = (r: AdminDispute) => (!!r.buyer_appeal || !!r.seller_appeal) && !r.appeal_decided_at

onMounted(() => {
  list.reload()
  loadCounts()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r), { rowClass: (r: any) => (r.progress.overdue ? 'dp-row--late' : '') })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.status, filters.reason, filters.user_id, filters.buyer_id, filters.seller_id, filters.escalated], run: () => list.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="查看双方陈述与调用记录，裁决争议并处理复核申请。" help="证据以调用记录为准（token 数、上游与平台计数、状态码、耗时），不含请求与响应内容。待裁决超期标红提醒，不自动裁决。" />
    <a-alert v-if="readOnly" type="info">当前角色无裁决权限</a-alert>

    <div class="st-card">
      <div class="dp-quick">
        <a-tabs v-model:active-key="quick" type="rounded" class="st-status-tabs" @change="list.reload()">
          <a-tab-pane key="open"><template #title>待初筛<TabCount :count="counts.open" /></template></a-tab-pane>
          <a-tab-pane key="seller_reply" title="待卖家回应" />
          <a-tab-pane key="arbitrating"><template #title>待平台裁决<TabCount :count="counts.arbitrating" /></template></a-tab-pane>
          <a-tab-pane key="confirm"><template #title>待买家确认<TabCount :count="counts.confirm" /></template></a-tab-pane>
          <a-tab-pane key="appeal"><template #title>争议复核申请<TabCount :count="counts.appeal" /></template></a-tab-pane>
          <a-tab-pane key="escalated" title="已标记超期" />
          <a-tab-pane key="all" title="全部" />
        </a-tabs>
      </div>
      <a-form :model="filters" layout="inline" class="dp-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item v-if="quick === 'all'" label="状态">
          <a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 130px" />
        </a-form-item>
        <a-form-item label="原因"><a-select v-model="filters.reason" :options="reasonOpts" allow-clear placeholder="全部" style="width: 120px" /></a-form-item>
        <a-form-item v-if="showUserFilter" label="买家或卖家"><UserPicker v-model="filters.user_id" query-key="user" /></a-form-item>
        <a-form-item label="买家"><UserPicker v-model="filters.buyer_id" query-key="buyer_id" /></a-form-item>
        <a-form-item label="卖家"><UserPicker v-model="filters.seller_id" query-key="seller_id" /></a-form-item>
        <a-form-item><a-checkbox v-model="filters.escalated">只看超期</a-checkbox></a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <a-table size="small"
        row-key="id"
        :data="displayRows"
        :loading="list.loading.value"
        :pagination="list.pager"
        :scroll="{ x: 1094 }"
        :row-class="rowClick.rowClass"
        @row-click="rowClick.onRowClick"
        @page-change="list.onPageChange"
        @page-size-change="list.onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="争议号" :width="190">
            <template #cell="{ record }"><CopyText :text="record.dispute_no" /></template>
          </a-table-column>
          <a-table-column title="原因" :width="100">
            <template #cell="{ record }">{{ DISPUTE_REASON[record.reason] ?? record.reason }}</template>
          </a-table-column>
          <a-table-column title="买家 / 卖家" :width="150">
            <template #cell="{ record }">
              <div :title="record.buyer_id || ''">{{ record.buyer_name || record.buyer_id || '—' }}</div>
              <div class="dp-sub" :title="record.seller_id">{{ record.seller_admin_name || record.seller_id }}</div>
            </template>
          </a-table-column>
          <a-table-column title="请求数" align="right" :width="84">
            <template #cell="{ record }">{{ record.items?.length ?? 0 }}</template>
          </a-table-column>
          <a-table-column title="争议金额" align="right" :width="120">
            <template #cell="{ record }"><Money :value="record.amount_micros" trim /></template>
          </a-table-column>
          <a-table-column title="状态" :width="158">
            <template #cell="{ record }">
              <a-tag v-if="record.progress.badge" size="small" class="st-tag st-tag--orange">{{ record.progress.badge }}</a-tag>
              <StatusTag v-else kind="dispute" :value="up(record.status)" />
              <a-tag v-if="record.progress.overdue" size="small" class="st-tag st-tag--red dp-tag">超期</a-tag>
              <a-tag v-if="hasAppeal(record)" size="small" class="st-tag st-tag--orange dp-tag">争议复核申请</a-tag>
              <AutoTag v-if="record.auto_decided" :rule="record.auto_rule" :label="AUTO_RULE_LABEL[record.auto_rule] ?? '系统自动'" class="dp-tag" />
            </template>
          </a-table-column>
          <a-table-column title="提交时间 / 进度" :width="192">
            <template #cell="{ record }">
              <div>{{ formatTime(record.created_at) }}</div>
              <div v-if="record.progress.overdue" class="dp-sub">已等待 {{ waited(record.created_at) }}</div>
              <div v-else-if="record.progress.note" class="dp-sub">{{ record.progress.note }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="100" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="open(record)">
                {{ !readOnly && !awaitingBuyer(record) && (record.status === 'open' || record.status === 'arbitrating') ? '裁决' : isSuper && hasAppeal(record) ? '处理复核' : '查看' }}
              </a-button>
            </template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有符合条件的争议" compact />
        </template>
      </a-table>
    </div>
    <DisputeDrawer v-model:visible="drawer" :dispute-id="currentId" @changed="onChanged" />
  </div>
</template>

<style scoped>
.dp-quick { margin-bottom: 12px; }
.dp-filter { margin-bottom: 12px; row-gap: 8px; }
.dp-mono { font-size: 12px; }
.dp-sub { font-size: 12px; color: var(--st-text-3); }
.dp-tag { margin-left: 4px; }
:deep(.dp-row--late .arco-table-td) { background: var(--st-danger-light); }
</style>
