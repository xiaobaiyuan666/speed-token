<script setup lang="ts">
import { PER_REQUEST_NOTE } from '@/utils/legal' // 「每次约 ¥x」说明计算方式（价格行为规则第 12 条）
import type { TableSortable } from '@arco-design/web-vue'
/**
 * 页签「挂牌报价」：默认按综合单价升序（同价按 24h 成功率降序，后端已排好），列头可切换输入价、输出价、成功率、延迟排序。
 * 来源筛选、隐藏降权只影响展示，不影响右侧面板的路由设置。
 * 本人挂牌：「选用」置灰，悬停提示「不能调用自己的挂牌」。
 * 「附加提示词」列：纯净计费显示标签；附加提示词由买家承担显示「每次 +min～max 输入 token / 约 ¥期望值」，
 * 附加量不固定的另标「不固定」；悬停看最高成本、缓存命中、可用上下文与公示中的变更。
 * 「只看纯净计费」与来源筛选一样只影响展示；最低价高亮直接用后端 is_lowest（只在纯净计费挂牌里取）。
 * （卖家逐行对比）：「较官方」列（显示「X 折」：discount_tenths，旧缓存按 save_vs_ref_ppm 换算，null 显示「—」）、「吞吐」列（24h，悬停看 7 天与样本数）、
 * 「24h 可用性」色条、「数据政策」列（未声明显示「未声明」）。列多了以后表格在卡片内横向滚动，卖家列固定在左侧。
 * 卖家列显示「卖家名 · 分组名」；同一卖家（seller_fold_key）的行放在一起，超过 1 行时默认只显示当前排序下最靠前的一行
 * （默认排序即最低价），点「展开同一卖家的其他挂牌」看全部；当前选中的挂牌不会被收起。
 * 卖家列显示卖家等级标（点击进该挂牌的可信报告 /trust/{短码}），点击「履约与价格」核对样本和现价。
 * （卖家变多后的区分）：表格上方「平台实测归纳」三张卡（SellerPicks.vue）；工具栏改为「按在意的条件筛选」
 * （官方直连、声明不留存、纯净计费、支持缓存、优选卖家、企业实名，多选取交集，只影响展示；取代原来的来源单选、只看纯净计费、卖家等级下拉）；
 * 卖家列多一行与众不同之处（在哪一项上第一，或近 7 天样本较少）；操作列按钮叫「选用」（原「指定此挂牌」）。口径见 picks.ts。
 */
import { computed, ref } from 'vue'
import { IconUser, IconUserGroup } from '@arco-design/web-vue/es/icon'
import SourceTag from '@/components/SourceTag.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import { supplierLine, type QuoteRow } from '@/api/market'
import { formatLatency, formatNumber, formatTokens } from '@/utils/format'
import { isEmbedLike } from '@/utils/model-kind'
import { OVERHEAD_UNSTABLE_HELP, cacheHitText, formatPerRequest, overheadSpan, pendingBearerText, perRequestText } from '@/utils/overhead'
import { DEGRADE_PPM, TPS_HELP, ppmPercent, tpsText } from '../Hall/shared'
import { DISCOUNT_HELP, discountText, rowDiscount } from '@/utils/discount'
import VerifyBadge from './VerifyBadge.vue'
import QuoteEstimator from './QuoteEstimator.vue'
import type { Workload } from './quoteEstimate'
import UptimeBar from '@/components/UptimeBar.vue'
import ProbeMark from '@/components/ProbeMark.vue'
import { shownQuality } from '@/utils/quality'
import DataPolicyBrief from '@/components/DataPolicyBrief.vue'
import GradeTag from '@/components/GradeTag.vue'
import CapBadges from '@/components/CapBadges.vue'
import { ttftPromiseText } from '@/utils/caps'
import OfferDrawer from './OfferDrawer.vue'
import SellerPicks from './SellerPicks.vue'
import { TRAITS, filterAlternatives, distinctText, enoughBuyerSamples, matchTraits, pickSellers, traitCounts, type TraitKey } from './picks'
import { SELLER_GROUP_TITLE, foldBySeller, foldToggleText, sellerGroupLabel, toggleFold, type FoldMeta } from '@/utils/seller-group'

// kind：模型类型；向量 / 重排模型的输出价列显示「—（不计费）」，不显示 0.00
// refBasis：官方参考价的出处说明（utils/legal.ts refPriceBasis）；为 null 时不做「较官方价」比较（没有来源、采集日期或汇率的参考价不拿来比）
const props = defineProps<{
  items: QuoteRow[]
  loading: boolean
  selected?: string | null
  relayHint: string
  kind?: string | null
  maxOutput?: number | null
  refBasis?: string | null
}>()
const embed = computed(() => isEmbedLike(props.kind))
const emit = defineEmits<{ refresh: []; buy: [shortCode: string]; sell: [usage?: Workload]; trial: [usage: Workload | null] }>()

const inspected = ref<QuoteRow | null>(null)
const hideDegraded = ref(false)
const filtersOpen = ref(false)
/** 条件筛选：选中的条件取交集 */
const traits = ref<TraitKey[]>([])
function toggleTrait(k: TraitKey) {
  traits.value = traits.value.includes(k) ? traits.value.filter((x) => x !== k) : [...traits.value, k]
}
const filtering = computed(() => !!traits.value.length || hideDegraded.value)
const counts = computed(() => traitCounts(rows.value))
const choices = computed(() => filtering.value ? filterAlternatives(props.items, traits.value, hideDegraded.value) : [])
function showSelf() {
  filtersOpen.value = true
  if (!traits.value.includes('self')) traits.value.push('self')
}
defineExpose({ showSelf })
/** 推荐、估价和表格使用同一批筛选结果。 */
const picks = computed(() => pickSellers(rows.value))
const filteredOut = computed(() => props.selected && props.items.some((q) => q.short_code === props.selected)
  && !rows.value.some((q) => q.short_code === props.selected))
/**
 * 默认只显示比价最需要的几列：卖家、输入/输出价、较官方价、成功率、出字速度、操作。
 * 其余（短码、缓存价、附加提示词、状态、吞吐、可用性、数据政策、验真）点「显示全部指标」再看，选择记在本浏览器。
 */
/** 工具调用正确率低于它标橙（与路由降位线的默认值一致） */
const TOOL_WARN_PPM = 970_000
const MORE_KEY = 'st.quotes.moreCols'
function readMore() {
  try {
    return localStorage.getItem(MORE_KEY) === '1'
  } catch {
    return false
  }
}
const moreCols = ref(readMore())
function setMore(v: boolean | (string | number | boolean)[]) {
  moreCols.value = !!v
  try {
    localStorage.setItem(MORE_KEY, moreCols.value ? '1' : '0')
  } catch {
    /* 存不了就只在本次生效 */
  }
}
const reportTo = (q: QuoteRow) => `/trust/${encodeURIComponent(q.short_code)}`
/** 首字延迟提示：7 天值；卖家有承诺时加「承诺 vs 实测」 */
function ttftTip(r: QuoteRow): string {
  const d7 = shownQuality(r, 'ttft', '7d')
  const base = `7 天：${formatLatency(d7.value)}${d7.probe ? '（平台探测）' : ''}`
  const p = r.promise?.ttft_p50_ms
  return p?.declared ? `${base}；${ttftPromiseText(p, r.promise?.ttft_source)}` : base
}

function successTip(r: QuoteRow): string {
  const d7 = shownQuality(r, 'success', '7d')
  return `7 天：${ppmPercent(d7.value)}${d7.probe ? '（平台探测）' : ''}`
}

function isBuyer(q: QuoteRow) {
  return q.overhead_bearer === 'buyer'
}
/** 悬停说明：实测附加量区间、每次固定成本（期望值与最高）、缓存命中、可用上下文、公示中的变更 */
function overheadTip(q: QuoteRow): string {
  const parts: string[] = []
  const span = overheadSpan(q.overhead_min_tokens, q.overhead_in_tokens)
  if (isBuyer(q)) {
    if (q.overhead_in_tokens) {
      const cache = cacheHitText(q.overhead_cache_hit_ppm, q.overhead_cache_source)
      parts.push(
        `上游每次附加约 ${span} 输入 token，计入你的费用（${perRequestText(q.per_request_overhead_micros, q.per_request_overhead_max_micros)}，${PER_REQUEST_NOTE}` +
          `${cache ? `；${cache}` : '；按全价估算，上游命中缓存时更低'}）。默认智能路由不选这类挂牌，需在「路由配置 › 高级设置」中允许或用「模型名@短码」指定。`,
      )
    } else parts.push('附加提示词由买家承担（平台实测中）。')
  } else {
    parts.push(q.overhead_in_tokens ? `上游每次附加约 ${span} 输入 token，由平台扣除、不计入你的费用。` : '平台实测没有附加提示词，或附加部分由平台扣除、不计费。')
  }
  if (q.overhead_unstable) parts.push(OVERHEAD_UNSTABLE_HELP)
  if (q.overhead_in_tokens && q.available_context_tokens !== null && q.available_context_tokens !== undefined)
    parts.push(`可用上下文约 ${formatTokens(q.available_context_tokens)} token（按附加量上限扣）。`)
  const pend = pendingBearerText(q.overhead_bearer_pending, q.overhead_bearer_effective_at)
  if (pend) parts.push(`${pend}（公示中）。`)
  return parts.join('')
}

type SortField = '' | 'in' | 'out' | 'success' | 'ttft' | 'tps'
const sort = ref<SortField>('')
const order = ref<'asc' | 'desc'>('asc')
const GET: Record<Exclude<SortField, ''>, (q: QuoteRow) => number | null> = {
  in: (q) => q.price_in_micros_per_m,
  out: (q) => q.price_out_micros_per_m,
  success: (q) => q.success_rate_24h_ppm,
  ttft: (q) => q.ttft_p50_24h_ms,
  tps: (q) => q.out_tps_24h_milli ?? null,
}

const rows = computed(() => {
  const list = props.items.filter((q) => {
    if (hideDegraded.value && q.quality_tier !== 'normal') return false
    return matchTraits(q, traits.value)
  })
  if (!sort.value) return list
  const get = GET[sort.value]
  const dir = order.value === 'asc' ? 1 : -1
  return [...list].sort((a, b) => {
    const va = get(a)
    const vb = get(b)
    if (va === null && vb === null) return 0
    if (va === null) return 1
    if (vb === null) return -1
    return (va - vb) * dir || a.composite_micros_per_m - b.composite_micros_per_m
  })
})

/** 同一卖家折叠：展开的组记 seller_fold_key，只在本页有效 */
const expanded = ref<Set<string>>(new Set())
const folded = computed(() => foldBySeller(rows.value, expanded.value, props.selected))
const allRows = computed(() => folded.value.map((x) => x.row))
/**
 * 卖家多了以后默认只列前 ROWS_DEFAULT 行（当前排序下最靠前的），其余点「查看全部」；
 * 选中的挂牌排在后面时不收起（否则选了看不到）。
 */
const ROWS_DEFAULT = 8
const showAll = ref(false)
const clipped = computed(
  () => !showAll.value && allRows.value.length > ROWS_DEFAULT && !allRows.value.slice(ROWS_DEFAULT).some((r) => r.short_code === props.selected),
)
const tableRows = computed(() => (clipped.value ? allRows.value.slice(0, ROWS_DEFAULT) : allRows.value))
const foldMeta = computed(() => new Map<string, FoldMeta>(folded.value.map((x) => [x.row.short_code, x.meta])))
const hasGroups = computed(() => props.items.some((q) => !!q.group_name))
function foldText(q: QuoteRow): string {
  const m = foldMeta.value.get(q.short_code)
  return m ? foldToggleText(m) : ''
}
function onToggleFold(q: QuoteRow) {
  const m = foldMeta.value.get(q.short_code)
  if (m) expanded.value = toggleFold(expanded.value, m.key)
}
/** 「较官方价」列：有参考价出处才默认显示 */
const showRef = computed(() => !!props.refBasis || moreCols.value)
/** 表格内容宽度 = 各列宽度之和（默认列：卖家、输入价、输出价、[较官方价]、成功率、首字延迟、吞吐、工具调用、操作） */
const scrollX = computed(() => (moreCols.value ? 1556 : (hasGroups.value ? 168 : 136) + 80 + 80 + (showRef.value ? 64 : 0) + 80 + 76 + 76 + 92 + 76))

function sortable(field: Exclude<SortField, ''>): TableSortable {
  return {
    sortDirections: ['ascend', 'descend'] as ('ascend' | 'descend')[],
    sorter: true,
    sortOrder: (sort.value === field ? (order.value === 'asc' ? 'ascend' : 'descend') : '') as TableSortable['sortOrder'],
  }
}
function onSorter(dataIndex: string, direction: string) {
  if (!direction) {
    sort.value = ''
    return
  }
  sort.value = dataIndex as SortField
  order.value = direction === 'ascend' ? 'asc' : 'desc'
}

const TIER: Record<string, { label: string; cls: string }> = {
  normal: { label: '正常', cls: 'ok' },
  degraded: { label: '降权', cls: 'warn' },
  fallback: { label: '备用', cls: 'bad' },
}

function rowClass(record: QuoteRow) {
  return [
    record.quality_tier !== 'normal' ? 'is-degraded' : '',
    record.short_code === props.selected ? 'is-selected' : '',
    foldMeta.value.get(record.short_code)?.child ? 'is-fold-child' : '',
  ].join(' ')
}
</script>

<template>
  <div class="qt">
    <div class="qt__bar">
      <QuoteEstimator :quotes="rows" :max-output="maxOutput" :embed="embed" :selected="selected" :loading="loading"
        @refresh="emit('refresh')" @buy="emit('buy', $event)" @sell="emit('sell', $event)" @trial="emit('trial', $event)" />
      <a-button v-if="items.length > 1 || filtering" size="small" :aria-expanded="filtersOpen" @click="filtersOpen = !filtersOpen">
        {{ filtersOpen ? '收起筛选' : '筛选报价' }}{{ filtering ? ' (' + (traits.length + Number(hideDegraded)) + ')' : '' }}
      </a-button>
      <a-link v-if="filtering" @click="traits = []; hideDegraded = false">清除筛选</a-link>
      <span class="qt__hint">{{ sort ? '按所选列排序' : '按综合单价升序' }} · ¥ / 百万 Token</span>
    </div>
    <div v-if="(items.length > 1 || filtering) && filtersOpen" class="qt__bar">
      <span class="qt__label">可选报价</span>
      <a-tooltip v-for="t in TRAITS" :key="t.key" :content="t.hint" mini>
        <button type="button" class="qt__chip" :class="{ on: traits.includes(t.key) }" :aria-pressed="traits.includes(t.key)" @click="toggleTrait(t.key)">
          {{ t.label }}<span class="qt__chip-n st-num">{{ counts[t.key] }}</span>
        </button>
      </a-tooltip>
      <a-checkbox v-model="hideDegraded">隐藏降权</a-checkbox>
    </div>
    <div v-else-if="filtering" class="qt__bar">
      <button v-for="t in TRAITS.filter(t => traits.includes(t.key))" :key="t.key" type="button"
        class="qt__chip on" :aria-label="'取消' + t.label" @click="toggleTrait(t.key)">{{ t.label }} ×</button>
      <button v-if="hideDegraded" type="button" class="qt__chip on" @click="hideDegraded = false">隐藏降权 ×</button>
    </div>
    <p v-if="filteredOut" class="qt__hint">
      当前筛选不包含已选报价 {{ selected }}，原选择仍保留。
    </p>
    <div v-if="!loading && choices.length" class="qt__recover" role="status">
      <span>当前条件下没有可选报价</span>
      <button v-for="choice in choices" :key="choice.labels.join(',')" type="button"
        @click="traits = choice.keep; hideDegraded = choice.hideDegraded">
        取消「{{ choice.labels.join('」「') }}」可选 {{ choice.count }} 份
      </button>
    </div>
    <p v-else-if="!loading && !tableRows.length" class="qt__hint">当前没有可选报价。</p>
    <SellerPicks :picks="picks" :filtered="filtering" :selected="selected" :embed="embed" @inspect="inspected = $event" @buy="(c) => emit('buy', c)" />
    <div v-if="tableRows.length" class="qt__columns">
      <a-checkbox :model-value="moreCols" @change="setMore">显示全部指标</a-checkbox>
    </div>
    <a-table v-if="tableRows.length || loading"
      :data="tableRows"
      row-key="short_code"
      :loading="loading"
      :pagination="false"
      :bordered="false"
      :row-class="rowClass"
      :scroll="{ x: scrollX }"
      size="medium"
      @sorter-change="onSorter"
    >
      <template #columns>
        <a-table-column :title="hasGroups ? SELLER_GROUP_TITLE : '卖家'" :width="hasGroups ? 168 : 136" fixed="left">
          <template #cell="{ record }">
            <div class="qt__seller">
              <div class="qt__seller-name">
                <a-tooltip :content="record.seller_kyc_type === 'enterprise' ? '企业实名' : '个人实名'" mini>
                  <IconUserGroup v-if="record.seller_kyc_type === 'enterprise'" class="qt__kyc" />
                  <IconUser v-else class="qt__kyc" />
                </a-tooltip>
                <router-link v-if="record.seller_ref" class="qt__name" :to="{ name: 'seller-storefront', params: { sellerRef: record.seller_ref } }"
                  :title="'查看卖家店铺 · ' + sellerGroupLabel(record as QuoteRow)">{{ sellerGroupLabel(record as QuoteRow) }}</router-link>
                <span v-else class="qt__name" :title="sellerGroupLabel(record as QuoteRow)">{{ sellerGroupLabel(record as QuoteRow) }}</span>
              </div>
              <a v-if="foldText(record as QuoteRow)" class="qt__fold" role="button" @click.stop="onToggleFold(record as QuoteRow)">
                {{ foldText(record as QuoteRow) }}
              </a>
              <div class="qt__tags">
                <a-tooltip v-if="record.source_tag === 'relay'" :content="relayHint">
                  <span><SourceTag :source="record.source_tag" :self-operated="record.self_operated" :mine="record.mine" /></span>
                </a-tooltip>
                <SourceTag v-else :source="record.source_tag" :self-operated="record.self_operated" :mine="record.mine" />
                <span v-if="record.self_operated" class="qt__gift">可用赠送余额</span>
                <a-tooltip v-if="!moreCols && isBuyer(record as QuoteRow)" :content="overheadTip(record as QuoteRow)" mini>
                  <span class="qt__gift is-warn">附加提示词另计</span>
                </a-tooltip>
              </div>
              <div class="qt__tags"><GradeTag :badge="record.seller_grade" :to="reportTo(record as QuoteRow)" /></div>
              <div v-if="record.capabilities" class="qt__tags"><CapBadges :view="record.capabilities" /></div>
              <div v-if="distinctText(record as QuoteRow, picks)" class="qt__distinct">{{ distinctText(record as QuoteRow, picks) }}</div>
              <!-- 近 7 天调用次数（样本够才写，没量时不写 0） -->
              <div v-if="enoughBuyerSamples(record as QuoteRow)" class="qt__distinct">近 7 天 {{ formatNumber(record.sample_n_7d) }} 次调用</div>
              <div v-if="record.self_operated && record.supplier" class="qt__supplier" :title="supplierLine(record.supplier)">{{ supplierLine(record.supplier) }}</div>
              <button type="button" class="qt__report" @click.stop="inspected = record as QuoteRow">履约与价格 ›</button>
            </div>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" title="短码" :width="94">
          <template #cell="{ record }">
            <CopyText :text="record.short_code" />
            <div><router-link :to="reportTo(record as QuoteRow)" class="qt__report">可信报告</router-link></div>
          </template>
        </a-table-column>
        <a-table-column title="输入价" data-index="in" :width="80" align="right" :sortable="sortable('in')">
          <template #cell="{ record }">
            <span class="qt__price" :class="{ lowest: record.is_lowest }"><UnitPrice :value="record.price_in_micros_per_m" bare /></span>
          </template>
        </a-table-column>
        <a-table-column title="输出价" data-index="out" :width="80" align="right" :sortable="embed ? undefined : sortable('out')">
          <template #cell="{ record }">
            <span v-if="embed" class="qt__na">—（不计费）</span>
            <span v-else class="qt__price" :class="{ lowest: record.is_lowest }"><UnitPrice :value="record.price_out_micros_per_m" bare /></span>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="60" align="right">
          <template #title><span class="qt__th2">缓存<br />读取</span></template>
          <template #cell="{ record }">
            <span class="qt__price" :class="{ lowest: record.is_lowest }">
              <UnitPrice :value="record.cache_supported ? record.price_cache_read_micros_per_m : null" bare />
            </span>
          </template>
        </a-table-column>
        <!-- 没有参考价出处时整列都是「—」，默认不占位（「显示全部指标」里仍有） -->
        <a-table-column v-if="showRef" :width="64" align="center">
          <template #title>
            <a-tooltip :content="refBasis ? `${DISCOUNT_HELP}（官方参考价${refBasis}）` : '官方参考价缺少来源、采集日期或汇率依据，或低于 1 折待人工复核，不做比较'" mini>
              <span class="qt__th2">较官方<br />价</span>
            </a-tooltip>
          </template>
          <template #cell="{ record }">
            <span v-if="refBasis && discountText(rowDiscount(record))" class="qt__save">{{ discountText(rowDiscount(record)) }}</span>
            <span v-else class="qt__none">—</span>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="96">
          <template #title><span class="qt__th2">附加<br />提示词</span></template>
          <template #cell="{ record }">
            <a-tooltip :content="overheadTip(record as QuoteRow)" mini>
              <div v-if="isBuyer(record as QuoteRow)" class="qt__oh is-buyer">
                <div>每次 +{{ record.overhead_in_tokens ? overheadSpan(record.overhead_min_tokens, record.overhead_in_tokens, true) : '—' }}</div>
                <div v-if="record.per_request_overhead_micros" class="qt__oh-sub">约 {{ formatPerRequest(record.per_request_overhead_micros) }}（估算）</div>
                <div v-if="record.overhead_unstable" class="qt__oh-sub is-unstable">附加量不固定</div>
              </div>
              <div v-else class="qt__oh">
                <span class="qt__clean">纯净计费</span>
                <div v-if="record.overhead_unstable" class="qt__oh-sub is-unstable">附加量不固定</div>
                <div v-if="record.overhead_bearer_pending" class="qt__oh-sub is-buyer">即将计入</div>
              </div>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="64">
          <template #title><span class="qt__th2">当前<br />状态</span></template>
          <template #cell="{ record }">
            <a-tooltip content="近 1 小时质量档位" mini>
              <span class="qt__tier" :class="TIER[record.quality_tier]?.cls">
                <i class="qt__dot" />{{ TIER[record.quality_tier]?.label ?? record.quality_tier }}
              </span>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column data-index="success" :width="80" align="right" :sortable="sortable('success')">
          <template #title><span class="qt__th2">24h<br />成功率</span></template>
          <template #cell="{ record }">
            <!-- 买家样本不足时用平台探测的结果，并标「探测」 -->
            <a-tooltip :content="successTip(record as QuoteRow)" mini>
              <span class="st-num" :class="{ warn: (shownQuality(record, 'success', '24h').value ?? 1_000_000) < DEGRADE_PPM }">
                {{ ppmPercent(shownQuality(record, 'success', '24h').value) }}
              </span>
            </a-tooltip>
            <ProbeMark v-if="shownQuality(record, 'success', '24h').probe" :n="record.probe_n_24h" />
          </template>
        </a-table-column>
        <a-table-column data-index="ttft" :width="76" align="right" :sortable="sortable('ttft')">
          <template #title><a-tooltip content="一半的请求在这个时间内开始出字（首字延迟中位数 P50）"><span class="qt__th2">首字<br />延迟</span></a-tooltip></template>
          <template #cell="{ record }">
            <a-tooltip :content="ttftTip(record as QuoteRow)" mini>
              <span class="st-num">{{ formatLatency(shownQuality(record, 'ttft', '24h').value) }}</span>
            </a-tooltip>
            <ProbeMark v-if="shownQuality(record, 'ttft', '24h').probe" :n="record.probe_n_24h" />
          </template>
        </a-table-column>
        <!-- 吞吐由「显示全部指标」提到默认列 -->
        <a-table-column data-index="tps" :width="76" align="right" :sortable="sortable('tps')">
          <template #title>
            <a-tooltip :content="TPS_HELP" mini><span class="qt__th2">吞吐<br />tok/s</span></a-tooltip>
          </template>
          <template #cell="{ record }">
            <a-tooltip :content="`7 天：${tpsText(record.out_tps_7d_milli)} token/s · 样本 24h ${formatNumber(record.tput_n_24h ?? 0)} / 7 天 ${formatNumber(record.tput_n_7d ?? 0)}`" mini>
              <span class="st-num">{{ tpsText(record.out_tps_24h_milli) }}</span>
            </a-tooltip>
          </template>
        </a-table-column>
        <!-- 工具调用正确率（近 7 天买家请求）；样本不足时写验真结论（上架验真与抽检实测是否支持工具调用） -->
        <a-table-column :width="92" align="right">
          <template #title>
            <a-tooltip content="近 7 天买家请求返回的工具调用里，格式正确（工具名在请求声明内、参数是合法 JSON）的比例。只衡量格式，不判断该不该调用工具；样本不足时显示平台验真的结论。" mini>
              <span class="qt__th2">工具调用<br />正确率</span>
            </a-tooltip>
          </template>
          <template #cell="{ record }">
            <a-tooltip v-if="record.tool_ok_rate_7d_ppm != null" :content="`近 7 天 ${formatNumber(record.tool_calls_n_7d ?? 0)} 个工具调用`" mini>
              <span class="st-num" :class="{ warn: record.tool_ok_rate_7d_ppm < TOOL_WARN_PPM }">{{ ppmPercent(record.tool_ok_rate_7d_ppm) }}</span>
            </a-tooltip>
            <a-tooltip v-else-if="record.capabilities?.tools === 'supported'" content="平台验真实测支持工具调用；买家请求的工具调用样本还不够，暂无正确率" mini>
              <span class="qt__verified">已验真</span>
            </a-tooltip>
            <span v-else-if="record.capabilities?.tools === 'unsupported'" class="qt__na">不支持</span>
            <span v-else class="qt__na">—</span>
          </template>
        </a-table-column>
        <!-- 结构化输出正确率、缓存命中率（近 7 天买家请求） -->
        <a-table-column v-if="moreCols" :width="92" align="right">
          <template #title>
            <a-tooltip content="近 7 天要求 JSON 输出（response_format）的买家请求里，返回的正文是合法 JSON 对象的比例。带代码围栏或夹带说明文字都算不合格；被长度上限截断的不计入。样本不足时显示平台验真的结论。" mini>
              <span class="qt__th2">结构化输出<br />正确率</span>
            </a-tooltip>
          </template>
          <template #cell="{ record }">
            <a-tooltip v-if="record.json_ok_rate_7d_ppm != null" :content="`近 7 天 ${formatNumber(record.json_n_7d ?? 0)} 次结构化输出请求`" mini>
              <span class="st-num" :class="{ warn: record.json_ok_rate_7d_ppm < TOOL_WARN_PPM }">{{ ppmPercent(record.json_ok_rate_7d_ppm) }}</span>
            </a-tooltip>
            <a-tooltip v-else-if="record.capabilities?.json_mode === 'supported'" content="平台验真实测支持 JSON 模式；买家请求的样本还不够，暂无正确率" mini>
              <span class="qt__verified">已验真</span>
            </a-tooltip>
            <span v-else-if="record.capabilities?.json_mode === 'unsupported'" class="qt__na">不支持</span>
            <span v-else class="qt__na">—</span>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="84" align="right">
          <template #title>
            <a-tooltip content="近 7 天成功请求里，缓存读取 token ÷ 输入 token 总量。受买家用法影响（没用提示词缓存的请求命中率是 0），用来比较同一模型下各挂牌的缓存是否真的生效。" mini>
              <span class="qt__th2">缓存<br />命中率</span>
            </a-tooltip>
          </template>
          <template #cell="{ record }">
            <a-tooltip v-if="record.cache_hit_rate_7d_ppm != null" :content="`近 7 天 ${formatNumber(record.cache_req_n_7d ?? 0)} 次请求`" mini>
              <span class="st-num">{{ ppmPercent(record.cache_hit_rate_7d_ppm) }}</span>
            </a-tooltip>
            <span v-else-if="!record.cache_supported" class="qt__na">不支持</span>
            <span v-else class="qt__na">—</span>
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="112">
          <template #title>
            <a-tooltip content="近 24 小时每小时一格，成功率不含 429：绿 ≥ 95%、橙 80%～95%、红 < 80%、浅红 = 全部被限流（429）、灰 = 没有数据。买家请求较少的小时按平台探测的结果着色" mini><span class="qt__th2">24h<br />可用性</span></a-tooltip>
          </template>
          <template #cell="{ record }"><UptimeBar :slots="record.uptime_24h" /></template>
        </a-table-column>
        <a-table-column v-if="moreCols" :width="112">
          <template #title>
            <a-tooltip content="卖家声明的是否留存、留存多久、是否用于训练、存储地域；平台无法核实" mini><span class="qt__th2">数据<br />政策</span></a-tooltip>
          </template>
          <template #cell="{ record }">
            <DataPolicyBrief
              :policy="record.data_policy"
              :pending="record.data_policy_pending"
              :effective-at="record.data_policy_effective_at"
              :updated-at="record.data_policy_updated_at"
              :source="record.data_policy_source"
            />
          </template>
        </a-table-column>
        <a-table-column v-if="moreCols" title="验真" :width="90">
          <template #cell="{ record }"><VerifyBadge :quote="record as QuoteRow" /></template>
        </a-table-column>
        <!-- 按钮叫「选用」（选中后接入面板按「模型名@短码」生成示例） -->
        <a-table-column title="操作" :width="76" align="center" fixed="right">
          <template #cell="{ record }">
            <a-tooltip v-if="record.mine" content="不能调用自己的挂牌；测试自己的挂牌请用「我的挂牌」里的自测" mini>
              <a-button size="mini" disabled>选用</a-button>
            </a-tooltip>
            <a-button
              v-else
              size="mini"
              :type="record.short_code === selected ? 'primary' : 'outline'"
              :disabled="!record.can_buy"
              @click="emit('buy', record.short_code)"
            >{{ record.short_code === selected ? '已选' : '选用' }}</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <OfferDrawer :target="inspected" :quotes="rows" :kind="kind" :loading="loading"
      @buy="emit('buy', $event)" @refresh="emit('refresh')" @close="inspected = null" />
    <div v-if="clipped" class="qt__more">
      <a-link :hoverable="false" @click="showAll = true">查看全部 {{ allRows.length }} 个挂牌</a-link>
      <span class="qt__hint qt__hint--inline">当前按{{ sort ? '所选列' : '综合单价' }}排序，显示前 {{ ROWS_DEFAULT }} 个</span>
    </div>
  </div>
</template>

<style scoped>
.qt__columns { display: flex; justify-content: flex-end; margin: 0 0 8px; }
.qt__recover { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; padding: 12px; font-size: 13px; border-radius: 6px; background: var(--st-bg-page); color: var(--st-text-2); }
.qt__recover button { padding: 0; background: none; border: 0; cursor: pointer; color: var(--st-primary-fill); font: inherit; text-align: left; }
.qt__recover button:hover { text-decoration: underline; }
.qt__bar { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; margin-bottom: 12px; }
.qt__label { font-size: 13px; color: var(--st-text-3); }
.qt__hint { margin-left: auto; font-size: 12px; color: var(--st-text-3); }
.qt__seller { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.qt__seller-name { display: flex; align-items: center; gap: 6px; min-width: 0; }
.qt__kyc { color: var(--st-text-3); flex: none; }
.qt__name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
a.qt__name { color: var(--st-primary-fill); }
a.qt__name:hover { text-decoration: underline; }
.qt__tags { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.qt__gift { font-size: 11px; color: var(--st-success); }
.qt__gift.is-warn { color: var(--st-warning, #d25f00); cursor: help; }
.qt__supplier { font-size: 11px; color: var(--st-text-3); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.qt__price { display: inline-block; padding: 1px 6px; border-radius: 4px; }
.qt__price.lowest { background: var(--st-success-light); }
.qt__tier { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; }
.qt__dot { width: 6px; height: 6px; border-radius: 50%; display: inline-block; background: currentColor; }
.qt__tier.ok { color: var(--st-success); }
.qt__tier.warn { color: var(--st-warning); }
.qt__tier.bad { color: var(--st-danger); }
.warn { color: var(--st-warning); }
.qt__oh { font-size: 12px; line-height: 16px; }
.qt__oh.is-buyer, .qt__oh-sub.is-buyer { color: var(--st-warning); }
.qt__oh-sub { color: var(--st-text-3); font-size: 11px; }
.qt__oh-sub.is-unstable { color: var(--st-text-3); text-decoration: underline dotted; }
.qt__clean { color: var(--st-success); }
.qt__save { font-size: 12px; color: var(--st-success); white-space: nowrap; }
.qt__none { color: var(--st-text-4); }
.qt__report { padding: 3px 0; font-size: 12px; color: var(--st-primary-fill); text-align: left; background: transparent; border: 0; cursor: pointer; }
.qt__report:hover { text-decoration: underline; }
.qt__chip {
  display: inline-flex; align-items: center; gap: 6px; height: 24px; padding: 0 10px; border-radius: 12px; cursor: pointer;
  font-size: 12px; color: var(--st-text-2); background: transparent; border: 1px solid var(--st-table-line);
}
.qt__chip.on { color: var(--st-primary-active); border-color: var(--st-primary-fill); background: var(--st-primary-light); }
.qt__chip-n { color: var(--st-text-3); }
.qt__distinct { font-size: 11px; color: var(--st-text-2); }
.qt__more { display: flex; align-items: center; gap: 12px; margin-top: 10px; font-size: 13px; }
.qt__hint--inline { margin-left: 0; }
.qt__fold { font-size: 11px; color: var(--st-primary-fill); cursor: pointer; white-space: nowrap; }
/* 同一卖家展开后的其余行：卖家列左侧竖线表示归属上一行 */
:deep(.is-fold-child .arco-table-td:first-child) { box-shadow: inset 2px 0 0 var(--st-primary-fill); }
/* 左栏约 820px：收窄单元格内边距，长表头分两行；加列后在卡片内横向滚动（卖家列、操作列固定） */
:deep(.arco-table-th .arco-table-cell),
:deep(.arco-table-td .arco-table-cell) { padding-left: 8px; padding-right: 8px; }
.qt__th2 { display: inline-block; line-height: 16px; white-space: normal; }
:deep(.is-degraded .arco-table-td) { color: var(--st-text-3); }
:deep(.is-selected .arco-table-td) { background: var(--st-primary-light); }
.qt__verified { display: inline-block; padding: 0 6px; border-radius: 10px; font-size: 12px; line-height: 20px; color: var(--st-success); background: rgba(103, 169, 67, 0.12); white-space: nowrap; }
.qt__na { color: var(--st-text-3); font-size: 12px; white-space: nowrap; }
</style>
