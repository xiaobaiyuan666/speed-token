<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { getQuoteRepeat, setQuotePin, type BuyerQuote, type RepeatPlan, type RepeatReport } from '@/api/console/buyer-quotes'
import { getModel, getPublicListing, getQuotes, type QuoteRow } from '@/api/market'
import SupplyPreview from '@/components/SupplyPreview.vue'
import { useSessionStore } from '@/stores/session'
import { formatMoneyTrim as money, formatNumber, microToYuanTrim, yuanToMicro } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { normKind } from '@/utils/model-kind'
import { sellerGroupLabel } from '@/utils/seller-group'
import { buyerCallLink } from '@/utils/trade-links'
import { ppmPct } from '@/utils/trust'
import { estimate } from '../../public/ModelDetail/quoteEstimate'
import { PICK_MIN_SAMPLES } from '../../public/ModelDetail/picks'
import { selectionIssue } from '../../public/ModelDetail/record'
import { compareBatch, type Comparison } from '../Usage/batch'
import { reasonLabel } from '../Usage/alternatives'
import { errText } from '../Wallet/helpers'
import { budgetAlternative } from './BuyerQuoteBudget'
import { repeatChoices, repeatOffers, repeatQualityNotice, sameRepeatHistory } from './buyerQuotes'

const props = defineProps<{ row: BuyerQuote }>()
const emit = defineEmits<{ close: []; reload: []; saved: [row: BuyerQuote]; pick: [offer: QuoteRow, key: string] }>()
const session = useSessionStore()
const report = shallowRef<RepeatReport>()
const history = computed(() => report.value?.history)
const prices = shallowRef<Comparison>()
const choices = computed(() => report.value && prices.value && repeatChoices(props.row.listing_id, report.value, prices.value.rows))
const model = computed(() => props.row.model_code)
const original = computed(() => model.value + '@' + props.row.short_code)
const qualityNotice = computed(() => report.value && repeatQualityNotice(report.value))
const available = computed(() => report.value?.offers.some(o => o.listing_id === props.row.listing_id))
const saved = computed(() => props.row.repeat_plan)
const days = ref<7 | 30>(saved.value?.days ?? 30)
const savedBudget = computed(() => saved.value?.budget_micros == null ? '' : microToYuanTrim(saved.value.budget_micros, false))
const budget = ref(savedBudget.value)
const alerts = ref(saved.value?.alerts_enabled === true)
const limit = computed(() => {
  const value = /^\d+(?:\.\d{0,6})?$/.test(budget.value.trim()) ? yuanToMicro(budget.value) : null
  return value != null && value <= 9223372036854775807n ? value : null
})
const invalidBudget = computed(() => !!budget.value.trim() && limit.value == null)
const budgetAlerts = ref(saved.value?.budget_alerts_enabled === true)
const notifyBudget = computed(() => budgetAlerts.value && limit.value != null)
const alternative = computed(() => {
  if (!choices.value || !report.value || limit.value == null) return
  const otherSellers = new Set(report.value.offers.filter(o => !o.same_seller).map(o => o.listing_id))
  return budgetAlternative(choices.value.rows, props.row.listing_id, otherSellers, limit.value)
})
const saving = ref(false)
const stale = ref(false)
const feedback = ref('')
const edited = computed(() => !saved.value || days.value !== saved.value.days ||
  saved.value.budget_micros !== limit.value?.toString() || saved.value.alerts_enabled !== alerts.value ||
  !!saved.value.budget_alerts_enabled !== notifyBudget.value)
const changed = computed(() => edited.value || saved.value?.change === 'repriced' || saved.value?.change === 'restored')
const more = ref(false)
const busy = ref(false)
const error = ref('')
const controller = new AbortController()
const opts = { signal: controller.signal, silent: true }
const syncing = ref(false)
let syncTimer: ReturnType<typeof setTimeout> | undefined
onBeforeUnmount(() => { clearTimeout(syncTimer); controller.abort() })
watch(() => session.account?.id, () => { controller.abort(); emit('close') }, { flush: 'sync' })
onMounted(() => load())

// 调价或恢复后，公开报价缓存可能还停留在上一版。等一个缓存周期后只重读一次，
// 不打断正在编辑的预算，不把不匹配的价格拿来补全原报价。
function syncQuotes(snapshot: RepeatReport, maxOutput: number | null) {
  syncing.value = true
  syncTimer = setTimeout(async () => {
    const active = () => !controller.signal.aborted && report.value?.history === snapshot.history
    if (!active()) return
    try {
      const quotes = await getQuotes(props.row.model_code, undefined, opts)
      if (!active() || quotes.model_code !== props.row.model_code) return
      const offers = repeatOffers(props.row, snapshot, quotes.items)
      const next = await compareBatch(snapshot.history, offers, maxOutput, estimate, controller.signal)
      if (active() && !busy.value) prices.value = next
    } catch {
      // 保留已核对的备选，仍可手动刷新。
    } finally {
      if (active()) syncing.value = false
    }
  }, 16000)
}

async function load(period = days.value) {
  if (busy.value || controller.signal.aborted) return
  clearTimeout(syncTimer)
  syncing.value = false
  report.value = prices.value = undefined
  more.value = false
  error.value = ''
  busy.value = true
  feedback.value = ''
  if (period !== days.value) budget.value = period === saved.value?.days ? savedBudget.value : ''
  days.value = period
  const row = props.row
  try {
    const [snapshot, detail, quotes] = await Promise.all([
      getQuoteRepeat(row.listing_id, period, opts), getModel(row.model_code, opts), getQuotes(row.model_code, undefined, opts),
    ])
    if (controller.signal.aborted) return
    stale.value = snapshot.repeat_version !== row.repeat_version
    if (stale.value) return
    const h = snapshot.history
    if (h.listing !== row.short_code || h.model_code !== row.model_code || h.kind !== row.kind ||
      quotes.model_code !== row.model_code || detail.model_code !== row.model_code || normKind(detail.kind) !== row.kind ||
      (snapshot.archived && !row.pinned)) {
      error.value = '挂牌或计费方式已变更，请返回刷新常用报价。'
      return
    }
    if (!h.over_limit && h.calls) {
      const offers = repeatOffers(row, snapshot, quotes.items)
      prices.value = await compareBatch(h, offers, detail.max_output_tokens, estimate, controller.signal)
      const refPrice = snapshot.reference_price_id
      if (!controller.signal.aborted && refPrice && snapshot.offers.some(o => o.listing_id === row.listing_id) &&
        !quotes.items.some(q => q.listing_id === row.listing_id && q.price_id === refPrice)) {
        syncQuotes(snapshot, detail.max_output_tokens)
      }
    }
    report.value = snapshot
  } catch (e) {
    if (!controller.signal.aborted) error.value = errText(e)
  } finally {
    busy.value = false
  }
}

async function savePlan(clear = false) {
  const snapshot = report.value
  if (!snapshot || busy.value || stale.value || controller.signal.aborted || (!clear && invalidBudget.value)) return
  const plan: RepeatPlan | undefined = clear ? undefined : { days: days.value, budget_micros: limit.value?.toString(), alerts_enabled: alerts.value, budget_alerts_enabled: notifyBudget.value }
  feedback.value = error.value = ''
  saving.value = busy.value = true
  try {
    const result = await setQuotePin(props.row.listing_id, {
      pinned: true, repeat_version: snapshot.repeat_version, clear_plan: clear,
      repeat_plan: plan && { ...plan, reference_price_id: snapshot.reference_price_id },
    }, opts)
    if (controller.signal.aborted) return
    if (!result.pinned || !result.repeat_version) {
      stale.value = true
      return
    }
    report.value = { ...snapshot, repeat_version: result.repeat_version }
    emit('saved', { ...props.row, pinned: true, repeat_version: result.repeat_version, repeat_plan: plan })
    alerts.value = plan?.alerts_enabled === true
    budgetAlerts.value = plan?.budget_alerts_enabled === true
    budget.value = plan?.budget_micros == null ? '' : microToYuanTrim(plan.budget_micros, false)
    feedback.value = clear ? '已清除设置，保留置顶' : '已保存，下次自动带入'
  } catch (e) {
    if (!controller.signal.aborted) error.value = errText(e)
  } finally {
    saving.value = busy.value = false
  }
}

async function pick(quote: QuoteRow) {
  const old = report.value
  if (!old || busy.value || controller.signal.aborted) return
  busy.value = true
  error.value = ''
  try {
    const [snapshot, detail] = await Promise.all([
      getQuoteRepeat(props.row.listing_id, days.value, opts), getPublicListing(quote.short_code, opts),
    ])
    if (controller.signal.aborted) return
    stale.value = old.repeat_version !== snapshot.repeat_version
    if (stale.value) return
    if (!sameRepeatHistory(old, snapshot) ||
      !repeatOffers(props.row, snapshot, [quote]).length || detail.quality_tier !== 'normal' ||
      detail.verify_status !== 'verified' || selectionIssue(quote, detail, Date.now())) {
      error.value = '用量、报价或供应状态已变化，请刷新后再选。'
      return
    }
    emit('pick', quote, quote.listing_id === props.row.listing_id ? snapshot.last_key_id ?? '' : '')
  } catch (e) {
    if (!controller.signal.aborted) error.value = errText(e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <a-drawer visible title="复购检查" width="min(600px, 100vw)" :footer="false" @cancel="!saving && emit('close')">
    <section class="repeat">
      <header><strong>{{ original }}</strong>
        <a-radio-group type="button" size="small" :model-value="days" :disabled="busy" @change="v => load(v === 7 ? 7 : 30)">
          <a-radio :value="7">7 天</a-radio><a-radio :value="30">30 天</a-radio>
        </a-radio-group>
        <a-link :disabled="busy" @click="load()">刷新</a-link>
      </header>
      <a-alert v-if="stale || error" type="warning">
        {{ stale ? '置顶或复购设置已变化。' : error }}
        <a-link :disabled="busy" @click="emit('reload')">返回刷新常用报价</a-link>
      </a-alert>
      <p v-if="busy && !history">正在核对原单和在售报价…</p>
      <template v-if="report && history && !stale">
        <div>
          <router-link :to="buyerCallLink(report.last_paid.request_id, report.last_paid.request_time)">
            上次扣费 · {{ report.archived ? history.to : beijingShort(report.last_paid.request_time) }}
          </router-link>
          <span v-if="qualityNotice" class="warn"> · {{ qualityNotice }}</span>
          <span v-else-if="!available" class="warn"> · {{ row.reason ? reasonLabel[row.reason] : '原报价暂不可选' }}</span>
          <span v-else-if="report.relisted_at"> · {{ beijingShort(report.relisted_at) }} 重新上架</span>
          <span v-else> · 目前在售</span>
        </div>
        <SupplyPreview v-if="report.last_key_id" :key-id="report.last_key_id" :model="available ? original : model"
          :call-type="report.call_type" :stream="report.stream" :smart="!!available" />
        <div v-else>没有可沿用的 Key，选用报价后请重新检查供应。</div>
        <div class="workload">
          <div>{{ report.archived ? '截至上次扣费日' : '近 ' + days + ' 天' }} · {{ history.from }} 至 {{ history.to }}</div>
          <div v-if="history.over_limit">超过 {{ formatNumber(history.limit) }} 笔，请缩短时段或逐笔核对。</div>
          <template v-else>
            <strong v-if="history.calls">可比 {{ formatNumber(history.calls) }} 笔 · 原扣费 {{ money(history.cost_micros) }}</strong>
            <span v-else>所选时段没有可比的完整账单。</span>
            <div v-if="history.estimated || history.incomplete">
              排除 {{ formatNumber(history.estimated + history.incomplete) }} 笔中断、估算、全退或用量不完整的请求。
            </div>
            <div v-if="history.calls === 1">仅一笔可比账单，请结合实际需求核对预算。</div>
          </template>
        </div>
        <div class="settings">
          <div class="summary">
            <strong>整批预算</strong>
            <a-input v-model="budget" :max-length="20" placeholder="整批预算（可选）" allow-clear size="small" aria-label="整批预算"
              :disabled="busy" inputmode="decimal" @input="feedback = ''" @clear="feedback = ''">
              <template #prefix>¥</template>
            </a-input>
            <a-button v-if="changed" type="outline" size="small" :disabled="busy || invalidBudget" @click="savePlan()">
              {{ !row.pinned ? '置顶并保存' : !saved ? '保存设置' : edited ? '更新设置' : '更新参考价' }}
            </a-button>
            <a-link v-if="saved" :disabled="busy" @click="savePlan(true)">清除设置</a-link>
          </div>
          <div class="subscriptions">
            <span>站内提醒</span>
            <a-checkbox v-model="alerts" class="subscription" :disabled="busy" @change="feedback = ''">缺货、恢复或调价</a-checkbox>
            <a-checkbox v-if="limit != null" v-model="budgetAlerts" class="budget-alert" :disabled="busy" @change="feedback = ''">调价后超预算或回到预算内</a-checkbox>
          </div>
          <p v-if="notifyBudget">按调价前后的单价试算同一批用量。仅用量变化不会提醒。</p>
          <p v-else-if="saved?.budget_alerts_enabled && limit == null" class="warn">移除预算并保存后，预算提醒会一并关闭。</p>
          <div v-if="invalidBudget" class="warn">请输入有效的非负金额，最多 6 位小数。</div>
          <p v-else-if="feedback" role="status" class="save">{{ feedback }}</p>
          <p v-else-if="saved">已保存 {{ saved.days }} 天{{ saved.budget_micros != null ? ' · 预算 ' + money(saved.budget_micros) : '' }}{{ edited ? '，当前更改尚未保存。' : changed ? '，请核对新的参考价。' : '' }}</p>
          <p v-else>保存后下次带入时段和预算，按最新报价重算。</p>
        </div>
        <template v-if="choices">
          <div class="summary">
            <strong>同量试算</strong>
            <span>{{ choices.otherSellers ? '另有 ' + choices.otherSellers + ' 家卖家' : '暂无其他卖家可比' }}</span>
          </div>
          <div v-if="alternative" class="within">
            其他卖家中，@{{ alternative.quote.short_code }} 同量约 {{ money(alternative.total) }}，在预算内。
            <a-link :disabled="busy" @click="pick(alternative.quote)">核对备选</a-link>
          </div>
          <div v-if="syncing" role="status">原报价正在同步，稍后自动刷新一次。</div>
          <div v-else-if="!choices.originalRow && available" class="warn">原报价暂时无法按这批用量试算，请核对报价或刷新。</div>
          <div v-if="!choices.rows.length">暂无能覆盖整批用量的可比报价。</div>
          <article v-for="{ quote, total, saving, upper, fallback } in choices.rows.slice(0, more ? undefined : 4)" :key="quote.listing_id">
            <div>
              <strong>{{ sellerGroupLabel(quote) }}</strong> · @{{ quote.short_code }}
              <div>{{ quote.listing_id === row.listing_id ? '原报价' : report.offers.find(o => o.listing_id === quote.listing_id)?.same_seller ? '同一卖家' : '其他卖家' }}
                · {{ quote.sample_n_7d < PICK_MIN_SAMPLES || quote.success_rate_7d_ppm == null ? '近 7 天样本不足' : '近 7 天成功率 ' + ppmPct(quote.success_rate_7d_ppm, 2) }}
              </div>
              <div v-if="fallback">缓存按普通输入价试算</div>
              <div v-if="upper != null">按附加费上限 {{ money(upper) }}</div>
            </div>
            <div class="amount">
              <strong>{{ money(total) }}</strong>
              <div :class="{ warn: saving < 0n, save: saving > 0n }">{{ saving === 0n ? '与原扣费持平' : saving < 0n ? '多付 ' + money(-saving) : '省 ' + money(saving) }}</div>
              <div v-if="limit != null" :class="{ warn: (upper ?? total) > limit }">
                {{ total > limit ? '超预算 ' + money(total - limit) : upper != null && upper > limit ? '附加费可能超预算' : '预算内' }}
              </div>
            </div>
            <a-button size="small" type="outline" :disabled="busy" @click="pick(quote)">选用</a-button>
          </article>
          <a-link v-if="choices.rows.length > 4" @click="more = !more">{{ more ? '收起' : '查看全部 ' + choices.rows.length + ' 份报价' }}</a-link>
          <p>仅比较已验真且质量正常的报价，部分退款按原扣费比较。预算只作估算，选用前会重新核对报价，不自动切换或扣费。</p>
        </template>
      </template>
    </section>
  </a-drawer>
</template>

<style scoped>
.repeat { display:grid; gap:14px; font-size:13px; line-height:1.6; color:var(--st-text-2); font-variant-numeric:tabular-nums; overflow-wrap:anywhere; }
header, .summary { display:flex; align-items:center; gap:6px 12px; flex-wrap:wrap; }
header strong { font-size:15px; margin-right:auto; }
strong { color:var(--st-text-1); font-weight:600; }
a { color:rgb(var(--primary-6)); text-decoration:none; }
.workload { padding:10px 12px; background:var(--color-fill-1); border-radius:8px; }
.summary :deep(.arco-input-wrapper) { width:170px; }
.subscriptions { display:flex; align-items:center; flex-wrap:wrap; gap:4px 10px; margin-top:8px; font-size:12px; }
.subscriptions :deep(.arco-checkbox) { font-size:12px; padding-left:0; }
.within { font-size:12px; color:var(--st-success); }
.settings p { margin-top:4px; }
article { display:grid; grid-template-columns:minmax(0,1fr) minmax(95px,auto) auto; gap:10px; align-items:center; padding-top:12px; border-top:1px solid var(--st-table-line); }
.amount { text-align:right; max-width:170px; }
.warn { color:var(--st-warning); }
.save { color:var(--st-success); }
p { font-size:12px; margin:0; }
@media(max-width:500px) {
  article { grid-template-columns:minmax(0,1fr) auto; gap:5px; }
  article :deep(.arco-btn) { grid-column:2; justify-self:end; }
  .summary :deep(.arco-input-wrapper) { width:100%; }
  .amount { max-width:130px; }
}
</style>
