<script setup lang="ts">
/**
 * 卖家概览 / 开通引导（/sell）。
 * 先读 GET /sell/eligibility：未开通卖出（且未冻结）显示开通引导（SellerOverview/OpenGuide.vue）；已开通或已冻结显示卖家概览：
 * 卖家待办 → 3 张卡：本月成交额（副行今日与环比、本月应结金额与平台服务费、验真补偿）、
 *   卖出收入（Statements/MoneyPath 紧凑版：待结算 / 可用 + 转入余额、申请结算）、在售（挂牌数、审核中、暂停、本月成功率、降权数）
 *   → 卖出回报（SellerOverview/SellFeed，10 秒刷新）+ 我的价格在市场里的位置（SellerOverview/PricePosition）
 *   → 成交趋势（成交额柱 + 应结线，近 7 / 30 天）→ 挂牌表现表（本月）。
 *   原 5 张卡（本月成交额、本月应结、待结算、在售挂牌、本月成功率）和「卖出收入」小卡的数字都还在，只是合进这 3 张卡。
 * 接口（以后端为准）：GET /hall/overview（sell 部分与卖出类 todos）、/sell/revenue（本月 group_by=listing 的 summary 与逐挂牌、
 * 趋势 group_by=day）、/sell/listings、/sell/quality（质量档位）、/sell/disputes?status=seller_reply（待回应）、/wallet（卖出收入）。
 * 卖出能力冻结：布局顶部有红色横幅，本页只读。
 * 验真补偿（验真、抽检调用按挂牌价结给卖家、平台承担）和成交收入都进「待结算」、也计入成交额与应结：
 * 待结算读 balances.probe_pending_micros、本月读 revenue 的 probe_income_micros，单独列出「其中验真补偿」。
 * 卖家待办：全部来自卖家统一待办 GET /sell/todos（stores/seller-todos，与顶栏「待办 N」、横幅共用），
 * 不再由前端分 4～6 次请求拼。「需要你处理」每条一个主按钮直接办；「系统正在帮你处理」列出不用管的（自动重测、对账单自动锁定）。
 */
import { computed, onMounted, ref, watch } from 'vue'
import Term from '@/components/Term.vue'
import { useRouter } from 'vue-router'
import VChart from 'vue-echarts'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  getHallOverview,
  getOverviewListings,
  getOverviewQuality,
  getSellRevenue,
  type HallOverview,
  type OverviewListing,
  type RevenueItem,
  type RevenueResp,
} from '@/api/console/overview'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import { type WalletIncome } from '@/api/console/wallet'
import { useSessionStore } from '@/stores/session'
import { formatMoney, formatNumber, formatPpm, formatTokensShort } from '@/utils/format'
import { bjDate, errText, tagValue } from './Wallet/helpers'
import { chartColors, microToChart } from './Overview/charts'
import OpenGuide from './SellerOverview/OpenGuide.vue'
import EntryChooser from './SellEntry/EntryChooser.vue'
import EntryDropdown from './SellEntry/EntryDropdown.vue'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { sellerTodoText, SELLER_TODO_ACTION } from '@/utils/seller-todo-text'
import { requestReverify } from '@/api/console/sell-listings'
import { Message } from '@arco-design/web-vue'
import { formatTime } from '@/utils/format'
import MoneyPath from './Statements/MoneyPath.vue'
import { isSelfOperated } from '@/utils/self-operated'
import SellFeed from './SellerOverview/SellFeed.vue'
import PricePosition from './SellerOverview/PricePosition.vue'

const router = useRouter()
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

/** 开通引导里实名提交、签协议后：重读开通状态与会话；刚开通的进上架资产第 1 步 */
async function onGuideChanged() {
  const before = opened.value
  await loadElig()
  await session.refreshAccount()
  if (!before && elig.value?.can_sell) router.push('/sell/new')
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
/** 一个挂牌都没有（含草稿、审核中）时，页首放「上架你的第一个接口」，不让新卖家先看一排 ¥0.00 */
const listingsLoaded = ref(false)
const noListings = computed(() => listingsLoaded.value && !listingsError.value && listings.value.length === 0)
const listingsLoading = ref(false)
const listingsError = ref('')
async function loadListings() {
  listingsLoading.value = true
  try {
    const [ls, q] = await Promise.all([getOverviewListings({ silent: true }), getOverviewQuality({ silent: true }).catch(() => ({ items: [] }))])
    const tiers = new Map((q.items ?? []).map((x) => [x.listing_id, x.quality_tier]))
    listings.value = ls.items.map((l) => ({
      ...l,
      month_req: 0,
      month_gross: 0,
      tier: tiers.get(l.id) ?? (l.route_tier === 'fallback' ? 'fallback' : 'normal'),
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
    .sort((a, b) => b.month_gross - a.month_gross || (a.status === 'listed' ? -1 : 1))
})
const listedCount = computed(() => listings.value.filter((l) => l.status === 'listed').length)
const reviewingCount = computed(() => listings.value.filter((l) => l.status === 'verifying' || l.status === 'pending_review').length)
const pausedCount = computed(() => listings.value.filter((l) => l.status === 'paused').length)
const degradedCount = computed(() => listings.value.filter((l) => l.status === 'listed' && l.tier !== 'normal').length)

const TIER: Record<string, { label: string; cls: string }> = {
  normal: { label: '正常', cls: 'is-ok' },
  degraded: { label: '降权', cls: 'is-warn' },
  fallback: { label: '备用', cls: 'is-bad' },
}
const listingRowClass = (r: ListingRow) => (r.status === 'listed' && r.tier === 'degraded' ? 'so-row--degraded' : '')
function openListing(r: ListingRow) {
  router.push(`/sell/assets/${r.asset_id}`)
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
const todos = computed<SellerTodo[]>(() => {
  const out: SellerTodo[] = (sellerTodos.data?.todos ?? []).map((t) => ({
      key: t.type,
      text: sellerTodoText(t),
      action: SELLER_TODO_ACTION[t.type] ?? '去处理',
      target: t.target,
      urgent: t.level === 'danger' || t.level === 'warn' || (t.days_left !== undefined && t.days_left <= 7),
    }))
  if (reviewingCount.value) out.push({ key: 'reviewing', text: `${reviewingCount.value} 个挂牌验真或审核中`, action: '查看', target: '/sell/listings' })
  return out
})
/** 系统正在帮你处理（无需操作） */
const handling = computed(() =>
  (sellerTodos.data?.handling ?? []).map((h) => ({
    ...h,
    text:
      h.type === 'auto_retest'
        ? `${h.count} 个挂牌因连接失败或长期无调用已暂停，将于 ${h.next_at ? formatTime(h.next_at, 'MM-DD HH:mm') : '稍后'} 自动重测，通过后自动恢复`
        : `近 7 天 ${h.count} 张对账单检查全部通过，已由系统自动锁定`,
  })),
)
const retesting = ref(false)
async function retestNow(listingId: string | undefined) {
  if (!listingId) {
    router.push('/sell/listings?status=paused')
    return
  }
  retesting.value = true
  try {
    await requestReverify(listingId, {}, { silent: true })
    Message.success('已申请重新验真，结果出来后会通知你')
    void sellerTodos.load(true)
  } catch (e) {
    Message.error(errText(e))
  } finally {
    retesting.value = false
  }
}

/* ---------------- 成交趋势 ---------------- */

const trendDays = ref<7 | 30>(7)
const trend = ref<RevenueItem[]>([])
const trendLoading = ref(false)
const trendError = ref('')
async function loadTrend() {
  trendLoading.value = true
  trendError.value = ''
  try {
    trend.value = (await getSellRevenue({ from: bjDate(-(trendDays.value - 1)), to: bjDate(0), group_by: 'day' }, { silent: true })).items
  } catch (e) {
    trendError.value = errText(e)
  } finally {
    trendLoading.value = false
  }
}
watch(trendDays, () => void loadTrend())
const trendHasData = computed(() => trend.value.some((d) => d.req_n > 0 || d.gross_micros !== 0))
const trendOption = computed(() => {
  const c = chartColors()
  const rows = trend.value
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
/** 本月成交额、应结里的验真补偿（待结算里的验真补偿在 MoneyPath 里显示） */
const monthProbe = computed(() => month.value?.probe_income_micros ?? 0)
const holdDays = computed(() => sell.value?.hold_days ?? income.value?.hold_days ?? elig.value?.hold_days ?? null)
const feeRate = computed(() => month.value?.fee_rate_ppm ?? sell.value?.fee_rate_ppm ?? elig.value?.service_fee_ppm ?? null)
/** 个人卖家且平台未开放个人结算「可用」只给转入余额 */
const individual = computed(() => session.kycLevel === 1 && !elig.value?.individual_settlement_enabled)
const transferBlocked = computed(() => (session.sellFrozen ? '卖出能力已冻结，暂不能转入余额' : income.value?.transfer?.blocked_reason || ''))
const changeText = computed(() => {
  const v = sell.value?.gross_change_ppm
  if (v === null || v === undefined) return ''
  const pct = v / 10_000
  return `较昨日同时段 ${pct > 0 ? '+' : ''}${pct.toFixed(0)}%`
})
const transferable = computed(() => {
  const t = income.value?.transfer
  return t && !t.blocked_reason ? t.transferable_micros : 0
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
  if (elig.value && elig.value.can_sell !== session.canSell) void session.refreshAccount()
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
        <!-- 「上架 ▾」二选一（上架单个接口 / 导入上游平台） -->
        <EntryDropdown :disabled="session.sellFrozen" />
      </template>
    </PageHeader>

    <a-result v-if="loadError && !ov" status="error" title="卖家概览读取失败" :subtitle="loadError">
      <template #extra><a-button type="primary" @click="loadMain">重试</a-button></template>
    </a-result>

    <template v-else>
      <!-- 新卖家：还没有任何挂牌时先引导上架 -->
      <div v-if="noListings && !session.sellFrozen" class="st-card so__first">
        <div class="so__first-title">上架你的第一个接口</div>
        <p class="so__muted">按你的上游类型选一种方式。提交后自动验真，通过即上架，结果会通过站内信通知你。</p>
        <EntryChooser full />
      </div>

      <!-- 卖家待办（草图 6.3） -->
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
          <a-button v-if="h.type === 'auto_retest'" size="mini" :loading="retesting" @click="retestNow(h.listing_id)">立即重测</a-button>
        </div>
      </div>

      <!-- 3 张卡 -->
      <a-spin :loading="loading && !ov" class="so__block">
        <div class="so__cards st-m-cols-1">
          <div class="st-stat-card so-card">
            <div class="st-stat-card__label">本月成交额</div>
            <div class="st-stat-card__value"><Money :value="monthSum?.gross_micros ?? null" /></div>
            <div class="st-stat-card__foot">今日 <Money :value="sell?.today.gross_micros ?? null" /><template v-if="changeText">，{{ changeText }}</template></div>
            <div class="st-stat-card__foot">
              本月<Term k="应结金额" /> <Money :value="monthSum?.income_micros ?? null" />（已扣<Term k="平台服务费" /> <Money :value="monthSum?.platform_fee_micros ?? null" /> · {{ formatPpm(feeRate) }}）
            </div>
            <div v-if="monthProbe > 0" class="st-stat-card__foot so__probe">其中<Term k="验真补偿" /> <Money :value="monthProbe" /></div>
          </div>
          <div class="st-stat-card so-card so-card--money">
            <div class="so-card__head">
              <span class="st-stat-card__label">卖出收入</span>
              <a-link class="so__mini-link" @click="router.push('/sell/statements')">收入明细 &gt;</a-link>
            </div>
            <MoneyPath
              compact
              :self-operated="isSelfOperated(session.account)"
              :balances="sell?.balances ?? null"
              :hold-days="holdDays"
              :individual="individual"
              :transfer-blocked="transferBlocked || (transferable <= 0 ? '暂无可转入余额的收入' : '')"
              :request-blocked="session.sellFrozen ? '卖出能力已冻结，暂不能申请结算' : ''"
              @transfer="router.push({ path: '/sell/statements', query: { action: 'transfer' } })"
              @request="router.push({ path: '/sell/statements', query: { tab: 'payouts', action: 'request' } })"
            />
          </div>
          <div class="st-stat-card so-card">
            <div class="st-stat-card__label">在售</div>
            <div class="st-stat-card__value">
              {{ formatNumber(listings.length ? listedCount : (elig?.listed_count ?? null)) }}<small class="so__unit"> 个<Term k="挂牌" /></small>
              <span class="so__limit">/ 上限 {{ elig?.listing_limit ?? '—' }}</span>
            </div>
            <div class="st-stat-card__foot">审核中 {{ reviewingCount }} · 已暂停 {{ pausedCount }}</div>
            <div class="st-stat-card__foot">
              本月<Term k="成功率" /> {{ formatPpm(monthSum?.success_rate_ppm ?? null) }}
              <template v-if="degradedCount"> · <span class="so__warn">{{ degradedCount }} 个挂牌降权或备用</span></template>
              · <a-link class="so__mini-link" @click="router.push('/sell/quality')">质量报告</a-link>
            </div>
          </div>
        </div>
      </a-spin>

      <!-- 卖出回报 + 价格位置 -->
      <div class="so__grid st-m-cols-1">
        <SellFeed />
        <PricePosition :listings="listings" />
      </div>

      <!-- 成交趋势 -->
      <div class="st-card">
        <div class="so__section-row">
          <h3 class="st-section-title">成交趋势</h3>
          <a-radio-group v-model="trendDays" type="button" size="small">
            <a-radio :value="7">近7天</a-radio>
            <a-radio :value="30">近30天</a-radio>
          </a-radio-group>
        </div>
        <a-spin :loading="trendLoading" class="so__chart-wrap">
          <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
          <EmptyState v-else-if="!trendHasData && !trendLoading" compact title="暂无成交" description="买家调用产生的成交额将在此显示" />
          <v-chart v-else class="so__chart" :option="trendOption" autoresize />
        </a-spin>
      </div>

      <!-- 挂牌表现（本月） -->
      <div class="st-card">
        <div class="so__section-row">
          <h3 class="st-section-title">挂牌表现 <span class="so__sub">本月</span></h3>
          <a-space :size="16">
            <a-link @click="router.push('/sell/disputes')">收到的争议</a-link>
            <a-link @click="router.push('/sell/listings')">我的挂牌 &gt;</a-link>
          </a-space>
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
          :scroll="{ x: 1060 }"
          @row-click="(r) => openListing(r as ListingRow)"
        >
          <template #columns>
            <a-table-column title="模型" :width="150" :ellipsis="true" :tooltip="true">
              <template #cell="{ record }">{{ record.model_code }}</template>
            </a-table-column>
            <a-table-column title="资产" data-index="asset_name" :width="144" :ellipsis="true" :tooltip="true" />
            <a-table-column title="短码" :width="90">
              <template #cell="{ record }"><span class="st-num">{{ record.short_code || '—' }}</span></template>
            </a-table-column>
            <a-table-column title="状态" :width="150">
              <template #cell="{ record }">
                <StatusTag kind="listing" :value="tagValue('listing', record.status)" :pause-reason="record.pause_reason" />
              </template>
            </a-table-column>
            <a-table-column title="输入 / 输出价" align="right" :width="140">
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
            <a-table-column title="近 1 小时" :width="100">
              <template #cell="{ record }">
                <a-tooltip v-if="record.status === 'listed' && record.tier === 'degraded'" content="近 1 小时成功率低于阈值，流量权重已下调；恢复后自动回升">
                  <span class="so__tier" :class="TIER[record.tier]?.cls">{{ TIER[record.tier]?.label }}</span>
                </a-tooltip>
                <span v-else-if="record.status === 'listed'" class="so__tier" :class="TIER[record.tier]?.cls">{{ TIER[record.tier]?.label ?? '—' }}</span>
                <span v-else>—</span>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState compact title="暂无挂牌" :description="noListings && !session.sellFrozen ? '上架后将在此显示，上架入口见页面顶部' : '按上游的类型选一种上架方式，上架后将在此显示'">
              <EntryChooser v-if="!(noListings && !session.sellFrozen)" :disabled="session.sellFrozen" />
            </EmptyState>
          </template>
        </a-table>
      </div>
    </template>
  </div>
</template>

<style scoped>
.so__need { margin-bottom: 12px; padding: 12px 16px; }
.so__need-title { font-weight: 600; margin-bottom: 6px; }
.so__muted { color: var(--st-text-3); font-weight: normal; font-size: 12px; }
.so__need-row { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 6px 0; border-bottom: 1px dashed var(--st-table-line); font-size: 13px; }
.so__need-row:last-child { border-bottom: none; }
.so__need-row.is-urgent .so__need-text { color: var(--st-danger); }
.so__need-mark { display: inline-block; width: 18px; }
.so__handling { background: var(--st-bg-page); }
.so__todos {
  display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 10px 16px;
  background: var(--st-warning-light); border: 1px solid #FAECD8; border-radius: var(--st-radius-card); font-size: 13px;
}
.so__todos-icon { color: var(--st-warning); }
.so__todos-label { color: var(--st-text-2); margin-right: 4px; }
.so__todo { font-size: 13px; }
.so__dot { color: var(--st-text-4); }
.so__block { display: block; }
.so__cards { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 2fr) minmax(0, 1fr); gap: 16px; }
@media (max-width: 1100px) {
  .so__cards { grid-template-columns: minmax(0, 1fr); }
}
.so__ellipsis { display: block; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.so__probe { margin-top: 2px; color: var(--st-text-2); }
/* 有「其中验真补偿」时卡片多一行：高度随内容（同一行卡片由 grid 拉齐） */
.so__cards .st-stat-card { height: auto; min-height: 104px; }
.so__limit { font-size: 13px; color: var(--st-text-3); margin-left: 6px; }
.so__unit { font-size: 13px; color: var(--st-text-3); font-family: var(--st-font); }
.so__warn { color: var(--st-warning); }
.so-card { display: flex; flex-direction: column; gap: 2px; }
.so-card__head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 6px; }
.so__mini-link { font-size: 11px; padding: 0; }
.so__section-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.so__section-row .st-section-title { margin-bottom: 18px; }
.so__section-row > .arco-link, .so__section-row > .arco-radio-group, .so__section-row > .arco-space { margin-bottom: 18px; }
.so__sub { font-size: 12px; font-weight: 400; color: var(--st-text-3); margin-left: 6px; }
.so__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 16px; }
.so__chart-wrap { display: block; }
.so__chart { height: 260px; width: 100%; }
.so__table--click :deep(.arco-table-tr) { cursor: pointer; }
.so__tier::before { content: ''; display: inline-block; width: 6px; height: 6px; border-radius: 50%; margin-right: 6px; vertical-align: middle; background: currentColor; }
.so__tier.is-ok { color: var(--st-success); }
.so__tier.is-warn { color: var(--st-warning); }
.so__tier.is-bad { color: var(--st-danger); }
:deep(.so-row--degraded) td:first-child { box-shadow: inset 3px 0 0 var(--st-warning); }
.so__first { padding: 20px 24px; display: flex; flex-direction: column; gap: 10px; border: 1px solid var(--st-primary-light); }
.so__first-title { font-size: 16px; font-weight: 600; color: var(--st-text-1); }
</style>
