<script setup lang="ts">
/**
 * 用量明细：统计卡片（随筛选联动）、用量趋势图、逐请求查询表格、请求详情抽屉、发起争议。
 * 接口：GET /api/console/buy/logs（含 summary）、/buy/logs/{request_id}、/buy/usage；POST /api/console/buy/disputes。
 * 时间范围一次最长 31 天；「导出 CSV」按当前已应用的筛选导出（GET /buy/logs/export，单次上限 10 万行）。
 * 状态筛选加「被拦截」（转发前就拒了、没发往上游、不计费）；选它时另列近 7 天「Key 不可用被拒」的请求（GET /buy/rejections）；
 *       按请求 ID 搜不到时自动查 GET /buy/lookup，显示原因和改法；失败行悬停看改法、点「去处理」。
 * 买家追踪号（请求头 X-Request-Id）与用量标签（X-ST-Tag / 请求体 user）——标签筛选、「标签 / 追踪号」可选列、
 *       「按标签」汇总（TagBreakdown）、搜索框可切到「我的追踪号」精确查。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import Term from '@/components/Term.vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconSearch, IconSettings } from '@arco-design/web-vue/es/icon'
import dayjs from 'dayjs'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { useIsMobile } from '@/composables/viewport'
import { SAVING_HELP, savingOf, savingPctText } from './Overview/trade'
import Money from '@/components/Money.vue'
import SourceTag from '@/components/SourceTag.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { getUsage, listLogs, listRejections, lookupRequest, type RejectionItem, type RequestLookup, type CallLog, type CallLogDetail, type LogQuery, type LogSummary } from '@/api/console/usage'
import { listKeys } from '@/api/console/keys'
import { formatClock, formatNumber, formatPercent, formatTime, formatTokens, formatTokensShort } from '@/utils/format'
import { logOverheadText } from '@/utils/overhead'
import { BILLING_OPTIONS, billingTag, errMsg, loadModelOptions } from './Usage/util'
import { clientIdHintText, lookupMismatchText } from './Usage/lookup-mismatch'
import { COL_KEY, OPTIONAL_COLS, readHiddenCols } from './Usage/columns'
import LogDetailDrawer from './Usage/LogDetailDrawer.vue'
import ChargeChecks from './Usage/ChargeChecks.vue'
import { disputeDraft, responseIssue } from './Usage/chargeCheck'
import type { ChargeCheck } from '@/api/console/usage'
import BatchCompare from './Usage/BatchCompare.vue'
import UsageChart from './Usage/UsageChart.vue'
import TagBreakdown from './Usage/TagBreakdown.vue'
import { UNTAGGED, idQuery, tagOptions as buildTagOptions, tagQuery, type IdKind } from './Usage/tags'
import CreateDisputeModal, { type DisputeTarget, type DisputeReceipt } from './Disputes/CreateDisputeModal.vue'
import { downloadFile } from '@/utils/download'
import ProjectBreakdown from './Usage/ProjectBreakdown.vue' // 按项目汇总
import { listProjects } from '@/api/console/projects'
import { UNASSIGNED, projectQuery } from '@/utils/projects'
import { exportCapHint, exportFileName, exportUrl } from '@/utils/export-url'
import { CONTENT_BLOCKED_HINT, CONTENT_BLOCKED_LABEL, isContentBlocked } from '@/utils/content-safety'

const PAGE_SIZE = 20
const MAX_DAYS = 31
const route = useRoute()
const router = useRouter()

/* ---------------- 筛选 ---------------- */

type RangeMode = 'today' | 'yesterday' | '7d' | 'custom'
interface Filters {
  range: RangeMode
  custom: string[]
  model: string
  listing: string
  key: string
  status: '' | 'success' | 'failed' | 'blocked'
  billing: '' | (typeof BILLING_OPTIONS)[number]['value']
  requestId: string
  /** 请求 ID 搜索的种类：platform 平台请求 ID（前缀）/ client 我的追踪号 X-Request-Id（精确） */
  idKind: IdKind
  /** 用量标签；UNTAGGED = 只看没打标签的 */
  tag: string
  /** 项目（prj_…；UNASSIGNED = 未分组） */
  project: string
}
const blank = (): Filters => ({ range: 'today', custom: [], model: '', listing: '', key: '', status: '', billing: '', requestId: '', idKind: 'platform', tag: '', project: '' })
const filters = reactive<Filters>(blank())
const isMobile = useIsMobile()
const moreOpen = ref(false)
/** 手机上收起的筛选里已设了几项（收起时显示在「更多筛选」后面） */
const moreCount = computed(() => [filters.listing, filters.key, filters.project, filters.status, filters.billing, filters.tag].filter((v) => !!v).length)
const applied = ref<Filters>(blank())

function dates(f: Filters): { from: string; to: string } {
  const today = dayjs().format('YYYY-MM-DD')
  switch (f.range) {
    case 'today':
      return { from: today, to: today }
    case 'yesterday': {
      const y = dayjs().subtract(1, 'day').format('YYYY-MM-DD')
      return { from: y, to: y }
    }
    case '7d':
      return { from: dayjs().subtract(6, 'day').format('YYYY-MM-DD'), to: today }
    case 'custom':
      return { from: f.custom[0] ?? today, to: f.custom[1] ?? today }
  }
}
const appliedDates = computed(() => dates(applied.value))

function disabledDate(d?: Date) {
  if (!d) return false
  return dayjs(d).isAfter(dayjs(), 'day') || dayjs(d).isBefore(dayjs().subtract(366, 'day'), 'day')
}

/* 选项 */
const modelOptions = ref<{ value: string; label: string }[]>([])
const listingOptions = ref<{ value: string; label: string }[]>([])
const keyOptions = ref<{ value: string; label: string }[]>([])
const tagSelectOptions = ref<{ value: string; label: string }[]>(buildTagOptions([]))
const projectOptions = ref<{ value: string; label: string }[]>([]) // 含已归档项目（历史用量仍可按它看）

/**
 * 筛选下拉的选项：原来进页就发 6 个请求（其中 3 个是近 30 天聚合），现在只先取项目列表（决定「项目」下拉是否出现），
 * 其余在下拉第一次展开时再取；地址里已带该筛选（待办直达、项目页「查看用量」等）时进页就取，好显示名称。
 */
type OptionKind = 'model' | 'listing' | 'key' | 'tag'
const optionsLoaded = new Set<OptionKind>()
/** 正在取选项的下拉（显示加载中，不显示「没有」） */
const optionsLoading = reactive<Record<OptionKind, boolean>>({ model: false, listing: false, key: false, tag: false })
function optionRange() {
  return { from: dayjs().subtract(30, 'day').format('YYYY-MM-DD'), to: dayjs().format('YYYY-MM-DD') }
}
async function ensureOptions(kind: OptionKind) {
  if (optionsLoaded.has(kind)) return
  optionsLoaded.add(kind)
  optionsLoading[kind] = true
  try {
    await fetchOptions(kind)
  } finally {
    optionsLoading[kind] = false
  }
}
async function fetchOptions(kind: OptionKind) {
  const d = optionRange()
  switch (kind) {
    case 'model':
      // 取失败时捕获，下次展开再试（与其他下拉一致）
      try {
        modelOptions.value = (await loadModelOptions()).map((x) => ({ value: x.value, label: x.value }))
        if (!modelOptions.value.length) optionsLoaded.delete(kind) // 目录与兜底接口都没取到：下次展开再试
      } catch {
        optionsLoaded.delete(kind)
      }
      return
    case 'listing':
      try {
        const lst = await getUsage({ ...d, group_by: 'listing' }, { silent: true })
        listingOptions.value = lst.items
          .filter((x) => x.listing)
          .map((x) => ({ value: x.listing!.listing_id, label: `${x.listing!.asset_name} · ${x.listing!.short_code}（${x.listing!.model_code}）` }))
      } catch {
        optionsLoaded.delete(kind) // 下次展开再试
      }
      return
    case 'key': {
      const [keysByUsage, keys] = await Promise.allSettled([getUsage({ ...d, group_by: 'key' }, { silent: true }), listKeys({ page: 1, page_size: 100 }, { silent: true })])
      const km = new Map<string, string>()
      if (keys.status === 'fulfilled') for (const k of keys.value.items) km.set(k.id, k.name)
      if (keysByUsage.status === 'fulfilled') {
        for (const k of keysByUsage.value.items) if (k.api_key_id && !km.has(k.api_key_id)) km.set(k.api_key_id, `${k.key_name ?? k.api_key_id}（已删除）`)
      }
      if (keys.status === 'rejected' && keysByUsage.status === 'rejected') optionsLoaded.delete(kind)
      keyOptions.value = [...km.entries()].map(([value, label]) => ({ value, label }))
      return
    }
    case 'tag':
      try {
        tagSelectOptions.value = buildTagOptions((await getUsage({ ...d, group_by: 'tag' }, { silent: true })).items)
      } catch {
        optionsLoaded.delete(kind)
      }
      return
  }
}
/** 下拉展开时取选项 */
const onPopup = (kind: OptionKind) => (visible: boolean) => {
  if (visible) void ensureOptions(kind)
}

function loadOptions() {
  listProjects(true, { silent: true })
    .then((r) => {
      projectOptions.value = (r.items ?? []).length
        ? [...r.items.map((p) => ({ value: p.id, label: p.archived ? `${p.name}（已归档）` : p.name })), { value: UNASSIGNED, label: '未分组' }]
        : []
    })
    .catch(() => {})
  // 地址里已带的筛选：进页就取对应选项，下拉里显示名称而不是 ID
  if (filters.listing) void ensureOptions('listing')
  if (filters.key) void ensureOptions('key')
}

/* ---------------- 列设置（记在浏览器本地；默认值与存储键见 Usage/columns.ts） ---------------- */

function readHidden(): string[] {
  return readHiddenCols((k) => localStorage.getItem(k))
}
const hidden = ref<string[]>(readHidden())
function toggleCol(k: string, show: boolean | (string | number | boolean)[]) {
  hidden.value = show ? hidden.value.filter((x) => x !== k) : [...new Set([...hidden.value, k])]
  try {
    localStorage.setItem(COL_KEY, JSON.stringify(hidden.value))
  } catch {
    /* 隐私模式等：只在本次会话生效 */
  }
}
const show = (k: string) => !hidden.value.includes(k)
/** 「3.3 折」「多付 5%」（写法同全站「X 折」）；只给计费成功、有参考价的行 */
const vsRef = (r: CallLog) => (r.success ? savingPctText(savingOf(r.ref_cost_micros ?? null, r.cost_micros)) : '')

/* ---------------- 列表 ---------------- */

const rows = ref<CallLog[]>([])
const total = ref(0)
const page = ref(1)
const summary = ref<LogSummary | null>(null)
const updatedAt = ref('')
const loading = ref(false)
const loadError = ref('')
const loaded = ref(false)
const chartToken = ref(0)

function toQuery(f: Filters): LogQuery {
  const d = dates(f)
  return {
    page: page.value,
    page_size: PAGE_SIZE,
    from: d.from,
    to: d.to,
    model: f.model || undefined,
    listing_id: f.listing || undefined,
    api_key_id: f.key || undefined,
    status: f.status || undefined,
    billing_state: f.billing || undefined,
    ...idQuery(f.idKind, f.requestId),
    ...tagQuery(f.tag),
    ...projectQuery(f.project),
  }
}

/* 按请求 ID 查原因（列表里没有时）、Key 不可用被拒的请求 */
const lookup = ref<RequestLookup | null>(null)
const rejections = ref<RejectionItem[]>([])
const rejTotal = ref(0)
// 查到了但列表里没有：说清是哪一项筛选挡住，不一律写「不在当前时间范围里」
// 审查修正：平台 ID 模式下兜底按追踪号匹配上的，原因是搜索模式不对，提示切到「我的追踪号」（给一键切换）
const lookupClientInPlatform = computed(
  () => !!lookup.value?.found && lookup.value.source === 'usage' && lookup.value.matched_by === 'client_request_id' && applied.value.idKind === 'platform',
)
function switchToClientId() {
  filters.idKind = 'client'
  search()
}
const lookupWhy = computed(() => {
  const l = lookup.value
  if (!l || !l.found || l.source !== 'usage') return ''
  const f = applied.value
  const d = appliedDates.value
  return (lookupClientInPlatform.value ? clientIdHintText : lookupMismatchText)(
    { day: l.request_time ? dayjs(l.request_time).format('YYYY-MM-DD') : '', api_key_id: l.api_key_id, listing_id: l.listing_id, model_code: l.model_code, success: l.success, billing_state: l.billing_state },
    { from: d.from, to: d.to, key: f.key, listing: f.listing, model: f.model, status: f.status, billing: f.billing },
  )
})
async function loadExtras() {
  lookup.value = null
  const rid = applied.value.requestId.trim()
  if (rid && rows.value.length === 0) {
    try {
      lookup.value = await lookupRequest(rid, { silent: true })
    } catch {
      lookup.value = null
    }
  }
  rejections.value = []
  rejTotal.value = 0
  if (applied.value.status === 'blocked') {
    try {
      const r = await listRejections({ page: 1, page_size: 20, api_key_id: applied.value.key || undefined }, { silent: true })
      rejections.value = r.items ?? []
      rejTotal.value = r.total
    } catch {
      rejections.value = []
    }
  }
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listLogs(toQuery(applied.value), { silent: true })
    rows.value = r.items ?? []
    total.value = r.total
    summary.value = r.summary
    updatedAt.value = r.updated_at
    loaded.value = true
    selected.value = []
    void loadExtras()
  } catch (e) {
    loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    loading.value = false
  }
}

function search() {
  if (filters.range === 'custom') {
    if (filters.custom.length !== 2) {
      Message.warning('请选择起止日期')
      return
    }
    if (dayjs(filters.custom[1]).diff(dayjs(filters.custom[0]), 'day') + 1 > MAX_DAYS) {
      Message.warning(`时间范围一次最长 ${MAX_DAYS} 天`)
      return
    }
  }
  applied.value = { ...filters, custom: [...filters.custom] }
  page.value = 1
  chartToken.value++
  load()
}
function resetFilters() {
  Object.assign(filters, blank())
  search()
}

/* 导出 CSV（与当前已应用的筛选一致，单次上限 10 万行） */
const exporting = ref(false)
async function exportCsv() {
  const hint = exportCapHint(total.value)
  if (hint) {
    Message.warning(hint)
    return
  }
  exporting.value = true
  try {
    await downloadFile(exportUrl('/api/console/buy/logs/export', toQuery(applied.value)), exportFileName('用量明细'))
  } finally {
    exporting.value = false
  }
}
function onRange(v: string | number | boolean) {
  if (v !== 'custom') search()
}
function onPage(p: number) {
  page.value = p
  load()
}
const filtered = computed(() => {
  const a = applied.value
  return !!(a.model || a.listing || a.key || a.status || a.billing || a.requestId || a.tag || a.project)
})

onMounted(() => {
  const q = route.query
  if (typeof q.request_id === 'string') {
    filters.requestId = q.request_id
    filters.range = '7d'
    if (typeof q.date === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(q.date) && dayjs(q.date).format('YYYY-MM-DD') === q.date) {
      filters.range = 'custom'
      filters.custom = [q.date, q.date]
    }
    if ((q.detail === '1' || q.detail === 'recent') && q.request_id) openById(q.request_id)
  }
  // ?client_request_id=（我的追踪号）、?tag=（untagged=1 只看没打标签的）
  if (typeof q.client_request_id === 'string') {
    filters.requestId = q.client_request_id
    filters.idKind = 'client'
    filters.range = '7d'
  }
  if (typeof q.tag === 'string') filters.tag = q.tag
  else if (q.untagged === '1' || q.untagged === 'true') filters.tag = UNTAGGED
  if (typeof q.model === 'string') filters.model = q.model
  if (typeof q.project_id === 'string') filters.project = q.project_id // 项目页「查看用量」
  if (typeof q.key === 'string') filters.key = q.key
  // 待办直达：?listing=、?status=success|failed、?range=today|yesterday|7d、?billing=
  if (typeof q.listing === 'string') filters.listing = q.listing
  if (q.status === 'success' || q.status === 'failed' || q.status === 'blocked') filters.status = q.status
  if (q.range === 'today' || q.range === 'yesterday' || q.range === '7d') filters.range = q.range
  if (typeof q.billing === 'string' && BILLING_OPTIONS.some((o) => o.value === q.billing)) filters.billing = q.billing as Filters['billing']
  applied.value = { ...filters, custom: [...filters.custom] }
  load()
  loadOptions()
})

/* ---------------- 展示 ---------------- */

function sec(ms: number | null | undefined) {
  if (ms === null || ms === undefined) return '—'
  return ms < 1000 ? `${(ms / 1000).toFixed(2)}s` : `${(ms / 1000).toFixed(1)}s`
}
const statCards = computed(() => {
  const s = summary.value
  return [
    { label: '请求数', value: s ? formatNumber(s.requests) : '—' },
    { label: '成功率', value: s ? formatPercent(s.success_rate) : '—' },
    { label: '平均耗时', value: s ? sec(s.avg_duration_ms) : '—' },
    { label: 'Token 总数', value: s ? formatTokensShort(s.total_tokens) : '—' },
  ]
})
const rangeText = computed(() => {
  const d = appliedDates.value
  return d.from === d.to ? d.from : `${d.from} ~ ${d.to}`
})

/* ---------------- 详情与争议 ---------------- */

const drawerVisible = ref(false)
const drawerId = ref<string | null>(null)
const checking = ref<ChargeCheck>()
function openDetail(r: CallLog) {
  openById(r.request_id)
}
function openById(id: string, check?: ChargeCheck) {
  checking.value = check
  drawerId.value = id
  drawerVisible.value = true
}
/** 「按标签」汇总里点一行：用这个标签筛选明细（再点同一个取消） */
/** 「按项目」汇总里点一行：用这个项目筛选明细（再点同一个取消） */
function pickProject(v: string) {
  filters.project = applied.value.project === v ? '' : v
  search()
}
function pickTag(v: string) {
  filters.tag = applied.value.tag === v ? '' : v
  search()
}

/** 可勾选发起争议：后端列表的 can_dispute（已计费、有费用、在争议期内、没有进行中的争议）；旧接口没有该字段时按已计费、有费用、命中挂牌判断 */
const selectable = (r: CallLog) => (r.can_dispute ?? (r.billing_state.startsWith('charged') && r.cost_micros > 0)) && !!r.listing_id
const tableRows = computed(() => rows.value.map((r) => ({ ...r, disabled: !selectable(r) })))
const selected = ref<string[]>([])
const selectedRows = computed(() => rows.value.filter((r) => selectable(r) && selected.value.includes(r.request_id)))

const disputeVisible = ref(false)
const disputeTargets = ref<DisputeTarget[]>([])
const draft = ref<ReturnType<typeof disputeDraft>>()
function disputeFromDrawer(d: CallLogDetail) {
  draft.value = disputeDraft(d, checking.value)
  disputeTargets.value = [{ request_id: d.request_id, model_code: d.model_code, seller_name: d.seller_name, seller_id: d.seller_id, cost_micros: d.cost_micros }]
  disputeVisible.value = true
}
/** 属于多个卖家时不再拦，弹窗里按卖家自动分组、各建一笔 */
function disputeSelected() {
  if (!selectedRows.value.length) return
  draft.value = undefined
  disputeTargets.value = selectedRows.value.map((r) => ({
    request_id: r.request_id,
    model_code: r.model_code,
    seller_name: r.seller_name,
    seller_id: r.seller_id,
    cost_micros: r.cost_micros,
  }))
  disputeVisible.value = true
}
const receipts = ref<DisputeReceipt[]>([])
function onDisputed(created: DisputeReceipt[]) {
  receipts.value.push(...created)
  void load()
  drawerVisible.value = false
  selected.value = []
}
</script>

<template>
  <div class="st-page">
    <PageHeader description="查看每次调用的模型、挂牌、Token 用量与费用，可对扣费发起争议。">
      <template #extra>
        <BatchCompare :model="applied.model" />
        <ChargeChecks @review="openById($event.request_id, $event)" />
        <router-link to="/buy/disputes"><a-button>争议记录</a-button></router-link>
      </template>
    </PageHeader>

    <a-alert v-if="receipts.length" class="us__receipts" type="success" closable @close="receipts = []">
      <template #title>已提交 {{ receipts.length }} 笔争议</template>
      <div v-for="r in receipts" :key="r.id" class="us__receipt">
        <span>{{ r.seller }} · {{ r.count }} 条请求</span>
        <router-link :to="{ path: '/buy/disputes', query: { id: r.id } }" target="_blank" rel="noopener">跟踪 {{ r.no }} ↗</router-link>
      </div>
    </a-alert>

    <div class="us__stats st-m-cols-2">
      <div v-for="c in statCards" :key="c.label" class="st-stat-card us__stat">
        <div class="st-stat-card__label">{{ c.label }}</div>
        <div class="st-stat-card__value">{{ c.value }}</div>
        <div class="st-stat-card__foot">{{ rangeText }}{{ filtered ? ' · 已筛选' : '' }}</div>
      </div>
      <div class="st-stat-card us__stat">
        <div class="st-stat-card__label">消费金额</div>
        <div class="st-stat-card__value"><Money v-if="summary" :value="summary.cost_micros" /><span v-else>—</span></div>
        <div class="st-stat-card__foot">{{ rangeText }}{{ filtered ? ' · 已筛选' : '' }}</div>
      </div>
    </div>

    <UsageChart :from="appliedDates.from" :to="appliedDates.to" :model="applied.model" :key-id="applied.key" :listing-id="applied.listing" :tag="applied.tag" :project-id="applied.project" :reload-token="chartToken" :recent-requests="summary?.requests ?? 0" />
    <ProjectBreakdown :from="appliedDates.from" :to="appliedDates.to" :model="applied.model" :key-id="applied.key" :listing-id="applied.listing" :reload-token="chartToken" :active="applied.project" :has-projects="projectOptions.length > 0" @pick="pickProject" />
    <TagBreakdown :from="appliedDates.from" :to="appliedDates.to" :model="applied.model" :key-id="applied.key" :listing-id="applied.listing" :reload-token="chartToken" :active="applied.tag" @pick="pickTag" />

    <div class="st-card">
      <div class="us__filters">
        <a-radio-group v-model="filters.range" type="button" @change="onRange">
          <a-radio value="today">今天</a-radio>
          <a-radio value="yesterday">昨天</a-radio>
          <a-radio value="7d">近 7 天</a-radio>
          <a-radio value="custom">自定义</a-radio>
        </a-radio-group>
        <a-range-picker
          v-if="filters.range === 'custom'"
          v-model="filters.custom"
          value-format="YYYY-MM-DD"
          :disabled-date="disabledDate"
          style="width: 240px"
        />
        <a-select v-model="filters.model" :options="modelOptions" placeholder="模型" allow-clear allow-search style="width: 170px" :loading="optionsLoading.model" @popup-visible-change="onPopup('model')($event)" />
        <!-- 手机上卖家、Key、项目、状态、计费状态、标签默认收起（原来 7 个筛选框占满一屏才到列表），已设的会显示条数 -->
        <a-link v-if="isMobile" class="us__more" @click="moreOpen = !moreOpen">{{ moreOpen ? '收起筛选' : `更多筛选${moreCount ? `（${moreCount}）` : ''}` }}</a-link>
        <template v-if="!isMobile || moreOpen">
          <a-select v-model="filters.listing" :options="listingOptions" placeholder="卖家" allow-clear allow-search style="width: 200px" :loading="optionsLoading.listing" @popup-visible-change="onPopup('listing')($event)">
            <template #empty><div class="us__opt-empty">近 31 天没有命中过的卖家</div></template>
          </a-select>
          <a-select v-model="filters.key" :options="keyOptions" placeholder="API Key" allow-clear allow-search style="width: 160px" :loading="optionsLoading.key" @popup-visible-change="onPopup('key')($event)" />
          <a-select v-if="projectOptions.length" v-model="filters.project" :options="projectOptions" placeholder="项目" allow-clear allow-search style="width: 140px" />
          <a-select v-model="filters.status" placeholder="状态" allow-clear style="width: 110px">
            <a-option value="success">成功</a-option>
            <a-option value="failed">失败</a-option>
            <a-option value="blocked">已拦截</a-option>
          </a-select>
          <a-select v-model="filters.billing" :options="BILLING_OPTIONS" placeholder="计费状态" allow-clear style="width: 160px" />
          <a-select v-model="filters.tag" :options="tagSelectOptions" placeholder="标签" allow-clear allow-search allow-create style="width: 150px" :loading="optionsLoading.tag" @popup-visible-change="onPopup('tag')($event)" />
        </template>
        <a-input-group>
          <a-select v-model="filters.idKind" style="width: 112px" aria-label="ID 种类">
            <a-option value="platform">请求 ID</a-option>
            <a-option value="client">自定义请求 ID</a-option>
          </a-select>
          <a-input
            v-model="filters.requestId"
            :placeholder="filters.idKind === 'client' ? '请求头 X-Request-Id 的值（精确匹配）' : '请求 ID 搜索（前缀匹配）'"
            allow-clear
            style="width: 240px"
            @press-enter="search"
          >
            <template #prefix><IconSearch /></template>
          </a-input>
        </a-input-group>
        <div class="us__filters-right">
          <a-button type="primary" @click="search">查询</a-button>
          <a-button @click="resetFilters">重置</a-button>
          <a-button :loading="exporting" @click="exportCsv">导出 CSV</a-button>
          <a-popover trigger="click" position="br">
            <a-button aria-label="列设置"><template #icon><IconSettings /></template></a-button>
            <template #content>
              <div class="us__cols-title">显示列</div>
              <div v-for="c in OPTIONAL_COLS" :key="c.key">
                <a-checkbox :model-value="show(c.key)" @change="(v: boolean | (string | number | boolean)[]) => toggleCol(c.key, v)">{{ c.label }}</a-checkbox>
              </div>
            </template>
          </a-popover>
        </div>
      </div>

      <div class="us__toolbar">
        <div>
          <template v-if="selected.length">
            已选 {{ selected.length }} 笔
            <a-button size="small" type="primary" class="us__tb-btn" @click="disputeSelected">对选中请求发起争议</a-button>
            <a-button size="small" type="text" @click="selected = []">取消选择</a-button>
          </template>
          <span v-else class="us__muted">可勾选已计费请求批量发起争议，按卖家分别创建</span>
        </div>
        <span v-if="updatedAt" class="us__muted">数据更新于 {{ formatClock(updatedAt) }}</span>
      </div>

      <!-- 按请求 ID 没在列表里找到时的原因 -->
      <a-alert v-if="lookup && lookup.found && lookup.source === 'rejection'" type="warning" class="us__err">
        <template #title>请求 {{ lookup.request_id }} 未通过鉴权，未计费</template>
        {{ lookup.message }}<template v-if="lookup.repeat_count">（1 分钟内重复 {{ lookup.repeat_count }} 次）</template>
        <div v-if="lookup.fix">处理建议：{{ lookup.fix }}</div>
        <template #action><a-button v-if="lookup.help" size="mini" @click="router.push(lookup.help!)">处理</a-button></template>
      </a-alert>
      <a-alert v-else-if="lookup && lookup.found && lookup.source === 'usage'" type="info" class="us__err">
        <template v-if="lookup.matched_by === 'client_request_id'">
          自定义请求 ID {{ lookup.request_id }} 对应平台请求 {{ lookup.platform_request_id }}<template v-if="(lookup.client_match_count ?? 0) > 1">（共 {{ lookup.client_match_count }} 条，显示最近一条）</template>，
        </template>
        <template v-else>请求 {{ lookup.request_id }} </template>在 {{ formatTime(lookup.request_time ?? '', 'MM-DD HH:mm:ss') }}，{{ lookupWhy }}
        <template v-if="isContentBlocked(lookup.error_code)">状态：{{ CONTENT_BLOCKED_LABEL }}。{{ CONTENT_BLOCKED_HINT }}</template>
        <template v-else-if="!lookup.success && lookup.fix">失败原因：{{ isContentBlocked(lookup.error_code) ? CONTENT_BLOCKED_LABEL : lookup.error_code }}。处理建议：{{ lookup.fix }}</template>
        <template #action>
          <a-space size="mini">
            <a-button v-if="lookupClientInPlatform" size="mini" type="primary" @click="switchToClientId">按自定义请求 ID 查询</a-button>
            <a-button size="mini" @click="openById(lookup.platform_request_id || lookup.request_id)">查看详情</a-button>
          </a-space>
        </template>
      </a-alert>
      <a-alert v-else-if="lookup && !lookup.found" type="info" class="us__err">{{ lookup.hint }}</a-alert>

      <div v-if="filters.status === 'blocked' && applied.status === 'blocked' && rejections.length" class="us__rej">
        <div class="us__rej-title">近 7 天鉴权失败的请求（{{ rejTotal }} 条）</div>
        <a-table :data="rejections" row-key="request_id" :pagination="false" size="small" :bordered="false">
          <template #columns>
            <a-table-column title="时间" :width="140"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.request_time, 'MM-DD HH:mm:ss') }}</span></template></a-table-column>
            <a-table-column title="请求 ID" :width="170"><template #cell="{ record }"><CopyText :text="record.request_id" :display="record.request_id.slice(0, 16)" /></template></a-table-column>
            <a-table-column title="API Key" :width="110"><template #cell="{ record }">{{ record.api_key_name ?? '—' }}</template></a-table-column>
            <a-table-column title="原因"><template #cell="{ record }">{{ record.message }}<span v-if="record.repeat_count" class="us__muted">（1 分钟内重复 {{ record.repeat_count }} 次）</span></template></a-table-column>
            <a-table-column title="处理建议"><template #cell="{ record }"><span class="us__muted">{{ record.fix }}</span></template></a-table-column>
            <a-table-column title="" :width="80"><template #cell="{ record }"><a-button v-if="record.help" type="text" size="mini" @click="router.push(record.help)">处理</a-button></template></a-table-column>
          </template>
        </a-table>
      </div>

      <a-alert v-if="loadError" type="error" class="us__err">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <a-table
        v-else
        v-model:selected-keys="selected"
        :data="tableRows"
        :loading="loading"
        row-key="request_id"
        :bordered="false"
        :scroll="{ x: 1690 }"
        :row-selection="{ type: 'checkbox', showCheckedAll: false, onlyCurrent: true }"
        :pagination="{ current: page, pageSize: PAGE_SIZE, total, showTotal: true, hideOnSinglePage: false }"
        @page-change="onPage"
      >
        <template #empty>
          <EmptyState v-if="filtered" compact title="无匹配结果" description="请调整筛选条件" />
          <EmptyState v-else compact title="暂无调用记录">
            <router-link to="/hall"><a-button type="primary" size="small">浏览模型</a-button></router-link>
            <router-link to="/buy/keys"><a-button size="small">管理 API Key</a-button></router-link>
          </EmptyState>
        </template>
        <template #columns>
          <a-table-column title="请求时间" :width="150">
            <template #cell="{ record }"><span class="st-num us__time">{{ formatTime(record.request_time, 'MM-DD HH:mm:ss') }}</span></template>
          </a-table-column>
          <a-table-column title="请求 ID" :width="160">
            <template #cell="{ record }">
              <a-tooltip :content="record.request_id">
                <CopyText :text="record.request_id" :display="record.request_id.slice(0, 16)" />
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column title="模型" :width="140">
            <template #cell="{ record }"><span class="st-num">{{ record.model_code }}</span></template>
          </a-table-column>
          <a-table-column v-if="show('seller')" title="卖家" :width="200">
            <template #cell="{ record }">
              <div v-if="record.seller_name" class="us__seller">
                <span class="us__seller-name">{{ record.seller_name }}</span>
                <SourceTag :source="record.source_tag" :self-operated="record.self_operated" />
                <a-tag size="small" class="st-tag st-tag--gray">{{ record.route_mode === 'pinned' ? '指定' : '智能' }}</a-tag>
              </div>
              <span v-else class="us__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column v-if="show('listing')" :width="100">
            <template #title><Term k="挂牌短码" /></template>
            <template #cell="{ record }">
              <CopyText v-if="record.listing_short_code" :text="record.listing_short_code" mono />
              <span v-else class="us__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column v-if="show('key')" title="API Key" :width="120">
            <template #cell="{ record }">
              {{ record.api_key_name ?? '—' }}
              <div v-if="record.project_name" class="us__muted">{{ record.project_name }}</div>
            </template>
          </a-table-column>
          <a-table-column v-if="show('tag')" title="标签 / 自定义请求 ID" :width="150">
            <template #cell="{ record }">
              <div v-if="record.tag || record.client_request_id" class="us__track">
                <a-tag v-if="record.tag" size="small" class="st-tag st-tag--gray us__tag" @click="pickTag(record.tag)">{{ record.tag }}</a-tag>
                <a-tooltip v-if="record.client_request_id" :content="`X-Request-Id：${record.client_request_id}`">
                  <CopyText :text="record.client_request_id" :display="record.client_request_id.slice(0, 18)" mono />
                </a-tooltip>
              </div>
              <span v-else class="us__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column title="输入" :width="80" align="right">
            <template #cell="{ record }">
              <a-tooltip v-if="logOverheadText(record.overhead_bearer, record.overhead_tokens)" :content="logOverheadText(record.overhead_bearer, record.overhead_tokens)">
                <span class="st-num">{{ formatTokens(record.input_tokens) }}<sup class="us__oh">{{ record.overhead_bearer === 'seller' ? '净' : '含' }}</sup></span>
              </a-tooltip>
              <span v-else class="st-num">{{ formatTokens(record.input_tokens) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="输出" :width="80" align="right">
            <template #cell="{ record }"><span class="st-num">{{ formatTokens(record.output_tokens) }}</span></template>
          </a-table-column>
          <a-table-column v-if="show('cache')" title="缓存" :width="80" align="right">
            <template #cell="{ record }">
              <span class="st-num">{{ record.cache_read_tokens + record.cache_write_tokens ? formatTokens(record.cache_read_tokens + record.cache_write_tokens) : '—' }}</span>
            </template>
          </a-table-column>
          <a-table-column title="费用" :width="110" align="right">
            <template #cell="{ record }"><Money :value="record.cost_micros" detail /></template>
          </a-table-column>
          <a-table-column v-if="show('vsref')" :width="110" align="right">
            <template #title>
              较官方参考价
              <a-tooltip :content="SAVING_HELP"><icon-question-circle class="us__help" /></a-tooltip>
            </template>
            <template #cell="{ record }">
              <span v-if="vsRef(record)" :class="vsRef(record)!.startsWith('多付') ? 'us__more' : 'us__save'">{{ vsRef(record) }}</span>
              <span v-else class="us__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column v-if="show('latency')" title="耗时 / 首 Token" :width="110" align="right">
            <template #cell="{ record }"><span class="st-num">{{ sec(record.duration_ms) }} / {{ sec(record.ttft_ms) }}</span></template>
          </a-table-column>
          <a-table-column title="状态" :width="100">
            <template #cell="{ record }">
              <!-- 内容安全中断优先单独说明，计费状态仍按实际账单展示。 -->
              <a-tooltip v-if="isContentBlocked(record.error_code)" :content="CONTENT_BLOCKED_HINT">
                <a-tag size="small" class="st-tag st-tag--orange">{{ CONTENT_BLOCKED_LABEL }}</a-tag>
              </a-tooltip>
              <a-tag v-else-if="responseIssue(record)" size="small" class="st-tag st-tag--orange">{{ responseIssue(record) }} {{ record.status_code }}</a-tag>
              <a-tag v-else-if="record.success" size="small" class="st-tag st-tag--green">成功</a-tag>
              <a-tooltip v-else :content="record.fix ? `${record.error_code}：${record.fix}` : (record.error_code ?? '')" :disabled="!record.error_code">
                <a-tag size="small" class="st-tag st-tag--red">{{ record.billing_state === 'blocked' ? '已拦截' : '失败' }} {{ record.status_code ?? '' }}</a-tag>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column v-if="show('billing')" title="计费状态" :width="140">
            <template #cell="{ record }">
              <StatusTag v-if="billingTag(record.billing_state)" kind="billing" :value="billingTag(record.billing_state)" />
              <span v-else class="us__muted">平台承担</span>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="70" fixed="right">
            <template #cell="{ record }"><a-button type="text" size="small" @click="openDetail(record)">详情</a-button></template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <LogDetailDrawer v-model:visible="drawerVisible" :request-id="drawerId"
      :check="checking"
      :recent="route.query.detail === 'recent' && route.query.request_id === drawerId"
      @posted="load" @dispute="disputeFromDrawer" />
    <CreateDisputeModal v-model:visible="disputeVisible" :targets="disputeTargets"
      :initial-reason="draft?.reason" :initial-statement="draft?.statement" @created="onDisputed" />
  </div>
</template>

<style scoped>
.us__receipts { margin-bottom: 16px; }
.us__receipt { display: flex; flex-wrap: wrap; gap: 6px 18px; align-items: center; margin-top: 6px; }
.us__receipt a { color: rgb(var(--primary-6)); text-decoration: underline; }
.us__stats { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 16px; }
.us__filters { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; margin-bottom: 12px; }
.us__more { font-size: 13px; }
/* 手机：「请求 ID」组合框撑满一行（原来 112 + 240px 超出卡片右边） */
@media (max-width: 767px) {
  .us__filters :deep(.arco-input-group) { display: flex; width: 100%; }
  .us__filters :deep(.arco-input-group > .arco-input-wrapper) { flex: 1; min-width: 0; width: auto !important; }
}
.us__filters-right { margin-left: auto; display: flex; gap: 8px; }
.us__toolbar { display: flex; justify-content: space-between; align-items: center; margin-bottom: 10px; font-size: 13px; min-height: 28px; }
.us__tb-btn { margin-left: 8px; }
.us__muted { color: var(--st-text-3); font-size: 12px; }
.us__err { margin-bottom: 12px; }
.us__time { font-size: 13px; }
.us__seller { display: flex; align-items: center; gap: 4px; flex-wrap: wrap; }
.us__seller-name { max-width: 110px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.us__cols-title { font-size: 12px; color: var(--st-text-3); margin-bottom: 6px; }
.us__opt-empty { padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
.us__rej { margin-bottom: 12px; padding: 10px 12px; background: var(--st-warning-light); border-radius: 4px; }
.us__rej-title { font-size: 12px; color: var(--st-text-2); margin-bottom: 6px; }
.us__oh { margin-left: 2px; color: var(--st-text-3); font-size: 10px; }
.us__track { display: flex; flex-direction: column; align-items: flex-start; gap: 2px; font-size: 12px; }
.us__tag { cursor: pointer; max-width: 140px; overflow: hidden; text-overflow: ellipsis; }
.us__help { color: var(--st-text-4); font-size: 12px; cursor: help; }
.us__save { color: var(--st-success); }
.us__more { color: var(--st-warning); }
</style>
