<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { getPublicListing, type PublicListingDetail, type QuoteRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import { formatLatency, formatNumber, formatTime } from '@/utils/format'
import { sellerGroupLabel } from '@/utils/seller-group'
import { ppmPct } from '@/utils/trust'
import { VERIFY_STATUS } from '@/utils/status'
import GradeTag from '@/components/GradeTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import SellerRecord from './SellerRecord.vue'
import OfferHistory from './OfferHistory.vue'
import PriceRecord from './PriceRecord.vue'
import { sameOffer, selectionIssue } from './record'
import { deliveryOf, missingDelivery, type DeliveryIndex } from './quoteEstimate'
import { useQuoteDelivery } from './useQuoteDelivery'

const props = defineProps<{ target: QuoteRow | null; quotes: QuoteRow[]; loading: boolean; kind?: string | null; delivery?: DeliveryIndex }>()
const emit = defineEmits<{ close: []; refresh: []; buy: [short: string] }>()
const attempt = ref(0)
const error = ref('')
const detail = shallowRef<PublicListingDetail>()
const current = computed(() => props.quotes.find(q => q.listing_id === props.target?.listing_id))
const weekly = computed(() => detail.value?.metrics.find(m => m.window === '7d'))
const { delivery, failed, retry } = useQuoteDelivery(() => !props.delivery && detail.value ? detail.value.model_code : '')
const report = computed(() => props.delivery ?? delivery.value)
const sample = computed(() => detail.value && deliveryOf(detail.value, report.value))
const checkedAt = ref(0)
const issue = computed(() => detail.value ? selectionIssue(current.value, detail.value, checkedAt.value) : '')

watch([() => props.target, attempt], async ([q], _, onCleanup) => {
  detail.value = undefined
  error.value = ''
  if (!q) return
  const controller = new AbortController()
  const { signal } = controller
  onCleanup(() => controller.abort())
  try {
    const d = await getPublicListing(q.short_code, { silent: true, signal, query: { history: '1' } })
    if (signal.aborted) return
    if (!sameOffer(q, d)) {
      error.value = '这份报价已变更，请返回列表重新选择。'
      return
    }
    checkedAt.value = Date.now()
    detail.value = d
  } catch (e) {
    if (!signal.aborted) error.value = isApiError(e) && e.status === 404 ? '这份报价已下架或不可见。' : '暂时无法读取报价详情。'
  }
}, { immediate: true })

function refresh() {
  emit('refresh')
  attempt.value++
}

function choose() {
  checkedAt.value = Date.now()
  if (props.loading || !detail.value || issue.value) return
  emit('buy', detail.value.short_code)
  emit('close')
}
</script>

<template>
  <a-drawer :visible="!!target" width="min(548px, 100vw)" title="履约与价格" unmount-on-close @cancel="emit('close')">
    <div v-if="error" class="offer__error" role="alert">{{ error }} <a-link @click="refresh">刷新报价</a-link></div>
    <a-skeleton v-else-if="!detail" animation><a-skeleton-line :rows="7" /></a-skeleton>
    <div v-else class="offer">
      <div>
        <div class="offer__name">
          <strong>{{ sellerGroupLabel(detail) }}</strong>
          <SourceTag :source="detail.source_tag" :self-operated="detail.self_operated" :mine="detail.mine" />
          <GradeTag :badge="detail.seller_grade" />
          <router-link v-if="detail.seller_ref" :to="{ name: 'seller-storefront', params: { sellerRef: detail.seller_ref } }">卖家店铺</router-link>
        </div>
        <div class="offer__model">{{ detail.model_param }}</div>
      </div>
      <section>
        <div class="offer__line"><b>这份报价 · 近 7 天</b>
          <span>{{ detail.verify_status === 'none' ? '暂无验真' : VERIFY_STATUS[detail.verify_status]?.label }}
            <template v-if="detail.last_verified_at"> · {{ formatTime(detail.last_verified_at, 'MM-DD HH:mm') }}</template>
          </span>
        </div>
        <div class="offer__numbers">
          <div>买家请求<strong :class="{ muted: !weekly }">{{ weekly ? formatNumber(weekly.sample_n) + ' 次' : '暂无统计' }}</strong></div>
          <div>成功率<strong :class="{ muted: weekly?.success_rate_ppm == null }">{{ weekly?.success_rate_ppm == null ? '样本不足' : ppmPct(weekly.success_rate_ppm) }}</strong></div>
          <div>首字延迟<strong :class="{ muted: weekly?.ttft_p50_ms == null }">{{ formatLatency(weekly?.ttft_p50_ms) }}</strong></div>
        </div>
        <div class="offer__delivery" role="status">
          <template v-if="report">
            <template v-if="sample && sample.delivery_rate_ppm !== null">
              <b>完整交付 {{ ppmPct(sample.delivery_rate_ppm, 2) }}</b> · {{ formatNumber(sample.delivered) }} / {{ formatNumber(sample.requests) }} 次
              · 限流 {{ formatNumber(sample.limited) }} 次 · 流式中断 {{ formatNumber(sample.stream_errors) }} 次
            </template>
            <template v-else>
              {{ missingDelivery(sample) }}<template v-if="sample?.requests">（{{ formatNumber(sample.requests) }} 次，需满 {{ formatNumber(report.min) }} 次）</template>
            </template>
            <details>
              <summary>交付率和成功率有什么区别？</summary>
              <div>完整交付按买家每次请求的最终结果统计，包含限流和客户端断开，排除拦截与平台探测。成功率按扣费统计，排除限流，已扣费的断流也可能计为成功。</div>
              <div>近 7 天 · 截至 {{ formatTime(report.asOf, 'MM-DD HH:mm') }} · 未完整交付的原因需另行核实。</div>
            </details>
          </template>
          <template v-else-if="failed">暂时无法核对完整交付率。<a-link @click="retry">重试</a-link></template>
          <template v-else>正在核对完整交付率…</template>
        </div>
        <p v-if="current && (current.probe_n_7d ?? 0) > 0" class="offer__probe">平台探测 {{ formatNumber(current.probe_n_7d ?? 0) }} 次<template v-if="current.probe_success_rate_7d_ppm != null"> · 成功率 {{ ppmPct(current.probe_success_rate_7d_ppm) }}</template><template v-if="current.probe_ttft_p50_7d_ms != null"> · 首字 {{ formatLatency(current.probe_ttft_p50_7d_ms) }}<template v-if="current.probe_ttft_n_7d != null">（{{ current.probe_ttft_n_7d }} 次）</template></template></p>
        <OfferHistory v-if="detail.history" :history="detail.history" />
      </section>
      <SellerRecord :grade="detail.seller_grade" :record="detail.seller_record" />
      <div>
        <PriceRecord :detail="detail" :kind="kind" @expired="refresh" />
        <p v-if="detail.overhead_bearer === 'buyer'" class="offer__warn">上游附加的提示词也会计入你的费用。</p>
      </div>
    </div>
    <template #footer>
      <div v-if="detail" class="offer__footer">
        <div v-if="issue" class="offer__warn" role="status">{{ issue }} <a-link v-if="!detail.mine" @click="refresh">刷新报价</a-link></div>
        <router-link :to="'/trust/' + encodeURIComponent(detail.short_code)" @click="emit('close')">完整可信报告</router-link>
        <a-button type="primary" :disabled="!!issue || loading" @click="choose">选用此报价</a-button>
      </div>
      <a-button v-else @click="emit('close')">返回</a-button>
    </template>
  </a-drawer>
</template>

<style scoped>
.offer { color: var(--st-text-1); overflow-wrap: anywhere; font-size: 13px; }
.offer > * + * { border-top: 1px solid var(--st-table-line); margin-top: 20px; padding-top: 18px; }
.offer__name, .offer__line, .offer__footer { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 12px; }
.offer__name strong { font-size: 18px; }
.offer__model, .offer__line span, .offer__probe { font-size: 12px; color: var(--st-text-3); }
.offer__model { margin-top: 5px; }
.offer__line, .offer__footer { justify-content: space-between; }
.offer__line b { font-size: 15px; }
.offer__numbers { display: grid; grid-template-columns: repeat(3,minmax(0,1fr)); gap: 4px; margin-top: 13px; color: var(--st-text-2); }
.offer__numbers strong { display: block; font-size: 17px; font-variant-numeric: tabular-nums; color: var(--st-text-1); margin-top: 4px; }
.offer__numbers .muted { font-size: 13px; font-weight: 400; line-height: 22px; color: var(--st-text-3); }
.offer__delivery { margin-top: 14px; font-size: 12px; line-height: 1.7; font-variant-numeric: tabular-nums; color: var(--st-text-2); }
.offer__delivery b { font-size: 13px; color: var(--st-text-1); }
.offer__delivery summary { width: fit-content; cursor: pointer; color: var(--st-primary-fill); }
.offer__name a, .offer__footer a { color: var(--st-primary-fill); }
.offer__probe { margin: 12px 0 0; background: var(--st-bg-page); padding: 8px 10px; border-radius: 5px; line-height: 1.6; }
.offer__warn { color: var(--st-warning); text-align: left; flex-basis: 100%; font-size: 13px; }
.offer__error { padding: 24px 0; text-align: center; }
@media(max-width:420px) { .offer__numbers { font-size: 12px; } }
</style>
