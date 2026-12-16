<script setup lang="ts">
import { computed, reactive, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { getModel, getQuotes, type ModelDetail, type Quotes } from '@/api/market'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { formatNumber, formatPpm, formatTime } from '@/utils/format'
import { sellerGroupLabel } from '@/utils/seller-group'
import { isEmbedLike } from '@/utils/model-kind'
import { estimate, rankedQuotes, workloadError, type Workload } from '../../public/ModelDetail/quoteEstimate'
import { qualityLink } from '../Quality/links'
import { limitReason, splitEstimate } from '../SellEntry/estimate'
import { comparisonPool, positionTarget, type ListedOffer } from './price-position'

const props = defineProps<{ offers: ListedOffer[]; initial: string; feeRate: number | null; frozen: boolean }>()
const emit = defineEmits<{ close: [] }>()
const router = useRouter()
const id = ref(props.initial)
const target = computed(() => props.offers.find(o => o.id === id.value))
const code = computed(() => target.value?.model)
const editable = computed(() => target.value && positionTarget(target.value))
const market = shallowRef<{ model: ModelDetail; quotes: Quotes }>()
const loading = ref(false)
const error = ref('')
const refresh = ref(0)
const cache = ref(false)
const counts = reactive({ input: 1000, output: 500, read: 0, write: 0, calls: 1000 })

// 切换同一模型的不同报价、修改用量，都沿用同一次市场快照。试算参数留在浏览器内。
watch([code, refresh], async ([modelCode], _, cleanup) => {
  market.value = undefined
  error.value = ''
  loading.value = !!modelCode
  if (!modelCode) return
  const controller = new AbortController()
  cleanup(() => controller.abort())
  const opts = { signal: controller.signal, silent: true }
  try {
    const [model, quotes] = await Promise.all([getModel(modelCode, opts), getQuotes(modelCode, undefined, opts)])
    if (controller.signal.aborted) return
    if (quotes.model_code === modelCode && model.model_code === modelCode) market.value = { model, quotes }
    else error.value = '模型已变更，请刷新报价。'
  } catch {
    if (!controller.signal.aborted) error.value = '暂时无法读取市场报价，请重试。'
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })

const pool = computed(() => market.value && target.value && comparisonPool(props.offers, target.value, market.value.quotes.items ?? []))
const batch = computed(() => isEmbedLike(market.value?.model.kind))
const workload = computed<Workload>(() => ({
  input: counts.input, output: batch.value ? 0 : counts.output, calls: counts.calls,
  read: cache.value && !batch.value ? counts.read : 0, write: cache.value && !batch.value ? counts.write : 0,
  batch: batch.value, maxOutput: market.value?.model.max_output_tokens,
}))
const invalid = computed(() => workloadError(workload.value) ||
  limitReason(workload.value, market.value?.model.context_length, market.value?.model.max_output_tokens))
const comparison = computed(() => {
  const data = pool.value
  if (!data || invalid.value) return
  const w = workload.value
  // 只构造一次本地买家视角的估算输入，不修改在售报价或自身购买资格。
  const own = estimate({ ...data.mine, mine: false, can_buy: true }, w)
  const ranked = rankedQuotes(data.peers, w)
  const eligible = ranked.filter(r => r.cost.total !== null)
  const best = eligible[0]
  const diff = own.total != null && best?.cost.total != null ? own.total - best.cost.total : null
  const fees = own.unit != null && !data.mine.self_operated ? splitEstimate(own.unit, w.calls, props.feeRate) : null
  return {
    own, fees, best, diff, count: eligible.length, amount: diff == null ? null : diff < 0n ? -diff : diff,
    skipped: ranked.filter(r => r.cost.total === null),
  }
})
// 窄屏会截断长模型名，短码放在前面以区分同模型的多份报价。
const options = computed(() => props.offers.map(o => ({ value: o.id, label: '@' + o.short + ' · ' + o.model + ' · ' + o.name })))
const breakdown = computed(() => {
  if (!pool.value || !comparison.value) return []
  const { own, best } = comparison.value
  return [{ label: '我的报价', quote: pool.value.mine, cost: own }, ...(best ? [{ label: '其他卖家最低', ...best }] : [])]
})
function edit() {
  if (editable.value && pool.value && !props.frozen) void router.push(editable.value)
}
</script>

<template>
  <a-drawer :visible="true" title="按量比价" width="min(560px, 100vw)" @cancel="emit('close')">
    <div class="position">
      <div class="position__line">
        <strong>我的在售报价</strong>
        <span v-if="market">更新于 {{ formatTime(market.quotes.computed_at, 'MM-DD HH:mm') }}</span>
        <a-link :disabled="loading || !target" @click="refresh++">刷新报价</a-link>
      </div>
      <a-select v-model="id" :options="options" allow-search aria-label="我的在售报价" />
      <a-skeleton v-if="loading" animation><a-skeleton-line :rows="6" /></a-skeleton>
      <p v-else-if="error || !pool" role="status">{{ error || '这份报价已不在当前市场，或无法确认归属。请重新选择。' }}</p>
      <template v-else>
        <div class="position__inputs">
          <label>{{ batch ? '每批输入' : '每次输入' }}<a-input-number v-model="counts.input" :min="1" :precision="0" hide-button /></label>
          <label v-if="!batch">每次输出<a-input-number v-model="counts.output" :min="0" :precision="0" hide-button /></label>
          <label>调用次数<a-input-number v-model="counts.calls" :min="1" :precision="0" hide-button /></label>
        </div>
        <a-checkbox v-if="!batch" v-model="cache">输入 Token 含缓存读写</a-checkbox>
        <p v-else>按整批输入 Token 计费，单条上限由上游检查。</p>
        <div v-if="!batch && cache" class="position__inputs">
          <label>每次缓存读<a-input-number v-model="counts.read" :min="0" :precision="0" hide-button /></label>
          <label>每次缓存写<a-input-number v-model="counts.write" :min="0" :precision="0" hide-button /></label>
        </div>
        <p v-if="invalid || comparison?.own.reason" class="warn" role="status">{{ invalid || comparison?.own.reason }}</p>
        <template v-else-if="comparison && comparison.own.total != null">
          <div class="position__totals" aria-live="polite">
            <span>{{ formatNumber(workload.calls) }} 次调用 · 买家预计支付</span>
            <div class="position__line">
              <strong><Money :value="comparison.own.total" trim /></strong>
              <b v-if="comparison.diff === 0n">与其他卖家最低价持平</b>
              <b v-else-if="comparison.diff != null" :class="comparison.diff > 0n ? 'warn' : 'low'">
                比其他卖家最低价{{ comparison.diff > 0n ? '高' : '低' }} <Money :value="comparison.amount" trim />
              </b>
            </div>
            <div v-if="comparison.best">其他卖家 {{ comparison.count }} 份可比报价，最低
              <Money :value="comparison.best.cost.total" trim /> · {{ sellerGroupLabel(comparison.best.quote) }} @{{ comparison.best.quote.short_code }}
            </div>
            <div v-else>{{ pool.peers.length ? '其他报价均无法按当前用量试算。' : '当前没有其他卖家的可比报价。' }}</div>
          </div>
          <div v-if="comparison.fees" class="position__line">
            <span>服务费（{{ formatPpm(feeRate) }}）<Money :value="comparison.fees.fee" trim /></span>
            <b>预计应结 <Money :value="comparison.fees.income" trim /></b>
            <span>未扣上游成本</span>
          </div>
          <p v-else-if="!pool.mine.self_operated">费率未知，暂无法计算应结。</p>
          <div class="position__detail">
            <div class="position__line"><strong>费用明细</strong><span>单价为元 / 百万 Token</span></div>
            <div v-for="r in breakdown" :key="r.quote.listing_id" class="position__row">
              <div class="position__line"><b>{{ r.label }} @{{ r.quote.short_code }}</b><span>单次 <Money :value="r.cost.unit" trim /></span></div>
              <div class="position__rates">
                <span>输入 <UnitPrice :value="r.quote.price_in_micros_per_m" bare /></span>
                <span v-if="!batch">输出 <UnitPrice :value="r.quote.price_out_micros_per_m" bare /></span>
                <span v-if="workload.read">缓存读 <UnitPrice :value="r.quote.cache_supported ? r.quote.price_cache_read_micros_per_m : null" bare /></span>
                <span v-if="workload.write">缓存写 <UnitPrice :value="r.quote.cache_supported ? r.quote.price_cache_write_micros_per_m : null" bare /></span>
              </div>
              <p v-if="r.cost.total != null && r.cost.fallback">没有单独缓存价的部分按普通输入价估算。</p>
              <p v-if="r.cost.total != null && r.quote.overhead_bearer === 'buyer'">
                每次已计入附加提示词费用约 <Money :value="r.cost.extra" trim />。买家需在路由配置中允许此类报价。
              </p>
            </div>
          </div>
          <details v-if="comparison.skipped.length">
            <summary>另有 {{ comparison.skipped.length }} 份报价未计入</summary>
            <p v-for="r in comparison.skipped" :key="r.quote.listing_id">@{{ r.quote.short_code }} · {{ r.cost.reason }}</p>
          </details>
        </template>
      </template>
    </div>
    <template #footer>
      <div v-if="target" class="position__footer">
        <router-link :to="qualityLink(target.id)">查看质量</router-link>
        <router-link v-if="pool" :to="{ name: 'model-detail', params: { modelCode: target.model }, query: { listing: target.short, view: 'market' } }">买家视角</router-link>
        <a-button v-if="editable" type="primary" :disabled="!pool || frozen" @click="edit">去调价</a-button>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.position { font-size: 13px; color: var(--st-text-1); overflow-wrap: anywhere; }
.position__line, .position__rates, .position__footer { display: flex; align-items: baseline; flex-wrap: wrap; gap: 6px 14px; }
.position__line { margin-bottom: 8px; }
.position__line > strong:first-child { margin-right: auto; }
.position__line > span, .position p, .position__rates { color: var(--st-text-2); }
.position__line > span, .position p { font-size: 12px; }
.position__inputs { display: grid; grid-auto-columns: minmax(0, 1fr); grid-auto-flow: column; gap: 8px; margin: 16px 0 10px; }
.position__inputs label { display: grid; gap: 5px; min-width: 0; }
.position__inputs :deep(.arco-input-number) { width: 100%; min-width: 0; }
.position__totals { line-height: 1.65; background: var(--st-bg-page); border-radius: 8px; margin: 16px 0 12px; padding: 14px; }
.position__totals strong { font-size: 22px; }
.position__totals .position__line { margin: 0 0 4px; }
.position__totals > span { font-size: 12px; color: var(--st-text-2); }
.position__detail { margin-top: 22px; }
.position__row { padding: 12px 0; border-top: 1px solid var(--st-table-line); }
.position__row p { margin: 5px 0 0; }
.position summary { color: var(--st-text-2); cursor: pointer; }
.position .warn { color: var(--st-warning); }
.position .low { color: var(--st-success); }
.position__footer { align-items: center; justify-content: flex-end; }
.position__footer a { color: var(--st-primary-fill); }
</style>
