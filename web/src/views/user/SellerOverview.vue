<script setup lang="ts">
/**
 * 卖家概览 / 开通引导（/sell）。
 * 先读 GET /sell/eligibility：未开通卖出（且未冻结）显示开通引导（SellerOverview/OpenGuide.vue）；已开通或已冻结显示卖家概览：
 * 待办与顶栏共用 seller-todos，收入与顶栏共用钱包。概览只提供入口，结算与转入仍在收入页复核。
 */
import { computed, onMounted, ref, watch } from 'vue'
import Term from '@/components/Term.vue'
import { useRoute, useRouter } from 'vue-router'
import { kycTypeNum } from '@/utils/status'
import { resumeSellEntry } from '@/stores/workbench'
import VChart from 'vue-echarts'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  getHallOverview,
  getOverviewListings,
  getSellRevenue,
  type HallOverview,
  type OverviewListing,
  type RevenueItem,
  type RevenueResp,
} from '@/api/console/overview'
import { getQuality, type QualityResp } from '@/api/console/sell-reports'
import { inScope, limited, qualityLink } from './Quality/links'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import { type WalletIncome } from '@/api/console/wallet'
import { useSessionStore } from '@/stores/session'
import { formatMoney, formatNumber, formatPpm, formatTime, formatTokensShort } from '@/utils/format'
import { bjDate, errText, tagValue } from './Wallet/helpers'
import { callQuery } from './Statements/income-daily'
import { chartColors, microToChart } from './Overview/charts'
import OpenGuide from './SellerOverview/OpenGuide.vue'
import EntryChooser from './SellEntry/EntryChooser.vue'
import EntryDropdown from './SellEntry/EntryDropdown.vue'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { sellerTodoText, SELLER_TODO_ACTION } from '@/utils/seller-todo-text'
import { listListings } from '@/api/console/sell-listings'
import { canReverify, showErr } from './AssetDetail/sell-utils'
import { requestRecheck } from './AssetDetail/recheck'
import { isSelfOperated } from '@/utils/self-operated'
import SellFeed from './SellerOverview/SellFeed.vue'
import Opportunities from './SellerOverview/Opportunities.vue'
import PricePosition from './SellerOverview/PricePosition.vue'
import { listedOffers } from './SellerOverview/price-position'

const router = useRouter()
const route = useRoute()
const session = useSessionStore()

/* ---------------- 开通状态 ---------------- */

const elig = ref<SellEligibility | null>(null)
const eligLoading = ref(true)
const eligError = ref('')
async function loadElig() {
  eligLoading.value = true
  try {
    elig.value = await getEligibility({ silent: true })
    eligError.value = ''
  } catch (e) {
    eligError.value = errText(e)
  } finally {
    eligLoading.value = false
  }
}
/** 读不到 eligibility 时按会话判断 */
const opened = computed(() => (elig.value ? elig.value.can_sell || elig.value.frozen : session.sellAccess))
const frozen = computed(() => session.sellFrozen || !!elig.value?.frozen)
function resumeOnboarding() {
  if (route.path !== '/sell' || !elig.value?.can_sell || !session.canSell || frozen.value) return
  const next = resumeSellEntry(route.query)
  if (next) void router.replace(next)
}

/** 开通后与再次访问共用接入选择，保留单接口草稿和分组导入两条路径。 */
async function onGuideChanged() {
  await loadElig()
  await session.refreshAccount()
  resumeOnboarding()
}

/* ---------------- 概览数据 ---------------- */

const ov = ref<HallOverview | null>(null)
const month = ref<RevenueResp | null>(null)
const income = ref<WalletIncome | null>(null)
const loading = ref(false)
const loadError = ref('')
const sell = computed(() => ov.value?.sell ?? null)

const monthStart = () => bjDate(0).slice(0, 8) + '01'

async function loadMain() {
  loading.value = true
  try {
    const [o, m, w] = await Promise.all([
      getHallOverview({ silent: true }),
      getSellRevenue({ from: monthStart(), to: bjDate(0), group_by: 'listing' }, { silent: true }),
      session.fetchWallet().catch(() => null), // 与顶栏同一份余额
    ])
    ov.value = o
    month.value = m
    income.value = w?.income ?? null
    loadError.value = ''
  } catch (e) {
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}

/* ---------------- 挂牌 ---------------- */

interface ListingRow extends OverviewListing {
  month_req: number
  month_gross: number
  tier: string
}
const listings = ref<ListingRow[]>([])
const quality = ref<QualityResp | null>(null)
const listingsLoaded = ref(false)
const listingsLoading = ref(false)
const listingsError = ref('')
// 草稿、已下架的挂牌不出现在表现表，但仍要能从概览回到我的挂牌。
const noListings = computed(() => listingsLoaded.value && !listingsError.value && listings.value.length === 0)
const showChooser = computed(() => !frozen.value && (noListings.value || route.query.entry === 'choose'))
const priceOffers = computed(() => listedOffers(listings.value, quality.value?.items,
  isSelfOperated(session.account) || !!elig.value?.self_operated))
async function loadListings() {
  listingsLoading.value = true
  try {
    const [ls, q] = await Promise.all([getOverviewListings({ silent: true }), getQuality({ silent: true }).catch(() => null)])
    quality.value = q
    const tiers = new Map((q?.items ?? []).map((x) => [x.listing_id, x.quality_tier]))
    listings.value = ls.items.map((l) => ({
      ...l,
      month_req: 0,
      month_gross: 0,
      tier: tiers.get(l.id) ?? (l.route_tier === 'fallback' ? 'fallback' : ''),
    }))
    listingsError.value = ''
    listingsLoaded.value = true
  } catch (e) {
    listingsError.value = errText(e)
  } finally {
    listingsLoading.value = false
  }
}
/** 挂牌表现：合并本月按挂牌的成交；草稿、已下架不列 */
const listingRows = computed(() => {
  const byListing = new Map((month.value?.items ?? []).filter((x) => x.listing).map((x) => [x.listing!.listing_id, x]))
  return listings.value
    .filter((l) => l.status !== 'draft' && l.status !== 'delisted')
    .map((l) => {
      const r = byListing.get(l.id)
      return { ...l, month_req: r?.req_n ?? 0, month_gross: r?.gross_micros ?? 0 }
    })
    .sort((a, b) => b.month_gross - a.month_gross || Number(b.status === 'listed') - Number(a.status === 'listed'))
})
// 尚无请求且全部正常在售时，报价表和「我的挂牌」已覆盖可用信息。
const showPerformance = computed(() => listingRows.value.some(l =>
  l.status !== 'listed' || (l.tier && l.tier !== 'normal') || l.month_req || l.month_gross ||
  l.stats_24h?.requests || l.metrics_24h?.sample_n || l.metrics_24h?.success_rate_ppm != null,
))
const listedCount = computed(() => listings.value.filter((l) => l.status === 'listed').length)
const reviewingCount = computed(() => listings.value.filter((l) => l.status === 'verifying' || l.status === 'pending_review').length)
const pausedCount = computed(() => listings.value.filter((l) => l.status === 'paused').length)
// 按完整的质量报告统计，不受概览只取前 100 条挂牌的限制。
const changedRows = computed(() => quality.value?.items.filter(l => inScope(l, 'changes', 0)) ?? [])
const limitedRows = computed(() => quality.value?.items.filter(limited) ?? [])
const thinRows = computed(() => {
  const q = quality.value
  return q ? q.items.filter(l => inScope(l, 'thin', q.min_samples)) : []
})

const TIER: Record<string, { label: string; cls: string }> = {
  normal: { label: '正常', cls: 'is-ok' },
  degraded: { label: '降权', cls: 'is-warn' },
  fallback: { label: '备用', cls: 'is-bad' },
}
const listingRowClass = (r: ListingRow) => (r.status === 'listed' && r.tier === 'degraded' ? 'so-row--degraded' : '')
function openListing(r: ListingRow) {
  router.push({ path: `/sell/assets/${r.asset_id}`, query: { listing_id: r.id } })
}

/* ---------------- 卖家待办（统一卖家待办接口，草图 6.3） ---------------- */

const sellerTodos = useSellerTodosStore()
interface SellerTodo {
  key: string
  text: string
  action: string
  target: string
  urgent?: boolean
}
/** 需要你处理：后端已按紧急程度排好；每条一个主按钮直接办 */
const todos = computed<SellerTodo[]>(() =>
  (sellerTodos.data?.todos ?? []).map((t) => ({
    key: t.type,
    text: sellerTodoText(t),
    action: SELLER_TODO_ACTION[t.type] ?? '去处理',
    target: t.target,
    urgent: t.level === 'danger' || t.level === 'warn' || (t.days_left !== undefined && t.days_left <= 7),
  })),
)
/** 系统正在帮你处理（无需操作） */
const handling = computed(() =>
  (sellerTodos.data?.handling ?? []).map((h) => ({
    ...h,
    text:
      h.type === 'auto_retest'
        ? `${h.count} 个暂停挂牌已安排自动重测${h.next_at ? '，最早预计 ' + formatTime(h.next_at, 'MM-DD HH:mm') : ''}`
        : `近 7 天 ${h.count} 张对账单检查全部通过，已由系统自动锁定`,
  })),
)
const retesting = ref(false)
async function retestNow(listingId: string | undefined) {
  if (frozen.value) return
  const l = listings.value.find(item => item.id === listingId)
  if (!l || l.status !== 'paused') {
    void router.push('/sell/listings?status=paused')
    return
  }
  retesting.value = true
  const seller = session.account?.id
  const path = route.path
  const active = () => !frozen.value && route.path === path && session.account?.id === seller
  try {
    const result = await listListings({ asset_id: l.asset_id, status: 'paused', model: l.model_code }, { silent: true })
    if (!active()) return
    const item = result.items.find(x => x.id === l.id)
    if (!item || !canReverify(item)) {
      void router.push('/sell/listings?status=paused')
      return
    }
    await requestRecheck(item, () => { void sellerTodos.load(true) }, active)
  } catch (e) {
    if (active()) showErr(e)
  } finally {
    retesting.value = false
  }
}

/* ---------------- 成交趋势 ---------------- */

const trendDays = ref<7 | 30>(7)
const trend = ref<RevenueItem[]>([])
// 日汇总按北京时间逐日补齐，切换区间无需再发请求。
const hasTrade = (d: RevenueItem) => d.req_n > 0 || d.gross_micros !== 0 || !!d.reversal_micros
const recent = computed(() => trend.value.slice(-trendDays.value))
const trendHasData = computed(() => trend.value.some(hasTrade))
const trendLoading = ref(false)
const trendError = ref('')
async function loadTrend() {
  trendLoading.value = true
  trendError.value = ''
  try {
    trend.value = (await getSellRevenue({ from: bjDate(-29), to: bjDate(0), group_by: 'day' }, { silent: true })).items
    if (trendHasData.value && !recent.value.some(hasTrade)) trendDays.value = 30
  } catch (e) {
    trendError.value = errText(e)
  } finally {
    trendLoading.value = false
  }
}
const trendOption = computed(() => {
  const c = chartColors()
  const rows = recent.value
  return {
    textStyle: { fontFamily: c.font },
    color: [c.primary, c.success],
    grid: { left: 56, right: 24, top: 32, bottom: 28 },
    legend: { top: 0, right: 0, textStyle: { color: c.text3 } },
    tooltip: {
      trigger: 'axis' as const,
      formatter: (ps: { dataIndex: number }[]) => {
        const r = rows[ps[0]?.dataIndex ?? 0]
        if (!r) return ''
        return [
          `<b>${r.day}</b>`,
          `成交额：${formatMoney(r.gross_micros)}`,
          `平台服务费：${formatMoney(r.platform_fee_micros)}`,
          `应结：${formatMoney(r.income_micros)}`,
          `请求数：${formatNumber(r.req_n)}`,
          `Token：入 ${formatTokensShort(r.in_tokens)} / 出 ${formatTokensShort(r.out_tokens)}`,
          r.reversal_micros ? `当日冲正：${formatMoney(r.reversal_micros)}` : '',
        ]
          .filter(Boolean)
          .join('<br/>')
      },
    },
    xAxis: { type: 'category' as const, data: rows.map((r) => (r.day ? r.day.slice(5) : '')), axisLabel: { color: c.text3 } },
    yAxis: {
      type: 'value' as const,
      axisLabel: { color: c.text3, formatter: (v: number) => `¥${v}` },
      splitLine: { lineStyle: { color: c.line } },
    },
    series: [
      { name: '成交额', type: 'bar' as const, barMaxWidth: 24, data: rows.map((r) => microToChart(r.gross_micros)) },
      { name: '应结', type: 'line' as const, smooth: true, symbolSize: 6, data: rows.map((r) => microToChart(r.income_micros)) },
    ],
  }
})

/* ---------------- 卡片口径 ---------------- */

const monthSum = computed(() => month.value?.summary ?? null)
const balances = computed(() => sell.value?.balances ?? income.value ?? month.value?.balances ?? null)
const showSummary = computed(() => !noListings.value || frozen.value || trendHasData.value ||
  !!monthSum.value?.req_n || !!balances.value?.pending_micros || !!balances.value?.payable_micros ||
  !!balances.value?.requested_micros || !!balances.value?.debt_micros)
const showFeed = computed(() => priceOffers.value.length > 0 || listingRows.value.length > 0 || trendHasData.value || !!monthSum.value?.req_n)
const monthProbe = computed(() => month.value?.probe_income_micros ?? 0)
const holdDays = computed(() => sell.value?.hold_days ?? income.value?.hold_days ?? elig.value?.hold_days ?? null)
const feeRate = computed(() => month.value?.fee_rate_ppm ?? sell.value?.fee_rate_ppm ?? elig.value?.service_fee_ppm ?? null)
/** 个人卖家且平台未开放个人结算「可用」只给转入余额 */
const individual = computed(() => (kycTypeNum(elig.value?.kyc_type) || session.kycLevel) === 1 && !elig.value?.individual_settlement_enabled)
const showRequest = computed(() => !individual.value && !isSelfOperated(session.account) && !elig.value?.self_operated)
const transferBlocked = computed(() => {
  if (frozen.value) return '卖出能力已冻结，暂不能转入余额'
  const transfer = income.value?.transfer
  if (transfer?.blocked_reason) return transfer.blocked_reason
  return (transfer?.transferable_micros ?? 0) > 0 ? '' : '暂无可转入余额的收入'
})
const changeText = computed(() => {
  const v = sell.value?.gross_change_ppm
  if (v === null || v === undefined) return ''
  const pct = v / 10_000
  return `较昨日同时段 ${pct > 0 ? '+' : ''}${pct.toFixed(0)}%`
})

/* ---------------- 加载 ---------------- */

function loadDashboard() {
  void loadMain()
  void loadListings()
  void sellerTodos.load(true)
  void loadTrend()
}
watch(opened, (v, old) => {
  if (v && !old) loadDashboard()
})
onMounted(async () => {
  // 会话已显示开通（或冻结只读）时，概览数据与开通状态并行读，不再等 eligibility 回来；
  // 会话显示未开通、eligibility 回来后变成已开通的，由上面的 watch(opened) 补读
  if (opened.value) loadDashboard()
  await loadElig()
  // 会话里的 can_sell 可能过期（在别处开通或被冻结）：与 eligibility 不一致时刷新顶栏与守卫用的会话
  if (elig.value && elig.value.can_sell !== session.canSell) await session.refreshAccount()
  resumeOnboarding()
})
</script>

<template>
  <a-result v-if="eligError && !elig && !session.sellAccess" status="error" title="卖出能力状态读取失败" :subtitle="eligError">
    <template #extra><a-button type="primary" @click="loadElig">重试</a-button></template>
  </a-result>

  <OpenGuide v-else-if="!opened" :elig="elig" :loading="eligLoading" @changed="onGuideChanged" />

  <div v-else class="st-page so">
    <PageHeader>
      <template #extra>
        <template v-if="!showSummary">
          <a-link @click="router.push('/sell/statements')">收入明细</a-link>
          <a-link @click="router.push('/sell/listings')">我的挂牌</a-link>
        </template>
        <router-link to="/sell/profile?tab=store">我的店铺</router-link>
        <router-link v-if="showSummary" :to="{ path: '/sell/analytics', query: { days: String(trendDays) } }">经营分析</router-link>
        <EntryDropdown v-if="!showChooser" :disabled="frozen" />
      </template>
    </PageHeader>

    <a-result v-if="loadError && !ov" status="error" title="卖家概览读取失败" :subtitle="loadError">
      <template #extra><a-button type="primary" @click="loadMain">重试</a-button></template>
    </a-result>

    <template v-else>
      <div v-if="showChooser" class="so__first">
        <div class="so__first-title">{{ noListings ? '上架你的第一个接口' : '选择上架方式' }}</div>
        <EntryChooser full />
      </div>

      <!-- 卖家待办 -->
      <div v-if="todos.length" class="st-card so__need">
        <div class="so__need-title">待办事项 <span class="so__muted">{{ todos.length }}</span></div>
        <div v-for="t in todos" :key="t.key" class="so__need-row" :class="{ 'is-urgent': t.urgent }">
          <span class="so__need-text"><span class="so__need-mark">{{ t.urgent ? '⚠' : '•' }}</span>{{ t.text }}</span>
          <a-button size="mini" :type="t.urgent ? 'primary' : 'outline'" @click="router.push(t.target)">{{ t.action }}</a-button>
        </div>
      </div>
      <div v-if="handling.length" class="st-card so__need so__handling">
        <div class="so__need-title">系统处理中</div>
        <div v-for="h in handling" :key="h.type" class="so__need-row">
          <span class="so__need-text"><span class="so__need-mark">{{ h.type === 'auto_retest' ? '↻' : '✔' }}</span>{{ h.text }}</span>
          <a-button v-if="h.type === 'auto_retest'" size="mini" :disabled="frozen" :loading="retesting" @click="retestNow(h.listing_id)">{{ h.listing_id ? '立即重测' : '查看进度' }}</a-button>
        </div>
      </div>

      <a-spin v-if="showSummary" :loading="loading && !ov" class="so__block">
        <div class="so__cards st-m-cols-1">
          <div class="st-stat-card so-card">
            <div class="so-card__head">
              <span class="st-stat-card__label">本月成交额</span>
              <a-link v-if="month" class="so__mini-link" @click="router.push({ path: '/sell/quality', query: callQuery(month) })">成交明细</a-link>
            </div>
            <div class="st-stat-card__value"><Money :value="monthSum?.gross_micros ?? null" /></div>
            <div class="st-stat-card__foot">今日 <Money :value="sell?.today.gross_micros ?? null" /><template v-if="changeText"> · {{ changeText }}</template></div>
            <div class="st-stat-card__foot">
              <Term k="应结金额">应结（未计冲正）</Term> <Money :value="monthSum?.income_micros ?? null" /> ·
              <Term k="平台服务费">服务费</Term> <Money :value="monthSum?.platform_fee_micros ?? null" />（{{ formatPpm(feeRate) }}）
            </div>
            <div v-if="monthProbe > 0" class="st-stat-card__foot">其中<Term k="验真补偿" /> <Money :value="monthProbe" /></div>
          </div>

          <div class="st-stat-card so-card--income">
            <div class="so-card">
              <div class="so-card__head"><span class="st-stat-card__label"><Term k="待结算" /></span></div>
              <div class="st-stat-card__value"><Money :value="balances?.pending_micros ?? null" /></div>
              <div class="st-stat-card__foot"><Term k="观察期" /> {{ holdDays ?? '—' }} 天</div>
              <div v-if="balances?.probe_pending_micros" class="st-stat-card__foot">其中<Term k="验真补偿" /> <Money :value="balances.probe_pending_micros" /></div>
            </div>
            <div class="so-card">
              <div class="so-card__head">
                <span class="st-stat-card__label"><Term k="可用">可用收入</Term></span>
                <a-link class="so__mini-link" @click="router.push('/sell/statements')">收入明细</a-link>
              </div>
              <div class="st-stat-card__value"><Money :value="balances?.payable_micros ?? null" /></div>
              <div v-if="(balances?.payable_micros ?? 0) > 0" class="so__actions">
                <a-tooltip :content="transferBlocked" :disabled="!transferBlocked">
                  <span><a-button type="text" size="mini" :disabled="!!transferBlocked" @click="router.push({ path: '/sell/statements', query: { action: 'transfer' } })">转入余额</a-button></span>
                </a-tooltip>
                <a-tooltip v-if="showRequest" content="卖出能力已冻结，暂不能申请结算" :disabled="!frozen">
                  <span><a-button type="text" size="mini" :disabled="frozen" @click="router.push({ path: '/sell/statements', query: { tab: 'payouts', action: 'request' } })">申请结算</a-button></span>
                </a-tooltip>
              </div>
            </div>
          </div>

          <div class="st-stat-card so-card">
            <div class="so-card__head">
              <span class="st-stat-card__label">在售<Term k="挂牌" /></span>
              <a-link class="so__mini-link" @click="router.push('/sell/listings')">我的挂牌</a-link>
            </div>
            <div class="st-stat-card__value">
              {{ formatNumber(listingsLoaded ? listedCount : (elig?.listed_count ?? null)) }}
              <span class="so__limit">/ 上限 {{ elig?.listing_limit ?? '—' }}</span>
            </div>
            <div v-if="reviewingCount || pausedCount" class="st-stat-card__foot">
              <a-link v-if="reviewingCount" class="so__mini-link" @click="router.push('/sell/listings?tab=reviewing')">审核中 {{ reviewingCount }}</a-link>
              <template v-if="reviewingCount && pausedCount"> · </template>
              <a-link v-if="pausedCount" class="so__mini-link" @click="router.push('/sell/listings?status=paused')">已暂停 {{ pausedCount }}</a-link>
            </div>
            <div class="st-stat-card__foot">
              <template v-if="monthSum?.success_rate_ppm != null">本月<Term k="成功率" /> {{ formatPpm(monthSum.success_rate_ppm) }} · </template>
              <template v-if="changedRows.length">
                <router-link :class="{ so__warn: changedRows.some(l => l.recent?.status === 'attention') }"
                  :to="qualityLink(changedRows.length === 1 ? changedRows[0].listing_id : undefined, 'changes')">{{ changedRows.length }} 个挂牌近期波动</router-link> ·
              </template>
              <template v-if="limitedRows.length">
                <router-link class="so__warn" :to="qualityLink(limitedRows.length === 1 ? limitedRows[0].listing_id : undefined, 'limited')">{{ limitedRows.length }} 个挂牌降权或备用</router-link> ·
              </template>
              <template v-else-if="!changedRows.length && thinRows.length">
                <router-link :to="qualityLink(thinRows.length === 1 ? thinRows[0].listing_id : undefined, 'thin')">{{ thinRows.length }} 个挂牌 24h 样本不足</router-link> ·
              </template>
              <a-link class="so__mini-link" @click="router.push('/sell/quality')">质量报告</a-link>
            </div>
          </div>
        </div>
      </a-spin>

      <Opportunities :account="session.account?.id" :frozen="frozen" />

      <div v-if="showFeed" class="so__grid st-m-cols-1">
        <SellFeed />
        <PricePosition v-if="priceOffers.length" :offers="priceOffers" :fee-rate="feeRate" :frozen="frozen" />
      </div>

      <!-- 成交趋势 -->
      <div v-if="trendHasData || trendError" class="st-card">
        <div class="so__section-row">
          <h3 class="st-section-title">成交趋势</h3>
          <a-radio-group v-model="trendDays" type="button" size="small">
            <a-radio :value="7">近7天</a-radio>
            <a-radio :value="30">近30天</a-radio>
          </a-radio-group>
        </div>
        <a-spin :loading="trendLoading" class="so__chart-wrap">
          <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
          <EmptyState v-else-if="!recent.some(hasTrade) && !trendLoading" compact :title="'近 ' + trendDays + ' 天暂无成交'" />
          <v-chart v-else class="so__chart" :option="trendOption" autoresize />
        </a-spin>
      </div>

      <!-- 挂牌表现（本月） -->
      <div v-if="listingsError || showPerformance" class="st-card">
        <div class="so__section-row">
          <h3 class="st-section-title">挂牌表现 <span class="so__sub">本月</span></h3>
          <a-link @click="router.push('/sell/disputes')">收到的争议</a-link>
        </div>
        <a-alert v-if="listingsError" type="error">{{ listingsError }} <a-link @click="loadListings">重试</a-link></a-alert>
        <a-table
          v-else
          :data="listingRows"
          :loading="listingsLoading"
          :pagination="listingRows.length > 10 ? { pageSize: 10 } : false"
          row-key="id"
          size="small"
          class="so__table--click"
          :row-class="listingRowClass"
          :scroll="{ x: 1020 }"
          @row-click="(r) => openListing(r as ListingRow)"
        >
          <template #columns>
            <a-table-column title="模型" :width="150" :ellipsis="true" :tooltip="true">
              <template #cell="{ record }">
                {{ record.model_code }}
                <div v-if="record.short_code" class="so__muted st-num">
                  <router-link v-if="['listed', 'paused', 'delisted'].includes(record.status)" @click.stop
                    :to="{ path: '/sell/analytics', query: { days: String(trendDays), listing: record.id, model: record.model_code } }">
                    @{{ record.short_code }} · 分析
                  </router-link>
                  <template v-else>短码 {{ record.short_code }}</template>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="资产" data-index="asset_name" :width="144" :ellipsis="true" :tooltip="true" />
            <a-table-column title="状态" :width="130">
              <template #cell="{ record }">
                <StatusTag kind="listing" :value="tagValue('listing', record.status)" :pause-reason="record.pause_reason" />
              </template>
            </a-table-column>
            <a-table-column title="输入 / 输出价" align="right" :width="160">
              <template #cell="{ record }">
                <span v-if="record.price" class="st-num">
                  <UnitPrice :value="record.price.price_in_micros_per_m" bare /> / <UnitPrice :value="record.price.price_out_micros_per_m" bare />
                </span>
                <span v-else>—</span>
              </template>
            </a-table-column>
            <a-table-column title="本月请求" align="right" :width="100">
              <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.month_req) }}</span></template>
            </a-table-column>
            <a-table-column title="本月成交额" align="right" :width="120">
              <template #cell="{ record }"><Money :value="record.month_gross" /></template>
            </a-table-column>
            <a-table-column title="24h 成功率" align="right" :width="116">
              <template #cell="{ record }"><span class="st-num">{{ formatPpm(record.metrics_24h?.success_rate_ppm ?? null) }}</span></template>
            </a-table-column>
            <a-table-column title="流量档位" :width="100">
              <template #cell="{ record }">
                <router-link :to="qualityLink(record.id)" @click.stop>
                  <span v-if="record.status === 'listed' && TIER[record.tier]" class="so__tier" :class="TIER[record.tier].cls">{{ TIER[record.tier].label }} ›</span>
                  <span v-else>质量详情 ›</span>
                </router-link>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </div>
    </template>
  </div>
</template>

<style scoped>
.so__need { padding: 12px 16px; }
.so__need-title { font-weight: 600; margin-bottom: 6px; }
.so__muted { color: var(--st-text-3); font-weight: normal; font-size: 12px; }
.so__need-row { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 6px 0; border-bottom: 1px dashed var(--st-table-line); font-size: 13px; }
.so__need-row:last-child { border-bottom: none; }
.so__need-row.is-urgent .so__need-text { color: var(--st-danger); }
.so__need-mark { display: inline-block; width: 18px; }
.so__handling { background: var(--st-bg-page); }
.so__block { display: block; }
.so__cards { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.3fr) minmax(0, 1fr); gap: 16px; }
.so-card { min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.so-card__head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; min-height: 20px; gap: 4px; }
.so-card--income { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.2fr); gap: 16px; }
.so-card--income > :last-child { border-left: 1px solid var(--st-table-line); padding-left: 16px; }
.so-card .st-stat-card__value { margin: 4px 0; overflow-wrap: anywhere; }
.so-card .st-stat-card__foot { font-size: 12px; line-height: 20px; }
.so__actions { display: flex; flex-wrap: wrap; gap: 4px 12px; }
.so__actions .arco-btn { height: 20px; padding: 0; }
.so__limit { font-size: 13px; color: var(--st-text-3); }
.so__warn { color: var(--st-warning); }
.so__mini-link { font-size: 12px; padding: 0; }
@media (min-width: 768px) and (max-width: 1100px) {
  .so__cards { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .so-card--income { grid-column: 1 / -1; grid-row: 2; }
}
.so__section-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.so__section-row .st-section-title { margin-bottom: 18px; }
.so__section-row > .arco-link, .so__section-row > .arco-radio-group, .so__section-row > .arco-space { margin-bottom: 18px; }
.so__sub { font-size: 12px; font-weight: 400; color: var(--st-text-3); margin-left: 6px; }
.so__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 16px; }
.so__grid:empty { display: none; }
.so__grid > :only-child { grid-column: 1 / -1; }
.so__chart-wrap { display: block; }
.so__chart { height: 260px; width: 100%; }
.so__table--click :deep(.arco-table-tr) { cursor: pointer; }
.so__tier::before { content: ''; display: inline-block; width: 6px; height: 6px; border-radius: 50%; margin-right: 6px; vertical-align: middle; background: currentColor; }
.so__tier.is-ok { color: var(--st-success); }
.so__tier.is-warn { color: var(--st-warning); }
.so__tier.is-bad { color: var(--st-danger); }
:deep(.so-row--degraded) td:first-child { box-shadow: inset 3px 0 0 var(--st-warning); }
.so__first { display: flex; flex-direction: column; gap: 12px; }
.so__first-title { font-size: 16px; font-weight: 600; color: var(--st-text-1); }
</style>
