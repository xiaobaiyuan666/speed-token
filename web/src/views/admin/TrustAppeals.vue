<script setup lang="ts">
/**
 * 申诉处理：卖家对可信报告和卖家等级的申诉。运营、超管。
 * 快捷页签：未结 / 已结 / 全部（地址栏 ?tab= 记住；未结件数挂在「未结」上）。原「处理中」与「未结」是同一批数据，已去掉，
 * 旧链接 ?status=processing 落到「未结」（TrustAppeals/tabs.ts）。筛选对象、卖家、挂牌短码、只看超期。
 * 作为「卖家等级与申诉」页（/admin/seller-grades?tab=appeals）的页签嵌入（embedded：不显示页头，状态参数改用 ?status=，
 * 因为 ?tab= 归外层页签）；旧地址 /admin/trust-appeals?tab=<状态> 重定向过去（utils/admin-nav.ts trustAppealsTarget）。
 * 处理期限 5 个工作日（后端给 overdue、due_soon）：超期整行浅红、剩 1 个工作日内黄字。超期不会自动出结论。
 */
import TabCount from '@/components/TabCount.vue'
import UserPicker from '@/components/UserPicker.vue'
import { onActivated, onDeactivated, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import AutoTag from '@/components/AutoTag.vue'
import { listAdminAppeals } from '@/api/admin/trust'
import type { AppealTarget, TrustAppeal } from '@/api/trust'
import { formatTime } from '@/utils/format'
import { APPEAL_TARGET_LABEL } from '@/utils/trust'
import { waited } from './admin2/helpers'
import { countOf, usePaged } from './admin2/usePaged'
import AppealDrawer from './TrustAppeals/AppealDrawer.vue'
import { ADMIN_APPEAL_STATUS } from './TrustAppeals/labels'
import { appealTabOf, type AppealTab } from './TrustAppeals/tabs'
import { useDrawerId } from '@/utils/drawer-id'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'
import { patchQuery, whenQuery } from '@/utils/route-query'

const props = defineProps<{ embedded?: boolean }>()
/** 地址栏里记状态的参数：嵌入时 ?status=（?tab= 是外层页签），独立打开时 ?tab= */
const statusKey = props.embedded ? 'status' : 'tab'
const route = useRoute()
const router = useRouter()
const tab = ref<AppealTab>(appealTabOf(route.query[statusKey]))
const filters = reactive<{ target: AppealTarget | ''; seller_id: string; short_code: string; overdue: boolean }>({
  target: '',
  seller_id: typeof route.query.seller_id === 'string' ? route.query.seller_id : '',
  short_code: '',
  overdue: false,
})
const counts = reactive<{ pending: number | null }>({ pending: null })

const list = usePaged<TrustAppeal>((pq) =>
  listAdminAppeals({
    ...pq,
    status: tab.value === 'all' ? undefined : tab.value,
    target: filters.target || undefined,
    seller_id: filters.seller_id.trim() || undefined,
    short_code: filters.short_code.trim() || undefined,
    overdue: filters.overdue ? 'true' : undefined,
  }),
)

async function loadCounts() {
  counts.pending = await countOf(() => listAdminAppeals({ status: 'pending', page_size: 1 }, { silent: true }))
}
function onTab() {
  router.replace({ query: { ...route.query, [statusKey]: tab.value, id: undefined } })
  list.reload()
}
function reset() {
  Object.assign(filters, { target: '', seller_id: '', short_code: '', overdue: false })
  list.reload()
  listQuery.sync()
}
const targetOpts = Object.entries(APPEAL_TARGET_LABEL).map(([value, label]) => ({ value, label }))

const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(r: TrustAppeal) {
  currentId.value = r.id
  drawer.value = true
}
// 链接直达 ?id=tap_…（旧链接 ?open= 同样认）：抽屉按编号自己取详情；只读地址栏参数，嵌进别的页面当页签也能用
useDrawerId({
  visible: () => drawer.value,
  id: () => currentId.value,
  open: (id) => {
    currentId.value = id
    drawer.value = true
  },
  prefixes: ['tap_'],
})
function onChanged() {
  list.load()
  loadCounts()
}
const unresolved = (s: string) => s === 'open' || s === 'processing' || s === 'reviewing'
const actionText = (s: string) => (unresolved(s) ? '出结论' : '查看')

onMounted(() => {
  // 旧链接 ?status=processing 等：地址栏改成「未结」，与页签一致
  const raw = route.query[statusKey]
  if (raw !== undefined && raw !== tab.value) router.replace({ query: { ...route.query, [statusKey]: tab.value } })
  list.reload()
  loadCounts()
})
// 嵌在「卖家等级与申诉」的 KeepAlive 里，外层切页签会清掉 ?status=、?seller_id=；切回来时按保留的状态与卖家筛选写回地址栏
let away = false
onDeactivated(() => (away = true))
onActivated(() => {
  if (!away) return
  away = false
  if (!props.embedded) return
  // 外层切页签的 router.replace 可能还没完成：等地址栏切到 ?tab=appeals 再写
  whenQuery(route, 'tab', 'appeals', () => {
    const q = patchQuery(route.query, { [statusKey]: tab.value, seller_id: filters.seller_id.trim() || undefined })
    if (q) void router.replace({ query: q as Record<string, string> })
  })
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r), { rowClass: (r: any) => (r.overdue ? 'ta-row--late' : '') })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.target, filters.seller_id, filters.overdue], text: () => [filters.short_code], run: () => list.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader v-if="!embedded"
      description="卖家对可信报告和卖家等级的申诉。提交即由系统受理；平台故障导致的由系统直接更正，其余由管理员出结论，确认即生效。"
      help="处理时限 5 个工作日，超期标红提醒。系统根据平台故障记录预填结论草案，供出结论时参考。"
    />

    <div class="st-card">
      <div class="ta-quick">
        <a-tabs v-model:active-key="tab" type="rounded" class="st-status-tabs" @change="onTab">
          <a-tab-pane key="pending"><template #title>未结<TabCount :count="counts.pending" /></template></a-tab-pane>
          <a-tab-pane key="closed" title="已结" />
          <a-tab-pane key="all" title="全部" />
        </a-tabs>
      </div>
      <a-form :model="filters" layout="inline" class="ta-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item label="对象"><a-select v-model="filters.target" :options="targetOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
        <a-form-item label="卖家"><UserPicker v-model="filters.seller_id" query-key="seller_id" /></a-form-item>
        <a-form-item label="挂牌"><a-input v-model="filters.short_code" allow-clear placeholder="短码" style="width: 110px" /></a-form-item>
        <a-form-item><a-checkbox v-model="filters.overdue">只看超期</a-checkbox></a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <a-table size="small"
        row-key="id"
        :data="list.items.value"
        :loading="list.loading.value"
        :pagination="list.pager"
        :scroll="{ x: 1180 }"
        :row-class="rowClick.rowClass"
        @row-click="rowClick.onRowClick"
        @page-change="list.onPageChange"
        @page-size-change="list.onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="编号" :width="200">
            <template #cell="{ record }"><CopyText :text="record.appeal_no" /></template>
          </a-table-column>
          <a-table-column title="对象" :width="150">
            <template #cell="{ record }">
              {{ APPEAL_TARGET_LABEL[record.target] ?? record.target }}
              <a v-if="record.short_code" :href="`/trust/${record.short_code}`" target="_blank" rel="noopener" class="ta-code">{{ record.short_code }}</a>
            </template>
          </a-table-column>
          <a-table-column title="卖家" :width="170">
            <template #cell="{ record }">
              <div>{{ record.seller_name || record.seller_id }}</div>
              <div v-if="record.seller_name && record.seller_name !== record.seller_id" class="ta-sub">{{ record.seller_id }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="120">
            <template #cell="{ record }">
              <span :class="`ta-st is-${ADMIN_APPEAL_STATUS[record.status]?.tone ?? 'info'}`">{{ ADMIN_APPEAL_STATUS[record.status]?.label ?? record.status }}</span>
              <a-tag v-if="record.overdue" size="small" class="st-tag st-tag--red ta-tag">超期</a-tag>
              <AutoTag v-if="record.repeat" repeat />
            </template>
          </a-table-column>
          <a-table-column title="提交时间 / 已等待" :width="170">
            <template #cell="{ record }">
              <div>{{ formatTime(record.created_at) }}</div>
              <div v-if="unresolved(record.status)" class="ta-sub">已等待 {{ waited(record.created_at) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="处理期限" :width="170">
            <template #cell="{ record }">
              <div v-if="unresolved(record.status)" :class="{ 'ta-late': record.overdue, 'ta-soon': record.due_soon }">
                {{ formatTime(record.reply_deadline) }}
                <div v-if="record.due_soon" class="ta-soon">即将超时</div>
              </div>
              <div v-else class="ta-sub">{{ record.decided_at ? `结论 ${formatTime(record.decided_at)}` : '—' }}</div>
            </template>
          </a-table-column>
          <a-table-column title="经办" :width="140">
            <template #cell="{ record }">
              <div v-if="record.auto_accepted">受理 <AutoTag label="申诉提交即受理并预填结论草案" /></div>
              <div v-else-if="record.handler_name">受理 {{ record.handler_name }}</div>
              <div v-if="record.reviewer_name" class="ta-sub">结论 {{ record.reviewer_name }}</div>
              <div v-else-if="record.decided_at" class="ta-sub">结论 <AutoTag label="申诉平台故障时段自动更正" /></div>
              <span v-if="!record.handler_name && !record.auto_accepted && !record.decided_at" class="ta-sub">—</span>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="open(record)">{{ actionText(record.status) }}</a-button>
            </template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有符合条件的申诉" compact />
        </template>
      </a-table>
    </div>
    <AppealDrawer v-model:visible="drawer" :appeal-id="currentId" @changed="onChanged" @open="(id: string) => (currentId = id)" />
  </div>
</template>

<style scoped>
.ta-quick { margin-bottom: 12px; overflow-x: auto; }
.ta-filter { margin-bottom: 12px; row-gap: 8px; }
.ta-sub { font-size: 12px; color: var(--st-text-3); }
.ta-code { margin-left: 6px; font-family: var(--st-mono); font-size: 12px; color: var(--st-primary); }
.ta-tag { margin-left: 4px; }
.ta-late { color: var(--st-danger); }
.ta-soon { color: var(--st-warning); font-size: 12px; }
.ta-st.is-warning { color: var(--st-warning); }
.ta-st.is-success { color: var(--st-success); }
.ta-st.is-danger { color: var(--st-danger); }
.ta-st.is-info { color: var(--st-text-2); }
:deep(.ta-row--late .arco-table-td) { background: var(--st-danger-light); }
</style>
