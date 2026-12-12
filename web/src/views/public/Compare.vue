<script setup lang="ts">
/**
 * 模型对比 /compare（游客可看）：从模型列表勾选 2～4 个进来，地址 ?items=a,b,模型@短码。
 * - 模型列：价格、缓存价取在售最低价挂牌（智能路由实际按命中挂牌计费），成功率、首字延迟取模型级（全部在售挂牌合计，近 24 小时）
 * - 挂牌列（模型名@短码）：全部取该挂牌自己的数字
 * - 每行更优的一格标绿（价格、首字延迟低者优；上下文、成功率高者优）
 * 数据：GET /api/market/ticker、/models/{code}、/models/{code}/quotes（拼装见 utils/compare.ts）。
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconClose, IconPlus } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import { getModel, getQuotes, getTicker, type QuoteRow, type Ticker } from '@/api/market'
import { isApiError } from '@/api/errors'
import { formatLatency, microToUnitPrice } from '@/utils/format'
import { policyBrief } from '@/utils/datapolicy'
import {
  MAX_COMPARE,
  MIN_COMPARE,
  bestKeys,
  buildListingCol,
  buildModelCol,
  parseCompareQuery,
  parseItemKey,
  type Better,
  type CompareCol,
} from '@/utils/compare'
import { refPriceBasis, refPriceLabel } from '@/utils/legal'
import { DISCOUNT_HELP, discountText, discountTenths, needsRefReview, rowDiscount } from '@/utils/discount'
import { ppmPercent } from './Hall/shared'
import { shortTokens } from './ModelDetail/labels'

const route = useRoute()
const router = useRouter()

const keys = ref<string[]>(parseCompareQuery(route.query.items))
const ticker = ref<Ticker | null>(null)
const cols = ref<CompareCol[]>([])
const loading = ref(false)
const err = ref('')
const addCode = ref<string | undefined>(undefined)

async function load() {
  loading.value = true
  err.value = ''
  try {
    if (!ticker.value) {
      const r = await getTicker(undefined, { silent: true })
      if (r.data) ticker.value = r.data
    }
    const rows = new Map((ticker.value?.items ?? []).map((r) => [r.model_code, r]))
    const models = [...new Set(keys.value.map((k) => parseItemKey(k).model))]
    const quotes = new Map<string, QuoteRow[]>()
    const ctx = new Map<string, number | null>()
    await Promise.all(
      models.map(async (m) => {
        if (!rows.has(m)) return
        const [q, d] = await Promise.all([
          getQuotes(m, undefined, { silent: true }).catch(() => null),
          getModel(m, { silent: true }).catch(() => null),
        ])
        quotes.set(m, q?.items ?? [])
        ctx.set(m, d?.context_length ?? null)
      }),
    )
    cols.value = keys.value.map((k) => {
      const { model, listing } = parseItemKey(k)
      const row = rows.get(model) ?? null
      const qs = quotes.get(model) ?? []
      const col = listing
        ? buildListingCol(row, qs.find((x) => x.short_code === listing) ?? null, k, ctx.get(model), policyBrief)
        : buildModelCol(row, qs, k, ctx.get(model))
      // 参考价只标「官方参考价 · 采集日期」；低于 1 折待人工复核参考价时不展示、不比较
      const review = needsRefReview(rowDiscount(row))
      return { ...col, ref_basis: review ? null : refPriceLabel(row), ref_full: review ? null : refPriceBasis(row) }
    })
  } catch (e) {
    err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    loading.value = false
  }
}

watch(
  keys,
  (v) => {
    router.replace({ query: v.length ? { items: v.join(',') } : {} })
    load()
  },
  { immediate: true },
)

function remove(k: string) {
  keys.value = keys.value.filter((x) => x !== k)
}
function add() {
  const c = addCode.value
  if (!c || keys.value.includes(c) || keys.value.length >= MAX_COMPARE) return
  keys.value = [...keys.value, c]
  addCode.value = undefined
}
const addOptions = computed(() =>
  (ticker.value?.items ?? []).filter((r) => !keys.value.includes(r.model_code)).map((r) => ({ value: r.model_code, label: `${r.model_code} · ${r.vendor}` })),
)

interface RowDef {
  key: string
  label: string
  help?: string
  better?: Better
  num?: (c: CompareCol) => number | null
  kind: 'price' | 'text' | 'num'
  text?: (c: CompareCol) => string
}
const ROWS: RowDef[] = [
  { key: 'in', label: '输入价', help: '¥ / 百万 tokens；模型列为在售最低价挂牌的价格', better: 'min', num: (c) => c.price_in, kind: 'price' },
  { key: 'out', label: '输出价', better: 'min', num: (c) => c.price_out, kind: 'price' },
  { key: 'cache', label: '缓存读取价', help: '命中提示词缓存时的输入价；挂牌不支持缓存显示「—」', better: 'min', num: (c) => c.cache_read, kind: 'price' },
  {
    key: 'ref',
    label: '官方参考价',
    help: '输入 / 输出；标采集日期（悬停查看来源与汇率依据）。缺来源、采集日期或汇率依据，或低于 1 折待人工复核时不展示',
    kind: 'text',
    text: (c) => (c.ref_basis && (c.ref_in || c.ref_out) ? `${fmt(c.ref_in)} / ${c.embed ? '—' : fmt(c.ref_out)}（${c.ref_basis}）` : '—'),
  },
  {
    // 与官方参考价比较统一写「X 折」；参考价缺依据或不低于官方价时「—」
    key: 'discount',
    label: '较官方价',
    help: DISCOUNT_HELP,
    better: 'min',
    num: (c) => colDiscount(c),
    kind: 'text',
    text: (c) => discountText(colDiscount(c)) || '—',
  },
  { key: 'ctx', label: '上下文', better: 'max', num: (c) => c.context_length, kind: 'text', text: (c) => shortTokens(c.context_length) },
  {
    key: 'succ',
    label: '24h 成功率',
    help: '不含 429；买家请求样本不足时用平台探测的结果，两者都没有显示「—」',
    better: 'max',
    num: (c) => c.success_ppm,
    kind: 'text',
    text: (c) => ppmPercent(c.success_ppm),
  },
  { key: 'ttft', label: '首字延迟', help: '近 24 小时 P50；买家请求样本不足时用平台探测的结果', better: 'min', num: (c) => c.ttft_ms, kind: 'text', text: (c) => formatLatency(c.ttft_ms) },
  { key: 'src', label: '来源', kind: 'text', text: (c) => c.source },
  { key: 'policy', label: '数据政策', help: '卖家自我声明，平台无法核实', kind: 'text', text: (c) => c.data_policy },
]
/** 列的折扣（0.1 折）：价格取该列（模型列为最低价挂牌）对比官方参考价；没有依据不比较 */
function colDiscount(c: CompareCol): number | null {
  if (!c.ref_basis || c.missing) return null
  // 报价行已带后端算好的折扣（含附加提示词每次成本）；旧缓存没有时按列上的价格现算
  if (typeof c.discount === 'number') return c.discount >= 1 && c.discount < 100 ? c.discount : null
  return discountTenths(c.ref_in, c.ref_out, c.price_in, c.price_out, ticker.value?.composite_weights)
}
function fmt(v: number) {
  return `¥${microToUnitPrice(v)}`
}
const best = computed(() => {
  const m: Record<string, Set<string>> = {}
  for (const r of ROWS) if (r.better && r.num) m[r.key] = bestKeys(cols.value, r.num, r.better)
  return m
})
</script>

<template>
  <div class="st-page cmp">
    <PageHeader title="模型对比" :description="`并排比较 ${MIN_COMPARE}～${MAX_COMPARE} 个模型或挂牌的价格、缓存价、上下文、成功率、首字延迟、来源与数据政策。`" />

    <div class="st-card">
      <div class="cmp__toolbar">
        <a-select
          v-model="addCode"
          :options="addOptions"
          allow-search
          allow-clear
          placeholder="添加模型"
          class="cmp__add"
          :disabled="keys.length >= MAX_COMPARE"
        />
        <a-button :disabled="!addCode || keys.length >= MAX_COMPARE" @click="add"><template #icon><IconPlus /></template>添加</a-button>
        <a-tooltip content="支持「模型名@短码」对比指定挂牌" mini><span class="cmp__hint cmp__label-help">已选 {{ keys.length }} / {{ MAX_COMPARE }}</span></a-tooltip>
        <a-link class="cmp__back" @click="router.push('/hall')">返回模型列表</a-link>
      </div>

      <a-alert v-if="err" type="error" class="cmp__err">{{ err }}</a-alert>
      <EmptyState v-if="keys.length < MIN_COMPARE && !loading" compact title="至少选 2 个模型" description="在模型列表勾选「对比」，或在上面添加。" />

      <a-spin v-else :loading="loading" class="cmp__spin">
        <div class="cmp__table" :style="{ '--cols': cols.length }">
          <div class="cmp__row cmp__row--head">
            <div class="cmp__label" />
            <div v-for="c in cols" :key="c.key" class="cmp__cell cmp__head">
              <div class="cmp__title">
                <a-link v-if="!c.missing" @click="router.push(`/hall/${encodeURIComponent(c.model_code)}`)">{{ c.title }}</a-link>
                <span v-else>{{ c.title }}</span>
                <IconClose class="cmp__remove" @click="remove(c.key)" />
              </div>
              <div class="cmp__sub">{{ c.missing ? (c.kind === 'listing' ? '挂牌已不在售' : '没有在售挂牌') : c.sub }}</div>
              <CopyText v-if="!c.missing" :text="c.model_param" success-text="已复制模型名" class="cmp__param" />
            </div>
          </div>
          <div v-for="r in ROWS" :key="r.key" class="cmp__row">
            <div class="cmp__label">
              <a-tooltip v-if="r.help" :content="r.help" mini><span class="cmp__label-help">{{ r.label }}</span></a-tooltip>
              <span v-else>{{ r.label }}</span>
            </div>
            <div v-for="c in cols" :key="c.key" class="cmp__cell" :class="{ 'cmp__cell--best': best[r.key]?.has(c.key) }">
              <span v-if="r.key === 'out' && c.embed" class="cmp__na">—（不计费）</span>
              <UnitPrice v-else-if="r.kind === 'price'" :value="r.num!(c)" bare />
              <a-tooltip v-else-if="r.key === 'ref' && c.ref_basis && c.ref_full" :content="c.ref_full" mini>
                <span class="st-num cmp__label-help">{{ r.text!(c) }}</span>
              </a-tooltip>
              <span v-else class="st-num">{{ r.text!(c) }}</span>
            </div>
          </div>
        </div>
      </a-spin>
    </div>
    <div class="cmp__foot">
      价格单位 ¥ / 百万 tokens。模型列的价格取在售最低价挂牌，智能路由按实际命中的挂牌计费，单价可能不同；成功率、首字延迟为近 24 小时、不含验真与抽检调用。
      数据政策是卖家的自我声明，平台无法核实。
    </div>
  </div>
</template>

<style scoped>
.cmp { display: flex; flex-direction: column; gap: 16px; }
.cmp__toolbar { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 10px; margin-bottom: 12px; }
.cmp__add { width: 260px; }
.cmp__hint { font-size: 12px; color: var(--st-text-3); }
.cmp__back { margin-left: auto; }
.cmp__err { margin-bottom: 12px; }
.cmp__spin { display: block; }
.cmp__table { overflow-x: auto; }
.cmp__row {
  display: grid;
  grid-template-columns: 120px repeat(var(--cols), minmax(180px, 1fr));
  border-top: 1px solid var(--st-table-line);
  min-width: calc(120px + var(--cols) * 180px);
}
.cmp__row--head { border-top: none; }
.cmp__label { padding: 10px 8px; font-size: 13px; color: var(--st-text-3); }
.cmp__label-help { border-bottom: 1px dashed var(--st-text-4); cursor: help; }
.cmp__cell { padding: 10px 8px; font-size: 13px; color: var(--st-text-1); }
.cmp__cell--best { background: var(--st-success-light); color: var(--st-success); font-weight: 600; }
.cmp__head { display: flex; flex-direction: column; gap: 2px; }
.cmp__title { display: flex; align-items: center; justify-content: space-between; gap: 6px; font-weight: 600; }
.cmp__remove { color: var(--st-text-3); cursor: pointer; flex: none; }
.cmp__sub { font-size: 12px; color: var(--st-text-3); }
.cmp__param { font-size: 12px; }
.cmp__foot { font-size: 12px; color: var(--st-text-3); line-height: 20px; }
@media (max-width: 767px) {
  .cmp__add { width: 100%; }
  .cmp__back { margin-left: 0; }
}
.cmp__na { color: var(--st-text-3); font-size: 12px; }
</style>
