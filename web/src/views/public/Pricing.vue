<script setup lang="ts">
/**
 * 实时价格页 /pricing（游客可看）。
 * - 精选模型卡片：GET /api/market/pricing（运营在模型目录标「精选」的在前，其余按近 24 小时成交量取前 pricing_featured_count 个）。
 *   每张卡：模型名、厂商 · 上下文、「X 折」角标、官方输入 / 输出价划线 → 在售最低价、「快速接入」（登录后进模型详情打开接入面板；游客先注册）。
 * - 折扣走势：GET /api/market/models/{code}/price-history?range=48h|7d，逐小时最低折扣曲线 + 当前折扣 / 平均 / 最低。
 * 折扣口径见 utils/discount.ts；参考价缺来源、采集日期或汇率依据时不划线、不显示折扣。每 60 秒静默刷新。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import VChart from 'vue-echarts'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import { LineChart } from 'echarts/charts'
import { GridComponent, TooltipComponent } from 'echarts/components'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { getPriceHistory, getPricing, type PriceHistory, type Pricing, type PricingCard } from '@/api/market'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { formatClock, formatTime } from '@/utils/format'
import { refPriceBasis } from '@/utils/legal'
import { isEmbedLike, kindLabel } from '@/utils/model-kind'
import { DISCOUNT_HELP, discountText, needsRefReview } from '@/utils/discount'
import { shortTokens } from './ModelDetail/labels'
import { accessTarget, fillHourly, statLabels, type HistoryRange } from './Pricing/pricing'

use([CanvasRenderer, LineChart, GridComponent, TooltipComponent])

const router = useRouter()
const session = useSessionStore()

const data = ref<Pricing | null>(null)
const loading = ref(true)
const err = ref('')

async function load(silent = false) {
  if (!silent) loading.value = true
  try {
    data.value = await getPricing({ silent: true })
    err.value = ''
    if (!selected.value || !cards.value.some((c) => c.model_code === selected.value)) selected.value = cards.value[0]?.model_code ?? ''
  } catch (e) {
    if (!data.value) err.value = isApiError(e) ? e.display : '价格加载失败，请稍后重试'
  } finally {
    loading.value = false
  }
}

const cards = computed(() => data.value?.items ?? [])
/** 列数按卡片数取，让每行排满（5 张原来是 4 + 1，最后一行孤零零一张）；窄屏的列数在样式里另定 */
const gridCols = computed(() => {
  const n = cards.value.length
  if (n <= 5) return Math.max(1, n)
  return n % 4 === 0 || n % 4 === 3 ? 4 : n % 3 === 0 ? 3 : 4
})
const basisOf = (c: PricingCard) => (needsRefReview(c.discount_tenths) ? null : refPriceBasis(c)) // 低于 1 折待人工复核参考价
/** 角标：有依据且低于官方价才显示 */
const badgeOf = (c: PricingCard) => (basisOf(c) ? discountText(c.discount_tenths) : '')
const ctxText = (c: PricingCard) => (c.context_length ? `上下文 ${shortTokens(c.context_length)}` : '')

function quickAccess(c: PricingCard) {
  router.push(accessTarget(session.loggedIn, c.model_code))
}

/* ---------------- 折扣走势 ---------------- */

const selected = ref('')
const range = ref<HistoryRange>('48h')
const hist = ref<PriceHistory | null>(null)
const histLoading = ref(false)
const histErr = ref('')
const labels = computed(() => statLabels(range.value))
const selectedCard = computed(() => cards.value.find((c) => c.model_code === selected.value) ?? null)
/** 选中模型的参考价没有依据时不出折扣（与卡片一致） */
const histUsable = computed(() => !!selectedCard.value && !!basisOf(selectedCard.value))

async function loadHistory(silent = false) {
  const code = selected.value
  if (!code) {
    hist.value = null
    return
  }
  if (!silent) histLoading.value = true
  try {
    const r = await getPriceHistory(code, range.value, { silent: true })
    if (code === selected.value) {
      hist.value = r
      histErr.value = ''
    }
  } catch (e) {
    if (!silent) histErr.value = isApiError(e) ? e.display : '走势加载失败，请稍后重试'
  } finally {
    histLoading.value = false
  }
}
watch([selected, range], () => loadHistory())

const slots = computed(() => (hist.value ? fillHourly(hist.value.points, hist.value.from, hist.value.to) : []))
const hasDiscount = computed(() => histUsable.value && slots.value.some((s) => s.value !== null))
const statText = (v: number | null | undefined) => (histUsable.value ? discountText(v) || '—' : '—')

function cssVar(name: string, fallback: string): string {
  if (typeof document === 'undefined') return fallback
  return getComputedStyle(document.body).getPropertyValue(name).trim() || fallback
}

const chartOpt = computed(() => {
  const fmt = range.value === '48h' ? 'HH:00' : 'MM-DD HH:00'
  const s = slots.value
  return {
    color: [cssVar('--st-primary-fill', '#165dff')],
    grid: { left: 44, right: 16, top: 16, bottom: 28 },
    tooltip: {
      trigger: 'axis',
      formatter: (ps: { dataIndex: number }[]) => {
        const slot = s[ps[0]?.dataIndex ?? -1]
        if (!slot) return ''
        const v = slot.value !== null ? `${slot.value.toFixed(1)} 折` : slot.has ? '不低于官方参考价' : '暂无报价'
        return `${formatTime(slot.hour, 'MM-DD HH:00')}<br/>最低折扣 ${v}`
      },
    },
    xAxis: { type: 'category', data: s.map((x) => formatTime(x.hour, fmt)), boundaryGap: false, axisLabel: { hideOverlap: true } },
    yAxis: { type: 'value', min: 0, max: 10, interval: 2, axisLabel: { formatter: '{value} 折' } },
    series: [{ type: 'line', data: s.map((x) => x.value), connectNulls: false, showSymbol: false, smooth: false, areaStyle: { opacity: 0.08 } }],
  }
})

let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  load()
  timer = setInterval(() => {
    if (document.visibilityState !== 'visible') return
    load(true)
    loadHistory(true)
  }, 60_000)
})
onBeforeUnmount(() => timer && clearInterval(timer))
</script>

<template>
  <div class="st-page pricing">
    <PageHeader title="实时价格" description="价格随挂牌报价实时变化，按调用时命中挂牌的价格计费。" />

    <a-spin v-if="loading && !data" class="pricing__loading" />
    <div v-else-if="err" class="st-card">
      <EmptyState title="价格加载失败" :description="err">
        <a-button size="small" @click="load()">重新加载</a-button>
      </EmptyState>
    </div>
    <template v-else>
      <div v-if="!cards.length" class="st-card">
        <EmptyState title="暂无可展示的模型" description="当前没有同时具备在售挂牌与官方参考价的模型。" />
      </div>
      <div v-else class="pricing__grid" :class="{ 'pricing__grid--5': gridCols === 5 }" :style="{ '--cols': gridCols }">
        <div v-for="c in cards" :key="c.model_code" class="st-card pricing__card">
          <div class="pricing__head">
            <div class="pricing__name-wrap">
              <router-link class="pricing__name st-num" :to="{ path: '/hall/' + encodeURIComponent(c.model_code), query: { pick: '1' } }" title="比较报价">
                {{ c.display_name || c.model_code }}
              </router-link>
              <div class="pricing__sub">
                {{ c.vendor }}<template v-if="ctxText(c)"> · {{ ctxText(c) }}</template>
                <a-tag v-if="isEmbedLike(c.kind)" size="small" class="pricing__kind">{{ kindLabel(c.kind) }}</a-tag>
              </div>
            </div>
            <a-tooltip v-if="badgeOf(c)" :content="DISCOUNT_HELP" mini>
              <span class="pricing__badge">{{ badgeOf(c) }}</span>
            </a-tooltip>
          </div>

          <div class="pricing__prices">
            <div class="pricing__row">
              <span class="pricing__label">输入</span>
              <a-tooltip v-if="basisOf(c)" :content="`官方参考价：${basisOf(c)}`" mini>
                <UnitPrice :value="c.ref_price_in_micros_per_m" bare strike />
              </a-tooltip>
              <span v-if="basisOf(c)" class="pricing__arrow">→</span>
              <UnitPrice :value="c.min_price_in_micros_per_m" bare primary />
            </div>
            <div class="pricing__row">
              <span class="pricing__label">输出</span>
              <template v-if="isEmbedLike(c.kind)"><span class="pricing__na">—（不计费）</span></template>
              <template v-else>
                <a-tooltip v-if="basisOf(c)" :content="`官方参考价：${basisOf(c)}`" mini>
                  <UnitPrice :value="c.ref_price_out_micros_per_m" bare strike />
                </a-tooltip>
                <span v-if="basisOf(c)" class="pricing__arrow">→</span>
                <UnitPrice :value="c.min_price_out_micros_per_m" bare primary />
              </template>
            </div>
            <div class="pricing__unit">元 / 百万 tokens · 在售最低价</div>
          </div>

          <a-button type="primary" long @click="quickAccess(c)">接入</a-button>
        </div>
      </div>

      <div v-if="cards.length" class="st-card pricing__trend">
        <div class="pricing__trend-head">
          <div class="pricing__trend-title">折扣走势</div>
          <div class="pricing__trend-ctrl">
            <a-select v-model="selected" class="pricing__select" size="small" :options="cards.map((c) => ({ value: c.model_code, label: c.display_name || c.model_code }))" />
            <a-radio-group v-model="range" type="button" size="small">
              <a-radio value="48h">48 小时</a-radio>
              <a-radio value="7d">7 天</a-radio>
            </a-radio-group>
          </div>
        </div>

        <div class="pricing__stats">
          <div class="pricing__stat">
            <div class="pricing__stat-label">{{ labels.current }}</div>
            <div class="pricing__stat-value st-num">{{ statText(hist?.summary.current) }}</div>
          </div>
          <div class="pricing__stat">
            <div class="pricing__stat-label">{{ labels.avg }}</div>
            <div class="pricing__stat-value st-num">{{ statText(hist?.summary.avg) }}</div>
          </div>
          <div class="pricing__stat">
            <div class="pricing__stat-label">{{ labels.min }}</div>
            <div class="pricing__stat-value st-num">{{ statText(hist?.summary.min) }}</div>
          </div>
        </div>

        <a-spin :loading="histLoading" class="pricing__chart-wrap">
          <EmptyState v-if="histErr" compact title="走势加载失败" :description="histErr" />
          <EmptyState
            v-else-if="!hasDiscount"
            compact
            title="暂无折扣记录"
            :description="histUsable ? '所选时间范围内没有低于官方参考价的报价记录。' : '该模型的官方参考价缺少来源、采集日期或汇率依据，暂不计算折扣。'"
          />
          <VChart v-else :option="chartOpt" autoresize class="pricing__chart" />
        </a-spin>
        <div class="pricing__foot">每小时取该小时内在售最低价计算折扣，每分钟更新。<template v-if="data"> 数据更新于 {{ formatClock(data.computed_at) }}</template></div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.pricing__loading { display: block; margin: 64px auto; }
.pricing__grid { display: grid; grid-template-columns: repeat(var(--cols, 4), minmax(0, 1fr)); gap: 16px; margin-bottom: 16px; }
/* 5 列只在宽屏放得下；放不下时 5 张排成 3 + 2，其余列数到 1100px 以下统一两列 */
@media (max-width: 1360px) { .pricing__grid--5 { grid-template-columns: repeat(3, minmax(0, 1fr)); } }
@media (max-width: 1100px) { .pricing__grid, .pricing__grid--5 { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
.pricing__card { display: flex; flex-direction: column; gap: 14px; margin: 0; }
.pricing__head { display: flex; align-items: flex-start; justify-content: space-between; gap: 8px; }
.pricing__name-wrap { min-width: 0; }
.pricing__name:hover { color: rgb(var(--primary-6)); text-decoration: underline; }
.pricing__name { font-size: 16px; font-weight: 600; color: var(--st-text-1); overflow-wrap: anywhere; }
.pricing__sub { margin-top: 4px; font-size: 12px; color: var(--st-text-3); }
.pricing__kind { margin-left: 6px; }
.pricing__badge {
  flex: none; padding: 2px 8px; border-radius: 4px; font-size: 13px; font-weight: 600; line-height: 20px;
  color: var(--st-success); background: var(--st-success-light); white-space: nowrap;
}
.pricing__prices { display: flex; flex-direction: column; gap: 6px; }
.pricing__row { display: flex; align-items: baseline; gap: 6px; flex-wrap: wrap; }
.pricing__label { width: 32px; font-size: 12px; color: var(--st-text-3); }
.pricing__arrow { font-size: 12px; color: var(--st-text-4); }
.pricing__na { color: var(--st-text-4); font-size: 12px; }
.pricing__unit { font-size: 12px; color: var(--st-text-4); }
.pricing__trend { margin: 0; }
.pricing__trend-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.pricing__trend-title { font-size: 15px; font-weight: 600; color: var(--st-text-1); }
.pricing__trend-ctrl { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.pricing__select { width: 220px; max-width: 100%; }
.pricing__stats { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; margin: 16px 0; }
.pricing__stat { padding: 10px 12px; border-radius: 6px; background: var(--st-fill-1, var(--color-fill-1)); }
.pricing__stat-label { font-size: 12px; color: var(--st-text-3); }
.pricing__stat-value { margin-top: 4px; font-size: 20px; font-weight: 600; color: var(--st-text-1); }
.pricing__chart-wrap { display: block; width: 100%; }
.pricing__chart { width: 100%; height: 260px; }
.pricing__foot { margin-top: 8px; font-size: 12px; color: var(--st-text-4); }
@media (max-width: 640px) {
  .pricing__grid { grid-template-columns: 1fr; gap: 12px; }
  .pricing__select { width: 100%; }
  .pricing__trend-ctrl { width: 100%; }
  .pricing__stats { gap: 8px; }
  .pricing__stat-value { font-size: 16px; }
  .pricing__chart { height: 220px; }
}
</style>
