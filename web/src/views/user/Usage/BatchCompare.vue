<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { getAlternatives, getComparisonHistory, type ComparisonHistory, type UnavailableListing } from '@/api/console/usage-compare'
import { getModel, getPublicListing, getQuotes, type QuoteRow } from '@/api/market'
import Money from '@/components/Money.vue'
import SourceTag from '@/components/SourceTag.vue'
import { useSessionStore } from '@/stores/session'
import { formatLatency, formatNumber, formatTime } from '@/utils/format'
import { normKind } from '@/utils/model-kind'
import { sellerGroupLabel } from '@/utils/seller-group'
import { ppmPct } from '@/utils/trust'
import { PICK_MIN_SAMPLES } from '../../public/ModelDetail/picks'
import { selectionIssue } from '../../public/ModelDetail/record'
import { estimate } from '../../public/ModelDetail/quoteEstimate'
import { compareBatch, type Comparison } from './batch'
import { eligibleAlternatives, originIssue, preferPeers, reasonLabel, sellerRelation } from './alternatives'
import AlternativeWatch from './AlternativeWatch.vue'

const props = defineProps<{ model: string; origin?: UnavailableListing }>()
const emit = defineEmits<{ stale: [] }>()
const stale = ref(false)
const router = useRouter()
const session = useSessionStore()
const visible = ref(false)
const days = ref<7 | 30>(7)
const model = ref('')
const options = ref<string[]>([])
const history = shallowRef<ComparisonHistory>()
const result = shallowRef<Comparison>()
const priceTime = ref('')
const loading = ref(false)
const checking = ref('')
const error = ref('')
const tokens = computed(() => {
  let input = 0n, output = 0n, cache = 0n
  for (const g of history.value?.groups ?? []) {
    const n = BigInt(g.calls)
    input += BigInt(g.input) * n
    output += BigInt(g.output) * n
    cache += BigInt(g.read + g.write) * n
  }
  return { input, output, cache }
})
const empty = computed(() => {
  const h = history.value
  if (!h) return ''
  if (!h.model_code || !h.models.includes(h.model_code)) return '这段时间内暂无已计费请求。'
  if (h.over_limit) return '已计费请求超过 ' + formatNumber(h.limit) + ' 笔，无法整批比价。' +
    (days.value === 30 ? '请改选近 7 天。' : '可在请求详情中逐笔比价。')
  if (!h.kind) return '该模型已不在公开目录，暂时无法比价。'
  if (!h.calls) return '没有可还原用量的已计费请求。'
  if (result.value && !result.value.rows.length)
    return props.origin ? '暂无符合条件、能覆盖这批用量的同模型报价。' : '暂无能覆盖全部用量的报价。'
  return ''
})
let controller: AbortController | undefined

function clear() {
  controller?.abort()
  loading.value = false
  checking.value = error.value = ''
  history.value = result.value = undefined
}
onUnmounted(clear)
watch(() => session.account?.id, () => { visible.value = false }, { flush: 'sync' })
watch(visible, open => {
  if (!open) {
    if (stale.value) emit('stale')
    clear()
    model.value = ''
    options.value = []
    return
  }
  days.value = 7
  model.value = props.model
  void refresh()
}, { flush: 'sync' })

async function refresh() {
  clear()
  stale.value = false
  controller = new AbortController()
  const { signal } = controller
  const opts = { silent: true, signal }
  loading.value = true
  try {
    const source = props.origin
    const [h, report] = await Promise.all([
      getComparisonHistory(days.value, model.value, opts, source?.short_code),
      source && getAlternatives(source.short_code, opts),
    ])
    if (signal.aborted) return
    if (source) {
      if (!report) throw new Error('缺少原报价状态')
      error.value = originIssue(source, report)
      if (!error.value && (h.listing !== source.short_code || h.model_code !== source.model_code ||
        (!h.over_limit && h.calls + h.estimated + h.incomplete !== source.calls)))
        error.value = '原报价用量不匹配，请返回总览刷新。'
      if (error.value) {
        stale.value = true
        return
      }
    }
    history.value = h
    model.value = h.model_code
    options.value = h.model_code && !h.models.includes(h.model_code) ? [h.model_code, ...h.models] : h.models
    if (empty.value) return
    const [detail, offers] = await Promise.all([getModel(h.model_code, opts), getQuotes(h.model_code, undefined, opts)])
    if (signal.aborted) return
    if (detail.model_code !== h.model_code || offers.model_code !== h.model_code || normKind(detail.kind) !== h.kind) {
      error.value = '模型或计费方式已变更，请刷新。'
      return
    }
    const candidates = source && report ? eligibleAlternatives(source, report, offers.items ?? []) : offers.items
    const compared = await compareBatch(h, candidates, detail.max_output_tokens, estimate, signal)
    if (signal.aborted) return
    if (source) compared.rows = preferPeers(source, compared.rows)
    priceTime.value = formatTime(offers.computed_at, 'MM-DD HH:mm:ss')
    result.value = compared
  } catch {
    if (!signal.aborted) error.value = '用量或报价加载失败，请重试。'
  } finally {
    if (!signal.aborted) loading.value = false
  }
}

async function select(quote: QuoteRow) {
  if (!controller || checking.value || !result.value?.rows.some(row => row.quote === quote)) return
  const { signal } = controller
  checking.value = quote.short_code
  error.value = ''
  try {
    const source = props.origin
    const opts = { silent: true, signal }
    const [detail, report] = await Promise.all([
      getPublicListing(quote.short_code, opts),
      source && getAlternatives(source.short_code, opts),
    ])
    if (signal.aborted) return
    error.value = selectionIssue(quote, detail, Date.now())
    if (!error.value && detail.verify_status !== 'verified') error.value = '验真状态已变化，请刷新报价。'
    if (source) {
      if (!report) throw new Error('缺少原报价状态')
      const issue = originIssue(source, report)
      stale.value = !!issue
      if (issue) error.value = issue
      else if (!report.eligible?.includes(quote.short_code) || detail.quality_tier !== 'normal' ||
        detail.seller_fold_key !== quote.seller_fold_key)
        error.value = '替代报价已不符合推荐条件，请重新比价。'
    }
    if (error.value) {
      result.value = undefined
      return
    }
    void router.push({ name: 'model-detail', params: { modelCode: model.value }, query: { listing: quote.short_code } })
  } catch {
    if (!signal.aborted) error.value = '暂时无法确认现价，请重试。'
  } finally {
    if (!signal.aborted) checking.value = ''
  }
}
</script>

<template>
  <a-button v-if="origin" type="outline" size="small" @click="visible = true">查看替代报价</a-button>
  <a-button v-else type="primary" @click="visible = true">历史用量比价</a-button>
  <a-drawer v-model:visible="visible" width="min(760px, 100vw)" :title="origin ? '替代报价' : '历史用量比价'" :footer="false" unmount-on-close>
    <div class="batch">
      <template v-if="origin">
        <div class="batch__head batch__source">
          <b>{{ origin.model_code }}@{{ origin.short_code }} · {{ reasonLabel[origin.reason] }}</b>
          <a-button :loading="loading" @click="refresh">刷新</a-button>
        </div>
        <p class="batch__note">按这份挂牌近 7 天的扣费用量试算。仅推荐已验真、质量正常的报价，优先其他卖家，组内按总价排序。</p>
      </template>
      <div v-else class="batch__controls">
        <a-select v-model="model" :options="options" placeholder="选择模型" allow-search
          aria-label="比价模型" :disabled="!options.length" @change="refresh" />
        <a-radio-group v-model="days" type="button" @change="refresh">
          <a-radio :value="7">近 7 天</a-radio>
          <a-radio :value="30">近 30 天</a-radio>
        </a-radio-group>
        <a-button :loading="loading" @click="refresh">刷新</a-button>
      </div>
      <p v-if="!origin" class="batch__note">按北京时间统计本账号全部 Key，仅沿用明细页的模型筛选。</p>
      <div v-if="loading" role="status" class="batch__state">正在按每次调用的实际用量比价…</div>
      <a-alert v-else-if="error" type="warning">{{ error }}
        <a-link v-if="stale" @click="visible = false">返回总览</a-link>
        <a-link v-else @click="refresh">重新比价</a-link>
      </a-alert>
      <template v-else-if="history">
        <div v-if="history.calls" class="batch__summary">
          <div>
            <small>{{ history.from }} 至 {{ history.to }}</small>
            <strong>{{ formatNumber(history.calls) }} 次调用</strong>
          </div>
          <div class="batch__origin"><small>原扣费 · 未抵退款</small><strong><Money :value="history.cost_micros" trim /></strong></div>
          <small class="batch__tokens">
            输入 {{ tokens.input.toLocaleString() }}
            <template v-if="tokens.cache">（含缓存 {{ tokens.cache.toLocaleString() }}）</template>
            <template v-if="history.kind === 'chat'"> · 输出 {{ tokens.output.toLocaleString() }}</template> Token
          </small>
        </div>
        <p v-if="history.estimated || history.incomplete" class="batch__note">
          未纳入比较
          <span v-if="history.estimated"> · {{ formatNumber(history.estimated) }} 次估算计费</span>
          <span v-if="history.incomplete"> · {{ formatNumber(history.incomplete) }} 次用量或原价无法还原</span>
        </p>
        <div v-if="empty" role="status" class="batch__state">{{ empty }}</div>
        <AlternativeWatch v-if="origin && empty && history.kind" :model="origin.model_code" />
        <template v-if="result">
          <div v-if="result.rows.length" class="batch__head">
            <b>按现价试算 · {{ result.rows.length }} 份报价</b>
            <small>报价更新于 {{ priceTime }}</small>
          </div>
          <div v-for="{ quote, total, saving, extra, upper, fallback } in result.rows" :key="quote.short_code" class="batch__row">
            <div class="batch__seller">
              <b>{{ sellerGroupLabel(quote) }} <SourceTag :source="quote.source_tag" :self-operated="quote.self_operated" /></b>
              <small>{{ quote.model_param }}<template v-if="origin"> · {{ sellerRelation(origin, quote) }}</template></small>
              <small v-if="quote.sample_n_7d >= PICK_MIN_SAMPLES">
                近 7 天成功率 {{ ppmPct(quote.success_rate_7d_ppm, 2) }}
                <template v-if="history.kind === 'chat'"> · 首字中位 {{ formatLatency(quote.ttft_p50_7d_ms) }}</template>
              </small>
              <small v-else>近 7 天买家请求不足 {{ PICK_MIN_SAMPLES }} 次</small>
              <small v-if="fallback">未单独定价的缓存按普通输入价计算</small>
              <small v-if="quote.overhead_bearer === 'buyer'">含附加提示词约 <Money :value="extra" trim /></small>
              <small v-if="upper !== null">按附加费上限共 <Money :value="upper" trim /></small>
            </div>
            <div class="batch__amount">
              <strong><Money :value="total" trim /></strong>
              <small v-if="saving > 0n" class="batch__saving">预计省 <Money :value="saving" trim /></small>
              <small v-else-if="saving < 0n">预计多付 <Money :value="-saving" trim /></small>
              <small v-else>与原扣费持平</small>
            </div>
            <a-button type="outline" size="small" :loading="checking === quote.short_code" :disabled="!!checking" @click="select(quote)">查看报价</a-button>
          </div>
          <details v-if="result.skipped.length" :open="!result.rows.length">
            <summary>未参与排名的 {{ result.skipped.length }} 份报价</summary>
            <p v-for="s in result.skipped" :key="s.quote.short_code">
              {{ sellerGroupLabel(s.quote) }} @{{ s.quote.short_code }} · {{ s.reason }}
            </p>
          </details>
          <p v-if="result.rows.length" class="batch__note">
            按每次调用的用量和缓存记录试算，原线路附加费换成新报价的预估值。实际缓存命中和费用可能变化。查看报价不会重发请求或切换默认线路。
            <template v-if="origin">指定 @短码 会跳过部分自动选路偏好，调用仍受 Key、项目和余额等限制。</template>
          </p>
        </template>
      </template>
    </div>
  </a-drawer>
</template>

<style scoped>
.batch { color: var(--st-text-1); overflow-wrap: anywhere; }
.batch__head, .batch__summary { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 10px; }
.batch__controls { display: grid; grid-template-columns: minmax(0, 1fr) auto auto; gap: 10px; }
.batch__note, .batch small, .batch details { color: var(--st-text-2); font-size: 12px; line-height: 1.65; }
.batch__note { margin: 10px 0 16px; }
.batch small { display: block; }
.batch__summary { background: var(--st-bg-page); border-radius: 8px; padding: 16px; }
.batch__summary strong { display: block; margin-top: 4px; font-size: 19px; }
.batch__tokens { flex-basis: 100%; }
.batch__origin, .batch__amount { text-align: right; }
.batch__head { padding: 24px 0 12px; }
.batch__source { padding: 0; }
.batch__row { display: grid; align-items: center; grid-template-columns: minmax(0, 1fr) auto auto; gap: 10px 18px; padding: 16px 0; border-top: 1px solid var(--st-table-line); }
.batch__row b { line-height: 1.8; }
.batch__amount strong { font-size: 16px; }
.batch small.batch__saving { color: var(--st-up); }
.batch__state { padding: 36px 0; text-align: center; color: var(--st-text-2); }
.batch details { padding: 14px 0; }
.batch summary { cursor: pointer; }
@media (max-width: 560px) {
  .batch__controls { grid-template-columns: auto auto; justify-content: space-between; }
  .batch__controls > :first-child { grid-column: 1 / -1; min-width: 0; }
  .batch__row { grid-template-columns: minmax(0, 1fr) auto; }
  .batch__seller { grid-column: 1 / -1; }
  .batch__amount, .batch__origin { text-align: left; }
}
/* Arco 抽屉锁滚动时会把打开时的宽度固定在 body 上，转到竖屏时要随视口收窄。 */
:global(body:has(.arco-drawer .batch)) { max-width: 100%; }
</style>
