<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { getPublicListing, type QuoteRow } from '@/api/market'
import OfferDrawer from './OfferDrawer.vue'
import Money from '@/components/Money.vue'
import { quoteSupplyText, sellerGroupLabel } from '@/utils/seller-group'
import SourceTag from '@/components/SourceTag.vue'
import { ppmPct } from '@/utils/trust'
import { selectionIssue } from './record'
import { PICK_MIN_SAMPLES } from './picks'
import { formatLatency, formatNumber, yuanToMicro } from '@/utils/format'
import { matchQuotes, offerModel, type QuotePriority, workloadError, type Workload } from './quoteEstimate'
import { useQuoteDelivery } from './useQuoteDelivery'

const props = defineProps<{
  quotes: QuoteRow[]
  embed: boolean
  maxOutput?: number | null
  selected?: string | null
  loading: boolean
  // 从请求详情打开时每次挂载一份新试算，不把历史用量放进地址栏或浏览器存储。
  history?: { model: string; cost: number; usage: Workload }
  demand?: { model: string; excluded: number; error: string; market?: boolean; truncated?: boolean }
}>()
const emit = defineEmits<{ refresh: []; buy: [short: string]; close: []; trial: [usage: Workload | null]; sell: [usage: Workload] }>()
const inspected = ref<QuoteRow | null>(null)
const refreshLabel = computed(() => props.demand?.market ? '刷新在售价' : '刷新响应')
const initial = props.history?.usage
const visible = ref(!!initial || !!props.demand)
const useCache = ref(!!(initial?.read || initial?.write))
const input = ref(initial?.input ?? 1000)
const output = ref(initial?.output ?? 500)
const calls = ref(initial?.calls ?? 1000)
const read = ref(initial?.read ?? 0)
const write = ref(initial?.write ?? 0)
const workload = computed(() => ({
  batch: props.embed, maxOutput: props.maxOutput,
  input: input.value, output: props.embed ? 0 : output.value, calls: calls.value,
  read: !props.embed && useCache.value ? read.value : 0,
  write: !props.embed && useCache.value ? write.value : 0,
}))
const invalid = computed(() => workloadError(workload.value))
function applyUsage(usage: Workload) {
  input.value = usage.input
  output.value = usage.output
  calls.value = usage.calls
  read.value = usage.read
  write.value = usage.write
  useCache.value = !!(usage.read || usage.write)
}
watch(workload, value => {
  if (visible.value && !props.history && !props.demand) emit('trial', invalid.value ? null : value)
})
const priority = ref<QuotePriority>('cost')
const budgetText = ref('')
const budget = computed(() => {
  const s = budgetText.value.trim()
  return /^\d+(?:\.\d{0,6})?$/.test(s) ? yuanToMicro(s) : null
})
const problem = computed(() => invalid.value || (budgetText.value.trim() && budget.value === null
  ? '总预算请填非负金额，最多 6 位小数。' : ''))
const model = computed(() => props.history?.model || props.demand?.model || offerModel(props.quotes[0]))
const { delivery, failed, retry } = useQuoteDelivery(() =>
  visible.value && priority.value === 'delivery' && props.quotes.length && !props.demand?.error && !props.loading ? model.value : '')
const result = computed(() => matchQuotes(visible.value && !problem.value && !props.demand?.error ? props.quotes : [],
  workload.value, priority.value, budget.value, PICK_MIN_SAMPLES, delivery.value))
const eligible = computed(() => result.value.matches.map(r => r.quote))

const checking = ref('')
const failure = ref('')
function choose(short: string) {
  if (props.loading || !eligible.value.some(q => q.short_code === short)) return
  // 求购由父组件同时核对需求、挂牌和行情，失败时保留试算条件。
  if (!props.demand) visible.value = false
  emit('buy', short)
}

// 直接从试算结果选用时也要核对现价。更改用量、关闭或刷新列表后丢弃上一次核对。
watch([result, () => props.loading, inspected], () => {
  checking.value = ''
  failure.value = ''
  if (!visible.value) inspected.value = null
}, { flush: 'sync' })
watch(checking, async (short, _, onCleanup) => {
  const quote = eligible.value.find(q => q.short_code === short)
  if (!quote || props.loading) return
  const controller = new AbortController()
  const { signal } = controller
  onCleanup(() => controller.abort())
  try {
    const d = await getPublicListing(short, { silent: true, signal })
    if (signal.aborted || checking.value !== short) return
    failure.value = selectionIssue(quote, d, Date.now())
    if (!failure.value) choose(short)
  } catch {
    if (!signal.aborted) failure.value = '暂时无法确认现价，请刷新后重试。'
  } finally {
    if (!signal.aborted) checking.value = ''
  }
})
</script>

<template>
  <a-button v-if="!history && !demand" size="small" type="outline" :disabled="!quotes.length || loading" @click="visible = true">按用量比价</a-button>
  <a-drawer v-model:visible="visible" width="min(780px, 100vw)" title="按用量比价" :footer="false" unmount-on-close
    :closable="!demand || !loading" :mask-closable="!demand || !loading" :esc-to-close="!demand || !loading" @close="emit('close')">
    <template v-if="!history" #title>
      <div class="estimate__title">
        {{ demand?.market ? '比较在售报价' : demand ? '比较卖家响应' : '按用量比价' }}
        <a-link v-if="demand" :disabled="loading" @click="emit('refresh')">{{ loading ? '核对中…' : refreshLabel }}</a-link>
        <a-link v-else :disabled="loading || !!invalid" @click="emit('sell', workload)">带此用量上架</a-link>
      </div>
    </template>
    <div class="estimate" :inert="!!demand && loading">
      <template v-if="demand">
        <p v-if="demand.market" class="estimate__help"><b>{{ demand.model }}</b> · 按需求单价上限筛选纯净计费的在售报价，不计入卖家响应。
          <span v-if="demand.truncated">按输入价、输出价升序取前 100 份。</span>
          <span v-if="demand.excluded">另有 {{ demand.excluded }} 份暂无法核价。</span>
        </p>
        <p v-else class="estimate__help"><b>{{ demand.model }}</b> · 仅比较本条需求的有效响应<span v-if="demand.excluded">，{{ demand.excluded }} 份已失效或暂无法核价</span>。</p>
        <slot name="changes" />
        <slot name="usage" :apply="applyUsage" />
      </template>
      <div v-if="history" class="estimate__history">
        <b>{{ history.model }}</b> · 原单 1 次 <Money :value="history.cost" detail />
        <p>已带入原单用量，扣除原线路的附加提示词。修改数量只影响本次试算。</p>
        <slot name="history-note" />
      </div>
      <div class="estimate__fields">
        <label>每次输入总量
          <a-input-number v-model="input" :min="1" :precision="0" hide-button />
        </label>
        <label v-if="!embed">每次输出
          <a-input-number v-model="output" :min="0" :precision="0" hide-button />
        </label>
        <label>调用次数
          <a-input-number v-model="calls" :min="1" :precision="0" hide-button />
        </label>
        <label>总预算（元）
          <a-input v-model="budgetText" inputmode="decimal" allow-clear placeholder="不限" />
        </label>
      </div>
      <div v-if="!embed" class="estimate__cache">
        <a-checkbox v-model="useCache">输入包含缓存读写</a-checkbox>
        <span v-if="useCache">读写量已包含在输入总量内</span>
      </div>
      <div v-if="useCache && !embed" class="estimate__fields">
        <label>每次缓存读取
          <a-input-number v-model="read" :min="0" :precision="0" hide-button />
        </label>
        <label>每次缓存写入
          <a-input-number v-model="write" :min="0" :precision="0" hide-button />
        </label>
      </div>
      <p v-if="demand" class="estimate__help">{{ embed ? '输入为整批 Token，单条长度限制由上游检查。' : '用量单位为 Token。' }}按现价试算，预算仅用于筛选。</p>
      <p v-else class="estimate__help">{{ history ? '按在售报价试算，不重发请求。' : '按当前筛选和现价试算。' }}{{ embed ? '输入为整批 Token，单条长度限制由上游检查。' : '用量单位为 Token。输入不含上游附加提示词，附加费已估入总价。' }}预算只用于比价，不限制实际扣费。</p>
      <a-radio-group v-model="priority" class="estimate__sort" type="button" size="small" aria-label="排序方式">
        <a-radio value="cost">总价最低</a-radio>
        <a-radio value="delivery">完整交付优先</a-radio>
        <a-radio value="success">成功率最高</a-radio>
        <a-radio v-if="!embed" value="latency">首字最快</a-radio>
      </a-radio-group>
      <p v-if="priority === 'delivery' && delivery" class="estimate__help">近 7 天满 {{ formatNumber(delivery.min) }} 次买家请求才参与排名。按最终结果统计，含限流和断开，排除拦截和探测。交付率相同时优先总价低的报价。</p>
      <p v-else-if="priority === 'success' || priority === 'latency'" class="estimate__help">仅比较近 7 天满 {{ PICK_MIN_SAMPLES }} 次买家请求且有对应指标的报价。{{ priority === 'success' ? '成功率按扣费统计，排除限流，已扣费的断流也可能计为成功。' : '' }}同等表现优先总价低的报价。</p>
      <a-alert v-if="demand?.error" type="warning">
        {{ demand.error }}
        <template #action><a-link :disabled="loading" @click="emit('refresh')">{{ refreshLabel }}</a-link></template>
      </a-alert>
      <a-alert v-else-if="problem" type="warning">{{ problem }}</a-alert>
      <a-empty v-else-if="!quotes.length" :description="demand?.market ? '暂无可比的在售报价，需求仍在进行中' : demand ? '暂无可比的有效响应' : '当前筛选没有报价'" />
      <div v-else-if="priority === 'delivery' && !delivery" class="estimate__notice" role="status">
        <template v-if="failed || !model">
          暂时无法核对完整交付率。
          <a-link @click="model ? retry() : emit('refresh')">重试</a-link>
          <a-link @click="priority = 'cost'">按总价查看</a-link>
        </template>
        <template v-else>正在核对近 7 天交付…</template>
      </div>
      <template v-else>
        <div class="estimate__caption" aria-live="polite">
          <b>{{ formatNumber(workload.calls) }} 次调用 · {{ eligible.length ? quoteSupplyText(eligible) : '暂无匹配报价' }}</b>
          <a-link v-if="budget !== null" @click="budgetText = ''">清除预算</a-link>
        </div>
        <div v-if="result.gap" class="estimate__notice">
          按当前条件最低需 <Money :value="result.gap.total" trim />，还差 <Money :value="result.gap.difference" trim />。
          <a-link v-if="result.gap.calls" @click="calls = result.gap.calls">改为 {{ formatNumber(result.gap.calls) }} 次</a-link>
        </div>
        <div v-if="result.unmeasured && result.affordable > eligible.length" class="estimate__help">
          另有 {{ result.affordable - eligible.length }} 份报价样本不足。
          <a-link @click="priority = 'cost'">按总价查看 {{ result.affordable }} 份报价</a-link>
        </div>
        <div v-if="failure" role="alert" class="estimate__notice">
          {{ failure }} <a-link :disabled="loading" @click="emit('refresh')">刷新报价</a-link>
        </div>
        <div v-for="{ quote, cost, upper, measured, delivery: sample } in result.matches" :key="quote.short_code" class="estimate__row">
          <div class="estimate__seller">
            <strong>{{ sellerGroupLabel(quote) }} <SourceTag :source="quote.source_tag" :self-operated="quote.self_operated" /></strong>
            <small>{{ quote.model_param }} <a-link @click="inspected = quote">履约与价格</a-link></small>
            <small v-if="sample" class="estimate__delivery">
              <b>完整交付 {{ ppmPct(sample.delivery_rate_ppm, 2) }}</b>
              · {{ formatNumber(sample.delivered) }} / {{ formatNumber(sample.requests) }} 次
              <template v-if="sample.limited"> · 限流 {{ formatNumber(sample.limited) }} 次</template>
              <template v-if="sample.stream_errors"> · 流式中断 {{ formatNumber(sample.stream_errors) }} 次</template>
            </small>
            <small v-else-if="measured">
              近 7 天 {{ formatNumber(quote.sample_n_7d) }} 次买家请求 · 成功率 {{ ppmPct(quote.success_rate_7d_ppm, 2) }}
              <template v-if="!embed"> · 首字中位 {{ formatLatency(quote.ttft_p50_7d_ms) }}</template>
            </small>
            <small v-else>近 7 天买家请求不足 {{ PICK_MIN_SAMPLES }} 次</small>
            <small v-if="cost.fallback">无单独缓存价，按普通输入价估算</small>
            <small v-if="quote.overhead_bearer === 'buyer'">每次含附加提示词约 <Money :value="cost.extra" trim /></small>
            <small v-if="upper !== null" :class="{ warn: budget !== null && upper > budget }">
              按附加费上限共 <Money :value="upper" trim />{{ budget !== null && upper > budget ? '，可能超预算' : '' }}
            </small>
          </div>
          <div class="estimate__cost"><b><Money :value="cost.total" trim /></b><small v-if="workload.calls > 1">每次 <Money :value="cost.unit" trim /></small></div>
          <a-button size="small" :type="quote.short_code === selected ? 'primary' : 'outline'"
            :loading="checking === quote.short_code" :disabled="loading || !!checking"
            @click="demand ? choose(quote.short_code) : checking = quote.short_code">
            {{ quote.short_code === selected ? '已选用' : '选用' }}
          </a-button>
        </div>
        <details v-if="result.skipped.length" :open="!eligible.length" class="estimate__skipped">
          <summary>未匹配的 {{ result.skipped.length }} 份报价</summary>
          <div v-for="row in result.skipped" :key="row.quote.short_code">
            <span>{{ sellerGroupLabel(row.quote) }} @{{ row.quote.short_code }}</span>
            <span>{{ row.reason }} <Money v-if="row.difference" :value="row.difference" trim /></span>
          </div>
        </details>
      </template>
    </div>
    <OfferDrawer :target="inspected" :quotes="eligible" :loading="loading" :kind="embed ? 'embedding' : null" :delivery="delivery"
      @close="inspected = null" @refresh="emit('refresh')" @buy="choose" />
  </a-drawer>
</template>

<style scoped>
.estimate { color: var(--st-text-1); overflow-wrap: anywhere; }
.estimate :deep(.arco-alert) { margin-bottom: 12px; }
.estimate__title { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 18px; }
.estimate__title :deep(.arco-link) { font-size: 13px; font-weight: normal; }
.estimate__history { margin-bottom: 16px; padding: 12px; font-size: 13px; overflow-wrap: anywhere; background: var(--st-bg-page); border-radius: 6px; }
.estimate__history p { color: var(--st-text-2); margin: 6px 0 0; line-height: 1.6; }
.estimate :deep(.st-money) { white-space: normal; overflow-wrap: anywhere; }
.estimate__fields { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(120px, 1fr)); }
.estimate__fields label { display: grid; gap: 8px; font-size: 13px; color: var(--st-text-2); }
.estimate__fields :deep(.arco-input-number) { width: 100%; }
.estimate__cache, .estimate__caption { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 16px; margin: 14px 0; }
.estimate__caption { justify-content: space-between; margin: 20px 0 10px; }
.estimate__caption span, .estimate__cache span, .estimate__help, .estimate__row small { color: var(--st-text-2); font-size: 12px; line-height: 1.6; }
.estimate__row { display: grid; grid-template-columns: minmax(0, 1fr) auto auto; gap: 12px 20px; align-items: center; padding: 15px 0; border-top: 1px solid var(--st-table-line); }
.estimate__seller, .estimate__cost { display: grid; gap: 4px; overflow-wrap: anywhere; }
.estimate__seller strong { font-weight: 500; }
.estimate__delivery b { color: var(--st-text-1); font-variant-numeric: tabular-nums; }
.estimate__cost { text-align: right; font-variant-numeric: tabular-nums; }
.estimate__notice { padding: 10px 12px; background: var(--st-bg-page); border-radius: 6px; line-height: 1.7; }
.estimate__seller small.warn { color: var(--st-warning); }
.estimate__skipped { margin-top: 12px; font-size: 13px; color: var(--st-text-2); overflow-wrap: anywhere; }
.estimate__skipped summary { cursor: pointer; padding: 10px 0; }
.estimate__skipped div { display: flex; flex-wrap: wrap; justify-content: space-between; gap: 4px 12px; padding: 6px 0; }
.estimate__help { margin: 12px 0; }
.estimate .estimate__sort { display: flex; width: fit-content; flex-wrap: wrap; }
@media (max-width: 600px) {
  .estimate__row { grid-template-columns: 1fr auto; }
  .estimate__seller { grid-column: 1 / -1; }
  .estimate__cost { text-align: left; }
  .estimate :deep(.arco-radio-button-content) { padding: 0 7px; }
}
@media (max-width: 379px) {
  .estimate .estimate__sort { display: grid; width: 100%; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .estimate :deep(.arco-radio-button) { text-align: center; }
  .estimate :deep(.arco-radio-button:nth-child(odd))::before { display: none; }
}
</style>
