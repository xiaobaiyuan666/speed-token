<script setup lang="ts">
import TabCount from '@/components/TabCount.vue'
import { computed, h, onMounted, reactive, ref, watch } from 'vue'
import { onBeforeRouteUpdate, useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import { getAdminOverview, getAdminTodos, getEngineStatus, TODO_BREAKDOWN_LABEL, type AdminOverview, type AdminTodo, type AdminTodosResp } from '@/api/admin/overview'
import { getChannels, type Channel } from '@/api/admin/channels'
import { getAdminUpstreamSummary, type UpstreamStatus } from '@/api/admin/upstream'
import { useAdminSetupStore } from '@/stores/admin-setup'
import { channelStatus } from '@/utils/channels'
import { hasProblem, statusRows } from './Workbench/status'
import { progressText } from '@/utils/setup-check'
import { getApprovals, getWorkbenchSummary, type ApprovalRow, type WorkbenchSummary } from '@/api/admin/workbench'
import { pickQuery, useQueryTab } from '@/utils/route-query'
import { formatMoney, formatTime } from '@/utils/format'
import { categoryOf, filterTodos, groupOf, partsText, sortTodos, summarizeTodos, TODO_CATEGORIES, waitText, withoutListedApprovals, type TodoCategory, type TodoSort } from '@/utils/todo-view'
import StatCards from './Overview/StatCards.vue'
import { todayBoard } from './Overview/trade-report'
import TrendChart from './Overview/TrendChart.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { errMsg } from './admin2/helpers'
import { quickApprove, quickReject } from './Workbench/quick'
import ApprovalsTable from './Workbench/ApprovalsTable.vue'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()
const store = useAdminTodosStore()
const setup = useAdminSetupStore()
const isSuper = computed(() => admin.role === 'super')
/** 单管理员模式：合并待办与审批、不显示「我发起、等别人」与视角切换 */
const single = computed(() => admin.singleAdmin)

// 旧地址 ?tab=auto（原「系统自动处理记录」页签）跳到运行监控 › 处理记录。
// 首次进入时在 setup 里跳转且不发数据请求；工作台已打开、组件被复用时由 onBeforeRouteUpdate 接住。
const AUTO_LOG = { path: '/admin/system-status', query: { tab: 'log' } }
const leavingToLog = route.query.tab === 'auto'
if (leavingToLog) void router.replace(AUTO_LOG)
onBeforeRouteUpdate((to) => (to.query.tab === 'auto' ? AUTO_LOG : true))
const TABS = ['mine', 'waiting', 'approvals'] as const
type Tab = (typeof TABS)[number]
const tab = useQueryTab<Tab>(TABS, 'mine', { clear: ['cat'] })
/** 单管理员模式下旧地址 ?tab=waiting|approvals 落到 mine */
const shownTab = computed<Tab>({
  get: () => (single.value && (tab.value === 'waiting' || tab.value === 'approvals') ? 'mine' : tab.value),
  set: (v) => (tab.value = v),
})

/* ---------- 视角（超管可按运营 / 财务看） ---------- */
const role = ref<'' | 'ops' | 'finance'>('')
const roleTodos = ref<AdminTodosResp | null>(null)
const todosLoading = ref(!store.loadedAt)
const todosError = computed(() => !todosLoading.value && (role.value ? !roleTodos.value : !store.loadedAt))
let todoRequest = 0
async function loadRole() {
  const request = ++todoRequest
  todosLoading.value = true
  try {
    if (!role.value) return await store.load()
    const result = await getAdminTodos({ silent: true, role: role.value })
    if (request === todoRequest) roleTodos.value = result
  } catch (e) {
    if (request === todoRequest) Message.error(errMsg(e))
  } finally {
    if (request === todoRequest) todosLoading.value = false
  }
}
watch(single, (v) => {
  if (v) role.value = ''
})
watch(role, () => {
  roleTodos.value = null
  approvals.value = []
  void loadRole()
  void loadApprovals()
})
const items = computed(() => role.value ? roleTodos.value?.items ?? [] : store.items)
const waiting = computed(() => role.value ? roleTodos.value?.waiting ?? [] : store.waiting)
const mineTotal = computed(() => items.value.reduce((n, t) => n + t.count, 0))
/** 单管理员模式下「待审批」表格已逐单列全的类型不在上方分组里重复出现 */
const listItems = computed(() => (single.value ? withoutListedApprovals(items.value, approvals.value) : items.value))
const waitingTotal = computed(() => waiting.value.reduce((n, t) => n + t.count, 0))

/* ---------- 待我处理：筛选、分组 ---------- */
const CATS = TODO_CATEGORIES.map((c) => c.key)
const filter = reactive({
  cat: pickQuery<TodoCategory | ''>(route.query.cat, CATS, ''),
  type: '',
  overdueOnly: false,
  minYuan: undefined as number | undefined,
  sort: 'oldest' as TodoSort,
})
watch(
  () => route.query.cat,
  (c) => (filter.cat = pickQuery<TodoCategory | ''>(c, CATS, '')),
)
const byCat = computed(() => (filter.cat ? listItems.value.filter((t) => categoryOf(t.type) === filter.cat) : listItems.value))
const typeOptions = computed(() => byCat.value.map((t) => ({ value: t.type, label: t.label })))
const shown = computed(() => sortTodos(filterTodos(byCat.value, filter), filter.sort))
const categories = computed(() => summarizeTodos(items.value).filter((c) => c.count > 0))
function clearFilters() {
  Object.assign(filter, { cat: '', type: '', overdueOnly: false, minYuan: undefined })
  if (route.query.cat) void router.replace({ query: { ...route.query, cat: undefined } })
}
function openCategory(target: string) {
  if (target.startsWith('/admin/workbench')) {
    const cat = new URLSearchParams(target.split('?')[1] ?? '').get('cat') ?? ''
    filter.cat = pickQuery<TodoCategory | ''>(cat, CATS, '')
    filter.type = ''
    shownTab.value = 'mine'
    document.getElementById('wb-list')?.scrollIntoView({ behavior: 'smooth', block: 'start' })
    return
  }
  open(target)
}
const groups = computed(() =>
  [
    { key: 'overdue', title: '已超期', items: shown.value.filter((t) => groupOf(t) === 'overdue') },
    { key: 'soon', title: '即将到期', items: shown.value.filter((t) => groupOf(t) === 'soon') },
    { key: 'other', title: '其他', items: shown.value.filter((t) => groupOf(t) === 'other') },
  ].filter((g) => g.items.length),
)
function breakdownText(t: AdminTodo): string {
  return Object.entries(t.breakdown ?? {})
    .filter(([, n]) => n > 0)
    .map(([k, n]) => `${TODO_BREAKDOWN_LABEL[k] ?? k} ${n}`)
    .join(' · ')
}
function open(target: string) {
  void router.push(target)
}

/* ---------- 我的审批 ---------- */
const approvals = ref<ApprovalRow[]>([])
const approvalsLoading = ref(true)
const approvalsError = ref(false)
let approvalRequest = 0
async function loadApprovals() {
  const request = ++approvalRequest
  approvalsLoading.value = true
  approvalsError.value = false
  try {
    const result = await getApprovals(role.value ? { role: role.value } : undefined, { silent: true })
    if (request === approvalRequest) approvals.value = result.items ?? []
  } catch {
    if (request === approvalRequest) {
      approvals.value = []
      approvalsError.value = true
    }
  } finally {
    if (request === approvalRequest) approvalsLoading.value = false
  }
}
const mineLoading = computed(() => (todosLoading.value && !items.value.length) || (single.value && approvalsLoading.value && !approvals.value.length))
const busy = ref<Record<string, boolean>>({})
function approve(r: ApprovalRow) {
  if (!r.quick) return
  Modal.confirm({
    title: `确认通过：${r.title}`,
    content: () =>
      h('div', { class: 'wb__confirm' }, [
        ...[
          ['事项', r.ref || r.title],
          ['对象', r.subject ?? ''],
          ['金额', r.detail || (r.amount_micros !== undefined ? formatMoney(r.amount_micros) : '')],
          ['发起人', r.initiator ?? ''],
        ]
          .filter(([, v]) => v)
          .map(([k, v]) => h('div', `${k}：${v}`)),
        r.warn ? h('div', { class: 'wb__due is-overdue' }, `注意：${r.warn}`) : null,
        h('div', '通过后立即生效。'),
      ]),
    okText: '通过',
    onBeforeOk: async () => {
      busy.value[r.id] = true
      try {
        await quickApprove(r.quick!, r.id)
        Message.success('已通过')
        await refreshAll()
        return true
      } catch (e) {
        Message.error(errMsg(e))
        return false
      } finally {
        busy.value[r.id] = false
      }
    },
  })
}
const rejecting = ref<ApprovalRow | null>(null)
const rejectVisible = ref(false)
function reject(r: ApprovalRow) {
  rejecting.value = r
  rejectVisible.value = true
}
async function submitReject(reason: string) {
  const r = rejecting.value
  if (!r?.quick) return
  try {
    await quickReject(r.quick, r.id, reason)
  } catch (e) {
    Message.error(errMsg(e))
    throw e
  }
  Message.success('已驳回')
  await refreshAll()
}

/* ---------- 自动处理 ---------- */
const summary = ref<WorkbenchSummary | null>(null)
const summaryError = ref(false)
async function loadSummary() {
  summaryError.value = false
  try {
    summary.value = await getWorkbenchSummary({ silent: true })
  } catch {
    summaryError.value = true
  }
}

/* ---------- 经营数据、7 天趋势 ---------- */
const range = ref<'today' | '7d' | '30d'>('today')
const week = ref<AdminOverview | null>(null)
const month = ref<AdminOverview | null>(null)
const boardError = ref(false)
// 总览接口带 todos=0，不再附带待办（待办由 /admin/todos 单独取）；
// 进页只取一次近 7 天数据（带 with_today=1 附带今天的卡片），「今天」「7 天」与 7 天趋势共用这一次请求；
// 只有切到「30 天」才另取一次。
// 缓存的数据超过 60 秒后，再切页签时重新拉取，保证「今天」的数字会更新。
const BOARD_FRESH_MS = 60_000
let weekAt = 0
let monthAt = 0
const stale = (at: number) => Date.now() - at > BOARD_FRESH_MS
const board = computed<AdminOverview | null>(() => {
  if (range.value === '30d') return month.value
  if (!week.value) return null
  if (range.value === '7d') return week.value
  return todayBoard(week.value)
})
async function loadWeek() {
  boardError.value = false
  try {
    week.value = await getAdminOverview({ silent: true, query: { range: '7d', todos: '0', with_today: '1' } })
    weekAt = Date.now()
  } catch {
    boardError.value = true
  }
}
async function loadMonth() {
  boardError.value = false
  try {
    month.value = await getAdminOverview({ silent: true, query: { range: '30d', todos: '0' } })
    monthAt = Date.now()
  } catch {
    boardError.value = true
  }
}
function loadBoard() {
  return range.value === '30d' ? loadMonth() : loadWeek()
}
watch(range, (r) => {
  boardError.value = false
  if (r === '30d') {
    if (!month.value || stale(monthAt)) void loadMonth()
  } else if (!week.value || stale(weekAt)) void loadWeek()
})
// 接口会给空白日期补零。有调用但还没有成交额时，优先展示请求趋势。
const trendDim = computed(() => {
  const data = week.value
  if (data?.cards.gross_micros != null && data.trend.some((p) => p.gross_micros)) return 'gross_micros'
  return data?.trend.some((p) => p.req_n) ? 'req_n' : null
})

/* ---------- 系统状态 ---------- */
const channels = ref<Channel[]>([])
/** 渠道读取失败（超管）；页面列「渠道 / 未能读取」，不显示正常标记 */
const channelsErr = ref(false)
/** 系统状态首次读取中：不显示正常标记，显示「读取中」 */
const statusLoading = ref(true)
/** undefined = 读取中；null = 没读到 */
const engine = ref<{ healthy: boolean } | null | undefined>(undefined)
/** 上游平台概况（仅超管）：undefined = 不适用或读取中；null = 没读到 */
const upstream = ref<UpstreamStatus | null | undefined>(undefined)
async function loadStatus() {
  const readChannels = async () => {
    if (!isSuper.value) return
    try {
      channels.value = ((await getChannels({ silent: true })).items ?? []).filter((c) => c.code !== 'site')
      channelsErr.value = false
    } catch {
      channels.value = []
      channelsErr.value = true
    }
  }
  const readEngine = async () => {
    try {
      engine.value = await getEngineStatus({ silent: true })
    } catch {
      engine.value = null
    }
  }
  const readUpstream = async () => {
    if (!isSuper.value) return
    try {
      upstream.value = await getAdminUpstreamSummary({ silent: true })
    } catch {
      upstream.value = null
    }
  }
  try {
    await Promise.all([readChannels(), readEngine(), readUpstream()])
  } finally {
    statusLoading.value = false
  }
}
const toneClass = (tone: string) => `st-tag st-tag--${tone === 'red' ? 'red' : tone === 'green' ? 'green' : tone === 'blue' ? 'blue' : 'gray'}`
const reconcileBad = computed(() => store.items.some((t) => ['reconcile_mismatches', 'invariant_mismatches', 'po_invariant_mismatches'].includes(t.type) && t.count > 0))
const statusList = computed(() =>
  statusRows({
    channels: channels.value.map((c) => ({ code: c.code, title: c.title, ...channelStatus(c), error: c.error })),
    channelsFailed: channelsErr.value,
    engineHealthy: engine.value === undefined ? undefined : engine.value === null ? null : engine.value.healthy,
    reconcileBad: reconcileBad.value,
    upstream: upstream.value,
  }),
)
const statusOK = computed(() => !statusLoading.value && !hasProblem(statusList.value))

async function refreshAll() {
  if (role.value) void store.load()
  await Promise.all([loadRole(), loadApprovals(), loadSummary()])
}
onMounted(() => {
  if (leavingToLog) return
  void refreshAll()
  void loadWeek()
  void loadStatus()
  // 上线准备进度：store 30 秒内复用，不强制刷新
  if (isSuper.value) void setup.load()
})
const setupBar = computed(() => (isSuper.value && setup.loaded && !setup.progress.complete ? progressText(setup.progress) : ''))
</script>

<template>
  <div class="st-page wb">
    <PageHeader>
      <template #extra>
        <a-select v-if="isSuper && !single" v-model="role" class="wb__role" style="width: 160px" size="small">
          <a-option value="">全部</a-option>
          <a-option value="ops">运营视角</a-option>
          <a-option value="finance">财务视角</a-option>
        </a-select>
      </template>
    </PageHeader>

    <!-- 上线准备进度 -->
    <div v-if="setupBar" class="st-card wb__setup" role="link" @click="open('/admin/setup')">
      <div class="wb__setup-text">{{ setupBar }}</div>
      <a-progress :percent="setup.progress.ready / setup.progress.total" :show-text="false" size="small" class="wb__setup-bar" />
      <a-button size="small" type="primary">查看上线准备</a-button>
    </div>

    <div v-if="categories.length" class="wb__cats">
      <div v-for="c in categories" :key="c.key" class="st-stat-card wb__cat" :class="{ 'is-overdue': c.overdueTypes, 'is-active': filter.cat === c.key }"
        @click="openCategory(c.target)">
        <div class="st-stat-card__label">{{ c.title }}<icon-right class="wb__cat-go" /></div>
        <div class="st-stat-card__value">{{ c.count }}</div>
        <div class="st-stat-card__foot" :title="`最早一单已等 ${waitText(c.oldestAt)}`">
          <span v-if="c.overdueTypes" class="wb__due is-overdue">已超期 {{ c.overdueTypes }} 类 · </span>{{ partsText(c.parts) }}
        </div>
      </div>
    </div>

    <div class="wb__body">
      <div class="wb__col">
        <div id="wb-list" class="st-card wb__main">
          <a-alert v-if="todosError" type="error">待办加载失败 <a-link @click="loadRole">重试</a-link></a-alert>
          <a-alert v-if="approvalsError" type="error">审批加载失败 <a-link @click="loadApprovals">重试</a-link></a-alert>
          <a-tabs v-model:active-key="shownTab" lazy-load :class="{ 'wb__tabs--bare': single }">
            <a-tab-pane key="mine">
              <template #title>{{ single ? '全部待处理' : '待我处理' }} <TabCount :count="mineTotal" /></template>
              <a-skeleton v-if="mineLoading" animation><a-skeleton-line :rows="1" /></a-skeleton>
              <div v-else-if="listItems.length" class="wb__filter">
                <a-select v-model="filter.cat" placeholder="全部大类" allow-clear class="wb__f-cat" style="width: 120px" size="small" @change="filter.type = ''">
                  <a-option v-for="c in TODO_CATEGORIES" :key="c.key" :value="c.key">{{ c.title }}</a-option>
                </a-select>
                <a-select v-model="filter.type" placeholder="全部类型" allow-clear class="wb__f-type" style="width: 200px" size="small">
                  <a-option v-for="o in typeOptions" :key="o.value" :value="o.value">{{ o.label }}</a-option>
                </a-select>
                <a-checkbox v-model="filter.overdueOnly">只看超期</a-checkbox>
                <a-input-number v-model="filter.minYuan" :min="0" placeholder="金额 ≥（元）" size="small" class="wb__f-amt" />
                <span class="wb__spacer" />
                <span class="wb__muted">排序</span>
                <a-select v-model="filter.sort" size="small" class="wb__f-sort" style="width: 120px">
                  <a-option value="oldest">等待最久</a-option>
                  <a-option value="amount">金额最大</a-option>
                  <a-option value="count">数量最多</a-option>
                </a-select>
              </div>
              <div v-else-if="!todosError && !(single && (approvals.length || approvalsError))" class="wb__muted">暂无待办</div>
              <div v-if="!mineLoading && listItems.length && !groups.length" class="wb__muted">
                没有符合条件的待办 <a-link @click="clearFilters">清除筛选</a-link>
              </div>
              <div v-for="g in mineLoading ? [] : groups" :key="g.key" class="wb__group">
                <div class="wb__group-title" :class="`is-${g.key}`">{{ g.title }}（{{ g.items.length }}）</div>
                <div v-for="t in g.items" :key="t.type" class="wb__row" :class="{ 'is-overdue': t.overdue }">
                  <div class="wb__row-main">
                    <span class="wb__row-label">{{ t.label }}</span>
                    <span class="wb__row-count">{{ t.count }} 件</span>
                    <Money v-if="t.amount_micros !== undefined" :value="t.amount_micros" class="wb__row-amt" />
                    <span v-if="breakdownText(t)" class="wb__muted">{{ breakdownText(t) }}</span>
                  </div>
                  <div class="wb__row-side">
                    <span class="wb__muted">已等待 {{ waitText(t.oldest_at) }}</span>
                    <span v-if="t.due_at" class="wb__due" :class="{ 'is-overdue': t.overdue, 'is-soon': !t.overdue && t.due_soon }">
                      {{ t.overdue ? '● 超期' : '到期' }} {{ formatTime(t.due_at, 'MM-DD HH:mm') }}
                    </span>
                    <a-button size="mini" type="primary" @click="open(t.target)">打开</a-button>
                  </div>
                </div>
              </div>
              <!-- 单管理员模式：逐单审批并入这里 -->
              <template v-if="single && approvals.length">
                <div class="wb__group-title wb__approvals-title">待审批（{{ approvals.length }}）</div>
                <ApprovalsTable :data="approvals" :loading="approvalsLoading" :busy="busy" :show-initiator="false" @approve="approve" @reject="reject" @open="open" />
              </template>
            </a-tab-pane>

            <a-tab-pane v-if="!single" key="waiting">
              <template #title>我发起的 <TabCount :count="waitingTotal || null" kind="total" /></template>
              <a-skeleton v-if="todosLoading && !waiting.length" animation><a-skeleton-line :rows="1" /></a-skeleton>
              <div v-else-if="!waiting.length && !todosError" class="wb__muted">暂无待他人处理的事项</div>
              <div v-for="w in waiting" :key="w.type" class="wb__row is-readonly">
                <div class="wb__row-main">
                  <span class="wb__row-label">{{ w.title }}</span>
                  <span class="wb__row-count">{{ w.count }} 件</span>
                  <Money v-if="w.amount_micros !== undefined" :value="w.amount_micros" class="wb__row-amt" />
                </div>
                <div class="wb__row-side">
                  <span class="wb__muted">已等待 {{ waitText(w.oldest_at) }}</span>
                  <a-button size="mini" @click="open(w.target)">查看</a-button>
                </div>
              </div>
            </a-tab-pane>

            <a-tab-pane v-if="!single" key="approvals">
              <template #title>我的审批 <TabCount :count="approvals.length" /></template>
              <a-skeleton v-if="approvalsLoading && !approvals.length" animation><a-skeleton-line :rows="1" /></a-skeleton>
              <div v-else-if="!approvals.length && !approvalsError" class="wb__muted">暂无待审批的事项</div>
              <ApprovalsTable v-if="approvals.length" :data="approvals" :loading="approvalsLoading" :busy="busy" @approve="approve" @reject="reject" @open="open" />
            </a-tab-pane>

          </a-tabs>
        </div>

        <!-- 经营数据 -->
        <div class="st-card wb__board">
          <div class="st-section-title wb__head">
            <span>经营数据</span>
            <span class="wb__head-right">
              <a-radio-group v-model="range" type="button" size="small">
                <a-radio value="today">今天</a-radio>
                <a-radio value="7d">7 天</a-radio>
                <a-radio value="30d">30 天</a-radio>
              </a-radio-group>
              <a-link @click="open('/admin/overview?range=' + range)">查看报表 ></a-link>
            </span>
          </div>
          <a-alert v-if="boardError" type="error">经营数据加载失败<template #action><a-button size="mini" @click="loadBoard">重试</a-button></template></a-alert>
          <StatCards v-else-if="board" :data="board" variant="workbench" />
          <a-skeleton v-else animation><a-skeleton-line :rows="2" /></a-skeleton>
          <template v-if="week && trendDim">
            <div class="st-section-title wb__trend-title">7 天趋势<span class="wb__muted">{{ trendDim === 'gross_micros' ? '成交额' : '请求数' }}</span></div>
            <TrendChart :points="week.trend" :dim="trendDim" />
          </template>
          <div v-else-if="week" class="wb__trend-title wb__muted">近 7 天暂无请求</div>
        </div>
      </div>

      <aside class="st-card wb__side">
        <div class="wb__side-title">
          系统状态
          <span v-if="statusLoading" class="wb__muted">读取中</span>
          <a-tag v-else-if="statusOK" size="small" :class="toneClass('green')">正常</a-tag>
        </div>
        <div v-for="r in statusLoading ? [] : statusList" :key="r.key" class="wb__stat">
          <span class="wb__stat-label">{{ r.label }}</span>
          <a-tooltip :content="r.tip" position="left"><a-tag size="small" :class="toneClass(r.tone)">{{ r.text }}</a-tag></a-tooltip>
        </div>
        <div class="wb__side-actions">
          <a-link @click="open('/admin/system-status?tab=engine')">运行与对账</a-link>
          <a-link v-if="isSuper" @click="open('/admin/settings?tab=channels')">渠道设置</a-link>
          <a-link v-if="isSuper && upstream && upstream.platforms > 0" @click="open('/admin/upstream-platforms')">上游平台</a-link>
        </div>
        <div class="wb__side-actions wb__auto">
          <span v-if="summary?.auto_today">今日自动处理 <a-link class="wb__num" @click="open('/admin/system-status?tab=log')">{{ summary.auto_today }}</a-link> 件</span>
          <a-link v-else @click="open('/admin/system-status?tab=log')">处理记录</a-link>
          <a-link @click="open('/admin/system-status?tab=overview')">{{ summary?.auto_today ? '概况' : '自动处理概况' }}</a-link>
        </div>
        <div v-if="summaryError" class="wb__muted">自动处理统计加载失败 <a-link @click="loadSummary">重试</a-link></div>
        <template v-else-if="summary?.auto_week.length">
          <div class="wb__side-title">近 7 天<span class="wb__muted">自动处理 / 转人工</span></div>
          <div v-for="s in summary.auto_week" :key="s.rule" class="wb__stat">
            <span class="wb__stat-label">{{ s.label }}</span>
            <span>{{ s.auto }}<span class="wb__muted"> / {{ s.to_human }}</span></span>
          </div>
        </template>
      </aside>
    </div>

    <ReasonModal
      v-model:visible="rejectVisible"
      :title="`驳回：${rejecting?.title ?? ''}`"
      label="驳回原因"
      placeholder="写明原因，发起人能看到"
      ok-text="驳回"
      danger
      :submit="submitReject"
    />
  </div>
</template>

<style scoped>
.wb__num { font-weight: 600; padding: 0 2px; }
.wb__body { display: grid; grid-template-columns: minmax(0, 1fr) 260px; gap: 16px; align-items: start; }
.wb__col { min-width: 0; display: flex; flex-direction: column; gap: 16px; }
.wb__side { min-width: 0; }
.wb__setup { display: flex; flex-wrap: wrap; align-items: center; gap: 16px; cursor: pointer; border: 1px solid var(--st-warning, #ff7d00); }
.wb__setup-text { font-weight: 600; }
.wb__setup-bar { flex: 1; min-width: 80px; }
.wb__cats { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 180px), 1fr)); gap: 16px; }
.wb__cat { cursor: pointer; }
.wb__cat.is-overdue { border-color: var(--st-danger, #f53f3f); }
.wb__cat.is-active { border-color: var(--st-primary); }
.wb__cat-go { font-size: 11px; margin-left: 4px; color: var(--st-text-4); }
.wb__f-cat { width: 120px; }
.wb__group + .wb__approvals-title { margin-top: 16px; }
.wb__head { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px; }
.wb__head-right { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; font-weight: normal; }
.wb__trend-title { margin-top: 16px; display: flex; gap: 8px; align-items: baseline; }
.wb__role { width: 160px; }
.wb__filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.wb__f-type { width: 200px; }
.wb__f-amt { width: 140px; }
.wb__f-sort { width: 120px; }
.wb__spacer { flex: 1; }
.wb__muted { color: var(--st-text-3); font-size: 12px; }
.wb__group { margin-bottom: 12px; }
.wb__group-title { font-size: 13px; font-weight: 600; margin: 8px 0 4px; color: var(--st-text-2); }
.wb__group-title.is-overdue { color: var(--st-danger, #f53f3f); }
.wb__group-title.is-soon { color: var(--st-warning, #ff7d00); }
.wb__row { display: flex; flex-wrap: wrap; justify-content: space-between; gap: 8px; align-items: center; padding: 10px 12px; border: 1px solid var(--st-table-line); border-radius: 6px; margin-bottom: 6px; }
.wb__row.is-overdue { border-color: var(--st-danger, #f53f3f); }
.wb__row.is-readonly { background: var(--st-bg-page); color: var(--st-text-2); }
.wb__row-main { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; min-width: 0; }
.wb__row-label { font-weight: 600; }
.wb__row-count { color: var(--st-text-2); }
.wb__row-amt { font-weight: 600; }
.wb__row-side { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; }
.wb__due { font-size: 12px; color: var(--st-text-3); }
.wb__due.is-overdue { color: var(--st-danger, #f53f3f); }
.wb__due.is-soon { color: var(--st-warning, #ff7d00); }
.wb__tabs--bare :deep(.arco-tabs-nav) { display: none; }
.wb__tabs--bare :deep(.arco-tabs-content) { padding-top: 0; }
.wb__side-title { display: flex; justify-content: space-between; align-items: center; font-weight: 600; }
.wb__stat { display: flex; justify-content: space-between; gap: 8px; font-size: 13px; padding-top: 8px; }
.wb__stat-label { color: var(--st-text-2); }
.wb__side-actions { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; margin-top: 8px; font-size: 13px; }
.wb__side-actions :deep(.arco-link) { font-size: inherit; padding: 0; }
.wb__auto { border-top: 1px solid var(--st-table-line); padding-top: 10px; }
.wb__auto + div { margin-top: 12px; }
@media (max-width: 1100px) {
  .wb__body { grid-template-columns: minmax(0, 1fr); }
}
</style>
