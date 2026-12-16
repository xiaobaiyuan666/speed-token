<script setup lang="ts">
/** 报价选择存在当前模型的 URL 上，供登录、实名和体验页往返。账号偏好只在明确确认后修改。 */
import { successFromProbe, successShown, ttftFromProbe, ttftShown } from '@/utils/quality'
import { computed, h, nextTick, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { putRouting } from '@/api/console/routing'
import Term from '@/components/Term.vue'
import { useRoute, useRouter } from 'vue-router'
import { IconStar, IconStarFill } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { getModel, getQuotes, type ModelDetail, type Quotes } from '@/api/market'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { sellEntry } from '@/stores/workbench'
import { saveMarketTrial } from '../user/SellEntry/trial'
import type { Workload } from './ModelDetail/quoteEstimate'
import { formatLatency, formatMoneyTrim } from '@/utils/format'
import { DEGRADE_PPM, ppmPercent, usePrivacyNotice, useWatchlist, vendorInitial } from './Hall/shared'
import WatchAlerts from './Hall/WatchAlerts.vue'
import BuyerDemands from './Hall/BuyerDemands.vue'
import WatchSyncNotice from './Hall/WatchSyncNotice.vue'
import { DISCOUNT_HELP, discountText, needsRefReview, rowDiscount } from '@/utils/discount'
import PrivacyBar from './Hall/PrivacyBar.vue'
import QuotesTable from './ModelDetail/QuotesTable.vue'
import SupplyMode from './ModelDetail/SupplyMode.vue'
import { platform, quoteIssue, supplyChoice, supplyQuery, type SupplyChoice } from './ModelDetail/supply'
import { offerChange, reviewedOffer } from './ModelDetail/record'
import { quoteSupplyText, sellerGroupLabel } from '@/utils/seller-group'
import QuickBuyPanel from './ModelDetail/QuickBuyPanel.vue'
import MetricsTab from './ModelDetail/MetricsTab.vue'
import ModelInfoTab from './ModelDetail/ModelInfoTab.vue'
import TrendPanel from './ModelDetail/TrendPanel.vue'
import { getUpcomingRaises, type UpcomingRaise } from '@/api/price-changes'
import PriceChangesNotice from './ModelDetail/PriceChangesNotice.vue'
import { filingText, NO_FILING_HELP, NO_FILING_LABEL, refPriceBasis, refPriceLabel } from '@/utils/legal'
import { CAPABILITY_LABEL, ORIGIN_LABEL_FULL, shortTokens } from './ModelDetail/labels'
import { isEmbedLike, kindBillingNote, kindLabel, kindTagColor, normKind } from '@/utils/model-kind'
import { emptyRangeHint, pickShownRange, type PanelRangeState } from './ModelDetail/priceRange'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const { isWatched, toggle: toggleWatch, storageText, syncing } = useWatchlist()
const { text: privacyText } = usePrivacyNotice()

type Tab = 'info' | 'trend' | 'metrics'
const code = computed(() => String(route.params.modelCode ?? ''))
const model = ref<ModelDetail | null>(null)
const quotes = ref<Quotes | null>(null)
const loading = ref(true)
const quotesLoading = ref(false)
const notFound = ref(false)
const loadError = ref('')
const tab = ref<Tab>('info')
const panelRef = ref<InstanceType<typeof QuickBuyPanel> | null>(null)
const choice = computed(() => supplyChoice(route.query))
const pinned = computed(() => choice.value.kind === 'pin' ? choice.value.listing : null)
const items = computed(() => quotes.value?.items ?? [])
const selected = computed(() => items.value.find(q => q.short_code === pinned.value))
const reviewed = ref<unknown>(null)
const lastPlatform = ref(platform())
// 同一模型改回平台选择时恢复临时排序。指定挂牌不会把排序带进调用。
watch([code, choice, () => session.account?.id], ([model, next, owner], previous) => {
  if (next.kind === 'platform') lastPlatform.value = next
  else if (previous[0] !== model || previous[2] !== owner) lastPlatform.value = platform()
}, { immediate: true })
watch([code, pinned], () => {
  const previous = router.options.history.state?.reviewedOffer
  reviewed.value = pinned.value ? previous : null
}, { immediate: true })
watch(selected, row => {
  if (!reviewed.value && row) reviewed.value = reviewedOffer(row)
})
const changed = computed(() => selected.value ? offerChange(reviewed.value, reviewedOffer(selected.value), formatMoneyTrim) : '')
const issue = computed(() => {
  if (!quotes.value && loadError.value) return '暂时无法读取报价，请重试。'
  return quoteIssue(choice.value, items.value) || changed.value
})
const panelBlocked = ref(false)
const panelError = ref('')
function updatePanelStatus(busy: boolean, error: string) {
  panelBlocked.value = busy || !!error
  panelError.value = error
}
const tableRef = ref<InstanceType<typeof QuotesTable> | null>(null)
const quoteList = ref<HTMLElement | null>(null)
const panelRange = ref<PanelRangeState | null>(null)

const quotesRef = ref<HTMLElement | null>(null)
/** 带 ?listing= 或 ?view=market 进来的（老链接、可信报告页跳回、市场视图）滚到报价表 */
const wantsQuotes = () => (typeof route.query.listing === 'string' && !!route.query.listing) || route.query.view === 'market'

// 页首、列表共用一份调价预告。跨过生效时间时重读现价，不在前端直接套用预告。
const notice = ref<{ items: UpcomingRaise[]; total: number }>({ items: [], total: 0 })
watch(quotes, async (value, _, onCleanup) => {
  notice.value = { items: [], total: 0 }
  if (!value?.items?.length) return
  const controller = new AbortController()
  let timer: ReturnType<typeof setTimeout> | undefined
  onCleanup(() => {
    controller.abort()
    clearTimeout(timer)
  })
  const result = await getUpcomingRaises({ model: code.value, page_size: 5 }, { signal: controller.signal, silent: true }).catch(() => null)
  if (!result?.items?.length || controller.signal.aborted) return
  const now = Date.now()
  const items = result.items.filter(row => row.model_code === code.value && Date.parse(row.effective_from) > now)
  if (!items.length) return
  notice.value = { items, total: result.total - result.items.length + items.length }
  const until = Date.parse(items[0].effective_from)
  function check() {
    const remaining = until - Date.now()
    if (remaining > 0) timer = setTimeout(check, Math.min(remaining, 2_147_483_647))
    else {
      notice.value = { items: [], total: 0 }
      if (!quotesLoading.value) void loadQuotes()
    }
  }
  check()
})

let quoteRequest = 0
async function loadQuotes(silent = false) {
  const request = ++quoteRequest
  quotesLoading.value = !silent
  try {
    const result = await getQuotes(code.value, undefined, { silent: true })
    if (request !== quoteRequest) return
    loadError.value = ''
    quotes.value = result
  } catch (e) {
    if (request === quoteRequest && (!silent || !quotes.value)) {
      quotes.value = null
      loadError.value = isApiError(e) ? e.display : '报价加载失败'
    }
  } finally {
    if (request === quoteRequest) quotesLoading.value = false
  }
}

let modelRequest = 0
async function load() {
  const request = ++modelRequest
  updatePanelStatus(false, '')
  loading.value = true
  notFound.value = false
  loadError.value = ''
  model.value = null
  quotes.value = null
  panelRange.value = null
  tab.value = 'info'
  try {
    const [m] = await Promise.all([getModel(code.value, { silent: true }), loadQuotes()])
    if (request !== modelRequest) return
    model.value = m
  } catch (e) {
    if (request !== modelRequest) return
    if (isApiError(e) && e.status === 404) notFound.value = true
    else loadError.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    if (request === modelRequest) loading.value = false
  }
  if (model.value) {
    await nextTick()
    if (route.query.buy === '1' && !issue.value) panelRef.value?.focus()
    else if (wantsQuotes() || (items.value.length && choice.value.kind === 'pick')) showQuotes()
  }
}
watch(code, () => code.value && load(), { immediate: true })

// 登录态变化（登录 / 退出）后重读报价，刷新「我的」标记和可命中区间
watch(
  () => session.loggedIn,
  () => model.value && loadQuotes(true),
)

async function choose(next: SupplyChoice) {
  if (next.kind === 'platform' && choice.value.kind !== 'platform') next = lastPlatform.value
  const row = next.kind === 'pin' ? items.value.find(q => q.short_code === next.listing) : null
  const stamp = row ? reviewedOffer(row) : null
  await router.replace({ path: route.path, query: { ...route.query, ...supplyQuery(next) }, hash: route.hash,
    state: { reviewedOffer: stamp }, force: !!row && !!changed.value })
  // 重新选用同一短码时地址不变，路由不会触发监听。
  if (row && row.short_code === pinned.value) reviewed.value = stamp
}
function openDemand() {
  void router.replace({ path: route.path, query: { ...route.query, demand: 'new' }, hash: route.hash })
}
// 留下需求页历史，便于比较多家报价。此处只选择本次页面的报价，不更改账号偏好。
async function inspectDemandQuote(short: string, latest: Quotes, focus: boolean) {
  const row = latest.items.find(q => q.short_code === short)
  if (!row || latest.model_code !== code.value) return
  ++quoteRequest
  quotesLoading.value = false
  loadError.value = ''
  quotes.value = latest
  const stamp = reviewedOffer(row)
  await router.push({ path: route.path, query: { ...route.query, ...supplyQuery({ kind: 'pin', listing: short }),
    demand: undefined, buy: focus ? '1' : undefined }, hash: route.hash, state: { reviewedOffer: stamp } })
  if (pinned.value !== short || code.value !== latest.model_code) return
  reviewed.value = stamp
  await nextTick()
  if (focus) panelRef.value?.focus()
  else showQuotes()
}
async function onBuy(short: string) {
  await choose({ kind: 'pin', listing: short })
  panelRef.value?.focus()
}
async function browse() {
  if (choice.value.kind === 'platform') await choose({ kind: 'pick' })
  quoteList.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
function showSelf() {
  tableRef.value?.showSelf()
  quoteList.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
function tryOnline() {
  if (issue.value || panelBlocked.value) return
  void router.push({ path: '/playground', query: { model: code.value, ...supplyQuery(choice.value) },
    state: { reviewedOffer: selected.value ? reviewedOffer(selected.value) : null } })
}
// 仅在主动上架时携带当前模型的公开试算量，切换模型即清空。
const trial = ref<Workload | null>(null)
watch(code, () => { trial.value = null })
function goSell(usage = trial.value) {
  const id = usage ? saveMarketTrial(code.value, session.account?.id ?? '', usage) : undefined
  const target = sellEntry(session.canSell, code.value, id)
  if (!session.loggedIn) router.push({ path: '/login', query: { mode: 'code', redirect: router.resolve(target).fullPath } })
  else router.push(target)
}
/** 来源说明、涨价预告里的「查看各卖家报价 ›」：滚到报价表 */
function showQuotes() {
  quotesRef.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
const callable = computed(() => items.value.filter((q) => !q.mine && q.can_buy))
const pinnedLabel = computed(() => selected.value && !issue.value ? sellerGroupLabel(selected.value) : '')

const caps = computed(() =>
  Object.entries(model.value?.capabilities ?? {})
    .filter(([k, v]) => v && k !== 'messages_native')
    .map(([k]) => CAPABILITY_LABEL[k] ?? k),
)
const stats = computed(() => model.value?.stats)
/** 划线参考价的出处说明；为 null 时不显示划线价。在售最低低于 1 折时参考价待人工复核，同样不显示、不比较 */
const refBasis = computed(() => (needsRefReview(rowDiscount(stats.value)) ? null : refPriceBasis(model.value)))
/** 价格下方的短标签「官方参考价 · 采集日期」，完整出处放悬停 */
const refLabel = computed(() => (refBasis.value ? refPriceLabel(model.value) : null))
const quoteSupply = computed(() => quoteSupplyText(items.value))
const shown = computed(() => pickShownRange(session.loggedIn, panelRange.value, quotes.value?.smart_range ?? null))
/** 区间为空时的说法：在售挂牌全是本人的先说这个，否则按面板交来的原因 */
const emptyHint = computed(() => emptyRangeHint(items.value.length > 0 && items.value.every((q) => q.mine), panelRange.value?.cause))
/**
 * 该模型只有「买家承担附加量」的挂牌、账号没允许时，价格卡直接给「允许附加提示词的挂牌」按钮
 * （原来只有「修改设置」链接，要到路由配置的高级设置里找开关）。确认框写明每次多付多少，确认后调账号级开关，面板重新读取。
 */
const overheadBlocked = computed(() => items.value.length > 0 && shown.value.personal && !shown.value.range && panelRange.value?.cause === 'overhead')
const overheadCostText = computed(() => {
  const qs = items.value.filter((q) => q.overhead_bearer === 'buyer' && !q.mine)
  if (!qs.length) return ''
  const lo = Math.min(...qs.map((q) => q.per_request_overhead_micros ?? 0))
  const hi = Math.max(...qs.map((q) => q.per_request_overhead_max_micros ?? q.per_request_overhead_micros ?? 0))
  const y = (m: number) => `¥${(m / 1_000_000).toFixed(m >= 10_000 ? 2 : 4)}`
  return y(lo) === y(hi) ? `每次约多付 ${y(lo)}` : `每次约多付 ${y(lo)}，最多 ${y(hi)}` // 四舍五入后相同只写一个
})
const panelKey = ref(0)
const allowingOverhead = ref(false)
function allowOverhead() {
  Modal.warning({
    title: '允许附加提示词的挂牌？',
    hideCancel: false,
    okText: '允许',
    cancelText: '取消',
    width: 520,
    content: () =>
      h('div', { style: 'font-size:13px;line-height:22px' }, [
        h('p', { style: 'margin:0' }, '该模型目前只有上游会附加固定提示词的挂牌。允许后，附加提示词产生的输入 Token 将计入费用' + (overheadCostText.value ? `（${overheadCostText.value}）` : '') + '。'),
        h('p', { style: 'margin:6px 0 0;color:var(--st-text-3)' }, '对账户下所有 API Key 生效，可随时在「路由配置 › 高级设置」关闭。'),
      ]),
    onOk: async () => {
      allowingOverhead.value = true
      try {
        await putRouting({ allow_overhead: true }, { silent: true })
        Message.success('已允许附加提示词的挂牌，1 分钟内生效')
        panelRange.value = null
        panelKey.value++
      } catch {
        Message.error('保存失败，请重试')
      } finally {
        allowingOverhead.value = false
      }
    },
  })
}
const officialCount = computed(() => items.value.filter(q => q.source_tag === 'official').length)
const relayCount = computed(() => items.value.length - officialCount.value)
const crumbs = computed(() => ['模型', model.value?.model_code ?? code.value])
</script>

<template>
  <div class="st-page md">
    <PageHeader :title="model?.model_code ?? code" :breadcrumb="crumbs">
      <template #title-extra>
        <a-tooltip v-if="model" :content="isWatched(code) ? '取消自选' : '加入自选（' + storageText + '）'" mini>
          <button type="button" class="md__star" :class="{ on: isWatched(code) }" :disabled="syncing"
            :aria-pressed="isWatched(code)" aria-label="自选模型" @click="toggleWatch(code)">
            <IconStarFill v-if="isWatched(code)" /><IconStar v-else />
          </button>
        </a-tooltip>
        <WatchAlerts v-if="model && items.length && isWatched(code)" />
      </template>
      <template #extra>
        <!-- 接口参考与 @短码指定挂牌的写法 -->
        <a-button type="text" @click="router.push('/docs/routing#pin')">接入文档</a-button>
        <a-button type="text" @click="router.push('/hall')">‹ 全部模型</a-button>
        <!-- 在线体验（对话模型；选了指定挂牌时带上短码）。未登录由路由守卫跳登录 -->
        <a-button v-if="model && items.length && !isEmbedLike(model.kind)" :disabled="!!issue || panelBlocked" @click="tryOnline">在线体验</a-button>
      </template>
    </PageHeader>
    <BuyerDemands :model-code="code" :kind="model ? normKind(model.kind) : undefined" :max-output="model?.max_output_tokens" @quote="inspectDemandQuote" />

    <WatchSyncNotice />
    <a-skeleton v-if="loading" animation class="st-card"><a-skeleton-line :rows="8" /></a-skeleton>

    <div v-else-if="notFound" class="st-card">
      <EmptyState title="模型不存在或已下架" :description="`没有找到「${code}」，可能已停用。`">
        <a-button type="primary" @click="router.push('/hall')">全部模型</a-button>
      </EmptyState>
    </div>

    <div v-else-if="loadError && !model" class="st-card">
      <EmptyState title="加载失败" :description="loadError">
        <a-button type="primary" @click="load">重试</a-button>
      </EmptyState>
    </div>

    <div v-else-if="model" class="md__body" :class="{ 'md__body--solo': !items.length }">
      <!-- 模型头 + 价格卡 + 质量卡 -->
      <div class="st-card md__head">
        <div class="md__head-main">
          <span class="md__icon">{{ vendorInitial(model.vendor) }}</span>
          <div>
            <div class="md__name">
              <span class="st-num">{{ model.model_code }}</span>
              <span class="md__display">{{ model.display_name }}</span>
              <!-- 向量 / 重排模型标类型 -->
              <a-tag v-if="kindTagColor(model.kind)" size="small" :color="kindTagColor(model.kind)">{{ kindLabel(model.kind) }}模型</a-tag>
            </div>
            <!-- 规格一项一格，不再连成一句；备案信息挪到下面标签行的末尾（仍按公示，没有的照旧标出来） -->
            <div class="md__meta">
              <span>{{ model.vendor }}</span>
              <span>{{ ORIGIN_LABEL_FULL[model.origin] ?? model.origin }}</span>
              <span>上下文 <b class="st-num">{{ shortTokens(model.context_length) }}</b></span>
              <span>最大输出 <b class="st-num">{{ shortTokens(model.max_output_tokens) }}</b></span>
            </div>
          </div>
        </div>
        <div class="md__caps">
          <a-tag v-for="c in caps" :key="c" size="small" class="st-tag st-tag--gray">{{ c }}</a-tag>
          <span class="md__ifaces">
            支持接口：<template v-if="model.interfaces.chat_completions">chat/completions</template
            ><template v-if="model.interfaces.chat_completions && model.interfaces.messages"> · </template
            ><template v-if="model.interfaces.messages">messages</template
            ><!-- 对话模型都能调 /v1/responses（有原生挂牌直通，否则平台转换） --><template v-if="!isEmbedLike(model.kind) && model.interfaces.chat_completions"> · responses</template
            ><template v-if="model.interfaces.embeddings">embeddings</template
            ><template v-if="model.interfaces.rerank">rerank</template>
            <template v-if="isEmbedLike(model.kind)"> · {{ kindBillingNote(model.kind) }}</template>
          </span>
          <!-- 公示所用模型的备案号或上线编号（网信办 2026-01-09 公告）；没有的标出来 -->
          <span class="md__filing">
            <template v-if="filingText(model.filing_no)">备案号 / 上线编号 <span class="st-num">{{ filingText(model.filing_no) }}</span></template>
            <a-tooltip v-else :content="NO_FILING_HELP" mini><a-tag size="small" color="orangered">{{ NO_FILING_LABEL }}</a-tag></a-tooltip>
          </span>
        </div>
        <div v-if="items.length" class="md__stats">
          <!-- 预计单价：智能路由按实际命中的挂牌计费，只写区间、不写统一价 -->
          <div class="md__stat md__price">
            <div class="md__stat-label">{{ pinned ? '所选报价' : choice.kind === 'pick' ? '待选报价' : '平台选择 · 预计单价' }} <span class="md__unit">¥ / 百万 tokens</span></div>
            <div v-if="choice.kind === 'pick'" class="md__price-empty">{{ callable.length ? '选定后显示该报价的单价' : issue }}</div>
            <div v-else-if="pinned && issue" class="md__price-empty">{{ issue }}</div>
            <div v-else-if="selected" class="md__price-row">
              输入 <UnitPrice :value="selected.price_in_micros_per_m" bare primary />
              <template v-if="!isEmbedLike(model.kind)">· 输出 <UnitPrice :value="selected.price_out_micros_per_m" bare primary /></template>
            </div>
            <template v-else-if="shown.range">
              <div class="md__price-row">
                输入 <span class="md__price-v"><UnitPrice :value="shown.range.in_min_micros_per_m" bare primary /><template v-if="shown.range.in_max_micros_per_m !== shown.range.in_min_micros_per_m">–<UnitPrice :value="shown.range.in_max_micros_per_m" bare primary /></template></span>
                <template v-if="!isEmbedLike(model.kind)">· 输出 <span class="md__price-v"><UnitPrice :value="shown.range.out_min_micros_per_m" bare primary /><template v-if="shown.range.out_max_micros_per_m !== shown.range.out_min_micros_per_m">–<UnitPrice :value="shown.range.out_max_micros_per_m" bare primary /></template></span></template>
              </div>
            </template>
            <div v-else-if="shown.personal" class="md__price-empty">
              {{ emptyHint.text }}
              <a-button v-if="overheadBlocked" size="mini" type="primary" class="md__allow" :loading="allowingOverhead" @click="allowOverhead">允许附加提示词的挂牌</a-button>
              <router-link v-else-if="emptyHint.to" :to="emptyHint.to" class="md__link">{{ emptyHint.link }}</router-link>
              <div v-if="overheadBlocked && overheadCostText" class="md__allow-note">{{ overheadCostText }}</div>
            </div>
            <div v-else class="md__price-empty">当前没有可命中的挂牌</div>
            <!-- （明码标价规定第 16、17、19 条）：划线参考价标采集日期，来源与汇率口径放悬停；取不到的不显示划线价 -->
            <div v-if="refBasis" class="md__stat-foot">
              <a-tooltip :content="refBasis" mini>
                <span><UnitPrice :value="model.ref_price_in_micros_per_m" bare strike /> / <UnitPrice :value="model.ref_price_out_micros_per_m" bare strike /></span>
              </a-tooltip>
              <!-- 「X 折」代替「省 N%」 -->
              <a-tooltip v-if="discountText(rowDiscount(stats))" :content="`在售最低价挂牌对比官方参考价。${DISCOUNT_HELP}`" mini>
                <span class="md__save">在售最低 {{ discountText(rowDiscount(stats)) }}</span>
              </a-tooltip>
              <a-tooltip :content="refBasis" mini>
                <div class="md__ref-basis">{{ refLabel }}</div>
              </a-tooltip>
            </div>
            <div class="md__stat-foot">
              按实际命中的挂牌计费，单价不超过限价上限 输入 <UnitPrice :value="model.price_cap_in_micros_per_m" bare /> · 输出
              <UnitPrice :value="model.price_cap_out_micros_per_m" bare />
            </div>
          </div>
          <div class="md__stat">
            <div class="md__stat-label">24h 成功率</div>
            <div
              class="md__stat-value st-num"
              :class="{ warn: (successShown(stats) ?? DEGRADE_PPM) < DEGRADE_PPM }"
            >
              {{ ppmPercent(successShown(stats)) }}
            </div>
            <!-- 买家样本不足时用验真探测的结果补位，并写明来源 -->
            <div v-if="successFromProbe(stats)" class="md__stat-foot">来自平台验真探测（近 24 小时 {{ stats?.probe_n_24h }} 次）；买家请求样本充足后改用买家请求的数据</div>
            <div v-else class="md__stat-foot">{{ successShown(stats) == null ? '样本不足，暂无数据' : '近 24 小时买家请求，不含验真与抽检' }}</div>
          </div>
          <div class="md__stat">
            <div class="md__stat-label">首字延迟</div>
            <div class="md__stat-value st-num">{{ formatLatency(ttftShown(stats)) }}</div>
            <div class="md__stat-foot">近 24 小时一般延迟（中位数 P50）{{ ttftFromProbe(stats) ? '，来自平台验真的流式探测' : '' }}</div>
          </div>
        </div>
      </div>

      <aside v-if="items.length" class="md__right">
        <QuickBuyPanel
          :key="panelKey"
          ref="panelRef"
          :model-code="model.model_code"
          :quotes="items"
          :guest-range="quotes?.smart_range ?? null"
          :logged-in="session.loggedIn"
          :privacy-text="privacyText"
          :choice="choice"
          :kind="model.kind"
          :issue="issue"
          @try-online="tryOnline"
          @browse="browse"
          @self="showSelf"
          @platform="choose(platform())"
          @refresh="loadQuotes()"
          @status="updatePanelStatus"
          @range-change="(r) => (panelRange = r)"
        />
      </aside>

      <p v-if="items.length && choice.kind !== 'pick'" class="md__source">
        <!-- 只有一个挂牌时不写「智能路由自动选择」「各卖家报价」 -->
        <template v-if="choice.kind !== 'platform'">
          {{ issue || ('已选 ' + pinnedLabel + ' · ' + pinned) }}
          <a-link :hoverable="false" class="md__source-link" @click="showQuotes">查看报价 ›</a-link>
        </template>
        <template v-else-if="items.length === 1">
          当前由 1 个<Term k="挂牌" />供应（{{ officialCount ? '官方直连' : '中转' }}），按该挂牌的价格计费。
          <a-link :hoverable="false" class="md__source-link" @click="showQuotes">查看该挂牌 ›</a-link>
        </template>
        <template v-else>
          由 {{ items.length }} 个<Term k="挂牌" />供应（<Term k="官方直连" /> {{ officialCount }} · <Term k="中转" /> {{ relayCount }}），平台<Term k="智能路由" />自动选择，按实际命中的挂牌计费。
          <a-link :hoverable="false" class="md__source-link" @click="showQuotes">查看各卖家报价 ›</a-link>
        </template>
      </p>

      <div class="md__privacy"><PrivacyBar fold /></div>
      <!-- 本模型在售挂牌的涨价预告（没有时不占位） -->
      <PriceChangesNotice :model-code="model.model_code" v-bind="notice" compact @open="showQuotes" />

      <!-- 供应方式 + 卖家报价（原「卖家报价」页签的内容提到页头卡之后） -->
      <div ref="quotesRef" class="st-card md__supply">
        <SupplyMode v-if="items.length" :choice="choice" :pinned-label="pinnedLabel" :callable="callable.length" @choose="choose" @browse="browse" />
        <a-alert v-if="choice.kind === 'pin' && (issue || panelError) && quotes" type="warning">
          {{ issue || panelError }}
          <template #action><a-link @click="choose(platform())">{{ items.length ? '平台选择' : '取消指定' }}</a-link></template>
        </a-alert>
        <a-alert v-if="!quotes && loadError" type="error">
          {{ loadError }}
          <template #action><a-button size="mini" :loading="quotesLoading" @click="loadQuotes()">重试</a-button></template>
        </a-alert>
        <div v-else-if="quotes && !items.length" class="md__waiting">
          <div>
            <b>{{ code }} · 暂无在售报价</b>
            <p v-if="isWatched(code)">已加入自选。{{ storageText }}</p>
            <p v-else>{{ session.loggedIn ? '' : '登录并' }}加入自选后，可设置恢复供应和降价提醒。</p>
          </div>
          <a-button v-if="!isWatched(code)" type="primary" :loading="syncing" @click="toggleWatch(code)">加入自选</a-button>
          <a-button v-else type="primary" @click="router.push('/hall?view=market&watch=1')">查看自选</a-button>
          <WatchAlerts v-if="isWatched(code)" />
          <a-button @click="openDemand">发布需求</a-button>
          <a-link @click="goSell()">我要卖这个模型</a-link>
          <a-link :disabled="quotesLoading" @click="loadQuotes()">刷新报价</a-link>
        </div>
        <div v-if="items.length" ref="quoteList" class="md__quotes-head">
          <span class="md__quotes-title">卖家报价（{{ quoteSupply }}）</span>
          <a-link :hoverable="false" class="md__demand" @click="openDemand">发布需求</a-link>
          <a-link :hoverable="false" class="md__sell" @click="goSell()">{{ trial ? '带试算用量上架' : '我要卖这个模型' }}</a-link>
        </div>
        <PriceChangesNotice :model-code="model.model_code" v-bind="notice" />
        <QuotesTable
          v-if="items.length"
          ref="tableRef"
          :items="items"
          :loading="quotesLoading"
          :selected="changed ? null : pinned"
          :kind="model.kind"
          :max-output="model.max_output_tokens"
          :ref-basis="refBasis"
          :relay-hint="'请求内容会经过该卖家的中转站及其上游，平台无法保证这些环节不留存。'"
          @buy="onBuy"
          @sell="goSell"
          @refresh="loadQuotes()"
          @trial="trial = $event"
        />
      </div>

      <div class="st-card md__left">
        <a-tabs v-model:active-key="tab" lazy-load>
          <a-tab-pane key="info" title="模型说明">
            <ModelInfoTab :model="model" />
          </a-tab-pane>
          <a-tab-pane key="trend" title="趋势">
            <TrendPanel :model-code="model.model_code" />
          </a-tab-pane>
          <a-tab-pane key="metrics" title="可用性指标">
            <MetricsTab :model-code="model.model_code" :quotes="items" :active="tab === 'metrics'" />
          </a-tab-pane>
        </a-tabs>
      </div>
    </div>
  </div>
</template>

<style scoped>
.md__star { background: none; border: none; padding: 3px; color: var(--st-text-4); cursor: pointer; font-size: 18px; display: inline-flex; }
.md__star.on { color: var(--st-warning); }
.md__head { display: flex; flex-direction: column; gap: 12px; min-width: 0; }
.md__ref-basis { font-size: 11px; color: var(--st-text-4, var(--st-text-3)); }
.md__head-main { display: flex; align-items: center; gap: 12px; }
.md__icon {
  width: 40px;
  height: 40px;
  border-radius: 8px;
  background: var(--st-primary-light);
  color: var(--st-primary-fill);
  font-size: 20px;
  font-weight: 600;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.md__name { font-size: 18px; font-weight: 600; display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 10px; }
.md__display { font-size: 13px; font-weight: 400; color: var(--st-text-3); }
.md__save { font-size: 11px; line-height: 18px; padding: 0 6px; border-radius: 4px; color: var(--st-success); background: var(--st-success-light); margin-left: 6px; }
.md__meta { display: flex; flex-wrap: wrap; gap: 2px 0; margin-top: 2px; font-size: 13px; line-height: 20px; color: var(--st-text-3); }
.md__meta > span + span::before { content: ''; display: inline-block; width: 1px; height: 10px; margin: 0 10px; background: var(--st-table-line, var(--color-border-2)); }
.md__meta b { font-weight: 500; color: var(--st-text-1); }
.md__filing { margin-left: auto; font-size: 12px; color: var(--st-text-4, var(--st-text-3)); white-space: nowrap; }
.md__caps { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.md__ifaces { font-size: 12px; color: var(--st-text-3); margin-left: 8px; }
.md__stats {
  display: grid;
  grid-template-columns: minmax(0, 2.2fr) repeat(2, minmax(0, 1fr));
  border: 1px solid var(--st-table-line);
  border-radius: 6px;
}
.md__stat { padding: 10px 16px; border-left: 1px solid var(--st-table-line); display: flex; flex-direction: column; gap: 2px; }
.md__stat:first-child { border-left: none; }
.md__stat-label { font-size: 12px; color: var(--st-text-3); }
.md__stat-value { font-size: 20px; line-height: 28px; font-family: var(--st-mono); }
.md__stat-foot { font-size: 11px; color: var(--st-text-3); line-height: 18px; }
.md__unit { font-size: 11px; color: var(--st-text-4); margin-left: 4px; }
.md__price-row { font-size: 13px; color: var(--st-text-2); line-height: 28px; }
.md__price-v { font-size: 18px; font-family: var(--st-mono); }
.md__price-empty { font-size: 13px; color: var(--st-warning); line-height: 28px; }
.md__link { color: var(--st-primary-fill); text-decoration: none; margin-left: 6px; }
.warn { color: var(--st-warning); }
.md__source { margin: 0; font-size: 13px; color: var(--st-text-2); line-height: 22px; }
.md__source-link { font-size: 13px; }
.md__sell { font-size: 13px; margin-right: 4px; }
/* 宽屏：左列页头卡 → 来源说明 → 隐私提示条 → 页签，右列面板吸顶；窄屏（< 1100px）：页头卡 → 面板 → 来源说明 → 提示条 → 页签 */
.md__body {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 360px;
  grid-template-areas:
    'head panel'
    'supply panel'
    'source panel'
    'privacy panel'
    'tabs panel';
  grid-template-rows: auto auto auto auto 1fr;
  gap: 16px;
  align-items: start;
}
.md__body.md__body--solo { grid-template-columns: minmax(0, 1fr); grid-template-areas: 'head' 'supply' 'privacy' 'tabs'; grid-template-rows: auto; }
.md__waiting { display: flex; align-items: center; flex-wrap: wrap; gap: 12px 18px; }
.md__waiting div { margin-right: auto; overflow-wrap: anywhere; }
.md__waiting p { color: var(--st-text-2); font-size: 13px; margin: 6px 0 0; }
.md__head { grid-area: head; }
.md__source { grid-area: source; }
.md__privacy { grid-area: privacy; min-width: 0; }
.md__left { grid-area: tabs; min-width: 0; padding-top: 8px; }
.md__supply { scroll-margin-top: 76px; grid-area: supply; min-width: 0; padding: 16px 18px; display: flex; flex-direction: column; gap: 12px; }
.md__quotes-head { scroll-margin-top: 80px; display: flex; flex-wrap: wrap; gap: 6px; align-items: center; justify-content: space-between; margin-top: 4px; }
.md__quotes-title { font-size: 15px; font-weight: 600; }
.md__demand { margin-left: auto; }
.md__right { grid-area: panel; position: sticky; top: 16px; }
@media (max-width: 1100px) {
  .md__body {
    grid-template-columns: minmax(0, 1fr);
    grid-template-areas: 'head' 'supply' 'panel' 'source' 'privacy' 'tabs';
    grid-template-rows: none;
  }
  .md__right { position: static; }
}
@media (max-width: 640px) {
  .md__stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .md__price { grid-column: 1 / -1; border-bottom: 1px solid var(--st-table-line); }
  .md__stat:nth-child(2) { border-left: none; }
}
.md__allow { margin-left: 6px; }
.md__allow-note { font-size: 12px; color: var(--st-text-3); margin-top: 4px; }
</style>
