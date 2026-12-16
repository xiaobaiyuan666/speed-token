<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import VChart from 'vue-echarts'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import { getBuyUsage, getHallOverview, type HallOverview, type OverviewTodo, type RecentCall, type UsageItem } from '@/api/console/overview'
import { useSessionStore } from '@/stores/session'
import { formatMoney, formatNumber, formatPpm, formatTokens, formatTokensShort } from '@/utils/format'
import RechargeModal from './Wallet/RechargeModal.vue'
import OnboardingSteps from './Overview/OnboardingSteps.vue'
import TradeFeed from './Overview/TradeFeed.vue'
import WatchQuotes from './Overview/WatchQuotes.vue'
import UnavailableQuotes from './Overview/UnavailableQuotes.vue'
import { SAVING_HELP, savingMoneyText, savingOf, savingPctText } from './Overview/trade'
import { bjDate, errText } from './Wallet/helpers'
import { BUY_TODO_TYPES, chartColors, microToChart } from './Overview/charts'

const router = useRouter()
const session = useSessionStore()
const BuyerQuotes = defineAsyncComponent(() => import('./Overview/BuyerQuotes.vue'))
const showQuotes = ref(false)
const route = useRoute()
const reminder = ref<string>()
const launch = ref(0)
function closeQuotes() {
  showQuotes.value = false
  reminder.value = undefined
}
watch(() => session.account?.id, closeQuotes)
// 消费一次链接参数，关闭抽屉或刷新页面后不再自动弹出。
watch([() => session.account?.id, () => route.query.repeat], ([account, value]) => {
  if (!account || value === undefined || route.name !== 'overview') return
  reminder.value = typeof value === 'string' ? value : ''
  launch.value++
  showQuotes.value = true
  void router.replace({ query: { ...route.query, repeat: undefined }, hash: route.hash })
}, { immediate: true })

const ov = ref<HallOverview | null>(null)
const loadError = ref('')

const buy = computed(() => ov.value?.buy ?? null)

/* ---------------- 待办条（只放买入类，卖出类在卖家概览） ---------------- */

// 余额偏低在金额旁提示，欠费和退款暂停仍优先展示。
const hasAlternatives = ref(false)
const recentUnavailable = computed(() => ov.value?.todos?.find(t => t.type === 'used_listing_unavailable'))
const todos = computed(() => (ov.value?.todos ?? []).filter((t) => BUY_TODO_TYPES.has(t.type) && t.level !== 'danger'
  && t.type !== 'low_balance' && !(hasAlternatives.value && t === recentUnavailable.value)))
const dangerTodos = computed(() => (ov.value?.todos ?? []).filter((t) => BUY_TODO_TYPES.has(t.type) && t.level === 'danger'))

function todoText(t: OverviewTodo): string {
  switch (t.type) {
    case 'keys_expiring':
      return `${t.count} 个 Key 即将过期`
    case 'used_listing_unavailable':
      return `近 24 小时调用过的 ${t.count} 个挂牌已暂停或下架`
    case 'kyc_expiring':
      return `实名证件还有 ${t.days_left ?? '—'} 天到期，请提交新证件`
    case 'arrears':
      return `账户欠款 ${formatMoney(t.amount_micros ?? 0)}，第三方挂牌已停止调用，充值后恢复`
    case 'refund_settling':
      return `退款结算中，调用暂停${t.days_left != null ? `（约 ${t.days_left} 天内结束）` : ''}`
    case 'dispute_decided':
      return t.count === 1 ? `争议 ${t.ref ?? ''} 已有结果，${t.days_left ?? '—'} 天内可申请复核` : `${t.count} 笔争议已有结果，可查看或申请复核`
    case 'dispute_seller_replied':
      return t.count === 1 ? `争议 ${t.ref ?? ''} 卖家已回应，裁决前可补充材料` : `${t.count} 笔争议卖家已回应，裁决前可补充材料`
    case 'kyc_cap_near':
      return (t.amount_micros ?? 0) > 0 ? `未实名可再充值 ${formatMoney(t.amount_micros ?? 0)}，请完成实名认证` : '未实名累计充值已达上限，请完成实名认证'
    case 'offline_voucher_missing':
      return t.count === 1 ? `对公转账订单 ${t.ref ?? ''} 待上传转账凭证` : `${t.count} 笔对公转账订单待上传转账凭证`
  }
  return `${t.count} 项待处理`
}
function goTodo(t: OverviewTodo) {
  if (t.type === 'arrears') {
    rechargeVisible.value = true
    return
  }
  router.push(t.target)
}

/* ---------------- 余额与用量 ---------------- */

const costChange = computed(() => {
  const v = buy.value?.cost_change_ppm
  if (v === null || v === undefined) return ''
  const pct = v / 10_000
  return `${pct > 0 ? '+' : ''}${pct.toFixed(0)}%`
})
const month = computed(() => buy.value?.month ?? null)
const monthLabel = computed(() => (month.value ? `${Number(month.value.from.slice(5, 7))} 月` : '本月'))
const monthSaving = computed(() => savingOf(month.value?.ref_cost_micros ?? null, month.value?.ref_base_micros ?? null))
const savingTone = computed(() => (monthSaving.value && monthSaving.value.saved < 0 ? 'is-orange' : monthSaving.value ? 'is-green' : ''))
/** 供货来源占比：官方直连 · 中转 · 自营（按本月实付，四舍五入；为 0 的不写） */
const sourceMix = computed(() => {
  const s = month.value?.by_source_cost_micros
  if (!s) return ''
  const total = s.official + s.relay + s.self
  if (total <= 0) return ''
  const parts: [string, number][] = [['官方直连', s.official], ['中转', s.relay], ['自营', s.self]]
  return parts
    .filter(([, v]) => v > 0)
    .map(([k, v]) => `${k} ${Math.round((v / total) * 100)}%`)
    .join(' · ')
})
const lowBalance = computed(() => {
  const b = buy.value
  if (!b || b.in_arrears || !b.low_balance) return false
  // 刚注册且未入金时无需告警，用户设置过余额提醒则保留。
  return !b.onboarding || b.onboarding.recharged || b.onboarding.called || b.balance_micros !== 0 || b.alert_threshold_micros != null
})

/* ---------------- 消费趋势与 TOP 5 ---------------- */

const trendDays = ref<7 | 30>(7)
const buyDays = ref<UsageItem[]>([])
const topModels = ref<UsageItem[]>([])
const topSellers = ref<UsageItem[]>([])
/** 花费去向：默认按卖家（「钱给了谁」） */
const spendBy = ref<'seller' | 'model'>('seller')
const trendLoading = ref(false)
const trendError = ref('')
let trendRequest = 0

async function loadTrend() {
  const request = ++trendRequest
  trendLoading.value = true
  trendError.value = ''
  const from = bjDate(-(trendDays.value - 1))
  const to = bjDate(0)
  try {
    const [d, m, sl] = await Promise.all([
      getBuyUsage({ from, to, group_by: 'day' }, { silent: true }),
      getBuyUsage({ from, to, group_by: 'model' }, { silent: true }),
      getBuyUsage({ from, to, group_by: 'seller' }, { silent: true }),
    ])
    if (request !== trendRequest) return
    buyDays.value = d.items
    topModels.value = m.items.filter((x) => x.cost_micros > 0)
    topSellers.value = sl.items.filter((x) => x.cost_micros > 0 && x.seller_id)
    if (!topSellers.value.length && topModels.value.length) spendBy.value = 'model'
    if (!topModels.value.length && topSellers.value.length) spendBy.value = 'seller'
  } catch (e) {
    if (request === trendRequest) trendError.value = errText(e)
  } finally {
    if (request === trendRequest) trendLoading.value = false
  }
}

const mmdd = (d?: string) => (d ? d.slice(5) : '')

const hasTrend = computed(() => buyDays.value.some(d => d.cost_micros > 0 || (d.ref_cost_micros ?? 0) > 0))
const hasDistribution = computed(() => topModels.value.length > 0 || topSellers.value.length > 0)

// 逐笔记录先于汇总更新。第一次成功调用后撤下引导，即使 5 分钟汇总尚未完成。
const feedSuccess = ref(false)
const feedEmpty = ref(false)
const recentlyPaid = ref(false)
function onFeedRows(rows: RecentCall[]) {
  feedEmpty.value = rows.length === 0
  feedSuccess.value = rows.some(r => r.success)
  const since = Date.now() - 15 * 60_000
  recentlyPaid.value = rows.some(r => r.cost_micros > 0 && Date.parse(r.request_time) >= since)
}
const monthLagging = computed(() => recentlyPaid.value && (month.value?.cost_micros ?? 0) === 0)
const hasHistory = computed(() => !!buy.value && (feedSuccess.value || buy.value.onboarding?.called !== false
  || buy.value.today.success_n > 0 || (month.value?.success_n ?? 0) > 0))
const onboarding = computed(() => !hasHistory.value && !dangerTodos.value.length ? buy.value?.onboarding : null)
// 逐笔记录也确认没有调用后，才给新用户展示在售模型。失败的调用仍优先展示详情。
const firstCall = computed(() => !!onboarding.value && !onboarding.value.done && feedEmpty.value
  && !buy.value?.today.req_n && !month.value?.req_n)

// 从未成功调用的账号无需拉取三份空报表。已有历史时保留 7 天和 30 天切换。
watch([hasHistory, trendDays], ([enabled]) => {
  if (enabled) void loadTrend()
})

/** 当天「若都按官方参考价」的估算成本 = 实付 + 省下（省下 = ref_cost − ref_base，没有参考价的模型按实付算） */
const refLine = (r: UsageItem) => r.cost_micros + Math.max(0, (r.ref_cost_micros ?? 0) - (r.ref_base_micros ?? 0))

/** 实付折线 + 官方参考成本（估算）虚线，两线之间填绿色 = 省下的钱 */
const trendOption = computed(() => {
  const c = chartColors()
  const rows = buyDays.value
  return {
    textStyle: { fontFamily: c.font },
    color: [c.primary, c.success],
    grid: { left: 56, right: 16, top: 32, bottom: 28 },
    legend: { top: 0, right: 0, textStyle: { color: c.text3 } },
    tooltip: {
      trigger: 'axis' as const,
      formatter: (ps: { dataIndex: number }[]) => {
        const r = rows[ps[0]?.dataIndex ?? 0]
        if (!r) return ''
        const sv = savingOf(r.ref_cost_micros ?? null, r.ref_base_micros ?? null)
        return [
          `<b>${r.day}</b>`,
          `实付：${formatMoney(r.cost_micros)}`,
          sv ? `较官方参考价：${sv.saved >= 0 ? '省' : '多付'} ${formatMoney(Math.abs(sv.saved))}${savingPctText(sv) ? `（${savingPctText(sv)}）` : ''}` : '较官方参考价：—',
          `请求数：${formatNumber(r.req_n)}`,
          `Token：${formatTokens(r.total_tokens)}（入 ${formatTokensShort(r.in_tokens)} / 出 ${formatTokensShort(r.out_tokens)}）`,
        ].join('<br/>')
      },
    },
    xAxis: { type: 'category' as const, boundaryGap: false, data: rows.map((r) => mmdd(r.day)), axisLabel: { color: c.text3 } },
    yAxis: {
      type: 'value' as const,
      axisLabel: { color: c.text3, formatter: (v: number) => `¥${v}` },
      splitLine: { lineStyle: { color: c.line } },
    },
    series: [
      {
        name: '实付',
        type: 'line' as const,
        stack: 'cost',
        smooth: true,
        symbolSize: 6,
        areaStyle: { opacity: 0.08 },
        data: rows.map((r) => microToChart(r.cost_micros)),
      },
      {
        name: '官方参考成本（估算）',
        type: 'line' as const,
        stack: 'cost',
        smooth: true,
        symbol: 'none',
        lineStyle: { type: 'dashed' as const, width: 1.5 },
        areaStyle: { color: c.success, opacity: 0.15 },
        // 堆叠在实付上面：画出来的高度 = 实付 + 省下
        data: rows.map((r) => microToChart(refLine(r) - r.cost_micros)),
        tooltip: { show: false },
      },
    ],
  }
})

/** 花费去向环形图：前 5 + 其他 */
const spendRows = computed(() => {
  const src = spendBy.value === 'seller' ? topSellers.value : topModels.value
  const label = (r: UsageItem) => (spendBy.value === 'seller' ? r.seller_name || '—' : r.model_code || '—')
  const head = src.slice(0, 5).map((r) => ({ name: label(r), value: r.cost_micros, share: r.share_ppm, self: !!r.self_operated }))
  const rest = src.slice(5)
  if (rest.length) {
    const v = rest.reduce((a, r) => a + r.cost_micros, 0)
    const sh = rest.reduce((a, r) => a + (r.share_ppm ?? 0), 0)
    head.push({ name: `其他 ${rest.length} 个`, value: v, share: sh, self: false })
  }
  return head
})
const spendOption = computed(() => {
  const c = chartColors()
  const rows = spendRows.value
  return {
    textStyle: { fontFamily: c.font },
    color: [c.primary, c.success, c.warning, '#8E7CC3', '#4DB6AC', c.info],
    tooltip: {
      trigger: 'item' as const,
      formatter: (p: { dataIndex: number }) => {
        const r = rows[p.dataIndex]
        return r ? `${r.name}${r.self ? '（自营）' : ''}<br/>金额：${formatMoney(r.value)}<br/>占比：${formatPpm(r.share)}` : ''
      },
    },
    legend: {
      orient: 'vertical' as const,
      right: 0,
      top: 'middle' as const,
      itemWidth: 10,
      itemHeight: 10,
      textStyle: { color: c.text3, width: 120, overflow: 'truncate' as const },
      formatter: (name: string) => {
        const r = rows.find((x) => x.name === name)
        return r ? `${name}  ${formatPpm(r.share)}` : name
      },
    },
    series: [
      {
        type: 'pie' as const,
        radius: ['48%', '72%'],
        center: ['32%', '50%'],
        avoidLabelOverlap: true,
        label: { show: false },
        data: rows.map((r) => ({ name: r.name, value: microToChart(r.value) })),
      },
    ],
  }
})
/** 自选行情没有自选时的兜底：本区间花费前 5 的模型 */
const fallbackModels = computed(() => topModels.value.slice(0, 5).map((r) => r.model_code!).filter(Boolean))

/* ---------------- 弹窗 ---------------- */

const rechargeVisible = ref(false)
function onMoneyChanged() {
  void load()
  void session.refreshWallet()
}

/* ---------------- 加载 ---------------- */

async function load() {
  try {
    ov.value = await getHallOverview({ silent: true })
    loadError.value = ''
  } catch (e) {
    loadError.value = errText(e)
  }
}

onMounted(load)
</script>

<template>
  <div class="st-page ov">
    <PageHeader>
      <template #extra>
        <a-button v-if="session.account?.id" type="outline" @click="showQuotes = true">常用报价</a-button>
      </template>
    </PageHeader>
    <BuyerQuotes v-if="showQuotes && session.account?.id" :key="session.account.id + '-' + launch" :reminder="reminder" @close="closeQuotes" />

    <a-result v-if="loadError && !ov" status="error" title="总览读取失败" :subtitle="loadError">
      <template #extra><a-button type="primary" @click="load">重试</a-button></template>
    </a-result>
    <template v-else>
      <a-alert v-if="loadError" type="error">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <!-- 待办条：调用被拦的红色在前 -->
      <div v-if="dangerTodos.length" class="ov__todos is-danger">
        <icon-close-circle-fill class="ov__todos-icon" />
        <template v-for="(t, i) in dangerTodos" :key="t.type">
          <span v-if="i > 0" class="ov__dot">·</span>
          <a-link class="ov__todo" status="danger" @click="goTodo(t)">{{ todoText(t) }}</a-link>
        </template>
      </div>
      <div v-if="todos.length" class="ov__todos">
        <icon-exclamation-circle-fill class="ov__todos-icon" />
        <template v-for="(t, i) in todos" :key="t.type">
          <span v-if="i > 0" class="ov__dot">·</span>
          <a-link class="ov__todo" @click="goTodo(t)">{{ todoText(t) }}</a-link>
        </template>
      </div>

      <UnavailableQuotes v-if="buy && ov" :account="session.account?.id" @shown="hasAlternatives = $event">
        <a-link v-if="recentUnavailable" @click="goTodo(recentUnavailable)">
          近 24 小时用过的 {{ recentUnavailable.count }} 份已暂停或下架
        </a-link>
      </UnavailableQuotes>

      <section v-if="buy && ov" class="st-card ov__account">
        <OnboardingSteps
          v-if="onboarding"
          :key="ov.user_id"
          :data="onboarding"
          :user-id="ov.user_id"
        />
        <div class="ov__metrics">
          <div class="ov__metric">
            余额
            <strong :class="{ 'is-red': buy.in_arrears }"><Money :value="buy.balance_micros" /></strong>
            <span v-if="lowBalance" class="is-orange">余额偏低</span>
            <a-link v-if="!dangerTodos.some(t => t.type === 'arrears')" @click="rechargeVisible = true">充值</a-link>
            <small v-if="buy.gift_balance_micros > 0">
              现金 <Money :value="buy.cash_balance_micros" /> · 赠送 <Money :value="buy.gift_balance_micros" />（仅限自营）
            </small>
          </div>
          <div class="ov__metric">
            今日调用 <strong>{{ formatNumber(buy.today.req_n) }} 次</strong>
            <small v-if="buy.today.req_n">{{ formatTokensShort(buy.today.total_tokens) }} Token · 成功率 {{ formatPpm(buy.today.success_rate_ppm) }}</small>
          </div>
          <div v-if="month" class="ov__metric">
            {{ monthLabel }}消费 <strong><Money :value="month.cost_micros" /></strong>
            <small v-if="monthLagging">最近调用稍后计入</small>
            <small v-else-if="buy.today.req_n || costChange">
              今日 <Money :value="buy.today.cost_micros" /><template v-if="costChange">，较昨日同时段 {{ costChange }}</template>
            </small>
          </div>
        </div>
        <div v-if="month && (monthSaving || month.seller_n)" class="ov__details">
          <span v-if="monthSaving">
            较官方参考价 <Money :value="month.ref_cost_micros ?? null" />
            <span :class="savingTone">{{ monthSaving.saved >= 0 ? '节省 ' : '' }}{{ savingMoneyText(monthSaving) }} {{ savingPctText(monthSaving) }}</span>
            <a-tooltip :content="SAVING_HELP">
              <icon-question-circle class="ov__help" aria-label="节省金额计算说明" />
            </a-tooltip>
          </span>
          <span v-if="month.seller_n">{{ month.seller_n }} 家卖家 · {{ month.listing_n }} 个挂牌<template v-if="sourceMix"> · {{ sourceMix }}</template></span>
        </div>
      </section>
      <a-skeleton v-else :animation="true"><a-skeleton-line :rows="2" /></a-skeleton>

      <div class="ov__grid st-m-cols-1">
        <TradeFeed @rows="onFeedRows" />
        <WatchQuotes :fallback="fallbackModels" :first-call="firstCall" />
      </div>

      <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
      <div v-else-if="hasHistory" class="ov__grid st-m-cols-1">
        <div class="st-card" :class="{ 'ov__compact': !hasTrend }">
          <div class="ov__section-row">
            <h3 class="st-section-title">消费趋势</h3>
            <a-radio-group v-model="trendDays" type="button" size="small">
              <a-radio :value="7">近 7 天</a-radio>
              <a-radio :value="30">近 30 天</a-radio>
            </a-radio-group>
          </div>
          <a-spin v-if="hasTrend" :loading="trendLoading" class="ov__chart-wrap">
            <v-chart class="ov__chart" :option="trendOption" autoresize />
          </a-spin>
          <span v-else class="ov__note">{{ trendLoading ? '加载中…' : recentlyPaid ? '最近调用稍后计入' : '这段时间暂无消费' }}</span>
        </div>
        <div v-if="hasDistribution" class="st-card">
          <div class="ov__section-row">
            <h3 class="st-section-title">消费分布 <span class="ov__note">近 {{ trendDays }} 天</span></h3>
            <a-radio-group v-if="topSellers.length && topModels.length" v-model="spendBy" type="button" size="small">
              <a-radio value="seller">按卖家</a-radio>
              <a-radio value="model">按模型</a-radio>
            </a-radio-group>
            <span v-else class="ov__note">{{ spendBy === 'seller' ? '按卖家' : '按模型' }}</span>
          </div>
          <a-spin :loading="trendLoading" class="ov__chart-wrap">
            <v-chart class="ov__chart" :option="spendOption" autoresize />
          </a-spin>
        </div>
      </div>
    </template>

    <RechargeModal v-model:visible="rechargeVisible" @paid="onMoneyChanged" />
  </div>
</template>

<style scoped>
.ov__todos {
  display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 10px 16px;
  background: var(--st-warning-light); border: 1px solid #FAECD8; border-radius: var(--st-radius-card); font-size: 13px;
}
.ov__todos-icon { color: var(--st-warning); }
.ov__todos.is-danger { background: var(--st-danger-light); border-color: #FDE2E2; }
.ov__todos.is-danger .ov__todos-icon { color: var(--st-danger); }
.ov__todo { font-size: 13px; }
.ov__dot { color: var(--st-text-4); }
.ov__metrics, .ov__details { display: flex; flex-wrap: wrap; align-items: baseline; gap: 12px 36px; }
.ov__metric { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 8px; color: var(--st-text-2); font-size: 13px; }
.ov__metric strong { color: var(--st-text-1); font-size: 17px; font-weight: 600; font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
.ov__details { margin-top: 10px; gap: 4px 28px; }
.ov__details, .ov__metric small, .ov__note { font-size: 12px; color: var(--st-text-3); }
.ov__section-row .ov__note { font-weight: 400; }
.ov__help { cursor: help; }
.ov__metric .is-red { color: var(--st-danger); }
.is-orange { color: var(--st-tag-orange); }
.is-green { color: var(--st-success); }
.ov__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 16px; align-items: start; }
.ov__grid:empty { display: none; }
.ov__grid > :only-child { grid-column: 1 / -1; }
.ov__section-row { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 12px; margin-bottom: 16px; }
.ov__section-row .st-section-title { margin-bottom: 0; }
.ov__compact { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px 20px; }
.ov__compact .ov__section-row { margin-bottom: 0; }
.ov__chart-wrap { display: block; }
.ov__chart { height: 260px; width: 100%; }
@media (max-width: 1080px) {
  .ov__grid { grid-template-columns: minmax(0, 1fr); }
}
@media (max-width: 767px) {
  .ov__metrics { gap: 10px 24px; }
  .ov__metric:first-child { width: 100%; }
  .ov__metric strong { font-size: 15px; }
  .ov__metric small { flex-basis: 100%; }
}
</style>
