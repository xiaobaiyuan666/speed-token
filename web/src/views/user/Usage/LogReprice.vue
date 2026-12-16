<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef } from 'vue'
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import type { CallLogDetail } from '@/api/console/usage'
import { getModel, getQuotes, type QuoteRow } from '@/api/market'
import { normKind } from '@/utils/model-kind'
import { estimate, quoteRates } from '../../public/ModelDetail/quoteEstimate'
import QuoteEstimator from '../../public/ModelDetail/QuoteEstimator.vue'
import { repriceWorkload } from './reprice'
import { compareRates, deliveredQuote, estimateChange } from './quoteReview'

const props = defineProps<{ detail: CallLogDetail }>()
const router = useRouter()
const usage = computed(() => repriceWorkload(props.detail))
type Action = 'review' | 'compare'
const current = shallowRef<{ items: QuoteRow[]; maxOutput: number | null } | null>(null)
const mode = ref<Action | null>(null)
const loading = ref<Action | null>(null)
const error = ref('')
const controller = new AbortController()
onUnmounted(() => controller.abort())

const original = computed(() => deliveredQuote(props.detail, current.value?.items ?? []))
const cost = computed(() => {
  if (!original.value || !usage.value) return null
  return estimate(original.value, { ...usage.value, maxOutput: current.value?.maxOutput })
})
const rates = computed(() => original.value ? compareRates(props.detail.items, quoteRates(original.value)) : [])
const change = computed(() => estimateChange(props.detail.cost_micros, cost.value?.unit ?? null))
const changes = computed(() => rates.value.filter(r => r.direction !== '持平'))
const unavailable = computed(() => {
  if (!original.value) return '本次成交的报价已不在当前报价表中。'
  if (original.value.mine) return '这是你自己发布的报价，不能选用。'
  if (!original.value.can_buy) return '该报价当前不可选用。'
  if (cost.value?.reason) return cost.value.reason
  return ''
})

async function open(action: Action, refresh = false) {
  if (loading.value || !usage.value) return
  if (!refresh && mode.value === action) {
    mode.value = null
    return
  }
  const { model_code: code, call_type: type } = props.detail
  const opts = { silent: true, signal: controller.signal }
  loading.value = action
  if (!refresh) mode.value = null
  error.value = ''
  try {
    const [model, quotes] = await Promise.all([getModel(code, opts), getQuotes(code, undefined, opts)])
    if (controller.signal.aborted || (refresh && mode.value !== action)) return
    const kind = type === 'embeddings' ? 'embedding' : type === 'rerank' ? 'rerank' : 'chat'
    if (model.model_code !== code || quotes.model_code !== code || normKind(model.kind) !== kind) {
      error.value = '模型或计费方式已变更，无法按这笔用量试算。'
    } else if (!quotes.items?.length) {
      error.value = '该模型暂无在售报价。'
    } else {
      current.value = { items: quotes.items, maxOutput: model.max_output_tokens }
      mode.value = action
    }
  } catch {
    error.value = '当前报价加载失败，请重试。'
  } finally {
    if (error.value) mode.value = null
    loading.value = null
  }
}

function select(short: string) {
  const q = current.value?.items.find(item => item.short_code === short)
  if (!q?.can_buy || q.mine) return
  void router.push({ name: 'model-detail', params: { modelCode: props.detail.model_code }, query: { listing: short } })
}
</script>

<template>
  <div v-if="usage" class="reprice">
    <a-button v-if="detail.listing_id && detail.listing_short_code" size="small" type="primary"
      :loading="loading === 'review'" :aria-expanded="mode === 'review'" @click="open('review')">
      {{ mode === 'review' ? '收起现价' : '查看现价再用' }}
    </a-button>
    <a-button size="small" type="outline" :loading="loading === 'compare'" @click="open('compare')">用这笔用量比价</a-button>
    <span v-if="error" role="status">{{ error }}</span>
    <div v-if="mode === 'review'" class="reprice__review" aria-live="polite">
      <template v-if="original">
        <div class="reprice__row"><strong>实际成交报价 @{{ original.short_code }}</strong>元 / 百万 Token</div>
        <div v-for="rate in rates" :key="rate.item" class="reprice__row">
          <span>{{ rate.label }}</span>
          <span><UnitPrice :value="rate.before" bare /> → <UnitPrice :value="rate.now" bare />　{{ rate.direction }}</span>
        </div>
        <div v-if="!rates.length">缺少可核对的历史单价。</div>
      </template>
      <div v-if="unavailable" class="reprice__notice">{{ unavailable }} 可比较其他报价。</div>
      <template v-else-if="cost && cost.total !== null && original">
        <div class="reprice__row"><span>原扣费 <Money :value="detail.cost_micros" trim /></span>
          <strong>同量现价约 <Money :value="cost.unit" trim /></strong>
        </div>
        <div v-if="change && change.amount">按原用量估算，比原扣费{{ change.direction }} <Money :value="change.amount" trim />。</div>
        <div v-else-if="change">同量估算与原扣费持平。</div>
        <div v-if="cost.fallback">没有单独缓存价的部分按普通输入价估算。</div>
        <div v-if="original.overhead_bearer === 'buyer'">预估包含当前报价的附加提示词费用。</div>
        <div class="reprice__notice">{{ detail.refund ? '比较不含退款。' : '' }}接入时重新核对报价，不会重发请求。</div>
        <a-button type="primary" size="small" @click="select(original.short_code)">按此报价接入</a-button>
      </template>
    </div>
    <QuoteEstimator v-if="mode === 'compare' && current" :quotes="current.items" :embed="!!usage.batch" :loading="loading !== null" @refresh="open('compare', true)"
      :max-output="current.maxOutput" :history="{ model: detail.model_code, cost: detail.cost_micros, usage }"
      @close="mode = null" @buy="select">
      <template #history-note>
        <div v-if="!original && detail.listing_short_code">{{ unavailable }}</div>
        <div v-else-if="original">原成交 @{{ original.short_code }}
          <span v-for="r in changes" :key="r.item"> · {{ r.label }}{{ r.direction }} <UnitPrice :value="r.before" bare /> → <UnitPrice :value="r.now" bare /></span>
          <span v-if="changes.length"> 元 / 百万 Token</span>
        </div>
      </template>
    </QuoteEstimator>
  </div>
</template>

<style scoped>
.reprice { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-top: 12px; font-size: 12px; color: var(--st-text-2); }
.reprice__review { flex-basis: 100%; min-width: 0; border-top: 1px solid var(--st-table-line); padding-top: 8px; line-height: 1.7; }
.reprice__row { display: flex; justify-content: space-between; flex-wrap: wrap; gap: 2px 12px; padding: 2px 0; }
.reprice__row strong { color: var(--st-text-1); font-size: 13px; }
.reprice__notice { margin: 6px 0; }
</style>
