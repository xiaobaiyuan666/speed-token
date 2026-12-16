<script setup lang="ts">
// 路由记录模型、统计期和选中的挂牌。买家人数取对应范围的服务端结果，不叠加各挂牌人数。
import { successPct } from '@/utils/trust'
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  getListingAnalytics,
  getSellerAnalytics,
  type AnalyticsListing,
  type SellerAnalytics,
  type SellerListingAnalytics,
} from '@/api/console/sell-analytics'
import { isApiError } from '@/api/errors'
import { useIsMobile } from '@/composables/viewport'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import { useSessionStore } from '@/stores/session'
import { positionTarget } from './SellerOverview/price-position'
import PositionDrawer from './SellerOverview/PositionDrawer.vue'
import Trend from './SellerAnalytics/Trend.vue'
import PriceChanges from './SellerAnalytics/PriceChanges.vue'
import BuyerReturns from './SellerAnalytics/BuyerReturns.vue'
import { qualityLink, ongoingLabel, recentLabel, recentPriority } from './Quality/links'
import { formatMoneyTrim, formatNumber, microToUnitPrice } from '@/utils/format'
import {
  bandColor,
  bandPos,
  analyticsOffer,
  failRatePpm,
  modelOptions,
  failShares,
  parseDays,
  pctOf,
  priceText,
  shareText,
  shareTone,
  repeatText,
} from './SellerAnalytics/analytics'

/** 首字延迟：没有数据时只写「—」，不带「毫秒」 */
function ms(v: number | null | undefined): string {
  return v === null || v === undefined ? '—' : `${v} 毫秒`
}
const route = useRoute()
const router = useRouter()
const mobile = useIsMobile()
const session = useSessionStore()
const days = computed(() => parseDays(route.query.days))
const model = computed(() => typeof route.query.model === 'string' ? route.query.model : '')
const detailID = computed(() => typeof route.query.listing === 'string' ? route.query.listing : '')
const showReturns = computed(() => route.query.returns === '1')
function toggleReturns() {
  void router.replace({ query: { ...route.query, returns: showReturns.value ? undefined : '1' } })
}
const data = ref<SellerAnalytics | null>(null)
const loading = ref(true)
const err = ref('')
const reload = ref(0)
const modelPage = ref(1)
const listingPage = ref(1)
const modelChoices = computed(() => modelOptions(data.value?.available_models ?? data.value?.models.map(m => m.model_code) ?? [], model.value))
const models = computed(() => [...(data.value?.models ?? [])].sort((a, b) => b.income_micros - a.income_micros))
const shownModels = computed(() => models.value.slice((modelPage.value - 1) * 6, modelPage.value * 6))
const ongoingOnly = ref(false)
const ongoing = computed(() => (data.value?.listings ?? []).filter(l => ongoingLabel(l.recent))
  .sort((a, b) => recentPriority(a.recent) - recentPriority(b.recent)))
const listings = computed(() => ongoingOnly.value && ongoing.value.length ? ongoing.value : (data.value?.listings ?? []))
const shownListings = computed(() => listings.value.slice((listingPage.value - 1) * 10, listingPage.value * 10))
watch(ongoingOnly, () => { listingPage.value = 1 })
watch([model, () => session.account?.id], () => { ongoingOnly.value = false })

function filter(next: { days?: number; model?: string }) {
  const window = next.days ?? days.value
  const code = next.model ?? model.value
  void router.replace({ query: { days: window === 7 ? undefined : String(window), model: code || undefined, returns: showReturns.value ? '1' : undefined } })
}

watch([days, model, reload, () => session.account?.id], async ([size, code], _, cleanup) => {
  const controller = new AbortController()
  const { signal } = controller
  cleanup(() => controller.abort())
  loading.value = true
  modelPage.value = listingPage.value = 1
  data.value = null
  err.value = ''
  try {
    const next = await getSellerAnalytics({ days: size, model: code }, { silent: true, signal })
    if (!signal.aborted) {
      data.value = next
      if (!ongoing.value.length) ongoingOnly.value = false
    }
  } catch (e) {
    if (!signal.aborted) err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    if (!signal.aborted) loading.value = false
  }
}, { immediate: true })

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
const detail = ref<SellerListingAnalytics | null>(null)
const eligibility = ref<SellEligibility>()
const dLoading = ref(false)
const dErr = ref('')
const dReload = ref(0)
const compare = ref(false)
const view = ref<'overview' | 'changes'>('overview')
const offer = computed(() => analyticsOffer(detail.value?.listing))
const editable = computed(() => offer.value && positionTarget(offer.value))
const frozen = computed(() => session.sellFrozen || !eligibility.value?.can_sell || !!eligibility.value.frozen)

watch([detailID, days, model, dReload, () => session.account?.id], async ([id, size, code], _, cleanup) => {
  const controller = new AbortController()
  const { signal } = controller
  cleanup(() => controller.abort())
  compare.value = false
  view.value = 'overview'
  dLoading.value = !!id
  detail.value = null
  dErr.value = ''
  eligibility.value = undefined
  if (!id) return
  try {
    const result = await getListingAnalytics(id, size, { silent: true, signal })
    if (signal.aborted || result.listing.listing_id !== id || (code && result.listing.model_code !== code)) return
    detail.value = result
    if (result.listing.status === 'listed') {
      void getEligibility({ signal }).then(value => {
        if (!signal.aborted) eligibility.value = value
      }).catch(() => { /* 状态未知时允许只读比价，禁用调价。 */ })
    }
  } catch (e) {
    if (!signal.aborted && !(isApiError(e) && e.status === 404)) dErr.value = isApiError(e) ? e.display : '加载失败，请重试'
  } finally {
    if (!signal.aborted) dLoading.value = false
  }
}, { immediate: true })

function openDetail(l: AnalyticsListing) {
  void router.replace({ query: { ...route.query, listing: l.listing_id } })
}
function closeDetail() {
  void router.replace({ query: { ...route.query, listing: undefined } })
}
</script>

<template>
  <div class="st-page sa">
    <PageHeader>
      <template #extra>
        <div class="sa__filters">
          <div class="sa__model">
            <a-select :model-value="model" @change="filter({ model: String($event || '') })"
              size="small" placeholder="全部模型" allow-clear allow-search aria-label="分析模型">
              <a-option value="">全部模型</a-option>
              <a-option v-for="m in modelChoices" :key="m" :value="m">{{ m }}</a-option>
            </a-select>
          </div>
          <a-radio-group :model-value="days" @change="filter({ days: Number($event) })" type="button" size="small">
            <a-radio :value="7">近 7 天</a-radio>
            <a-radio :value="30">近 30 天</a-radio>
          </a-radio-group>
        </div>
      </template>
    </PageHeader>
    <a-spin :loading="loading" class="sa__spin">
      <a-skeleton v-if="loading" animation><a-skeleton-line :rows="6" /></a-skeleton>
      <a-alert v-else-if="err" type="error" class="sa__block">{{ err }} <a-link @click="reload++">重试</a-link></a-alert>
      <template v-else-if="data">
        <div class="sa__scope">
          <span>{{ data.from }} 至 {{ data.to }} · 北京时间</span>
          <a-space>
            <a-button type="text" size="small" :aria-expanded="showReturns" @click="toggleReturns">{{ showReturns ? '收起回访' : '买家回访' }}</a-button>
            <a-link size="small" @click="reload++">刷新</a-link>
          </a-space>
        </div>
        <BuyerReturns v-if="showReturns && !detailID" :days="days" :model="model" :listings="data.listings" />
        <div v-if="data.demands?.responded" class="sa__scope sa__outcomes">
          <span>本期回应 <b>{{ formatNumber(data.demands.responded) }}</b> 条求购，其中 <b>{{ formatNumber(data.demands.charged) }}</b> 条按回应的报价成交</span>
          <a-tooltip content="按求购去重。只计回应有效期内，同一买家按该挂牌和价格版本发生过的正扣费。实际结算见对账单。">
            <span class="sa__muted" tabindex="0">统计口径</span>
          </a-tooltip>
        </div>
        <a-alert v-if="data.truncated" type="warning" class="sa__block">本次仅统计前 500 份挂牌，请按模型缩小范围。</a-alert>
        <EmptyState v-if="!data.listings.length" :title="model ? '该模型在统计期内没有可分析的挂牌' : '还没有可分析的挂牌'"
          :description="model ? '可查看全部模型，或调整统计周期。' : '上架后可在这里查看买家、收入和履约情况。'">
          <a-button v-if="model" size="small" @click="filter({ model: '' })">全部模型</a-button>
          <a-button v-else-if="!session.sellFrozen" type="primary" size="small" @click="router.push('/sell/new')">上架资产</a-button>
        </EmptyState>
        <template v-else>
          <div class="sa__kpis">
            <div class="sa__kpi">
              <div class="sa__kpi-l">成交收入</div>
              <div class="sa__kpi-v">{{ formatMoneyTrim(totals.income) }}</div>
              <span class="sa__muted">以对账单为准</span>
            </div>
            <div class="sa__kpi">
              <div class="sa__kpi-l">扣费买家</div>
              <div class="sa__kpi-v">{{ formatNumber(data.buyers?.paid) }}</div>
              <span class="sa__muted">请求 {{ formatNumber(totals.req) }} 次</span>
            </div>
            <div class="sa__kpi">
              <div class="sa__kpi-l">跨日复购</div>
              <div class="sa__kpi-v">{{ formatNumber(data.buyers?.repeat) }}</div>
              <span class="sa__muted">占扣费买家 {{ repeatText(data.buyers) }}</span>
            </div>
            <div class="sa__kpi">
              <div class="sa__kpi-l">路由份额</div>
              <div class="sa__kpi-v">{{ totals.cand ? pctOf(Math.floor((totals.sel * 1e6) / totals.cand)) : '—' }}</div>
              <span class="sa__muted">选中 {{ formatNumber(totals.sel) }} / 候选 {{ formatNumber(totals.cand) }}</span>
            </div>
          </div>
          <p class="sa__muted sa__foot">买家按当前范围内有正扣费的账号去重，含赠金。至少两天扣费计入跨日复购。各模型和挂牌分别去重，人数不能直接相加。</p>
          <!-- 趋势 + 失败 -->
          <div class="sa__grid">
            <div class="sa__panel">
              <Trend :rows="data.trend" />
            </div>
            <div class="sa__panel">
              <h3 class="sa__h">失败原因（{{ formatNumber(totals.fail) }} 次）</h3>
              <div v-if="!failAll.length" class="sa__muted">统计期内没有失败的调用。</div>
              <div v-for="f in failAll" :key="f.class" class="sa__fail">
                <div class="sa__fail-l"><span>{{ f.label }}</span><span class="sa__muted">{{ formatNumber(f.n) }} · {{ f.pct }}%</span></div>
                <div class="sa__fail-track"><div class="sa__fail-bar" :class="`is-${f.class}`" :style="{ width: `${f.pct}%` }" /></div>
              </div>
              <p class="sa__muted sa__foot">买家侧参数错误、请求过大、内容审核不计入。买家中途断开单独列出。</p>
            </div>
          </div>

          <!-- 按模型 -->
          <div class="sa__scope">
            <h3 class="sa__h">按模型</h3>
            <a-link v-if="model" @click="filter({ model: '' })">全部模型</a-link>
            <a-pagination v-else-if="models.length > 6" v-model:current="modelPage" :total="models.length" :page-size="6" size="small" simple />
          </div>
          <div class="sa__models">
            <div v-for="m in shownModels" :key="m.model_code" class="sa__card">
              <div class="sa__card-h">
                <span class="sa__mono">{{ m.model_code }}</span>
                <a-link v-if="!model" @click="filter({ model: m.model_code })">{{ m.listing_n }} 份挂牌 ›</a-link>
                <span v-else class="sa__muted">{{ m.listing_n }} 份挂牌</span>
              </div>
              <div class="sa__row"><span>扣费买家 / 跨日复购</span><b>{{ formatNumber(m.buyers?.paid) }} / {{ formatNumber(m.buyers?.repeat) }}</b></div>
              <div class="sa__row"><span>路由份额</span><b :class="`is-${shareTone(m.route)}`">{{ shareText(m.route) }}</b></div>
              <div class="sa__row"><span>占该模型全部选中</span><b>{{ pctOf(m.market_share_ppm) }}</b></div>
              <div class="sa__row">
                <span>价格位置</span>
                <span v-if="m.best_price"><a-tag size="small" :color="bandColor(m.best_price.band)">{{ m.best_price.band_label }}</a-tag></span>
                <span v-else class="sa__muted">暂无有效在售价格</span>
              </div>
              <div class="sa__row">
                <span>成功率 / 首字</span>
                <b>{{ successPct(m.quality.success_rate_ppm) }} / {{ ms(m.quality.ttft_p50_ms) }}</b>
              </div>
              <div class="sa__row"><span>成交收入</span><b>{{ formatMoneyTrim(m.income_micros) }}</b></div>
            </div>
          </div>

          <!-- 逐个挂牌 -->
          <div class="sa__listing-heading">
            <h3 class="sa__h">逐个挂牌</h3>
            <a-checkbox v-if="ongoing.length" v-model="ongoingOnly">仅看持续异常（{{ ongoing.length }}）</a-checkbox>
          </div>
          <p v-if="ongoing.length" class="sa__muted sa__quality-note">相邻两小时均触发同一提醒，优先排查加重的指标。筛选仅影响下方列表。</p>
          <div v-if="mobile" class="sa__models">
            <button v-for="x in shownListings" :key="x.listing_id" type="button" class="sa__card" @click="openDetail(x)">
              <span class="sa__card-h">{{ x.asset_name }} @{{ x.short_code }} <span>详情 ›</span></span>
              <span class="sa__muted">{{ x.model_code }} · {{ STATUS[x.status]?.label }}</span>
              <span v-if="recentLabel(x.recent)" class="sa__quality" :class="x.recent?.status">{{ recentLabel(x.recent) }}</span>
              <span class="sa__row"><span>成交收入</span><b>{{ formatMoneyTrim(x.income_micros) }}</b></span>
              <span class="sa__row"><span>扣费买家 / 跨日复购</span><b>{{ formatNumber(x.buyers?.paid) }} / {{ formatNumber(x.buyers?.repeat) }}</b></span>
              <span class="sa__row"><span>请求 / 失败</span><b>{{ formatNumber(x.quality.req_n) }} / {{ formatNumber(x.fail_n) }}</b></span>
            </button>
          </div>
          <a-table v-else :data="shownListings" row-key="listing_id" :pagination="false" :scroll="{ x: 1400 }" size="small">
            <template #columns>
              <a-table-column title="挂牌" :width="200" fixed="left">
                <template #cell="{ record }">
                  <div>{{ record.asset_name }}</div>
                  <div class="sa__muted"><span class="sa__mono">{{ record.short_code }}</span> · {{ record.model_code }}</div>
                  <a-tag size="small" :color="STATUS[record.status]?.color ?? 'gray'">{{ STATUS[record.status]?.label ?? record.status }}</a-tag>
                  <router-link v-if="recentLabel(record.recent)" :to="qualityLink(record.listing_id, 'changes')" class="sa__quality" :class="record.recent?.status">
                    {{ recentLabel(record.recent) }} ›
                  </router-link>
                </template>
              </a-table-column>
              <a-table-column title="扣费买家" :width="120">
                <template #cell="{ record }">
                  <div>{{ formatNumber(record.buyers?.paid) }} 人</div>
                  <div class="sa__muted">跨日复购 {{ formatNumber(record.buyers?.repeat) }} 人</div>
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
                  <span v-else class="sa__muted">暂无生效价</span>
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
                  <div>{{ formatMoneyTrim(record.income_micros) }}</div>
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
          <a-pagination v-if="listings.length > 10" v-model:current="listingPage" :total="listings.length" :page-size="10" size="small" simple />
          <p class="sa__muted sa__foot">
            路由份额按选中次数除以候选次数计算。同模型平均使用全市场该模型的选中和候选总次数计算。
            价格位置按综合单价（输入与输出权重为 {{ data.composite_weights.in }} : {{ data.composite_weights.out }}）与同模型在售挂牌比较，暂停中的挂牌按恢复在售时比较。
            成交收入为已计费调用的卖出收入，不含验真补偿、冲正与调整，以对账单为准。
          </p>
        </template>
      </template>
    </a-spin>

    <a-drawer :visible="!!detailID" width="min(560px, 100vw)" :footer="false" unmount-on-close @cancel="closeDetail">
      <template #title>挂牌经营分析</template>
      <a-spin :loading="dLoading" class="sa__spin">
        <a-skeleton v-if="dLoading" animation><a-skeleton-line :rows="6" /></a-skeleton>
        <a-alert v-else-if="!detail && dErr" type="error">
          {{ dErr }}
          <template #action><a-button size="mini" @click="dReload++">重试</a-button></template>
        </a-alert>
        <EmptyState v-else-if="!detail" compact title="没有找到这个挂牌" />
        <template v-else-if="detail">
          <div class="sa__d-h">
            <b>{{ detail.listing.asset_name }} · {{ STATUS[detail.listing.status]?.label }}</b>
            <span class="sa__muted"><span class="sa__mono">@{{ detail.listing.short_code }}</span> · {{ detail.listing.model_code }}</span>
            <span class="sa__muted">{{ detail.from }} 至 {{ detail.to }} · 北京时间</span>
          </div>
          <div class="sa__d-links">
            <a-button v-if="offer" type="primary" size="small" @click="compare = true">按量比价</a-button>
            <router-link :to="qualityLink(detail.listing.listing_id, detail.listing.recent ? 'changes' : 'all')">质量报告</router-link>
            <a-button type="text" size="small" :aria-expanded="showReturns" @click="toggleReturns">{{ showReturns ? '收起回访' : '买家回访' }}</a-button>
            <router-link v-if="editable && !frozen" :to="editable">去调价</router-link>
            <router-link v-else-if="!offer" to="/sell/listings">我的挂牌</router-link>
          </div>
          <router-link v-if="recentLabel(detail.listing.recent)" :to="qualityLink(detail.listing.listing_id, 'changes')" class="sa__quality" :class="detail.listing.recent?.status">
            {{ recentLabel(detail.listing.recent) }} · 核对近两小时 ›
          </router-link>
          <BuyerReturns v-if="showReturns" :days="days" :model="detail.listing.model_code" :listing-id="detailID" :listings="[detail.listing]" />
          <a-radio-group v-if="detail.price_changes?.length" v-model="view" class="sa__tabs" type="button" size="small">
            <a-radio value="overview">经营概况</a-radio>
            <a-radio value="changes">调价前后（{{ detail.price_changes.length }}）</a-radio>
          </a-radio-group>
          <p v-else-if="detail.price_changes" class="sa__muted">近 {{ detail.days }} 天没有可对比的相邻生效价。</p>
          <PriceChanges v-if="view === 'changes' && detail.price_changes?.length" :changes="detail.price_changes" />
          <template v-else>
            <div class="sa__row">
              <span>扣费买家 / 跨日复购</span>
              <b>{{ formatNumber(detail.listing.buyers?.paid) }} / {{ formatNumber(detail.listing.buyers?.repeat) }}（{{ repeatText(detail.listing.buyers) }}）</b>
            </div>
            <ul class="sa__hints">
              <li v-for="(h, i) in detail.listing.hints" :key="i">{{ h }}</li>
            </ul>
            <p class="sa__muted">{{ detail.notice }}</p>
            <div class="sa__row"><span>路由份额</span><b :class="`is-${shareTone(detail.listing.route)}`">{{ shareText(detail.listing.route) }}</b></div>
            <div class="sa__row"><span>价格位置</span><b>{{ detail.listing.price ? `${detail.listing.price.band_label}（${priceText(detail.listing.price)}）` : '暂无生效价' }}</b></div>
            <div class="sa__row"><span>请求 / 成功率</span><b>{{ formatNumber(detail.listing.quality.req_n) }} / {{ successPct(detail.listing.quality.success_rate_ppm) }}</b></div>
            <div class="sa__row"><span>首字延迟</span><b>{{ ms(detail.listing.quality.ttft_p50_ms) }}</b></div>
            <div class="sa__row"><span>成交收入</span><b>{{ formatMoneyTrim(detail.listing.income_micros) }}</b></div>

            <Trend class="sa__d-sec" :rows="detail.trend" />
            <div class="sa__scope sa__d-sec">
              <h3 class="sa__h">失败原因（{{ formatNumber(detail.listing.fail_n) }} 次）</h3>
              <router-link v-if="detail.listing.fail_n" :to="{ path: '/sell/quality', query: {
                tab: 'logs', listing_id: detail.listing.listing_id, from: detail.from, to: detail.to,
                analytics_days: String(detail.days), analytics_model: model || undefined,
              } }">查看本期失败调用</router-link>
            </div>
            <div v-if="!detail.listing.failures.length" class="sa__muted">统计期内没有失败的调用。</div>
            <div v-for="f in failShares(detail.listing.failures)" :key="f.class" class="sa__fail">
              <div class="sa__fail-l"><span>{{ f.label }}</span><span class="sa__muted">{{ formatNumber(f.n) }} · {{ f.pct }}%</span></div>
              <div class="sa__fail-track"><div class="sa__fail-bar" :class="`is-${f.class}`" :style="{ width: `${f.pct}%` }" /></div>
            </div>
          </template>
          <PositionDrawer v-if="compare && offer" :offers="[offer]" :initial="offer.id"
            :fee-rate="eligibility?.service_fee_ppm ?? null" :frozen="frozen" @close="compare = false" />
        </template>
      </a-spin>
    </a-drawer>
  </div>
</template>

<style scoped>
.sa { min-width: 0; }
.sa__scope { display: flex; justify-content: space-between; align-items: center; gap: 8px; color: var(--st-text-2); font-size: 13px; flex-wrap: wrap; }
.sa__outcomes { padding: 10px 0; margin-bottom: 8px; border-top: 1px solid var(--st-table-line); }
.sa__outcomes b { color: var(--st-text-1); }
.sa__scope:first-child { margin-bottom: 10px; }
.sa__scope :deep(.arco-pagination) { margin: 8px 0; }
.sa__spin { display: block; width: 100%; min-width: 0; overflow-wrap: anywhere; }
.sa__filters { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; }
.sa__model { width: 180px; }
.sa__block { margin-bottom: 12px; }
.sa__listing-heading { display: flex; align-items: baseline; flex-wrap: wrap; gap: 0 16px; }
.sa__quality-note { margin: 0 0 8px; }
.sa__quality { display: block; font-size: 12px; line-height: 1.6; color: var(--st-text-2); overflow-wrap: anywhere; white-space: normal; }
.sa__quality.attention { color: var(--st-warning); }
.sa__quality.improved { color: var(--st-success); }
.sa__h { margin: 16px 0 8px; font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.sa__muted { font-size: 12px; color: var(--st-text-3); }
.sa__mono { font-family: var(--st-mono); }
.sa__kpis { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 12px; }
.sa__kpi { padding: 12px 14px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); }
.sa__kpi-l { font-size: 12px; color: var(--st-text-3); }
.sa__kpi-v { margin: 6px 0; font-variant-numeric: tabular-nums; font-size: 18px; font-weight: 600; }
.sa__models { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 310px), 1fr)); gap: 12px; }
.sa__card { padding: 12px 14px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); display: flex; flex-direction: column; gap: 6px; }
button.sa__card { cursor: pointer; text-align: left; color: var(--st-text-1); }
button.sa__card .sa__card-h span { color: var(--st-primary-fill); flex: none; }
.sa__card-h { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px; font-weight: 600; }
.sa__row { display: flex; justify-content: space-between; gap: 12px; font-size: 13px; line-height: 22px; }
.sa__row > span:first-child { color: var(--st-text-3); flex: none; }
.sa__row b { font-weight: 500; text-align: right; }
.is-low { color: var(--st-danger); }
.is-high { color: var(--st-success); }
.sa__tone { margin-left: 4px; font-size: 12px; }
.sa__grid { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 12px; margin-top: 4px; }
@media (max-width: 900px) { .sa__grid { grid-template-columns: minmax(0, 1fr); } }
.sa__panel { min-width: 0; padding: 14px; border: 1px solid var(--st-border); border-radius: 6px; background: var(--st-bg-card); }
.sa__panel .sa__h { margin-top: 2px; }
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
.sa__tabs { margin-bottom: 12px; }
.sa__d-h { display: flex; flex-direction: column; gap: 2px; }
.sa__d-sec { margin-top: 16px; }
.sa__d-links { display: flex; gap: 16px; margin: 16px 0; font-size: 13px; align-items: center; flex-wrap: wrap; }
@media (min-width: 970px) {
  .sa__models .sa__card:only-child { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); column-gap: 40px; }
  .sa__card:only-child .sa__card-h { grid-column: 1 / -1; }
}
@media (max-width: 820px) {
  .sa__kpis { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
  .sa__kpi { padding: 10px; }
  .sa__kpi-v { font-size: 16px; }
  .sa :deep(.st-page-header__row) { flex-wrap: wrap; gap: 8px; }
  .sa :deep(.st-page-header__extra) { width: 100%; min-width: 0; }
  .sa__filters { width: 100%; }
  .sa__model { flex: 1 1 112px; min-width: 0; }
}
@media (max-width: 420px) {
  .sa__panel, .sa__card { padding: 10px; }
  .sa__row { flex-wrap: wrap; gap: 2px 6px; }
}
</style>
