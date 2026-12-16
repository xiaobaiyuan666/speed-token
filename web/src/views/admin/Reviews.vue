<script setup lang="ts">
/**
 * 挂牌管理（由「上架审核」改名，地址不变）
 * 默认打开「在售」；?tab=pending 打开待审核（待办、上线准备都带这个参数），待审核页签照常显示角标；
 * 不带 tab 的旧链接若带 ?id=rev_…（审核单，全局搜索）仍落在「待审核」。
 * 页签：待审核（GET /admin/reviews）、在售 / 已暂停 / 已驳回与下架（GET /admin/listings）、
 * 免审抽查（Reviews/AuditsTab.vue）、暂停待复核（Reviews/PausedReviewTab.vue）。
 * 顶部显示今天系统上架 N、系统退回或驳回 K、转人工 M 及原因分布（上架审核是内置流程，没有开关，只有例外转人工）。
 * 审核详情抽屉见 Reviews/ReviewDrawer.vue。必过项失败的挂牌由系统直接驳回，不进待审核队列。
 * （Reviews/tab-visibility.ts）：「已驳回与下架」「免审抽查」「暂停待复核」数量为 0 时不显示（数量没加载出来、
 * 或从链接直接进入该页签时照常显示）；今日自动处理统计全为 0 时不显示；待审核表 6 列（审核单号在详情标题里，
 * 来源并入接口域名，风险标签并入验真）。
 */
import TabCount from '@/components/TabCount.vue'
import { listCounts } from '@/api/admin/list-counts'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import {
  getAdminListing,
  getReview,
  listAdminListings,
  getReviewAutoSummary,
  approveReview,
  listReviews,
  type ReviewAutoSummary,
  type AdminListing,
  type ListingStatusCode,
  type ReviewItem,
} from '@/api/admin/reviews'
import { listModels } from '@/api/admin/models'
import { PAUSE_REASON } from '@/utils/status'
import { formatTime, formatFromNow, formatLatency, formatNumber } from '@/utils/format'
import { useDrawerId } from '@/utils/drawer-id'
import { isSystemConfirming, todoCount } from '@/utils/todo-view'
import { useAdminTodosStore } from '@/stores/admin-todos'
import BatchBar from '@/components/BatchBar.vue'
import BatchModal from '@/components/BatchModal.vue'
import { BATCH_MAX } from '@/api/admin/batch'
import { reviewBatchBlocker, runEachEligible } from '@/utils/batch-approve'
import { errMsg } from './admin2/helpers'
import { sampleMeterText } from './Reviews/sample'
import ReviewDrawer from './Reviews/ReviewDrawer.vue'
import { useListNav } from './admin2/drawer-nav'
import AuditsTab from './Reviews/AuditsTab.vue'
import PausedReviewTab from './Reviews/PausedReviewTab.vue'
import { closedCount, hasAutoStats, REVIEWS_DEFAULT_TAB, reviewsInitialTab, showCountTab } from './Reviews/tab-visibility'
import { AUTO_ROUTE_REASON, RISK_TAG_LABEL, REVIEWABLE_PAUSE, VERDICT_LABEL, kycTypeLabel, ppmPct, riskTagColor, up, waitText } from './Reviews/helpers'
import { successPct } from '@/utils/trust'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

type Tab = 'pending' | 'listed' | 'paused' | 'closed' | 'audits' | 'paused-review'
const route = useRoute()
const router = useRouter()

const tab = ref<Tab>(initialTab())
function initialTab(): Tab {
  return reviewsInitialTab(route.query)
}

const counts = reactive({ pending: null as number | null, listed: null as number | null, paused: null as number | null, closed: null as number | null })
const modelOptions = ref<{ label: string; value: string }[]>([])

/* ---------------- 筛选 ---------------- */
const filter = reactive({
  q: String(route.query.q ?? ''),
  model: String(route.query.model ?? ''),
  source: '' as '' | 'official' | 'relay',
  ownership: '' as '' | 'self' | 'third',
  risk_tag: '',
  pause_reason: '',
  closed: 'rejected' as 'rejected' | 'delisted',
  time: [] as string[],
})
function ownershipLabel(seller?: AdminListing['seller']) {
  if (seller?.self_operated == null) return '归属未知'
  return seller.self_operated ? '平台自营' : '第三方'
}
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const loading = ref(false)
const reviews = ref<ReviewItem[]>([])
/* 批量通过：只在「待审核」页签；验真未通过、有灰区的逐条记为失败并写明原因，其余逐条调用原通过接口 */
const selected = ref<string[]>([])
const batchVisible = ref(false)
const selectedRows = computed(() => reviews.value.filter((r) => selected.value.includes(r.id)))
const batchEligible = computed(() => selectedRows.value.filter((r) => !reviewBatchBlocker(r)).length)
const batchNames = computed(() => Object.fromEntries(selectedRows.value.map((r) => [r.id, `${r.no} · ${r.listing?.model_code ?? ''}`])))
function batchApprove(note: string) {
  return runEachEligible(selectedRows.value, (r) => r.id, reviewBatchBlocker, (id) => approveReview(id, { opinion: note }, { silent: true }), errMsg)
}
function onBatchDone() {
  selected.value = []
  load()
}
const listings = ref<AdminListing[]>([])
const loadError = ref('')

const riskOptions = Object.entries(RISK_TAG_LABEL).map(([value, label]) => ({ value, label }))
const pauseOptions = Object.entries(PAUSE_REASON).map(([value, label]) => ({ value, label }))

const summary = ref<ReviewAutoSummary | null>(null)
async function loadSummary() {
  try {
    summary.value = await getReviewAutoSummary({ silent: true })
  } catch {
    summary.value = null
  }
}
function routeReasons(r: ReviewItem): string {
  return (r.auto_route?.reasons ?? []).map((x) => AUTO_ROUTE_REASON[x] ?? x).join('、')
}
const reasonList = computed(() =>
  Object.entries(summary.value?.reasons ?? {})
    .sort((a, b) => b[1] - a[1])
    .map(([k, n]) => `${AUTO_ROUTE_REASON[k] ?? k} ${n}`)
    .join('、'),
)

/**
 * 「待审核」角标读待办同一个数（与工作台「审核」卡片、顶栏一致，不计系统确认中的单）；
 * 待办还没读到时用页内计数兜底。
 */
const todos = useAdminTodosStore()
const pendingBadge = computed(() => (todos.loadedAt ? todoCount(todos.items, 'listing_reviews') : counts.pending))

async function loadCounts() {
  loadSummary()
  todos.load()
  // 页签数字一次取齐（GET /admin/list-counts，口径同各列表）
  const n = await listCounts({
    pending: ['/admin/reviews'],
    listed: ['/admin/listings', { status: 'listed' }],
    paused: ['/admin/listings', { status: 'paused' }],
    rejected: ['/admin/listings', { status: 'rejected' }],
    delisted: ['/admin/listings', { status: 'delisted' }],
  })
  counts.pending = n.pending
  counts.listed = n.listed
  counts.paused = n.paused
  counts.closed = closedCount(n.rejected, n.delisted)
}

async function loadModels() {
  try {
    const r = await listModels({ page_size: 100 }, { silent: true })
    modelOptions.value = r.items.map((m) => ({ label: m.model_code, value: m.model_code }))
  } catch {
    modelOptions.value = []
  }
}

let latestLoad = 0
async function load() {
  const id = ++latestLoad
  if (tab.value === 'audits' || tab.value === 'paused-review') return // 各自组件加载
  loading.value = true
  loadError.value = ''
  try {
    if (tab.value === 'pending') {
      const r = await listReviews(
        {
          status: 'pending',
          q: filter.q.trim() || undefined,
          model: filter.model || undefined,
          source: filter.source || undefined,
          ownership: filter.ownership || undefined,
          risk_tag: filter.risk_tag || undefined,
          submitted_from: filter.time[0] ? new Date(filter.time[0] + 'T00:00:00+08:00').toISOString() : undefined,
          submitted_to: filter.time[1] ? new Date(new Date(filter.time[1] + 'T00:00:00+08:00').getTime() + 86_400_000).toISOString() : undefined,
          page: page.current,
          page_size: page.pageSize,
        },
        { silent: true },
      )
      if (id !== latestLoad) return
      reviews.value = r.items ?? []
      selected.value = selected.value.filter((id) => reviews.value.some((x) => x.id === id))
      page.total = r.total
      counts.pending = filtersEmpty() ? r.total : counts.pending
    } else {
      const status: ListingStatusCode = tab.value === 'listed' ? 'listed' : tab.value === 'paused' ? 'paused' : filter.closed
      const r = await listAdminListings(
        {
          status,
          q: filter.q.trim() || undefined,
          model: filter.model || undefined,
          source: filter.source || undefined,
          ownership: filter.ownership || undefined,
          pause_reason: tab.value === 'paused' ? filter.pause_reason || undefined : undefined,
          page: page.current,
          page_size: page.pageSize,
        },
        { silent: true },
      )
      if (id !== latestLoad) return
      listings.value = r.items ?? []
      page.total = r.total
    }
  } catch (e) {
    if (id !== latestLoad) return
    loadError.value = (e as { display?: string }).display ?? '加载失败'
    reviews.value = []
    listings.value = []
  } finally {
    if (id === latestLoad) loading.value = false
  }
}

function filtersEmpty() {
  return !filter.q && !filter.model && !filter.source && !filter.ownership && !filter.risk_tag && !filter.time.length
}
function onSearch() {
  page.current = 1
  load()
}
function onReset() {
  Object.assign(filter, { q: '', model: '', source: '', ownership: '', risk_tag: '', pause_reason: '', time: [] })
  onSearch()
  filterQuery.sync()
}
function onPage(p: number) {
  page.current = p
  load()
}
function onPageSize(s: number) {
  page.pageSize = s
  page.current = 1
  load()
}

watch(tab, (t) => {
  page.current = 1
  router.replace({ query: { ...route.query, tab: t === REVIEWS_DEFAULT_TAB ? undefined : t, status: undefined, id: undefined } })
  load()
})

onMounted(() => {
  load()
  loadCounts()
  loadModels()
})

/* ---------------- 抽屉 ---------------- */
const drawer = reactive({ visible: false, mode: 'review' as 'review' | 'listing', review: null as ReviewItem | null, listing: null as AdminListing | null })
// 按当前列表顺序上一条 / 下一条、处理并下一条
const reviewNav = useListNav(reviews, (r) => r.id, (r) => Object.assign(drawer, { visible: true, mode: 'review', review: r, listing: null }), () => (drawer.visible = false))
const listingNav = useListNav(listings, (l) => l.id, (l) => Object.assign(drawer, { visible: true, mode: 'listing', review: null, listing: l }), () => (drawer.visible = false))
const curNav = computed(() => (drawer.mode === 'review' ? reviewNav : listingNav))
function openReview(r: ReviewItem) {
  reviewNav.track(r)
  Object.assign(drawer, { visible: true, mode: 'review', review: r, listing: null })
}
function openListing(l: AdminListing) {
  listingNav.track(l)
  Object.assign(drawer, { visible: true, mode: 'listing', review: null, listing: l })
}
// 链接直达 ?id=rev_…（审核单）/ ?id=lst_…（挂牌）：先在当前列表里找，没有就按编号取
async function openById(id: string) {
  try {
    if (id.startsWith('rev_')) {
      const r = reviews.value.find((x) => x.id === id) ?? (await getReview(id))
      openReview(r)
    } else {
      const l = listings.value.find((x) => x.id === id) ?? (await getAdminListing(id))
      openListing(l)
    }
  } catch {
    /* http 已提示 */
  }
}
useDrawerId({
  visible: () => drawer.visible,
  id: () => (drawer.mode === 'review' ? drawer.review?.id : drawer.listing?.id),
  open: openById,
  prefixes: ['rev_', 'lst_'],
  active: () => tab.value !== 'audits' && tab.value !== 'paused-review',
})
async function onProcessed() {
  if (drawer.mode !== 'review') return
  await reviewNav.afterProcessed(async () => {
    await load()
    loadCounts()
  })
}
function onChanged() {
  load()
  loadCounts()
}

/* ---------------- 展示 ---------------- */
function priceText(r: ReviewItem) {
  const pin = r.pricing.find((x) => x.item === 'in')
  const pout = r.pricing.find((x) => x.item === 'out')
  return { pin, pout, ratio: pin ? ppmPct(pin.ratio_to_ref_ppm, 0) : '—' }
}
function verifyCell(r: ReviewItem): { text: string; color: string } {
  const v = r.report?.verdict
  if (!r.report) return { text: '无报告', color: 'gray' }
  if (v === 'gray' || r.risk_tags.includes('gray')) return { text: '一致性存疑', color: 'orange' }
  if (v === 'pass') return { text: '验真通过', color: 'green' }
  if (v === 'fail') return { text: '未通过', color: 'red' }
  return { text: '验真中', color: 'gray' }
}
/* 可隐藏页签：summary 没加载出来时数量记为未知，照常显示 */
const showClosed = computed(() => showCountTab(counts.closed, tab.value === 'closed'))
const showAudits = computed(() => showCountTab(summary.value?.open_audits, tab.value === 'audits'))
const showPausedReview = computed(() => showCountTab(summary.value?.paused_reviews, tab.value === 'paused-review'))
const showAutoStats = computed(() => hasAutoStats(summary.value))
const shownTags = (r: ReviewItem) => r.risk_tags.filter((t) => t !== 'gray' && t !== 'official_no_fingerprint' && t !== 'first_listing')
function successClass(ppm: number | null) {
  if (ppm === null) return ''
  return ppm < 950_000 ? 'rv-warn' : ''
}

const emptyText = computed(() => {
  if (tab.value === 'pending') return filtersEmpty() ? { t: '没有待审核的挂牌', d: '' } : { t: '没有符合条件的审核单', d: '换个筛选条件试试' }
  if (tab.value === 'listed') return { t: '没有在售的挂牌', d: '' }
  if (tab.value === 'paused') return { t: '没有已暂停的挂牌', d: '' }
  return { t: filter.closed === 'rejected' ? '没有已驳回的挂牌' : '没有已下架的挂牌', d: '' }
})
/** 整行点开详情 */
/** 在售 / 已暂停 / 已驳回与下架整行点开详情 */
const listingRowClick = useRowClick((r: AdminListing) => openListing(r))
const rowClick = useRowClick((r: ReviewItem) => openReview(r), { rowClass: (r: ReviewItem) => (isSystemConfirming(r.auto_route?.reasons) ? 'rv-row--confirming' : '') })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filter.model, filter.source, filter.ownership, filter.risk_tag, filter.time, filter.pause_reason, filter.closed], text: () => [filter.q], run: onSearch })
</script>

<template>
  <div class="st-page">
    <PageHeader title="挂牌管理" description="管理在售与已暂停挂牌，审核卖家新提交的挂牌。" />

    <div class="st-card rv-card">
      <a-tabs v-model:active-key="tab" type="rounded" size="medium" class="rv-tabs">
        <a-tab-pane key="listed"><template #title>在售 <TabCount :count="counts.listed" kind="total" /></template></a-tab-pane>
        <a-tab-pane key="pending">
          <template #title>待审核 <TabCount :count="pendingBadge" /></template>
        </a-tab-pane>
        <a-tab-pane key="paused"><template #title>已暂停 <TabCount :count="counts.paused" kind="total" /></template></a-tab-pane>
        <a-tab-pane v-if="showClosed" key="closed"><template #title>已驳回与下架 <TabCount :count="counts.closed" kind="total" /></template></a-tab-pane>
        <a-tab-pane v-if="showAudits" key="audits">
          <template #title>免审抽查 <TabCount :count="summary?.open_audits" /></template>
        </a-tab-pane>
        <a-tab-pane v-if="showPausedReview" key="paused-review">
          <template #title>暂停待复核 <TabCount :count="summary?.paused_reviews" /></template>
        </a-tab-pane>
      </a-tabs>

      <div v-if="summary && showAutoStats && tab === 'pending'" class="rv-auto">
        今日系统上架 <b class="st-num">{{ summary.auto_approved }}</b> 个，系统退回或驳回 <b class="st-num">{{ summary.auto_returned }}</b> 个，转人工审核 <b class="st-num">{{ summary.to_manual }}</b> 个<span v-if="reasonList">（{{ reasonList }}）</span>
      </div>

      <AuditsTab v-if="tab === 'audits'" @changed="loadCounts" />
      <PausedReviewTab v-else-if="tab === 'paused-review'" @changed="loadCounts" />

      <template v-else>
      <!-- 筛选栏 -->
      <div class="rv-filter">
        <a-input v-model="filter.q" allow-clear :placeholder="tab === 'pending' ? '卖家 / 资产名 / 域名 / 手机号' : '资产名 / 域名'" style="width: 220px" @press-enter="filterQuery.flush()" />
        <a-select v-model="filter.model" allow-clear allow-search placeholder="模型" :options="modelOptions" style="width: 170px" />
        <a-select v-model="filter.ownership" allow-clear placeholder="经营归属" style="width: 120px">
          <a-option value="third">第三方</a-option>
          <a-option value="self">平台自营</a-option>
        </a-select>
        <a-select v-model="filter.source" allow-clear placeholder="接入来源" style="width: 110px">
          <a-option value="official">官方直连</a-option>
          <a-option value="relay">中转</a-option>
        </a-select>
        <template v-if="tab === 'pending'">
          <a-select v-model="filter.risk_tag" allow-clear placeholder="风险标签" :options="riskOptions" style="width: 170px" />
          <a-range-picker v-model="filter.time" style="width: 240px" :placeholder="['提交开始', '提交结束']" />
        </template>
        <a-select v-if="tab === 'paused'" v-model="filter.pause_reason" allow-clear placeholder="暂停原因" :options="pauseOptions" style="width: 200px" />
        <a-radio-group v-if="tab === 'closed'" v-model="filter.closed" type="button">
          <a-radio value="rejected">已驳回</a-radio>
          <a-radio value="delisted">已下架</a-radio>
        </a-radio-group>
        <span class="rv-filter__ops">
          <a-button @click="onReset">重置</a-button>
        </span>
      </div>

      <a-alert v-if="loadError" type="error" class="rv-error">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <!-- 待审核 -->
      <BatchBar v-if="tab === 'pending'" :count="selected.length" :hint="`其中 ${batchEligible} 条验真已通过，可批量通过`" @clear="selected = []">
        <a-button size="small" type="primary" :disabled="!selected.length || selected.length > BATCH_MAX" @click="batchVisible = true">批量通过</a-button>
      </BatchBar>
      <a-table size="small"
        v-if="tab === 'pending'"
        v-model:selected-keys="selected"
        :row-selection="{ type: 'checkbox', showCheckedAll: true }"
        :data="reviews"
        :loading="loading"
        row-key="id"
        :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true, showPageSize: true }"
        :scroll="{ x: 1200 }"
        :row-class="rowClick.rowClass"
        @page-change="onPage"
        @page-size-change="onPageSize"
        @row-click="rowClick.onRowClick"
      >
        <template #empty><EmptyState :title="emptyText.t" :description="emptyText.d" /></template>
        <template #columns>
          <a-table-column title="卖家" :width="170">
            <template #cell="{ record }">
              <div class="rv-ellipsis">{{ record.seller.real_name ?? record.seller.phone_masked }}（{{ kycTypeLabel(record.seller.kyc_type) }}）</div>
              <span class="rv-sub">{{ ownershipLabel(record.seller) }} </span>
              <a-tag v-if="record.risk_tags.includes('first_listing')" size="small" class="st-tag st-tag--blue">首次上架</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="资产 / 模型" :width="200">
            <template #cell="{ record }">
              <div class="rv-ellipsis">{{ record.listing.asset_name }}</div>
              <div class="st-num rv-sub">{{ record.listing.model_code }}</div>
            </template>
          </a-table-column>
          <a-table-column title="接口域名" :width="170">
            <template #cell="{ record }">
              <span class="st-num rv-ellipsis">{{ record.listing.source_tag === 'official' && record.asset.endpoint_vendor ? record.asset.endpoint_vendor : record.asset.base_host }}</span>
              <SourceTag :source="record.listing.source_tag" />
            </template>
          </a-table-column>
          <a-table-column title="挂牌价（输入 / 输出）" :width="190" align="right">
            <template #cell="{ record }">
              <template v-if="priceText(record).pin">
                <UnitPrice :value="priceText(record).pin!.listing_micros_per_m" bare /> / <UnitPrice :value="priceText(record).pout?.listing_micros_per_m" bare />
                <span class="rv-sub">（{{ priceText(record).ratio }}）</span>
              </template>
              <UnitPrice v-else :value="record.listing.price?.price_in_micros_per_m" bare />
            </template>
          </a-table-column>
          <a-table-column title="验真" :width="200">
            <template #cell="{ record }">
              <span :class="`rv-v-${verifyCell(record).color}`">{{ verifyCell(record).text }}</span>
              <div v-if="isSystemConfirming(record.auto_route?.reasons)"><a-tag size="small" class="st-tag st-tag--gray">系统确认中</a-tag></div>
              <div v-else-if="record.auto_route && !record.auto_route.approved" class="rv-sub">
                转人工：{{ routeReasons(record) }}
              </div>
              <div v-if="shownTags(record).length" class="rv-tags">
                <a-tag v-for="t in shownTags(record)" :key="t" size="small" :class="['st-tag', `st-tag--${riskTagColor(t)}`, 'rv-tag']">{{ RISK_TAG_LABEL[t] ?? t }}</a-tag>
              </div>
            </template>
          </a-table-column>
          <a-table-column title="提交时间 / 已等待" :width="150">
            <template #cell="{ record }">
              <div class="st-num">{{ formatTime(record.submitted_at, 'MM-DD HH:mm') }}</div>
              <div :class="record.waited_minutes > 1440 ? 'rv-danger' : 'rv-sub'">{{ waitText(record.waited_minutes) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }"><a-button type="text" size="small" @click.stop="openReview(record)">审核</a-button></template>
          </a-table-column>
        </template>
      </a-table>

      <!-- 在售 / 已暂停 / 已驳回与下架 -->
      <a-table size="small"
        v-else
        :data="listings"
        :loading="loading"
        row-key="id"
        :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true, showPageSize: true }"
        :scroll="{ x: 1200 }"
        :row-class="listingRowClick.rowClass"
        @page-change="onPage"
        @page-size-change="onPageSize"
        @row-click="listingRowClick.onRowClick"
      >
        <template #empty><EmptyState :title="emptyText.t" :description="emptyText.d" /></template>
        <template #columns>
          <a-table-column title="资产 / 模型" :width="190">
            <template #cell="{ record }">
              <div class="rv-ellipsis">{{ record.asset_name }}</div>
              <div class="st-num rv-sub">{{ record.model_code }}</div>
            </template>
          </a-table-column>
          <a-table-column title="卖家" :width="150">
            <template #cell="{ record }"><div class="rv-ellipsis">{{ record.seller?.real_name ?? record.seller?.phone_masked }}</div><div class="rv-sub">{{ ownershipLabel(record.seller) }} · {{ kycTypeLabel(record.seller?.kyc_type) }}</div></template>
          </a-table-column>
          <a-table-column title="来源" :width="100">
            <template #cell="{ record }">
              <SourceTag :source="record.source_tag" />
              <a-tag v-if="record.auto_approved" size="small" class="st-tag st-tag--gray">免审上架</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="挂牌价（输入 / 输出）" :width="170" align="right">
            <template #cell="{ record }"><UnitPrice :value="record.price?.price_in_micros_per_m" bare /> / <UnitPrice :value="record.price?.price_out_micros_per_m" bare /></template>
          </a-table-column>
          <!-- 近 1 小时 / 24 小时 / 7 天成功率合成一列；7 天首字延迟、请求数放第二行 -->
          <a-table-column title="成功率（1 小时 / 24 小时 / 7 天）" :width="200" align="right">
            <template #cell="{ record }">
              <span class="st-num">
                <span :class="successClass(record.metrics_1h?.success_rate_ppm)">{{ successPct(record.metrics_1h?.success_rate_ppm) }}</span>
                / {{ successPct(record.metrics_24h?.success_rate_ppm) }}
                / <span :class="successClass(record.metrics_7d?.success_rate_ppm ?? null)">{{ successPct(record.metrics_7d?.success_rate_ppm) }}</span>
              </span>
              <a-tag v-if="record.route_tier === 'fallback'" size="small" class="st-tag st-tag--red rv-tag-gap">备用</a-tag>
              <div v-if="record.metrics_7d" class="rv-sub st-num">7 天首字 {{ formatLatency(record.metrics_7d.ttft_p50_ms) }} · {{ formatNumber(record.metrics_7d.sample_n) }} 次</div>
            </template>
          </a-table-column>
          <!-- 「最近验真」与「最近抽检」合成「最近检测」：第一行验真、第二行抽检（计量偏差在悬停提示里） -->
          <a-table-column title="最近检测" :width="180">
            <template #cell="{ record }">
              <div>
                <span class="rv-sub">验真 </span><StatusTag kind="verify" :value="record.verify_status === 'none' ? null : record.verify_status" />
                <span class="rv-sub"> {{ record.last_verified_at ? formatFromNow(record.last_verified_at) : '' }}</span>
              </div>
              <div v-if="record.last_sample" :title="sampleMeterText(record.last_sample)">
                <span class="rv-sub">抽检 </span><a-tag size="small" :class="['st-tag', `st-tag--${VERDICT_LABEL[record.last_sample.verdict]?.color ?? 'gray'}`]">{{ VERDICT_LABEL[record.last_sample.verdict]?.label ?? record.last_sample.verdict }}</a-tag>
                <span class="rv-sub"> {{ formatFromNow(record.last_sample.at) }}</span>
              </div>
              <div v-else class="rv-sub">未抽检</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="150">
            <template #cell="{ record }"><StatusTag kind="listing" :value="up(record.status)" :pause-reason="record.pause_reason" /></template>
          </a-table-column>
          <!-- 操作列只留「详情」（已暂停待复核的叫「去复核」）；强制暂停、解除暂停、重新验真在详情抽屉里 -->
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click.stop="openListing(record)">{{ record.status === 'paused' && REVIEWABLE_PAUSE.includes(record.pause_reason ?? '') ? '去复核' : '详情' }}</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
      </template>
    </div>

    <BatchModal
      v-model:visible="batchVisible"
      title="批量通过上架审核"
      :count="selected.length"
      :tip="`将逐条通过所选 ${selected.length} 条审核单（其中 ${batchEligible} 条符合条件），通过后挂牌上架；验真未通过或结论存疑的不会通过，需逐单审核。`"
      note-label="审核意见"
      note-default="批量审核通过"
      :note-required="true"
      ok-text="确认通过"
      :names="batchNames"
      :submit="batchApprove"
      @done="onBatchDone"
    />
    <ReviewDrawer
      v-model:visible="drawer.visible"
      :mode="drawer.mode"
      :review="drawer.review"
      :listing="drawer.listing"
      :has-prev="curNav.hasPrev.value"
      :has-next="curNav.hasNext.value"
      @changed="onChanged"
      @processed="onProcessed"
      @prev="curNav.go(-1)"
      @next="curNav.go(1)"
    />
  </div>
</template>

<style scoped>
.rv-card { padding-top: 8px; }
.rv-tabs { margin-bottom: 12px; }
.rv-auto { font-size: 13px; color: var(--st-text-2); background: var(--st-fill-1, #f7f8fa); border-radius: 6px; padding: 8px 12px; margin-bottom: 12px; }
.rv-filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.rv-filter__ops { margin-left: auto; display: inline-flex; gap: 8px; }
.rv-error { margin-bottom: 12px; }
.rv-sub { font-size: 12px; color: var(--st-text-3); }
.rv-danger { font-size: 12px; color: var(--st-danger); font-weight: 600; }
.rv-warn { color: var(--st-warning); }
.rv-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block; }
.rv-tag { margin: 0 4px 4px 0; }
.rv-tag-gap { margin-left: 4px; }
.rv-tags { margin-top: 4px; }
.rv-v-green { color: var(--st-success); }
.rv-v-orange { color: var(--st-warning); font-weight: 600; }
.rv-v-red { color: var(--st-danger); }
.rv-v-gray { color: var(--st-text-3); }
/* 系统还在确认中的单（首个上架基线拟合中）：仍列出，整行文字变灰，不计入角标 */
:deep(.rv-row--confirming .arco-table-td) { color: var(--st-text-3); }
</style>
