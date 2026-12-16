<script setup lang="ts">
import ChargeReview from './ChargeReview.vue'
import { computed, onMounted, ref, shallowRef, watch } from 'vue'
import type { DeliveryReport, ModelDelivery } from '@/api/admin/models'
import { getMarketListingDelivery, getMarketRetryOrigins, type ListingDeliveryReport, type ListingWindow, type RetryOriginReport } from '@/api/listing-delivery'
import { formatNumber } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { LISTING_STATUS, type ListingStatus } from '@/utils/status'
import {
  attempts, chargeScopes, chargeCount, isChargeScope, destinations, firstFailures, issues, listingBreakdown, listingLink, listingRows, listingScope, listingScopes,
  rate, retryBreakdown, retryRows, retryScopes, type DeliveryScope, type ListingScope, type RetryScope,
} from './delivery'

const props = defineProps<{ row: ModelDelivery; parent: DeliveryReport; window: ListingWindow; scope: DeliveryScope; retryOrigins: boolean }>()
defineEmits<{ back: []; reload: [] }>()
const back = ref<HTMLButtonElement>()
onMounted(() => back.value?.focus())
type Detail =
  | { retry: true; report: RetryOriginReport; total: NonNullable<ReturnType<typeof retryBreakdown>> }
  | { retry: false; report: ListingDeliveryReport; total: NonNullable<ReturnType<typeof listingBreakdown>> }
const detail = shallowRef<Detail>()
const failed = ref(false)
const retry = ref(0)
const initialScope = props.scope === 'all' && !attempts(props.row) && props.row.charge_review?.incomplete
  ? 'incomplete' : listingScope(props.scope)
const scope = ref<RetryScope | ListingScope>(props.retryOrigins ? 'all' : initialScope)
const search = ref('')
const page = ref(1)
const size = 8
const outcomes = ['limited', 'service_errors', 'stream_errors', 'disconnected', 'other'] as const
const reasons = { limited: '限流', service_errors: '服务异常', other: '其他' }
const routes = { same_listing: '原挂牌', switched_listing: '切换挂牌', unknown_destination: '无法比对' }
const matches = computed(() => {
  const d = detail.value
  if (!d) return []
  return d.retry ? retryRows(d.report.items, scope.value as RetryScope, search.value)
    : listingRows(d.report.items, scope.value as ListingScope, search.value)
})
const shown = computed(() => matches.value.slice((page.value - 1) * size, page.value * size).map(item => {
  const model = 'model_code' in item ? item.model_code : props.row.model_code
  return {
    item, model,
    label: item.short_code ? '@' + item.short_code : item.listing_id,
    link: model && listingLink(model, item),
    state: LISTING_STATUS[item.status?.toUpperCase() as ListingStatus]?.label,
    count: 'retried' in item ? item.retried : item.requests,
    success: 'retried' in item ? item.recovered : item.delivered,
  }
}))
watch([scope, search], () => { page.value = 1 })

watch([() => props.row.model_code, () => props.window, () => props.parent.as_of, retry], async ([model, window, asOf], _, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  detail.value = undefined
  const opts = { signal: controller.signal, silent: true }
  try {
    if (props.retryOrigins) {
      const report = await getMarketRetryOrigins(model, window, asOf, opts)
      if (controller.signal.aborted) return
      const total = retryBreakdown(report, props.parent, props.row)
      if (total) detail.value = { retry: true, report, total }
    } else {
      const report = await getMarketListingDelivery(model, window, asOf, opts)
      if (controller.signal.aborted) return
      const total = listingBreakdown(report, props.parent, props.row)
      if (total) detail.value = { retry: false, report, total }
    }
    failed.value = !detail.value
  } catch {
    if (!controller.signal.aborted) failed.value = true
  }
}, { immediate: true })
</script>

<template>
  <section class="listings" :aria-label="retryOrigins ? '重试来源' : '按挂牌查看交付'">
    <header>
      <button ref="back" type="button" @click="$emit('back')">← 返回模型</button>
      <strong>{{ retryOrigins ? '重试来源 · ' : '' }}{{ row.model_code }}</strong>
      <span>{{ beijingShort(parent.from) }} 至 {{ beijingShort(parent.as_of) }}（北京时间）</span>
    </header>
    <a-alert v-if="failed" type="error">
      暂时无法核对{{ retryOrigins ? '重试来源' : '挂牌交付' }}，请重试或刷新汇总。
      <button type="button" @click="retry++">重试</button>
      <button type="button" @click="$emit('reload')">刷新汇总</button>
    </a-alert>
    <p v-else-if="!detail" role="status">正在核对{{ retryOrigins ? '重试来源' : '挂牌交付结果' }}…</p>
    <template v-else>
      <a-alert v-if="detail.total.changed" type="warning">
        {{ retryOrigins ? '重试' : '交付或扣费' }}记录与模型汇总有变化，可能有迟到入账。
        <button type="button" @click="$emit('reload')">刷新汇总</button>
      </a-alert>
      <p class="totals">
        <template v-if="detail.retry">
          <span>重试恢复 <b>{{ rate(detail.total.recovered, detail.total.retried) }}</b>（{{ formatNumber(detail.total.recovered) }} / {{ formatNumber(detail.total.retried) }} 次）</span>
          <button v-if="detail.total.retried > detail.total.recovered" type="button" @click="scope = 'unresolved'; search = ''">
            仍未交付 {{ formatNumber(detail.total.retried - detail.total.recovered) }} 次
          </button>
        </template>
        <template v-else>
          <span>完整交付 <b>{{ rate(detail.total.delivered, detail.total.requests) }}</b>（{{ formatNumber(detail.total.delivered) }} / {{ formatNumber(detail.total.requests) }} 次）</span>
          <span>交付异常 <b>{{ formatNumber(issues(detail.total)) }}</b> 次</span>
        </template>
        <button v-if="detail.total.unassigned" type="button" @click="scope = 'unassigned'; search = ''">未归属挂牌 {{ formatNumber(detail.total.unassigned) }} 次</button>
      </p>
      <ChargeReview v-if="!detail.retry" :charges="detail.total.charges" :scope="scope" @select="scope = $event; search = ''" />
      <div class="controls">
        <a-select v-model="scope" :aria-label="detail.retry ? '筛选重试来源' : '筛选挂牌结果'" size="small">
          <a-option v-for="(label, key) in (detail.retry ? retryScopes : listingScopes)" :key="key" :value="key">{{ label }}</a-option>
        </a-select>
        <a-input v-model="search" :placeholder="detail.retry ? '模型 / 短码 / 编号' : '挂牌短码 / 编号'" :input-attrs="{ 'aria-label': '查找挂牌' }" allow-clear size="small" />
        <button v-if="scope !== 'all' || search" type="button" @click="scope = 'all'; search = ''">重置</button>
      </div>
      <table v-if="shown.length">
        <thead>
          <tr v-if="detail.retry"><th>首轮挂牌</th><th>重试恢复</th><th>首轮失败原因</th><th>恢复去向</th><th>仍未交付</th></tr>
          <tr v-else-if="isChargeScope(scope)"><th>挂牌 · 当前状态</th><th>完整交付</th><th v-for="(label, key) in chargeScopes" :key="key">{{ label }}</th></tr>
          <tr v-else><th>挂牌 · 当前状态</th><th>完整交付</th><th v-for="key in outcomes" :key="key">{{ listingScopes[key] }}</th></tr>
        </thead>
        <tbody>
          <tr v-for="{ item, model, label, link, state, count, success } in shown" :key="item.listing_id || 'unassigned'">
            <td>
              <template v-if="link">
                <router-link :to="link" target="_blank" rel="noopener">{{ label }}</router-link>
                <small v-if="model !== row.model_code">{{ model }}</small>
                <small>{{ state }}</small>
              </template>
              <template v-else>未归属挂牌</template>
            </td>
            <td>
              <b>{{ rate(success, count) }}</b>
              <small v-if="count > 0 && count < detail.report.min_samples" class="few">样本少</small>
              <small v-if="count">{{ formatNumber(success) }} / {{ formatNumber(count) }} 次</small>
              <small v-else>仅平台拦截</small>
            </td>
            <template v-if="'retried' in item">
              <td class="group">
                <small class="mobile">首轮</small>
                <template v-for="key in firstFailures" :key="key">
                  <span v-if="item[key]">{{ reasons[key] }} {{ formatNumber(item[key]) }}</span>
                </template>
              </td>
              <td class="group" :class="{ muted: !success }">
                <small class="mobile">恢复</small>
                <template v-for="key in destinations" :key="key">
                  <span v-if="item[key]">{{ routes[key] }} {{ formatNumber(item[key]) }}</span>
                </template>
                <span v-if="!success">—</span>
              </td>
              <td :class="count > success ? 'alert' : 'muted'"><small class="mobile">仍未交付</small>{{ formatNumber(count - success) }}</td>
            </template>
            <template v-else-if="isChargeScope(scope)">
              <td v-for="(label, key) in chargeScopes" :key="key" :class="{ muted: !chargeCount(item.charge_review, key), alert: scope === key }">
                <small class="mobile">{{ label }}</small>{{ formatNumber(chargeCount(item.charge_review, key)) }}
                <small v-if="key === 'incomplete' && item.charge_review?.blocked">含拦截 {{ item.charge_review.blocked }}</small>
              </td>
            </template>
            <template v-else>
              <td v-for="key in outcomes" :key="key" :class="{ muted: !item[key], alert: item[key] && key !== 'disconnected' && key !== 'other' }">
                <small class="mobile">{{ listingScopes[key] }}</small>{{ formatNumber(item[key]) }}
              </td>
            </template>
          </tr>
        </tbody>
      </table>
      <a-empty v-else :description="detail.retry ? '没有符合当前筛选的重试记录' : '没有符合当前筛选的调用记录'" />
      <a-pagination v-if="matches.length > size" v-model:current="page" :page-size="size" :total="matches.length" simple size="small" />
      <p v-if="detail.retry">按最终模型筛选，再看首次失败的挂牌。每个请求只计一次，最终完整交付才算恢复。首轮或最终挂牌不明时无法比对，切换挂牌可能仍在同一家店。</p>
      <p v-else>按最终结果归属挂牌。交付异常含限流、服务异常和流式中断。客户端断开和其他失败计入交付率分母，平台拦截和探测不计入。</p>
      <p>点挂牌短码查看详情。<template v-if="detail.report.min_samples">不足 {{ formatNumber(detail.report.min_samples) }} 次标为样本少。</template>限流或失败的原因需结合调用记录核实。</p>
    </template>
  </section>
</template>

<style scoped>
.listings { font-size: 13px; color: var(--st-text-1); font-variant-numeric: tabular-nums; overflow-wrap: anywhere; line-height: 1.6; }
header, .totals, .controls { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 14px; }
header { margin-bottom: 12px; }
header strong { font-size: 15px; }
header span { margin-left: auto; }
button, a { padding: 0; border: 0; background: none; color: var(--st-primary-fill); cursor: pointer; font: inherit; text-decoration: none; }
button:hover, a:hover { text-decoration: underline; }
header span, p, small, th, .muted { color: var(--st-text-3); font-size: 12px; }
p { margin: 8px 0; }
.totals { color: var(--st-text-2); font-size: inherit; margin: 14px 0; }
.totals b { font-size: 17px; color: var(--st-text-1); }
.controls :deep(.arco-select) { width: 140px; }
.controls :deep(.arco-input-wrapper) { width: 190px; }
table { width: 100%; table-layout: fixed; border-collapse: collapse; margin: 12px 0; }
th, td { text-align: right; padding: 10px 8px; }
th { font-weight: normal; background: var(--st-bg-page); }
td { border-bottom: 1px solid var(--st-table-line); }
th:first-child, td:first-child, th:nth-child(2), td:nth-child(2) { width: 18%; text-align: left; }
td small { display: block; }
.group span { display: inline-block; margin-left: 8px; }
.few { display: inline; color: var(--st-warning); margin-left: 6px; }
.alert { color: var(--st-warning); font-weight: 500; }
.mobile { display: none; }
.listings :deep(.arco-pagination) { justify-content: flex-end; }
@media (max-width: 740px) {
  header span { width: 100%; }
  .controls { gap: 6px; }
  .controls :deep(.arco-input-wrapper) { flex: 1; min-width: 120px; }
  .controls :deep(.arco-select) { width: 120px; }
  thead { display: none; }
  tr { display: flex; flex-wrap: wrap; gap: 5px 12px; padding: 12px 0; border-top: 1px solid var(--st-table-line); }
  td { padding: 0; border: none; text-align: left; }
  td:first-child, td:nth-child(2) { width: calc(50% - 6px); }
  td:nth-child(2) { text-align: right; }
  td.muted { display: none; }
  td.group { width: 100%; }
  .group span { margin: 0 8px 0 0; }
  .mobile { display: inline; font-weight: normal; margin-right: 4px; }
}
</style>
