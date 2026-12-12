<script setup lang="ts">
/**
 * 实名审核
 * 页签：待审核 / 待补充 / 已通过 / 已驳回 / 已失效（GET /admin/kyc?status=，响应带各状态 counts）。取消事后抽查，「抽查」页签删除。
 * 自动核验一致的（个人、以及经办人是法定代表人本人的企业）不进待审核，直接在「已通过」（标「自动」）。
 * 待审核按转人工原因分组筛选（reason_counts）。审核抽屉见 Kyc/KycDrawer.vue。
 * 冻结或解冻卖出能力不在本页，在用户管理。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import StatusTag from '@/components/StatusTag.vue'
import { approveKyc, listKyc, type AdminKycItem, type KycStatusCode } from '@/api/admin/kyc'
import BatchBar from '@/components/BatchBar.vue'
import BatchModal from '@/components/BatchModal.vue'
import { BATCH_MAX } from '@/api/admin/batch'
import { kycBatchBlocker, runEachEligible } from '@/utils/batch-approve'
import { errMsg } from './admin2/helpers'
import { formatTime } from '@/utils/format'
import { useDrawerId } from '@/utils/drawer-id'
import KycDrawer from './Kyc/KycDrawer.vue'
import { useListNav } from './admin2/drawer-nav'
import { MANUAL_REASON_LABEL } from './Kyc/labels'
import { up, kycTypeNum, waitText } from './Reviews/helpers'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const route = useRoute()
const router = useRouter()
type Tab = KycStatusCode
const TABS: { key: Tab; title: string }[] = [
  { key: 'pending', title: '待审核' },
  { key: 'need_more', title: '待补充' },
  { key: 'approved', title: '已通过' },
  { key: 'rejected', title: '已驳回' },
  { key: 'expired', title: '已失效' },
]
const q0 = String(route.query.status ?? route.query.tab ?? '')
const tab = ref<Tab>(TABS.some((t) => t.key === q0) ? (q0 as Tab) : 'pending')
const counts = ref<Partial<Record<KycStatusCode, number>>>({})
const reasonCounts = ref<Record<string, number>>({})
const filter = reactive({ keyword: '', kind: '' as '' | 'individual' | 'enterprise', time: [] as string[], reason: '' })
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const rows = ref<AdminKycItem[]>([])
const loading = ref(false)
const loadError = ref('')
/* 批量通过：只在「待审核」页签；自动核验逐项一致、无关联命中的才通过，其余逐条记为失败并写明原因 */
const selected = ref<string[]>([])
const batchVisible = ref(false)
const selectedRows = computed(() => rows.value.filter((r) => selected.value.includes(r.id)))
const batchEligible = computed(() => selectedRows.value.filter((r) => !kycBatchBlocker(r)).length)
const batchNames = computed(() => Object.fromEntries(selectedRows.value.map((r) => [r.id, r.real_name])))
function batchApprove(note: string) {
  return runEachEligible(selectedRows.value, (r) => r.id, kycBatchBlocker, (id) => approveKyc(id, { opinion: note }, { silent: true }), errMsg)
}
function onBatchDone() {
  selected.value = []
  load()
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listKyc(
      {
        status: tab.value as KycStatusCode,
        kind: filter.kind || undefined,
        reason: tab.value === 'pending' ? filter.reason || undefined : undefined,
        keyword: filter.keyword.trim() || undefined,
        from: filter.time[0] ? new Date(filter.time[0] + 'T00:00:00+08:00').toISOString() : undefined,
        to: filter.time[1] ? new Date(new Date(filter.time[1] + 'T00:00:00+08:00').getTime() + 86_400_000).toISOString() : undefined,
        page: page.current,
        page_size: page.pageSize,
      },
      { silent: true },
    )
    rows.value = r.items ?? []
    selected.value = selected.value.filter((id) => rows.value.some((x) => x.id === id))
    page.total = r.total
    counts.value = r.counts ?? {}
    reasonCounts.value = r.reason_counts ?? {}
  } catch (e) {
    rows.value = []
    loadError.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
function onSearch() {
  page.current = 1
  load()
}
function onReset() {
  Object.assign(filter, { keyword: '', kind: '', time: [], reason: '' })
  onSearch()
  filterQuery.sync()
}
watch(tab, (t) => {
  page.current = 1
  router.replace({ query: { ...route.query, status: t === 'pending' ? undefined : t, tab: undefined, id: undefined } })
  load()
})
/** 待审核按转人工原因分组 */
const reasonOptions = computed(() => Object.entries(reasonCounts.value).filter(([, n]) => n > 0).sort((a, b) => b[1] - a[1]))
function pickReason(r: string) {
  filter.reason = filter.reason === r ? '' : r
  onSearch()
}
onMounted(load)

const drawer = reactive({ visible: false, id: null as string | null })
// 按当前列表顺序上一条 / 下一条、处理并下一条
const nav = useListNav(rows, (r) => r.id, (r) => Object.assign(drawer, { visible: true, id: r.id }), () => (drawer.visible = false))
function open(r: AdminKycItem) {
  nav.track(r)
  drawer.id = r.id
  drawer.visible = true
}
// 链接直达 ?id=kyc_…：抽屉按编号自己取详情，不在当前列表里也能打开
useDrawerId({
  visible: () => drawer.visible,
  id: () => drawer.id,
  open: (id) => Object.assign(drawer, { visible: true, id }),
  prefixes: ['kyc_'],
})

function waitMinutes(r: AdminKycItem) {
  return Math.floor(r.waiting_seconds / 60)
}
const isPending = computed(() => tab.value === 'pending')
const emptyTitle = computed(() => {
  const hasFilter = filter.keyword || filter.kind || filter.time.length || filter.reason
  if (hasFilter) return '没有符合条件的申请'
  return ({ pending: '没有待审核的实名申请', need_more: '没有待补充的申请', approved: '还没有通过的实名', rejected: '没有已驳回的申请', expired: '没有已失效的实名' } as Record<string, string>)[tab.value] ?? ''
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filter.kind, filter.time], text: () => [filter.keyword], run: onSearch })
</script>

<template>
  <div class="st-page">
    <PageHeader title="实名审核" description="审核转人工的个人、企业实名，查看核验差异与关联检查结果。" help="接入核验渠道后，核验一致的申请由系统直接通过；未接入时逐条人工审核，审核一次即生效。" />

    <div class="st-card ky-card">
      <a-tabs v-model:active-key="tab" type="rounded" class="ky-tabs">
        <a-tab-pane v-for="t in TABS" :key="t.key">
          <template #title>
            {{ t.title }}
            <TabCount v-if="t.key === 'pending'" :count="counts.pending" />
            <TabCount v-else :count="counts[t.key]" kind="total" />
          </template>
        </a-tab-pane>
      </a-tabs>

      <div v-if="isPending && reasonOptions.length" class="ky-reasons">
        <span class="ky-sub">按转人工原因：</span>
        <a-tag v-for="[r, n] in reasonOptions" :key="r" checkable :checked="filter.reason === r" @check="pickReason(r)">
          {{ MANUAL_REASON_LABEL[r] ?? r }} {{ n }}
        </a-tag>
      </div>
      <div class="ky-filter">
        <a-input v-model="filter.keyword" allow-clear placeholder="名称 / 证件号后四位" style="width: 220px" @press-enter="filterQuery.flush()" />
        <a-select v-model="filter.kind" allow-clear placeholder="类型" style="width: 130px">
          <a-option value="enterprise">企业</a-option>
          <a-option value="individual">个人</a-option>
        </a-select>
        <a-range-picker v-model="filter.time" style="width: 240px" :placeholder="['提交开始', '提交结束']" />
        <span class="ky-filter__ops">
          <a-button @click="onReset">重置</a-button>
        </span>
      </div>

      <a-alert v-if="loadError" type="error" class="ky-error">
        {{ loadError }}<template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <BatchBar v-if="isPending" :count="selected.length" :hint="`其中 ${batchEligible} 条自动核验一致，可批量通过`" @clear="selected = []">
        <a-button size="small" type="primary" :disabled="!selected.length || selected.length > BATCH_MAX" @click="batchVisible = true">批量通过</a-button>
      </BatchBar>
      <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
        v-model:selected-keys="selected"
        :row-selection="isPending ? { type: 'checkbox', showCheckedAll: true } : undefined"
        :data="rows"
        :loading="loading"
        row-key="id"
        :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true, showPageSize: true }"
        :scroll="{ x: isPending ? 1220 : 1400 }"
        @page-change="(p: number) => { page.current = p; load() }"
        @page-size-change="(s: number) => { page.pageSize = s; page.current = 1; load() }"
      >
        <template #empty><EmptyState :title="emptyTitle" :description="isPending ? '企业实名和自动核验未通过的个人实名会出现在这里' : ''" /></template>
        <template #columns>
          <a-table-column title="申请单号" :width="200"><template #cell="{ record }"><span class="st-num">{{ record.id }}</span></template></a-table-column>
          <a-table-column title="用户" :width="180">
            <template #cell="{ record }"><div class="st-num ky-sub">{{ record.user.id }}</div><div>{{ record.user.phone_masked }}</div></template>
          </a-table-column>
          <a-table-column title="类型" :width="130">
            <template #cell="{ record }">{{ record.kind === 'enterprise' ? '企业' : '个人' }}</template>
          </a-table-column>
          <a-table-column title="名称" :width="200"><template #cell="{ record }"><span class="ky-ellipsis">{{ record.real_name }}</span></template></a-table-column>
          <a-table-column v-if="isPending" title="转人工原因" :width="150">
            <template #cell="{ record }">{{ MANUAL_REASON_LABEL[record.manual_reason ?? ''] ?? record.manual_reason ?? '—' }}</template>
          </a-table-column>
          <a-table-column title="关联检查" :width="110">
            <template #cell="{ record }">
              <span v-if="!record.related_hits.length" class="ky-ok">无命中</span>
              <a-tooltip v-else :content="record.related_hits.map((h: any) => h.detail).join('；')">
                <span class="ky-hit">命中 {{ record.related_hits.length }} 项</span>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column v-if="!isPending" title="状态" :width="140">
            <template #cell="{ record }">
              <StatusTag kind="kyc" :value="up(record.status)" :kyc-type="kycTypeNum(record.kind)" />
              <a-tag v-if="record.auto_approved" size="small" class="st-tag st-tag--gray">自动</a-tag>
            </template>
          </a-table-column>
          <a-table-column :title="isPending ? '提交时间 / 已等待' : '提交 / 处理时间'" :width="150">
            <template #cell="{ record }">
              <div class="st-num">{{ formatTime(record.supplemented_at ?? record.submitted_at, 'MM-DD HH:mm') }}</div>
              <div v-if="isPending" :class="record.overdue ? 'ky-danger' : 'ky-sub'">{{ waitText(waitMinutes(record)) }}</div>
              <div v-else class="ky-sub st-num">{{ formatTime(record.decided_at, 'MM-DD HH:mm') }}</div>
            </template>
          </a-table-column>
          <a-table-column v-if="!isPending" title="审核意见" :width="200"><template #cell="{ record }"><span class="ky-ellipsis ky-sub">{{ record.opinion ?? '—' }}</span></template></a-table-column>
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }"><a-button type="text" size="small" @click="open(record)">{{ record.status === 'pending' ? '审核' : '查看' }}</a-button></template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <BatchModal
      v-model:visible="batchVisible"
      title="批量通过实名审核"
      :count="selected.length"
      :tip="`将逐条通过所选 ${selected.length} 条实名申请（其中 ${batchEligible} 条自动核验逐项一致、无关联命中）；其余不会通过，需逐单审核。`"
      note-label="审核意见"
      note-default="自动核验一致，批量通过"
      :note-required="true"
      ok-text="确认通过"
      :names="batchNames"
      :submit="batchApprove"
      @done="onBatchDone"
    />
    <KycDrawer
      :id="drawer.id"
      v-model:visible="drawer.visible"
      :has-prev="nav.hasPrev.value"
      :has-next="nav.hasNext.value"
      @changed="load"
      @processed="nav.afterProcessed(load)"
      @prev="nav.go(-1)"
      @next="nav.go(1)"
    />
  </div>
</template>

<style scoped>
.ky-card { padding-top: 8px; }
.ky-tabs { margin-bottom: 12px; }
.ky-reasons { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-bottom: 12px; }
.ky-filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.ky-filter__ops { margin-left: auto; display: inline-flex; gap: 8px; }
.ky-error { margin-bottom: 12px; }
.ky-sub { font-size: 12px; color: var(--st-text-3); }
.ky-danger { font-size: 12px; color: var(--st-danger); font-weight: 600; }
.ky-ok { color: var(--st-success); }
.ky-hit { color: var(--st-danger); font-weight: 600; cursor: help; }
.ky-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block; }
</style>
