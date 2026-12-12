<script setup lang="ts">
/**
 * 总览（买家端）：只放买入数据——卖出数据在卖家中心的卖家概览。
 * 快速开始卡片（取代原三步开始调用；建过 Key 且调通过自动隐藏）→ 买入待办条
 * → 4 张卡（余额、本月成交、本月省下、供货来源）→ 成交回报（10 秒刷新）+ 自选行情 → 消费趋势（实付 / 官方参考成本）+ 花费去向（按卖家 / 按模型）。
 * 展示费用节省、供应方和市场动态。
 *   原「今日请求数」「今日 Token」卡并进成交回报标题右侧一行；原「最近调用」表换成成交回报；原「模型消费 TOP 5」加按卖家切换。
 * 接口见 api/console/overview.ts（hall/overview 只用 buy 与买入类 todos）；复用钱包充值弹窗（views/user/Wallet/）。
 * 用词：不说「交易大厅」「买入调用」，改「去挑模型」「还没有调用」；最近调用的「卖家」列照居间规则保留（3.1）。
 * 买家端不显示卖出数据、不弹开通卖出提示：充值弹窗不传可转入的卖出收入。
 */
import { computed, onMounted, ref, watch } from 'vue'
import Term from '@/components/Term.vue'
import { useRouter } from 'vue-router'
import VChart from 'vue-echarts'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { getBuyUsage, getHallOverview, type HallOverview, type OverviewTodo, type UsageItem } from '@/api/console/overview'
import { useSessionStore } from '@/stores/session'
import { formatMoney, formatNumber, formatPpm, formatTokens, formatTokensShort } from '@/utils/format'
import RechargeModal from './Wallet/RechargeModal.vue'
import OnboardingSteps from './Overview/OnboardingSteps.vue'
import TradeFeed from './Overview/TradeFeed.vue'
import WatchQuotes from './Overview/WatchQuotes.vue'
import { SAVING_HELP, savingMoneyText, savingOf, savingPctText } from './Overview/trade'
import { bjDate, errText } from './Wallet/helpers'
import { BUY_TODO_TYPES, chartColors, microToChart } from './Overview/charts'

const router = useRouter()
const session = useSessionStore()

const ov = ref<HallOverview | null>(null)
const loading = ref(true)
const loadError = ref('')

const buy = computed(() => ov.value?.buy ?? null)

/* ---------------- 待办条（只放买入类，卖出类在卖家概览） ---------------- */

/** 调用已被拦的（level=danger：欠款、退款等待期）单独一条红色放最前 */
const todos = computed(() => (ov.value?.todos ?? []).filter((t) => BUY_TODO_TYPES.has(t.type) && t.level !== 'danger'))
const dangerTodos = computed(() => (ov.value?.todos ?? []).filter((t) => BUY_TODO_TYPES.has(t.type) && t.level === 'danger'))

function todoText(t: OverviewTodo): string {
  switch (t.type) {
    case 'low_balance':
      return '余额不足，请充值'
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
  if (t.type === 'low_balance' || t.type === 'arrears') {
    rechargeVisible.value = true
    return
  }
  router.push(t.target)
}

/* ---------------- 卡片 ---------------- */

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
  if (total <= 0) return '本月暂无成交'
  const parts: [string, number][] = [['官方直连', s.official], ['中转', s.relay], ['自营', s.self]]
  return parts
    .filter(([, v]) => v > 0)
    .map(([k, v]) => `${k} ${Math.round((v / total) * 100)}%`)
    .join(' · ')
})
const balanceTone = computed(() => (buy.value?.in_arrears ? 'is-red' : buy.value?.low_balance ? 'is-orange' : ''))

/* ---------------- 消费趋势与 TOP 5 ---------------- */

const trendDays = ref<7 | 30>(7)
const buyDays = ref<UsageItem[]>([])
const topModels = ref<UsageItem[]>([])
const topSellers = ref<UsageItem[]>([])
/** 花费去向：默认按卖家（「钱给了谁」） */
const spendBy = ref<'seller' | 'model'>('seller')
const trendLoading = ref(false)
const trendError = ref('')

async function loadTrend() {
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
    buyDays.value = d.items
    topModels.value = m.items.filter((x) => x.cost_micros > 0)
    topSellers.value = sl.items.filter((x) => x.cost_micros > 0 && x.seller_id)
  } catch (e) {
    trendError.value = errText(e)
  } finally {
    trendLoading.value = false
  }
}
watch(trendDays, () => void loadTrend())

const mmdd = (d?: string) => (d ? d.slice(5) : '')

const buyHasData = computed(() => buyDays.value.some((d) => d.req_n > 0))
/** 成交记录（实时）里最近 15 分钟内的笔数：统计卡与走势按约 5 分钟汇总，刚调用完还是 0，用它判断「有调用、只是还没汇总」 */
const feedCount = ref(0)
function onFeedRows(rows: { request_time: string }[]) {
  const since = Date.now() - 15 * 60_000
  feedCount.value = rows.filter((r) => Date.parse(r.request_time) >= since).length
}
const recentCalls = computed(() => (buy.value?.today.req_n ?? 0) > 0 || feedCount.value > 0)
/** 实时有调用、本月汇总还是 0：卡片底部说明一下，免得以为没扣钱 */
const monthLagging = computed(() => feedCount.value > 0 && (month.value?.cost_micros ?? 0) === 0)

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
  } finally {
    loading.value = false
  }
}

// 总览与趋势互不依赖，并行读
onMounted(() => {
  void load()
  void loadTrend()
})
</script>

<template>
  <div class="st-page ov">
    <PageHeader description="账户余额、消费与调用概况">
      <template #title-extra>
        <span class="ov__who">{{ session.nickname }}</span>
        <a-tag v-if="session.kycLevel > 0" size="small" class="st-tag st-tag--green">{{ session.kycLevel === 2 ? '企业实名' : '个人实名' }}</a-tag>
        <a-tag v-else size="small" class="st-tag st-tag--gray">未实名</a-tag>
      </template>
      <template #extra>
        <a-button @click="router.push({ path: '/buy/keys', query: { action: 'create' } })">创建 API Key</a-button>
        <a-button type="primary" @click="rechargeVisible = true">充值</a-button>
      </template>
    </PageHeader>

    <a-result v-if="loadError && !ov" status="error" title="总览读取失败" :subtitle="loadError">
      <template #extra><a-button type="primary" @click="load">重试</a-button></template>
    </a-result>

    <template v-else>
      <OnboardingSteps v-if="buy?.onboarding && ov" :data="buy.onboarding" :user-id="ov.user_id" />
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

      <!-- 4 张卡：余额、本月成交、本月省下、供货来源 -->
      <a-spin :loading="loading" class="ov__block">
        <div class="ov__cards st-m-cols-2">
          <div class="st-stat-card ov-card">
            <div class="ov-card__head">
              <span class="st-stat-card__label">余额</span>
              <a-tag v-if="buy?.in_arrears" size="small" class="st-tag st-tag--red">已欠费</a-tag>
              <a-tag v-else-if="buy?.low_balance" size="small" class="st-tag st-tag--orange">余额偏低</a-tag>
              <a-link class="ov-card__link" @click="rechargeVisible = true">充值</a-link>
            </div>
            <div class="st-stat-card__value" :class="balanceTone"><Money :value="buy?.balance_micros ?? null" /></div>
            <div class="st-stat-card__foot ov-card__foot" title="赠送余额仅限自营挂牌">
              充值 <Money :value="buy?.cash_balance_micros ?? null" /> + 赠送 <Money :value="buy?.gift_balance_micros ?? null" />（仅限自营）
            </div>
          </div>
          <div class="st-stat-card ov-card">
            <div class="ov-card__head"><span class="st-stat-card__label">{{ monthLabel }}成交</span></div>
            <div class="st-stat-card__value"><Money :value="month?.cost_micros ?? null" /></div>
            <div class="st-stat-card__foot ov-card__foot">
              <template v-if="monthLagging">最近几分钟的调用稍后计入</template>
              <template v-else>
                今日 <Money :value="buy?.today.cost_micros ?? null" />
                <template v-if="costChange">，较昨日同时段 {{ costChange }}</template>
              </template>
            </div>
          </div>
          <div class="st-stat-card ov-card">
            <div class="ov-card__head">
              <span class="st-stat-card__label">{{ monthLabel }}{{ monthSaving && monthSaving.saved < 0 ? '较官方参考价' : '节省金额' }}</span>
              <a-tooltip :content="SAVING_HELP" position="bottom">
                <icon-question-circle class="ov-card__help" aria-label="节省金额计算说明" />
              </a-tooltip>
              <a-tag v-if="savingPctText(monthSaving)" size="small" class="st-tag" :class="monthSaving!.saved < 0 ? 'st-tag--orange' : 'st-tag--green'">
                {{ savingPctText(monthSaving) }}
              </a-tag>
            </div>
            <div class="st-stat-card__value" :class="savingTone">{{ savingMoneyText(monthSaving) }}</div>
            <div class="st-stat-card__foot ov-card__foot">
              <template v-if="monthSaving">较官方参考价 <Money :value="month?.ref_cost_micros ?? null" /> 估算</template>
              <template v-else>有成交后按官方参考价估算</template>
            </div>
          </div>
          <div class="st-stat-card ov-card">
            <div class="ov-card__head"><span class="st-stat-card__label">{{ monthLabel }}供应来源</span></div>
            <div class="st-stat-card__value ov-card__src">
              <template v-if="month && month.seller_n > 0">
                {{ month.seller_n }}<small> 家<Term k="卖家" /></small> · {{ month.listing_n }}<small> 个<Term k="挂牌" /></small>
              </template>
              <template v-else>—</template>
            </div>
            <div class="st-stat-card__foot ov-card__foot" :title="sourceMix">{{ sourceMix || '—' }}</div>
          </div>
        </div>
      </a-spin>

      <!-- 成交回报 + 自选行情 -->
      <div class="ov__grid st-m-cols-1">
        <TradeFeed :today="buy?.today ?? null" @rows="onFeedRows" />
        <WatchQuotes :fallback="fallbackModels" />
      </div>

      <!-- 消费趋势（实付 / 官方参考成本）+ 花费去向 -->
      <div class="ov__grid st-m-cols-1">
        <div class="st-card">
          <div class="ov__section-row">
            <h3 class="st-section-title">消费趋势</h3>
            <div class="ov__seg">
              <a-radio-group v-model="trendDays" type="button" size="small">
                <a-radio :value="7">近7天</a-radio>
                <a-radio :value="30">近30天</a-radio>
              </a-radio-group>
            </div>
          </div>
          <a-spin :loading="trendLoading" class="ov__chart-wrap">
            <a-alert v-if="trendError" type="error">{{ trendError }} <a-link @click="loadTrend">重试</a-link></a-alert>
            <EmptyState
              v-else-if="!buyHasData && !trendLoading"
              compact
              :title="recentCalls ? '最近的调用稍后计入走势' : '暂无调用记录'"
              :description="recentCalls ? '走势约 5 分钟更新一次，逐笔记录见上方成交记录和用量明细。' : '选择模型并创建 API Key 后即可开始调用。'"
            >
              <a-button v-if="recentCalls" type="primary" @click="router.push('/buy/usage')">查看用量明细</a-button>
              <a-button v-else type="primary" @click="router.push('/hall')">浏览模型</a-button>
            </EmptyState>
            <v-chart v-else class="ov__chart" :option="trendOption" autoresize />
          </a-spin>
        </div>
        <div class="st-card">
          <div class="ov__section-row">
            <h3 class="st-section-title">消费分布 <span class="ov__sub">近 {{ trendDays }} 天</span></h3>
            <div class="ov__seg">
              <a-radio-group v-model="spendBy" type="button" size="small">
                <a-radio value="seller">按卖家</a-radio>
                <a-radio value="model">按模型</a-radio>
              </a-radio-group>
            </div>
          </div>
          <EmptyState v-if="!spendRows.length && !trendLoading" compact title="暂无消费" description="产生调用后将按卖家和模型展示消费分布。">
            <a-button @click="router.push('/hall')">浏览模型</a-button>
          </EmptyState>
          <v-chart v-else class="ov__chart" :option="spendOption" autoresize />
        </div>
      </div>
    </template>

    <RechargeModal v-model:visible="rechargeVisible" @paid="onMoneyChanged" />
  </div>
</template>

<style scoped>
.ov__who { font-size: 14px; color: var(--st-text-2); margin-left: 12px; }
.ov__todos {
  display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 10px 16px;
  background: var(--st-warning-light); border: 1px solid #FAECD8; border-radius: var(--st-radius-card); font-size: 13px;
}
.ov__todos-icon { color: var(--st-warning); }
.ov__todos.is-danger { background: var(--st-danger-light); border-color: #FDE2E2; margin-bottom: 8px; }
.ov__todos.is-danger .ov__todos-icon { color: var(--st-danger); }
.ov__todo { font-size: 13px; }
.ov__dot { color: var(--st-text-4); }
.ov__block { display: block; }
.ov__cards { display: grid; grid-template-columns: repeat(4, 1fr); gap: 16px; }
.ov-card__head { display: flex; align-items: center; gap: 6px; }
.ov-card__link { margin-left: auto; font-size: 12px; }
/* 卡片固定高 104px，脚注只能一行：不换行，放不下时省略（悬停看全文） */
.ov-card__foot { display: block; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.st-stat-card__value.is-red { color: var(--st-danger); }
.st-stat-card__value.is-orange { color: var(--st-warning); }
.ov__section-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.ov__section-row .st-section-title { margin-bottom: 18px; }
.ov__section-row > .arco-link, .ov__seg { margin-bottom: 18px; }
.ov__seg { display: flex; gap: 8px; }
.ov__sub { font-size: 12px; font-weight: 400; color: var(--st-text-3); margin-left: 6px; }
.ov__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 16px; }
.ov__chart-wrap { display: block; }
.ov__chart { height: 260px; width: 100%; }
.st-stat-card__value.is-green { color: var(--st-success); }
.ov-card__help { color: var(--st-text-4); font-size: 13px; cursor: help; }
.ov-card__src small { font-size: 13px; color: var(--st-text-3); font-family: var(--st-font); }
</style>
