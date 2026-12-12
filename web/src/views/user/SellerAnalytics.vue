<script setup lang="ts">
/**
 * 卖家中心「经营分析」（路由 /sell/analytics）。
 * GET /api/console/sell/analytics?days=7|30&model=…：按模型汇总、按日趋势（份额 / 收入 / 请求 / 成功率）、失败原因分布、逐个挂牌的
 *   路由份额（被选中次数 ÷ 作为候选次数）、同模型在售价格位置、请求数、成功率、首字延迟、成交收入与白话经营提示。
 * 点「详情」打开抽屉：GET /api/console/sell/analytics/listings/{id}，单个挂牌的按日趋势与失败分布；?listing=lst_… 直接打开。
 * 经营提示只说现象与可考虑的方向，页面固定展示后端 notice（不承诺调整后的效果）。
 */
import { successPct } from '@/utils/trust'
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  getListingAnalytics,
  getSellerAnalytics,
  type AnalyticsDay,
  type AnalyticsListing,
  type SellerAnalytics,
  type SellerListingAnalytics,
} from '@/api/console/sell-analytics'
import { isApiError } from '@/api/errors'
import { formatMoney, formatNumber, microToUnitPrice } from '@/utils/format'
import {
  bandColor,
  bandPos,
  bars,
  failRatePpm,
  modelOptions,
  failShares,
  parseDays,
  pctOf,
  priceText,
  shareText,
  shareTone,
  shortDay,
} from './SellerAnalytics/analytics'

/** 首字延迟：没有数据时只写「—」，不带「毫秒」 */
function ms(v: number | null | undefined): string {
  return v === null || v === undefined ? '—' : `${v} 毫秒`
}
const route = useRoute()
const router = useRouter()
const days = ref<7 | 30>(parseDays(route.query.days))
const model = ref<string>(typeof route.query.model === 'string' ? route.query.model : '')
const data = ref<SellerAnalytics | null>(null)
const loading = ref(true)
const err = ref('')
const allModels = ref<string[]>([])
// 下拉选项：全部模型 + 当前选中的（带 ?model= 打开时先有当前值，随后补一次不筛选的列表）
const modelChoices = computed(() => modelOptions(allModels.value, model.value))
let modelsFilled = false

async function fillAllModels() {
  try {
    const all = await getSellerAnalytics({ days: days.value }, { silent: true })
    allModels.value = all.models.map((m) => m.model_code)
    modelsFilled = true
  } catch {
    /* 选项补不上时仍保留当前模型，下次加载再试 */
  }
}

async function load() {
  loading.value = true
  err.value = ''
  try {
    data.value = await getSellerAnalytics({ days: days.value, model: model.value }, { silent: true })
    if (!model.value) {
      allModels.value = data.value.models.map((m) => m.model_code)
      modelsFilled = true
    } else if (!modelsFilled) void fillAllModels()
  } catch (e) {
    err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    loading.value = false
  }
}

watch([days, model], () => {
  const q: Record<string, string> = {}
  if (days.value !== 7) q.days = String(days.value)
  if (model.value) q.model = model.value
  if (typeof route.query.listing === 'string') q.listing = route.query.listing
  void router.replace({ query: q })
  load()
  if (drawer.value && detailID.value) loadDetail(detailID.value)
})

/* ---------- 趋势 ---------- */
type Metric = 'share' | 'selected' | 'income' | 'req' | 'success'
const metric = ref<Metric>('share')
const METRICS: { key: Metric; label: string }[] = [
  { key: 'share', label: '路由份额' },
  { key: 'selected', label: '被选中次数' },
  { key: 'income', label: '成交收入' },
  { key: 'req', label: '请求数' },
  { key: 'success', label: '成功率' },
]
function pick(m: Metric) {
  return (d: AnalyticsDay): number | null => {
    switch (m) {
      case 'share':
        return d.share_ppm
      case 'selected':
        return d.selected_n
      case 'income':
        return d.income_micros
      case 'req':
        return d.req_n
      case 'success':
        return d.success_rate_ppm
    }
  }
}
function valueText(m: Metric, v: number | null) {
  if (v === null) return '—'
  if (m === 'success') return successPct(v)
  if (m === 'share') return pctOf(v)
  if (m === 'income') return formatMoney(v)
  return formatNumber(v)
}
function dayTip(d: AnalyticsDay) {
  return [
    d.day,
    `候选 ${formatNumber(d.candidate_n)} 次，被选中 ${formatNumber(d.selected_n)} 次（${pctOf(d.share_ppm)}）`,
    `请求 ${formatNumber(d.req_n)}，成功率 ${successPct(d.success_rate_ppm)}，首字延迟 ${ms(d.ttft_p50_ms)}`,
    `成交收入 ${formatMoney(d.income_micros)}，失败 ${formatNumber(d.fail_n)}`,
  ].join('\n')
}
const trendBars = computed(() => bars(data.value?.trend ?? [], pick(metric.value)))

const totals = computed(() => {
  const t = { cand: 0, sel: 0, req: 0, income: 0, fail: 0 }
  for (const d of data.value?.trend ?? []) {
    t.cand += d.candidate_n
    t.sel += d.selected_n
    t.req += d.req_n
    t.income += d.income_micros
    t.fail += d.fail_n
  }
  return t
})

const failAll = computed(() => failShares(data.value?.failures ?? []))

/* ---------- 挂牌 ---------- */
const STATUS: Record<string, { label: string; color: string }> = {
  listed: { label: '在售', color: 'green' },
  paused: { label: '已暂停', color: 'orange' },
  delisted: { label: '已下架', color: 'gray' },
}
const TONE_TEXT = { low: '低于平均', high: '高于平均', normal: '接近平均', none: '' } as const

/* ---------- 详情抽屉 ---------- */
const drawer = ref(false)
const detailID = ref('')
const detail = ref<SellerListingAnalytics | null>(null)
const dLoading = ref(false)
// 详情加载失败（非 404）：显示错误与重试，不再一律说「没有找到这个挂牌」
const dErr = ref('')
const dMetric = ref<Metric>('share')
const dBars = computed(() => bars(detail.value?.trend ?? [], pick(dMetric.value)))

async function loadDetail(id: string) {
  dLoading.value = true
  dErr.value = ''
  try {
    detail.value = await getListingAnalytics(id, days.value, { silent: true })
  } catch (e) {
    detail.value = null
    if (!(isApiError(e) && e.status === 404)) dErr.value = isApiError(e) ? e.display : '加载失败，请重试'
  } finally {
    dLoading.value = false
  }
}
function openDetail(l: AnalyticsListing) {
  detailID.value = l.listing_id
  drawer.value = true
  void router.replace({ query: { ...route.query, listing: l.listing_id } })
  loadDetail(l.listing_id)
}
function closeDetail() {
  const q = { ...route.query }
  delete q.listing
  void router.replace({ query: q })
}

onMounted(() => {
  load()
  const lid = route.query.listing
  if (typeof lid === 'string' && lid.startsWith('lst_')) {
    detailID.value = lid
    drawer.value = true
    loadDetail(lid)
  }
})
</script>

<template>
  <div class="sa">
    <PageHeader description="看自己的挂牌被路由选中的份额、价格在同模型里的位置、失败原因和收入走势，决定要不要调价或排查质量。">
      <template #extra>
        <div class="sa__filters">
          <a-select v-model="model" size="small" class="sa__model" placeholder="全部模型" allow-clear>
            <a-option value="">全部模型</a-option>
            <a-option v-for="m in modelChoices" :key="m" :value="m">{{ m }}</a-option>
          </a-select>
          <a-radio-group v-model="days" type="button" size="small">
            <a-radio :value="7">近 7 天</a-radio>
            <a-radio :value="30">近 30 天</a-radio>
          </a-radio-group>
        </div>
      </template>
    </PageHeader>

    <a-spin :loading="loading" class="sa__spin">
      <a-alert v-if="err" type="error" class="sa__block">{{ err }}</a-alert>
      <template v-else-if="data">
        <a-alert type="info" class="sa__block" :show-icon="false">
          统计 {{ data.from }} 至 {{ data.to }}（北京时间）。{{ data.notice }}
        </a-alert>

        <EmptyState v-if="!data.listings.length" title="还没有可分析的挂牌" description="上架并在售后，这里会显示路由份额、价格位置和收入走势。">
          <a-button type="primary" size="small" @click="router.push('/sell/new')">上架资产</a-button>
        </EmptyState>

        <template v-else>
          <!-- 合计 -->
          <div class="sa__kpis">
            <div class="sa__kpi"><div class="sa__kpi-l">作为候选</div><div class="sa__kpi-v">{{ formatNumber(totals.cand) }} 次</div></div>
            <div class="sa__kpi"><div class="sa__kpi-l">被选中</div><div class="sa__kpi-v">{{ formatNumber(totals.sel) }} 次</div></div>
            <div class="sa__kpi">
              <div class="sa__kpi-l">路由份额</div>
              <div class="sa__kpi-v">{{ totals.cand ? pctOf(Math.floor((totals.sel * 1e6) / totals.cand)) : '—' }}</div>
            </div>
            <div class="sa__kpi"><div class="sa__kpi-l">请求数</div><div class="sa__kpi-v">{{ formatNumber(totals.req) }}</div></div>
            <div class="sa__kpi"><div class="sa__kpi-l">成交收入</div><div class="sa__kpi-v">{{ formatMoney(totals.income) }}</div></div>
          </div>

          <!-- 按模型 -->
          <h3 class="sa__h">按模型</h3>
          <div class="sa__models">
            <div v-for="m in data.models" :key="m.model_code" class="sa__card">
              <div class="sa__card-h">
                <span class="sa__mono">{{ m.model_code }}</span>
                <span class="sa__muted">{{ m.listing_n }} 个挂牌</span>
              </div>
              <div class="sa__row"><span>路由份额</span><b :class="`is-${shareTone(m.route)}`">{{ shareText(m.route) }}</b></div>
              <div class="sa__row"><span>占该模型全部选中</span><b>{{ pctOf(m.market_share_ppm) }}</b></div>
              <div class="sa__row">
                <span>价格位置</span>
                <span v-if="m.best_price"><a-tag size="small" :color="bandColor(m.best_price.band)">{{ m.best_price.band_label }}</a-tag></span>
                <span v-else class="sa__muted">没有在售挂牌</span>
              </div>
              <div class="sa__row">
                <span>成功率 / 首字</span>
                <b>{{ successPct(m.quality.success_rate_ppm) }} / {{ ms(m.quality.ttft_p50_ms) }}</b>
              </div>
              <div class="sa__row"><span>成交收入</span><b>{{ formatMoney(m.income_micros) }}</b></div>
            </div>
          </div>

          <!-- 趋势 + 失败 -->
          <div class="sa__grid">
            <div class="sa__panel">
              <div class="sa__panel-h">
                <h3 class="sa__h">按日趋势</h3>
                <a-radio-group v-model="metric" type="button" size="mini">
                  <a-radio v-for="x in METRICS" :key="x.key" :value="x.key">{{ x.label }}</a-radio>
                </a-radio-group>
              </div>
              <div class="sa__bars" :class="{ 'is-dense': trendBars.length > 10 }">
                <a-tooltip v-for="(b, i) in trendBars" :key="b.day" :content="dayTip(data.trend[i])" mini>
                  <div class="sa__bar-col">
                    <div class="sa__bar-v">{{ trendBars.length <= 10 ? valueText(metric, b.v) : '' }}</div>
                    <div class="sa__bar-track"><div class="sa__bar" :style="{ height: `${b.h}%` }" /></div>
                    <div class="sa__bar-d">{{ trendBars.length <= 10 || i % 5 === 0 || i === trendBars.length - 1 ? shortDay(b.day) : '' }}</div>
                  </div>
                </a-tooltip>
              </div>
            </div>
            <div class="sa__panel">
              <h3 class="sa__h">失败原因（{{ formatNumber(totals.fail) }} 次）</h3>
              <div v-if="!failAll.length" class="sa__muted">统计期内没有失败的调用。</div>
              <div v-for="f in failAll" :key="f.class" class="sa__fail">
                <div class="sa__fail-l"><span>{{ f.label }}</span><span class="sa__muted">{{ formatNumber(f.n) }} · {{ f.pct }}%</span></div>
                <div class="sa__fail-track"><div class="sa__fail-bar" :class="`is-${f.class}`" :style="{ width: `${f.pct}%` }" /></div>
              </div>
              <p class="sa__muted sa__foot">买家侧错误（参数错误、请求过大、内容审核）不计入；买家中途断开单独列出。</p>
            </div>
          </div>

          <!-- 逐个挂牌 -->
          <h3 class="sa__h">逐个挂牌</h3>
          <a-table :data="data.listings" row-key="listing_id" :pagination="false" :scroll="{ x: 1180 }" size="small">
            <template #columns>
              <a-table-column title="挂牌" :width="200" fixed="left">
                <template #cell="{ record }">
                  <div>{{ record.asset_name }}</div>
                  <div class="sa__muted"><span class="sa__mono">{{ record.short_code }}</span> · {{ record.model_code }}</div>
                  <a-tag size="small" :color="STATUS[record.status]?.color ?? 'gray'">{{ STATUS[record.status]?.label ?? record.status }}</a-tag>
                </template>
              </a-table-column>
              <a-table-column title="路由份额" :width="170">
                <template #cell="{ record }">
                  <div :class="`is-${shareTone(record.route)}`">{{ pctOf(record.route.share_ppm) }}
                    <span v-if="shareTone(record.route) !== 'none'" class="sa__tone">{{ TONE_TEXT[shareTone(record.route)] }}</span>
                  </div>
                  <div class="sa__muted">候选 {{ formatNumber(record.route.candidate_n) }} · 选中 {{ formatNumber(record.route.selected_n) }}</div>
                  <div class="sa__muted">同模型平均 {{ pctOf(record.route.model_share_ppm) }}</div>
                </template>
              </a-table-column>
              <a-table-column title="价格位置" :width="200">
                <template #cell="{ record }">
                  <template v-if="record.price">
                    <a-tag size="small" :color="bandColor(record.price.band)">{{ record.price.band_label }}</a-tag>
                    <div v-if="bandPos(record.price.pos_ppm) !== null" class="sa__pos" :title="'左便宜、右贵'">
                      <i class="sa__pos-dot" :style="{ left: `${bandPos(record.price.pos_ppm)}%` }" />
                    </div>
                    <div class="sa__muted">{{ priceText(record.price) }}</div>
                    <div class="sa__muted">综合 ¥{{ microToUnitPrice(record.price.composite_micros_per_m) }}，最低 ¥{{ microToUnitPrice(record.price.min_composite_micros_per_m) }}，中位 ¥{{ microToUnitPrice(record.price.median_composite_micros_per_m) }}</div>
                  </template>
                  <span v-else class="sa__muted">未定价</span>
                </template>
              </a-table-column>
              <a-table-column title="请求 / 成功率" :width="150">
                <template #cell="{ record }">
                  <div>{{ formatNumber(record.quality.req_n) }} · {{ successPct(record.quality.success_rate_ppm) }}</div>
                  <div class="sa__muted">同模型中位 {{ successPct(record.quality.model_success_rate_ppm) }}</div>
                </template>
              </a-table-column>
              <a-table-column title="首字延迟" :width="120">
                <template #cell="{ record }">
                  <div>{{ ms(record.quality.ttft_p50_ms) }}</div>
                  <div class="sa__muted">中位 {{ record.quality.model_ttft_p50_ms ?? '—' }}</div>
                </template>
              </a-table-column>
              <a-table-column title="成交收入" :width="120" align="right">
                <template #cell="{ record }">
                  <div>{{ formatMoney(record.income_micros) }}</div>
                  <div class="sa__muted">{{ formatNumber(record.charged_n) }} 笔</div>
                </template>
              </a-table-column>
              <a-table-column title="失败" :width="110">
                <template #cell="{ record }">
                  <div>{{ formatNumber(record.fail_n) }} · {{ pctOf(failRatePpm(record.fail_n, record.charged_n)) }}</div>
                  <div v-if="record.failures.length" class="sa__muted">主要：{{ record.failures[0].label }}</div>
                </template>
              </a-table-column>
              <a-table-column title="经营提示" :width="260">
                <template #cell="{ record }">
                  <div class="sa__hint">{{ record.hints[0] }}</div>
                  <div v-if="record.hints.length > 1" class="sa__muted">另有 {{ record.hints.length - 1 }} 条，见详情</div>
                </template>
              </a-table-column>
              <a-table-column title="操作" :width="70" fixed="right">
                <template #cell="{ record }"><a-link @click="openDetail(record)">详情</a-link></template>
              </a-table-column>
            </template>
          </a-table>
          <p class="sa__muted sa__foot">
            路由份额 = 被选中次数 ÷ 候选次数；同模型平均为该模型全部挂牌的平均份额。
            价格位置按综合单价（输入 : 输出 = {{ data.composite_weights.in }} : {{ data.composite_weights.out }}）与同模型在售挂牌比较，暂停中的挂牌按恢复在售时比较。
            成交收入为已计费调用的卖出收入，不含验真补偿、冲正与调整，以对账单为准。
          </p>
        </template>
      </template>
    </a-spin>

    <a-drawer v-model:visible="drawer" :width="560" :footer="false" unmount-on-close @close="closeDetail">
      <template #title>挂牌经营分析</template>
      <a-spin :loading="dLoading" class="sa__spin">
        <a-alert v-if="!dLoading && !detail && dErr" type="error">
          {{ dErr }}
          <template #action><a-button size="mini" @click="loadDetail(detailID)">重试</a-button></template>
        </a-alert>
        <EmptyState v-else-if="!dLoading && !detail" compact title="没有找到这个挂牌" />
        <template v-else-if="detail">
          <div class="sa__d-h">
            <b>{{ detail.listing.asset_name }}</b>
            <span class="sa__muted"><span class="sa__mono">{{ detail.listing.short_code }}</span> · {{ detail.listing.model_code }} · {{ detail.from }} 至 {{ detail.to }}</span>
          </div>
          <ul class="sa__hints">
            <li v-for="(h, i) in detail.listing.hints" :key="i">{{ h }}</li>
          </ul>
          <p class="sa__muted">{{ detail.notice }}</p>
          <div class="sa__row"><span>路由份额</span><b :class="`is-${shareTone(detail.listing.route)}`">{{ shareText(detail.listing.route) }}</b></div>
          <div class="sa__row"><span>价格位置</span><b>{{ detail.listing.price ? `${detail.listing.price.band_label}（${priceText(detail.listing.price)}）` : '未定价' }}</b></div>
          <div class="sa__row"><span>请求 / 成功率</span><b>{{ formatNumber(detail.listing.quality.req_n) }} / {{ successPct(detail.listing.quality.success_rate_ppm) }}</b></div>
          <div class="sa__row"><span>首字延迟</span><b>{{ ms(detail.listing.quality.ttft_p50_ms) }}</b></div>
          <div class="sa__row"><span>成交收入</span><b>{{ formatMoney(detail.listing.income_micros) }}</b></div>

          <div class="sa__panel-h sa__d-sec">
            <h3 class="sa__h">按日趋势</h3>
            <a-radio-group v-model="dMetric" type="button" size="mini">
              <a-radio v-for="x in METRICS" :key="x.key" :value="x.key">{{ x.label }}</a-radio>
            </a-radio-group>
          </div>
          <div class="sa__bars is-small" :class="{ 'is-dense': dBars.length > 10 }">
            <a-tooltip v-for="(b, i) in dBars" :key="b.day" :content="dayTip(detail.trend[i])" mini>
              <div class="sa__bar-col">
                <div class="sa__bar-v">{{ dBars.length <= 10 ? valueText(dMetric, b.v) : '' }}</div>
                <div class="sa__bar-track"><div class="sa__bar" :style="{ height: `${b.h}%` }" /></div>
                <div class="sa__bar-d">{{ dBars.length <= 10 || i % 5 === 0 || i === dBars.length - 1 ? shortDay(b.day) : '' }}</div>
              </div>
            </a-tooltip>
          </div>

          <h3 class="sa__h sa__d-sec">失败原因（{{ formatNumber(detail.listing.fail_n) }} 次）</h3>
          <div v-if="!detail.listing.failures.length" class="sa__muted">统计期内没有失败的调用。</div>
          <div v-for="f in failShares(detail.listing.failures)" :key="f.class" class="sa__fail">
            <div class="sa__fail-l"><span>{{ f.label }}</span><span class="sa__muted">{{ formatNumber(f.n) }} · {{ f.pct }}%</span></div>
            <div class="sa__fail-track"><div class="sa__fail-bar" :class="`is-${f.class}`" :style="{ width: `${f.pct}%` }" /></div>
          </div>
          <div class="sa__d-links">
            <router-link :to="`/sell/quality?listing_id=${encodeURIComponent(detail.listing.listing_id)}`">质量报告</router-link>
            <router-link to="/sell/listings">去我的挂牌调价</router-link>
          </div>
        </template>
      </a-spin>
    </a-drawer>
  </div>
</template>

<style scoped>
.sa { min-width: 0; }
.sa__spin { display: block; width: 100%; }
.sa__filters { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; }
.sa__model { width: 180px; }
.sa__block { margin-bottom: 12px; }
.sa__h { margin: 16px 0 8px; font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.sa__muted { font-size: 12px; color: var(--st-text-3); }
.sa__mono { font-family: var(--st-mono); }
.sa__kpis { display: grid; grid-template-columns: repeat(auto-fit, minmax(140px, 1fr)); gap: 12px; }
.sa__kpi { padding: 12px 14px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); }
.sa__kpi-l { font-size: 12px; color: var(--st-text-3); }
.sa__kpi-v { margin-top: 4px; font-size: 18px; font-weight: 600; }
.sa__models { display: grid; grid-template-columns: repeat(auto-fill, minmax(260px, 1fr)); gap: 12px; }
.sa__card { padding: 12px 14px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); display: flex; flex-direction: column; gap: 6px; }
.sa__card-h { display: flex; justify-content: space-between; gap: 8px; font-weight: 600; }
.sa__row { display: flex; justify-content: space-between; gap: 12px; font-size: 13px; line-height: 22px; }
.sa__row > span:first-child { color: var(--st-text-3); flex: none; }
.sa__row b { font-weight: 500; text-align: right; }
.is-low { color: var(--st-danger); }
.is-high { color: var(--st-success); }
.sa__tone { margin-left: 4px; font-size: 12px; }
.sa__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 12px; margin-top: 4px; }
@media (max-width: 900px) { .sa__grid { grid-template-columns: minmax(0, 1fr); } }
.sa__panel { min-width: 0; padding: 4px 14px 12px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); }
.sa__panel-h { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 8px; }
.sa__bars { display: flex; align-items: flex-end; gap: 6px; height: 180px; overflow-x: auto; }
.sa__bars.is-small { height: 140px; }
.sa__bars.is-dense { gap: 2px; }
.sa__bar-col { flex: 1 1 0; min-width: 10px; height: 100%; display: flex; flex-direction: column; align-items: stretch; }
.sa__bar-v { height: 16px; font-size: 11px; color: var(--st-text-3); text-align: center; white-space: nowrap; overflow: visible; }
.sa__bar-track { flex: 1; display: flex; align-items: flex-end; }
.sa__bar { width: 100%; min-height: 1px; border-radius: 2px 2px 0 0; background: var(--st-primary-fill); }
.sa__bar-d { height: 18px; font-size: 11px; color: var(--st-text-3); text-align: center; white-space: nowrap; }
.sa__fail { margin: 8px 0; }
.sa__fail-l { display: flex; justify-content: space-between; font-size: 13px; }
.sa__fail-track { height: 6px; margin-top: 4px; border-radius: 3px; background: var(--st-bg-page); overflow: hidden; }
.sa__fail-bar { height: 100%; background: var(--st-danger); }
.sa__fail-bar.is-rate_limited { background: var(--st-warning); }
.sa__fail-bar.is-client_closed, .sa__fail-bar.is-other { background: var(--st-text-3); }
.sa__foot { margin-top: 8px; line-height: 20px; }
.sa__pos { position: relative; height: 6px; margin: 6px 0 4px; border-radius: 3px; background: linear-gradient(90deg, var(--st-success), var(--st-warning), var(--st-danger)); opacity: 0.8; max-width: 160px; }
.sa__pos-dot { position: absolute; top: -3px; width: 12px; height: 12px; margin-left: -6px; border-radius: 50%; background: var(--st-bg-card); border: 2px solid var(--st-text-1); }
.sa__hint { font-size: 13px; line-height: 20px; }
.sa__hints { margin: 8px 0; padding-left: 18px; font-size: 13px; line-height: 22px; }
.sa__d-h { display: flex; flex-direction: column; gap: 2px; }
.sa__d-sec { margin-top: 16px; }
.sa__d-links { display: flex; gap: 16px; margin-top: 16px; font-size: 13px; }
</style>
