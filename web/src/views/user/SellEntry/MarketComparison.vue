<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef, watch } from 'vue'
import { getModel, getQuotes, type ModelDetail, type Quotes } from '@/api/market'
import { formatTime } from '@/utils/format'
import { isEmbedLike } from '@/utils/model-kind'
import { sellerGroupLabel } from '@/utils/seller-group'
import Money from '@/components/Money.vue'
import { rankedQuotes, type Workload } from '../../public/ModelDetail/quoteEstimate'
import { limitReason } from './estimate'

const props = defineProps<{
  model: string
  usage: Workload
  gross: bigint | null
  automatic: boolean
}>()
const market = shallowRef<{ model: ModelDetail; quotes: Quotes }>()
const error = ref('')
const loading = ref(false)
let pending: AbortController | undefined

// 本地修改用量和价格只重算，不重复取报价，也不将用量或待上架价格传给市场。
async function load() {
  pending?.abort()
  const code = props.model
  const request = new AbortController()
  pending = request
  const opts = { silent: true, signal: request.signal }
  loading.value = true
  error.value = ''
  market.value = undefined
  try {
    const [model, quotes] = await Promise.all([getModel(code, opts), getQuotes(code, undefined, opts)])
    if (request.signal.aborted) return
    if (model.model_code !== code || quotes.model_code !== code) {
      error.value = '市场模型已变更，请刷新。'
      return
    }
    market.value = { model, quotes }
  } catch {
    if (!request.signal.aborted) error.value = '暂时无法读取在售报价。'
  } finally {
    if (!request.signal.aborted) loading.value = false
  }
}
watch(() => [props.model, props.automatic], () => {
  pending?.abort()
  loading.value = false
  error.value = ''
  market.value = undefined
  if (props.automatic) void load()
}, { immediate: true })
onUnmounted(() => pending?.abort())

const comparison = computed(() => {
  const data = market.value
  if (!data || props.gross === null) return null
  const { model, quotes } = data
  if (isEmbedLike(model.kind) !== !!props.usage.batch) return { reason: '当前计费方式不同，无法按此用量比较。' }
  const reason = limitReason(props.usage, model.context_length, model.max_output_tokens)
  if (reason) return { reason }
  // 按照买家试算的上下文、附加提示词及缓存规则，过滤自己所有线路和不可直接选用的报价。
  const others = (quotes.items ?? []).filter(row => row.mine === false && row.can_buy)
  const ranked = rankedQuotes(others, { ...props.usage, maxOutput: model.max_output_tokens })
    .filter(row => row.cost.total !== null)
  const first = ranked[0]
  if (!first || first.cost.total === null) return { reason: others.length ? '其他报价暂无法按这组用量计算。' : '当前没有其他卖家的可比报价。' }
  const diff = props.gross - first.cost.total
  return {
    reason: '', count: ranked.length, lowest: first.cost.total,
    seller: sellerGroupLabel(first.quote), diff, amount: diff < 0n ? -diff : diff,
  }
})
</script>

<template>
  <div class="market-compare">
    <span v-if="loading">正在查询在售报价…</span>
    <span v-else-if="error">{{ error }}</span>
    <template v-else-if="comparison">
      <span v-if="comparison.reason">{{ comparison.reason }}</span>
      <template v-else-if="comparison.diff != null">
        <span>同用量可比 {{ comparison.count }} 份报价 · 最低 <Money :value="comparison.lowest" trim />（{{ comparison.seller }}）</span>
        <strong v-if="comparison.diff === 0n">与最低报价持平</strong>
        <strong v-else>我的报价{{ comparison.diff < 0n ? '低' : '高' }} <Money :value="comparison.amount" trim /></strong>
      </template>
      <span v-if="market?.quotes.computed_at" class="time">更新于 {{ formatTime(market.quotes.computed_at, 'MM-DD HH:mm') }}</span>
    </template>
    <a-link v-if="!loading && gross !== null" @click="load">{{ market || error ? '刷新报价' : '按此用量对比在售报价' }}</a-link>
  </div>
</template>

<style scoped>
.market-compare { margin-bottom: 10px; display: flex; align-items: baseline; gap: 6px 14px; flex-wrap: wrap; overflow-wrap: anywhere; color: var(--st-text-2); }
.market-compare strong { color: var(--st-text-1); }
.market-compare :deep(.arco-link), .time { font-size: 12px; }
.time { color: var(--st-text-3); }
</style>
