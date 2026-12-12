<script setup lang="ts">
/**
 * 模型详情（分默认层与卖家报价层）
 * - 默认层：模型头（GET /api/market/models/{code}）、预计单价卡 + 24h 成功率、首字延迟两张质量卡、来源说明一行、隐私提示条，
 *   右侧「接入这个模型」面板（吸顶；窄屏 < 1100px 放在质量卡之后、来源说明和页签之前）：ModelDetail/QuickBuyPanel.vue
 * - 预计单价区间：游客用报价接口的 smart_range；登录用户用面板接口按账号设置算好的区间（面板 range-change 交上来，切换「只用官方直连」时跟着变）
 * - 页头卡之后是「供应与报价」卡——选择供应方式（ModelDetail/SupplyMode.vue）+ 卖家报价表（GET /api/market/models/{code}/quotes，
 *   含平台实测归纳三家、条件筛选，ModelDetail/QuotesTable.vue）。报价表不再放在页签里：多家同台比价是平台的主要价值。
 * - 页签：模型说明 → 趋势 → 可用性指标
 * 查询参数：buy=1 让面板获得焦点；listing=短码 直接选用指定挂牌并滚到报价表；view=market 滚到报价表。
 */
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
import { formatLatency } from '@/utils/format'
import { DEGRADE_PPM, ppmPercent, usePrivacyNotice, useWatchlist, vendorInitial } from './Hall/shared'
import { DISCOUNT_HELP, discountText, needsRefReview, rowDiscount } from '@/utils/discount'
import PrivacyBar from './Hall/PrivacyBar.vue'
import QuotesTable from './ModelDetail/QuotesTable.vue'
import SupplyMode from './ModelDetail/SupplyMode.vue'
import { sellerGroupLabel } from '@/utils/seller-group'
import QuickBuyPanel from './ModelDetail/QuickBuyPanel.vue'
import MetricsTab from './ModelDetail/MetricsTab.vue'
import ModelInfoTab from './ModelDetail/ModelInfoTab.vue'
import TrendPanel from './ModelDetail/TrendPanel.vue'
import PriceChangesNotice from './ModelDetail/PriceChangesNotice.vue'
import { filingText, NO_FILING_HELP, NO_FILING_LABEL, refPriceBasis, refPriceLabel } from '@/utils/legal'
import { CAPABILITY_LABEL, ORIGIN_LABEL_FULL, shortTokens } from './ModelDetail/labels'
import { isEmbedLike, kindBillingNote, kindLabel, kindTagColor } from '@/utils/model-kind'
import { emptyRangeHint, pickShownRange, type PanelRangeState } from './ModelDetail/priceRange'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const { isWatched, toggle: toggleWatch } = useWatchlist()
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
const pinned = ref<string | null>(null)
const panelRange = ref<PanelRangeState | null>(null)

const quotesRef = ref<HTMLElement | null>(null)
/** 带 ?listing= 或 ?view=market 进来的（老链接、可信报告页跳回、市场视图）滚到报价表 */
const wantsQuotes = () => (typeof route.query.listing === 'string' && !!route.query.listing) || route.query.view === 'market'

async function loadQuotes(silent = false) {
  quotesLoading.value = !silent
  try {
    quotes.value = await getQuotes(code.value, undefined, { silent: true })
  } catch (e) {
    if (!silent && !quotes.value) loadError.value = isApiError(e) ? e.display : '报价加载失败'
  } finally {
    quotesLoading.value = false
  }
}

async function load() {
  loading.value = true
  notFound.value = false
  loadError.value = ''
  model.value = null
  quotes.value = null
  panelRange.value = null
  tab.value = 'info'
  try {
    const [m] = await Promise.all([getModel(code.value, { silent: true }), loadQuotes()])
    model.value = m
  } catch (e) {
    if (isApiError(e) && e.status === 404) notFound.value = true
    else loadError.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    loading.value = false
  }
  if (model.value) {
    await nextTick()
    if (wantsQuotes()) quotesRef.value?.scrollIntoView({ block: 'start' })
    const listing = typeof route.query.listing === 'string' ? route.query.listing : ''
    const qs = quotes.value as Quotes | null
    if (listing && qs?.items.some((q) => q.short_code === listing && !q.mine)) onBuy(listing)
    else if (route.query.buy === '1') panelRef.value?.focus()
  }
}
watch(code, () => code.value && load(), { immediate: true })

// 登录态变化（登录 / 退出）后重读报价，刷新「我的」标记和可命中区间
watch(
  () => session.loggedIn,
  () => model.value && loadQuotes(true),
)

function onBuy(short: string) {
  pinned.value = short
  panelRef.value?.pin(short)
}
/** 「我要卖这个模型」（卖出入口跟着报价区走，去掉页头那一处）：未登录先登录并回到本页；已开通卖出进上架资产（带上本模型），未开通进卖家中心开通引导 */
function goSell() {
  if (!session.loggedIn) router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })
  else router.push(sellEntry(session.canSell, code.value))
}
/** 来源说明、涨价预告里的「查看各卖家报价 ›」：滚到报价表 */
function showQuotes() {
  quotesRef.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
/** 供应方式：可调用的挂牌、选定挂牌的名称；「指定卖家」卡在还没选时默认选用最低价的一家 */
const callable = computed(() => items.value.filter((q) => !q.mine && q.can_buy))
const pinnedLabel = computed(() => {
  const q = items.value.find((x) => x.short_code === pinned.value)
  return q ? sellerGroupLabel(q) : ''
})
function pinDefault() {
  const q = callable.value.find((x) => x.is_lowest) ?? callable.value[0]
  if (q) onBuy(q.short_code)
}
function unpin() {
  pinned.value = null
  panelRef.value?.unpin()
}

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
const items = computed(() => quotes.value?.items ?? [])
const shown = computed(() => pickShownRange(session.loggedIn, panelRange.value, quotes.value?.smart_range ?? null))
/** 区间为空时的说法：在售挂牌全是本人的先说这个，否则按面板交来的原因 */
const emptyHint = computed(() => emptyRangeHint(items.value.length > 0 && items.value.every((q) => q.mine), panelRange.value?.cause))
/**
 * 该模型只有「买家承担附加量」的挂牌、账号没允许时，价格卡直接给「允许附加提示词的挂牌」按钮
 * （原来只有「修改设置」链接，要到路由配置的高级设置里找开关）。确认框写明每次多付多少，确认后调账号级开关，面板重新读取。
 */
const overheadBlocked = computed(() => shown.value.personal && !shown.value.range && panelRange.value?.cause === 'overhead')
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
const officialCount = computed(() => stats.value?.official_count ?? 0)
const relayCount = computed(() => Math.max(0, (stats.value?.listing_count ?? 0) - officialCount.value))
const crumbs = computed(() => ['模型', model.value?.model_code ?? code.value])
</script>

<template>
  <div class="st-page md">
    <PageHeader :title="model?.model_code ?? code" :breadcrumb="crumbs">
      <template #title-extra>
        <a-tooltip :content="isWatched(code) ? '取消自选' : session.loggedIn ? '加入自选（同步到账号）' : '加入自选（保存在本浏览器，登录后同步到账号）'" mini>
          <span class="md__star" :class="{ on: isWatched(code) }" role="button" @click="toggleWatch(code)">
            <IconStarFill v-if="isWatched(code)" /><IconStar v-else />
          </span>
        </a-tooltip>
      </template>
      <template #extra>
        <!-- 接口参考与 @短码指定挂牌的写法 -->
        <a-button type="text" @click="router.push('/docs/routing#pin')">接入文档</a-button>
        <a-button type="text" @click="router.push('/hall')">‹ 全部模型</a-button>
        <!-- 在线体验（对话模型；选了指定挂牌时带上短码）。未登录由路由守卫跳登录 -->
        <a-button v-if="model && !isEmbedLike(model.kind)" @click="router.push({ path: '/playground', query: { model: model.model_code, listing: pinned || undefined } })">在线体验</a-button>
      </template>
    </PageHeader>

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

    <div v-else-if="model" class="md__body">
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
        <div class="md__stats">
          <!-- 预计单价：智能路由按实际命中的挂牌计费，只写区间、不写统一价 -->
          <div class="md__stat md__price">
            <div class="md__stat-label">预计单价 <span class="md__unit">¥ / 百万 tokens</span></div>
            <template v-if="shown.range">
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

      <aside class="md__right">
        <QuickBuyPanel
          :key="panelKey"
          ref="panelRef"
          :model-code="model.model_code"
          :quotes="items"
          :guest-range="quotes?.smart_range ?? null"
          :logged-in="session.loggedIn"
          :privacy-text="privacyText"
          @pinned-change="(s) => (pinned = s)"
          @range-change="(r) => (panelRange = r)"
        />
      </aside>

      <!-- 隐私提示条用后台正式文案，默认折成首行 +「展开」；来源说明（居间模式，按挂牌计，不写「N 个卖家」） -->
      <p class="md__source">
        <!-- 只有一个挂牌时不写「智能路由自动选择」「各卖家报价」 -->
        <template v-if="(stats?.listing_count ?? 0) === 1">
          当前由 1 个<Term k="挂牌" />供应（{{ officialCount ? '官方直连' : '中转' }}），按该挂牌的价格计费。
          <a-link :hoverable="false" class="md__source-link" @click="showQuotes">查看该挂牌 ›</a-link>
        </template>
        <template v-else>
          由 {{ stats?.listing_count ?? 0 }} 个<Term k="挂牌" />供应（<Term k="官方直连" /> {{ officialCount }} · <Term k="中转" /> {{ relayCount }}），平台<Term k="智能路由" />自动选择，按实际命中的挂牌计费。
          <a-link :hoverable="false" class="md__source-link" @click="showQuotes">查看各卖家报价 ›</a-link>
        </template>
      </p>

      <div class="md__privacy"><PrivacyBar fold /></div>
      <!-- 本模型在售挂牌的涨价预告（没有时不占位） -->
      <PriceChangesNotice :model-code="model.model_code" compact @open="showQuotes" />

      <!-- 供应方式 + 卖家报价（原「卖家报价」页签的内容提到页头卡之后） -->
      <div ref="quotesRef" class="st-card md__supply">
        <SupplyMode
          :model-code="model.model_code"
          :pinned="pinned"
          :pinned-label="pinnedLabel"
          :callable="callable.length"
          :logged-in="session.loggedIn"
          @pin="pinDefault"
          @unpin="unpin"
        />
        <div class="md__quotes-head">
          <span class="md__quotes-title">{{ items.length === 1 ? '供应挂牌' : `卖家报价（${items.length}）` }}</span>
          <a-link :hoverable="false" class="md__sell" @click="goSell">我要卖这个模型</a-link>
        </div>
        <PriceChangesNotice :model-code="model.model_code" />
        <QuotesTable
          :items="items"
          :loading="quotesLoading"
          :selected="pinned"
          :kind="model.kind"
          :ref-basis="refBasis"
          :relay-hint="'请求内容会经过该卖家的中转站及其上游，平台无法保证这些环节不留存。'"
          @buy="onBuy"
          @sell="goSell"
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
.md__star { color: var(--st-text-4); cursor: pointer; font-size: 18px; display: inline-flex; }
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
.md__head { grid-area: head; }
.md__source { grid-area: source; }
.md__privacy { grid-area: privacy; min-width: 0; }
.md__left { grid-area: tabs; min-width: 0; padding-top: 8px; }
.md__supply { grid-area: supply; min-width: 0; padding: 16px 18px; display: flex; flex-direction: column; gap: 12px; }
.md__quotes-head { display: flex; align-items: center; justify-content: space-between; margin-top: 4px; }
.md__quotes-title { font-size: 15px; font-weight: 600; }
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
