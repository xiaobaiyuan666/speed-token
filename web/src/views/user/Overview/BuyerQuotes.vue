<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { IconBookmark, IconPushpin } from '@arco-design/web-vue/es/icon'
import BuyerQuoteRepeat from './BuyerQuoteRepeat.vue'
import BuyerQuoteInterruptions from './BuyerQuoteInterruptions.vue'
import { getBuyerQuotes, setQuotePin, type BuyerQuote, type BuyerQuotes } from '@/api/console/buyer-quotes'
import { getLog } from '@/api/console/usage'
import { getModel, getPublicListing, getQuotes, type QuoteRow } from '@/api/market'
import Money from '@/components/Money.vue'
import { normKind } from '@/utils/model-kind'
import { formatMoneyTrim, formatNumber, microToYuanTrim } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { buyerCallLink } from '@/utils/trade-links'
import { selectionIssue, reviewedOffer } from '../../public/ModelDetail/record'
import { estimate, type Workload } from '../../public/ModelDetail/quoteEstimate'
import QuoteEstimator from '../../public/ModelDetail/QuoteEstimator.vue'
import { reasonLabel } from '../Usage/alternatives'
import { repriceWorkload } from '../Usage/reprice'
import { deliveredQuote, estimateChange } from '../Usage/quoteReview'
import { errText } from '../Wallet/helpers'
import { billIssue, buyerRates, comparableOffers, comparisonCall, comparisonKey, issueName, reminderQuote, reuseIssue } from './buyerQuotes'

const props = defineProps<{ reminder?: string }>()
const emit = defineEmits<{ close: [] }>()
const session = useSessionStore()
const confirmUnpin = ref('')
const router = useRouter()
const size = 5
const filter = ref('')
const keyword = ref('')
const pinned = ref(props.reminder !== undefined)
const missingPlan = ref(false)
const interrupted = ref(false)
const expanded = ref('')
const page = ref(1)
const results = shallowRef<BuyerQuotes>()
const rows = computed(() => results.value?.items.map(quote => ({
  quote, rates: buyerRates(quote), incident: quote.last_incomplete, source: comparisonCall(quote),
})) ?? [])
const loading = ref(false)
const loadError = ref('')
const issue = ref('')
const action = ref('')
const target = ref('')
const busy = computed(() => loading.value || !!action.value)
const controller = new AbortController()
const opts = { signal: controller.signal, silent: true }
onBeforeUnmount(() => controller.abort())
watch(() => session.account?.id, () => {
  controller.abort()
  results.value = repeat.value = comparison.value = undefined
  emit('close')
}, { flush: 'sync' })
onMounted(() => load(1, props.reminder))

function search() {
  keyword.value = filter.value.trim()
  void load(1)
}

async function load(next = page.value, reminder?: string) {
  if (busy.value || opts.signal.aborted) return
  missingPlan.value = false
  expanded.value = confirmUnpin.value = ''
  loading.value = true
  loadError.value = issue.value = ''
  try {
    const query = { q: keyword.value, interrupted: interrupted.value ? 1 as const : undefined, page: next, page_size: reminder === undefined ? size : 20, pinned: pinned.value ? 1 as const : undefined }
    const result = await getBuyerQuotes(query, opts)
    if (opts.signal.aborted) return
    // 个人置顶上限 20 项。提醒定位取一次完整列表，关闭检查后保留该项所在页。
    if (reminder !== undefined) {
      const match = reminderQuote(result.items, reminder)
      const start = match ? Math.floor(result.items.indexOf(match) / size) * size : 0
      page.value = start / size + 1
      results.value = { total: result.total, items: result.items.slice(start, start + size) }
      missingPlan.value = !match
      repeat.value = match
    } else if (next > 1 && !result.items.length) { // 取消末页最后一项置顶后回到首页
      results.value = await getBuyerQuotes({ ...query, page: 1 }, opts)
      page.value = 1
    } else {
      page.value = next
      results.value = result
    }
  } catch (e) {
    results.value = undefined
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}

async function pin(row: BuyerQuote, confirmed = false) {
  if (busy.value || opts.signal.aborted) return
  if (row.repeat_plan && !confirmed) {
    confirmUnpin.value = row.listing_id
    return
  }
  confirmUnpin.value = ''
  target.value = row.listing_id
  action.value = 'pin'
  issue.value = ''
  try {
    await setQuotePin(row.listing_id, { pinned: !row.pinned, repeat_version: row.repeat_version }, opts)
  } catch (e) {
    issue.value = errText(e)
    return
  } finally {
    action.value = ''
  }
  await load(row.pinned ? page.value : 1)
}

function openOffer(model: string, offer: QuoteRow, keyId: string) {
  return router.push({ name: 'model-detail', params: { modelCode: model },
    query: { listing: offer.short_code, buy: '1' },
    state: {
      reviewedOffer: reviewedOffer(offer),
      repeatKey: { id: keyId, model, listing: offer.short_code },
    },
  })
}

const repeat = shallowRef<BuyerQuote>()
function saved(row: BuyerQuote) {
  if (controller.signal.aborted || repeat.value?.listing_id !== row.listing_id) return
  const wasPinned = repeat.value.pinned
  repeat.value = row
  void load(wasPinned ? page.value : 1)
}
const changeLabel = { restored: '已恢复供应', repriced: '价格已更新', unavailable: '原报价暂不可用' }
const comparison = shallowRef<{
  row: BuyerQuote
  history: { model: string; cost: number; usage: Workload }
  keyId: string
  comparedAt: string
  refunded: boolean
  offers: QuoteRow[]
  computedAt: string
  unchanged: boolean
  maxOutput: number | null
  cost: ReturnType<typeof estimate> | null
  change: ReturnType<typeof estimateChange>
}>()

async function compare(row: BuyerQuote, refresh = false) {
  const source = comparisonCall(row)
  if (busy.value || !row.model_enabled || !source) return
  target.value = row.listing_id
  action.value = 'compare'
  issue.value = ''
  try {
    const [bill, model, quotes] = await Promise.all([
      getLog(source.request_id, opts), getModel(row.model_code, opts), getQuotes(row.model_code, undefined, opts),
    ])
    if (opts.signal.aborted || (refresh && !comparison.value)) return
    issue.value = billIssue(row, bill)
    if (issue.value) return
    if (model.model_code !== row.model_code || quotes.model_code !== row.model_code || normKind(model.kind) !== row.kind) {
      issue.value = '模型或计费方式已变化，请刷新后重试。'
      return
    }
    const usage = repriceWorkload(bill)
    if (!usage) {
      issue.value = '无法核对原单用量、缓存或附加量明细。'
      return
    }
    const offers = comparableOffers(row, quotes.items)
    if (!offers.length) {
      issue.value = '暂无已验真且计价完整的可用报价。'
      return
    }
    const maxOutput = model.max_output_tokens
    const original = deliveredQuote(bill, offers)
    const cost = original && estimate(original, { ...usage, maxOutput })
    comparison.value = {
      row, offers, maxOutput, cost, change: estimateChange(bill.cost_micros, cost?.unit ?? null),
      history: { model: row.model_code, cost: bill.cost_micros, usage },
      comparedAt: bill.request_time, refunded: !!bill.refund, keyId: comparisonKey(row, bill),
      computedAt: quotes.computed_at, unchanged: refresh && quotes.computed_at === comparison.value?.computedAt,
    }
  } catch {
    if (!opts.signal.aborted && (!refresh || comparison.value)) issue.value = '账单或当前报价加载失败，请重试。'
  } finally {
    if (issue.value) comparison.value = undefined
    action.value = ''
  }
}

function selectCompared(short: string) {
  const c = comparison.value
  const offer = c?.offers.find(q => q.short_code === short)
  if (!c || !offer || busy.value) return
  // 试算抽屉已核对挂牌现价。接入页再核对一次，切换报价时不预选原单密钥。
  void openOffer(c.row.model_code, offer, offer.listing_id === c.row.listing_id ? c.keyId : '')
}

async function reuse(row: BuyerQuote) {
  if (busy.value || !row.current || row.reason) return
  target.value = row.listing_id
  action.value = 'reuse'
  issue.value = ''
  try {
    const [fresh, detail, quotes] = await Promise.all([
      getBuyerQuotes({ listing: row.listing_id }, opts),
      getPublicListing(row.short_code, opts),
      getQuotes(row.model_code, undefined, opts),
    ])
    if (opts.signal.aborted) return
    const offer = quotes.model_code === row.model_code ? quotes.items.find(q => q.short_code === row.short_code) : undefined
    issue.value = reuseIssue(row, fresh.items.length === 1 ? fresh.items[0] : undefined, offer) ||
      selectionIssue(offer, detail, Date.now())
    if (!issue.value && offer) await openOffer(row.model_code, offer, fresh.items[0]?.last_key_id || '')
  } catch {
    if (!opts.signal.aborted) issue.value = '暂时无法确认现价，请刷新后重试。'
  } finally {
    action.value = ''
  }
}
</script>

<template>
  <a-drawer visible title="常用报价" width="min(670px, 100vw)" :footer="false" @cancel="$emit('close')">
    <div class="bq">
      <div class="bq__toolbar">
        <a-input-search v-model="filter" placeholder="搜索模型或挂牌短码" allow-clear :disabled="busy" :max-length="100"
          @search="search" @press-enter="search" @clear="filter = ''; search()" />
        <a-checkbox v-model="pinned" :disabled="busy" @change="load(1)">只看置顶</a-checkbox>
        <a-checkbox v-model="interrupted" :disabled="busy" @change="load(1)">含中断扣费</a-checkbox>
        <a-link :disabled="busy" @click="load()">刷新</a-link>
      </div>
      <p>近 30 天扣费的报价，最多置顶 20 份长期保留。</p>
      <a-alert v-if="missingPlan" type="info">这份复购设置已移除或报价无法查询，请查看其他常用报价。</a-alert>
      <a-alert v-if="loadError" type="error">{{ loadError }} <a-link @click="load()">重试</a-link></a-alert>
      <a-spin v-else :loading="loading" class="bq__list">
        <a-empty v-if="results && !rows.length" :description="keyword || interrupted ? '没有匹配的报价' : pinned ? '暂无置顶报价' : '近 30 天暂无扣费报价'">
          <template #image><IconBookmark :size="32" /></template>
        </a-empty>
        <article v-for="{ quote: row, rates, incident, source } in rows" :key="row.listing_id" class="bq__row">
          <div class="bq__head">
            <strong>{{ row.model_code }}@{{ row.short_code }}</strong>
            <span v-if="!row.model_enabled" class="bq__warning">模型已停用</span>
            <span v-else-if="row.reason" class="bq__warning">{{ reasonLabel[row.reason] }}</span>
            <a-link :disabled="busy" :loading="target === row.listing_id && action === 'pin'" @click="pin(row)">
              <template #icon><IconPushpin /></template>{{ row.pinned ? '取消置顶' : '置顶' }}
            </a-link>
          </div>
          <div v-if="row.listing_id === confirmUnpin" class="bq__stats">
            <span class="bq__warning">取消置顶会同时移除复购设置{{ row.repeat_plan?.alerts_enabled || row.repeat_plan?.budget_alerts_enabled ? '和站内提醒' : '' }}。</span>
            <a-link status="danger" @click="pin(row, true)">确认取消</a-link>
            <a-link @click="confirmUnpin = ''">保留</a-link>
          </div>
          <div v-else-if="row.repeat_plan" class="bq__stats">
            <span>复购 · {{ row.repeat_plan.days }} 天<template v-if="row.repeat_plan.budget_micros != null"> · 预算 {{ formatMoneyTrim(row.repeat_plan.budget_micros) }}</template></span>
            <span v-if="row.repeat_plan.budget_alerts_enabled">{{ row.repeat_plan.alerts_enabled ? '报价与预算提醒' : '预算提醒' }}</span>
            <span v-else-if="row.repeat_plan.alerts_enabled">已订阅提醒</span>
            <span v-if="row.repeat_plan.change" :class="row.repeat_plan.change === 'restored' ? 'bq__restored' : 'bq__warning'">
              {{ changeLabel[row.repeat_plan.change] }}
            </span>
          </div>
          <div class="bq__stats">
            <template v-if="row.success + row.failed + row.limited + row.disconnected || row.cost_micros !== '0'">
              <span>成功 {{ formatNumber(row.success) }}</span>
              <span :class="{ bq__warning: row.failed }">失败 {{ formatNumber(row.failed) }}</span>
              <span v-if="row.limited">限流 {{ formatNumber(row.limited) }}</span>
              <span v-if="row.disconnected">客户端断开 {{ formatNumber(row.disconnected) }}</span>
              <span>原扣费 {{ formatMoneyTrim(row.cost_micros) }}</span>
              <template v-if="row.returned_micros && row.returned_micros !== '0' && row.net_micros != null">
                <span>已退 {{ formatMoneyTrim(row.returned_micros) }}</span>
                <span>净额 {{ formatMoneyTrim(row.net_micros) }}</span>
              </template>
            </template>
            <span v-else>近 30 天暂无调用</span>
          </div>
          <div v-if="incident" class="bq__incident">
            <span :class="{ bq__warning: !incident.recovery && incident.outcome !== 'disconnected' }">
              {{ beijingShort(incident.request_time) }} {{ issueName[incident.outcome] }}
            </span>
            <router-link class="bq__bill" :to="buyerCallLink(incident.request_id, incident.request_time)">
              {{ incident.cost_micros !== '0' ? '核对扣费 ' + formatMoneyTrim(incident.cost_micros) : '查看回执' }}
            </router-link>
            <router-link v-if="incident.recovery" class="bq__bill" :to="buyerCallLink(incident.recovery.request_id, incident.recovery.request_time)">
              此后完整交付 · {{ beijingShort(incident.recovery.request_time) }}
            </router-link>
            <span v-else>此后暂无完整交付</span>
          </div>
          <template v-if="row.interrupted_charges">
            <div class="bq__stats">
              <a-link :disabled="busy" :aria-expanded="expanded === row.listing_id"
                @click="expanded = expanded === row.listing_id ? '' : row.listing_id">
                {{ expanded === row.listing_id ? '收起' : '查看' }}中断扣费 · {{ row.interrupted_charges }} 笔
              </a-link>
              <span v-if="row.interrupted_net_micros != null">中断净额 {{ formatMoneyTrim(row.interrupted_net_micros) }}</span>
            </div>
            <BuyerQuoteInterruptions v-if="expanded === row.listing_id" :listing="row.listing_id" />
          </template>
          <div v-if="rates.length" class="bq__prices">
            <div class="bq__units">
              <span>{{ !row.current ? '上次扣费单价' : !row.previous ? '现价' : rates.some(v => v.changed) ? '上次扣费 → 现价' : '现价与上次相同' }}（元 / 百万 Token）</span>
              <span v-if="row.current && row.kind === 'chat'">
                <template v-if="row.previous?.overhead_bearer && row.previous.overhead_bearer !== row.current.overhead_bearer">附加量承担方式已变更 · </template>
                {{ row.current.overhead_bearer === 'buyer' ? '买家' : '卖家' }}承担附加量
              </span>
            </div>
            <div class="bq__rates">
              <div v-for="price in rates" :key="price.label">
                <span>{{ price.label }}</span>
                <div>
                  <span v-if="price.changed">{{ price.old == null ? '—' : microToYuanTrim(price.old) }} → </span>
                  <b :class="price.trend">{{ row.current && price.now == null ? '—' : microToYuanTrim(price.now ?? price.old) }}</b>
                </div>
              </div>
            </div>
          </div>
          <p v-if="row.last_paid && !row.previous">缺少历史单价，按原单试算时以实际扣费为准。</p>
          <a-alert v-if="issue && target === row.listing_id" type="warning">
            {{ issue }} <a-link @click="load()">刷新</a-link>
          </a-alert>
          <div class="bq__actions">
            <router-link v-if="row.request_id && row.last_paid && row.request_id !== incident?.request_id && row.request_id !== incident?.recovery?.request_id"
              class="bq__bill" :to="buyerCallLink(row.request_id, row.last_paid)">
              最近账单 · {{ beijingShort(row.last_paid) }}
            </router-link>
            <div v-if="row.model_enabled">
              <a-link :disabled="busy" @click="repeat = row">
                {{ row.repeat_plan ? row.reason ? '重算备选' : '按设置重算' : '复购检查' }}
              </a-link>
              <a-link v-if="source" :disabled="busy"
                :loading="target === row.listing_id && action === 'compare'" @click="compare(row)">
                {{ source.request_id === row.request_id ? '按原单比价' : '用完整账单比价' }}
              </a-link>
              <a-link v-if="!source || (issue && target === row.listing_id)" :disabled="busy"
                @click="router.push({ name: 'model-detail', params: { modelCode: row.model_code }, query: { view: 'market' } })">同模型比价</a-link>
              <a-button v-if="row.current" size="small" type="primary" :disabled="busy"
                :loading="target === row.listing_id && action === 'reuse'" @click="reuse(row)">再次选用</a-button>
            </div>
          </div>
        </article>
        <a-pagination v-if="results && results.total > size" simple :current="page" :page-size="size"
          :total="results.total" :disabled="busy" @change="load" />
        <p v-if="rows.length" class="bq__foot">按北京时间统计你的调用，包含未扣费失败。限流和客户端断开单列。净额按原扣费减去钱包已到账退款计算。再次选用只打开接入页，不会发起调用或更改路由。</p>
      </a-spin>
    </div>
  </a-drawer>
  <BuyerQuoteRepeat v-if="repeat" :row="repeat" @close="repeat = undefined" @saved="saved" @reload="repeat = undefined; load()"
    @pick="(offer, key) => repeat && openOffer(repeat.model_code, offer, key)" />
  <QuoteEstimator v-if="comparison" :quotes="comparison.offers" :embed="!!comparison.history.usage.batch"
    :loading="busy" :max-output="comparison.maxOutput" :history="comparison.history"
    @refresh="compare(comparison.row, true)" @buy="selectCompared" @close="comparison = undefined">
    <template #history-note>
      <div v-if="comparison.row.comparison_request && comparison.row.comparison_request.request_id !== comparison.row.request_id">
        按 <router-link class="bq__bill" :to="buyerCallLink(comparison.row.comparison_request.request_id, comparison.comparedAt)">{{ beijingShort(comparison.comparedAt) }} 的完整账单</router-link> 试算。
      </div>
      <div>原报价 @{{ comparison.row.short_code }}
        <template v-if="!comparison.cost">当前不可选，以下为同模型备选。</template>
        <template v-else-if="comparison.cost.total === null">{{ comparison.cost.reason }}。</template>
        <template v-else>
          · 按原单用量现价约 <Money :value="comparison.cost.unit" trim />
          <span v-if="comparison.change?.amount">，比原扣费{{ comparison.change.direction }} <Money :value="comparison.change.amount" trim />。</span>
          <span v-else>，与原扣费持平。</span>
          <span v-if="comparison.cost.fallback">无单独缓存价，按普通输入价估算。</span>
        </template>
        <span v-if="comparison.refunded">比较不含退款。</span>
      </div>
      <div v-if="comparison.unchanged" role="status" class="bq__warning">
        行情尚未更新，请稍后重试。
        <a-link :disabled="busy" @click="compare(comparison.row, true)">刷新报价</a-link>
      </div>
    </template>
  </QuoteEstimator>
</template>

<style scoped>
.bq { color: var(--st-text-2); font-size: 13px; line-height: 1.6; font-variant-numeric: tabular-nums; }
.bq p { margin: 8px 0; }
.bq__toolbar, .bq__head, .bq__actions, .bq__units, .bq__stats, .bq__incident, .bq__actions > div {
  display: flex; align-items: center; gap: 6px 14px; flex-wrap: wrap;
}
.bq__toolbar { gap: 8px; flex-wrap: nowrap; }
.bq__toolbar :deep(.arco-input-wrapper) { min-width: 0; flex: 1; }
.bq__toolbar :deep(.arco-checkbox), .bq__toolbar :deep(.arco-link) { flex: none; white-space: nowrap; }
.bq__list { width: 100%; min-height: 100px; display: block; }
.bq__row { padding: 18px 0; border-top: 1px solid var(--st-table-line); }
.bq__head { gap: 4px 8px; }
.bq__head strong { font-size: 15px; color: var(--st-text-1); overflow-wrap: anywhere; }
.bq__head :deep(.arco-link), .bq__actions > div { margin-left: auto; }
.bq__warning, .bq__rates b.up { color: var(--st-warning); }
.bq__restored, .bq__rates b.down { color: var(--st-success); }
.bq__stats, .bq__incident { margin-top: 5px; gap: 2px 12px; }
.bq__prices { margin: 12px 0; padding: 10px 12px; background: var(--color-fill-1); border-radius: 8px; }
.bq__units { font-size: 12px; justify-content: space-between; gap: 2px 10px; }
.bq__rates { display: grid; grid-template-columns: repeat(auto-fit, minmax(112px, 1fr)); gap: 8px; margin-top: 8px; }
.bq__rates b { color: var(--st-text-1); font-weight: 600; }
.bq__rates > div { overflow-wrap: anywhere; }
.bq__actions { margin-top: 8px; }
.bq__bill { color: rgb(var(--primary-6)); text-decoration: none; }
.bq__bill:hover { text-decoration: underline; }
.bq__foot { font-size: 12px; }
@media (max-width: 520px) {
  .bq__row { padding: 14px 0; }
  .bq__toolbar { gap: 2px 8px; flex-wrap: wrap; }
  .bq__toolbar :deep(.arco-input-wrapper) { flex-basis: 100%; }
  .bq__actions { gap: 6px; }
  .bq__actions > div { gap: 8px; }
}
</style>
