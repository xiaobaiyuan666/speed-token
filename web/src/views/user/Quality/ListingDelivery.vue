<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRoute } from 'vue-router'
import type { QualityItem, SellDeliveryOutcome } from '@/api/console/sell-reports'
import { getSellerListingDelivery, type ListingDeliveryReport, type ListingWindow } from '@/api/listing-delivery'
import { formatNumber, formatPpm, formatTime } from '@/utils/format'
import { outcomes, periods, readPeriod, resultKeys, validDelivery } from './delivery'
import RetryOrigins from './RetryOrigins.vue'

const props = defineProps<{ item: QualityItem }>()
const route = useRoute()
const initial = readPeriod(route.query.delivery_window)
const expanded = ref(!!initial)
const showRetries = ref(false)
const range = ref<ListingWindow>(initial ?? '24h')
const report = shallowRef<ListingDeliveryReport>()
const detail = computed(() => report.value?.items[0])
const refresh = ref(0)
const failed = ref(false)

watch([expanded, range, () => props.item, refresh], async ([open, window, item], _, cleanup) => {
  report.value = undefined
  failed.value = false
  if (!open) return
  const controller = new AbortController()
  cleanup(() => controller.abort())
  const { signal } = controller
  try {
    const data = await getSellerListingDelivery(item.listing_id, window, { silent: true, signal })
    if (signal.aborted) return
    if (validDelivery(data, item, window)) report.value = data
    else failed.value = true
  } catch {
    if (!signal.aborted) failed.value = true
  }
}, { immediate: true })

const logs = (outcome: SellDeliveryOutcome) => ({
  path: '/sell/quality',
  query: {
    tab: 'logs', listing_id: props.item.listing_id, scope: route.query.scope, dispute: route.query.dispute,
    delivery_from: report.value?.from, delivery_until: report.value?.as_of, delivery_window: range.value, delivery_outcome: outcome,
  },
})
</script>

<template>
  <section class="delivery" aria-label="买家完整交付">
    <button type="button" class="delivery__toggle" :aria-expanded="expanded" @click="expanded = !expanded; showRetries = false">
      <strong>买家完整交付</strong>
      <span v-if="!expanded">含限流和客户端断开</span>
    </button>
    <div v-if="expanded" class="delivery__panel">
      <div class="delivery__bar">
        <a-radio-group v-model="range" size="small" type="button" aria-label="交付时段">
          <a-radio v-for="(name, key) in periods" :key="key" :value="key">{{ name }}</a-radio>
        </a-radio-group>
        <a-link v-if="report" @click="refresh++">刷新</a-link>
      </div>
      <div v-if="failed" role="alert">暂时无法核对交付结果，<a-link @click="refresh++">重试</a-link></div>
      <div v-else-if="!report || !detail" role="status">正在核对交付结果…</div>
      <template v-else>
        <div v-if="!detail.requests">这个时段没有最终归到本挂牌的请求。</div>
        <template v-else>
          <div class="delivery__bar">
            <span><b>{{ formatPpm(detail.delivery_rate_ppm) }}</b> 完整交付率</span>
            <span v-if="detail.requests < report.min_samples" class="delivery__thin">样本不足 {{ formatNumber(report.min_samples) }} 次</span>
            <router-link :to="logs('all')">全部 {{ formatNumber(detail.requests) }} 次调用</router-link>
          </div>
          <div class="delivery__counts">
            <template v-for="k in resultKeys" :key="k">
              <router-link v-if="detail[k]" :to="logs(k)">
                {{ outcomes[k] }} <b>{{ formatNumber(detail[k]) }}</b>
              </router-link>
              <span v-else>{{ outcomes[k] }} <b>0</b></span>
            </template>
          </div>
        </template>
        <small>{{ formatTime(report.from, 'MM-DD HH:mm:ss') }} 至 {{ formatTime(report.as_of, 'MM-DD HH:mm:ss') }} · 按请求最终结果统计，排除拦截和探针。挂牌成功率按计费统计，排除限流。</small>
        <div class="delivery__retry">
          <button type="button" :aria-expanded="showRetries" @click="showRetries = !showRetries">首轮异常与重试</button>
          <RetryOrigins v-if="showRetries" :item="item" :report="report" :window="range" />
        </div>
      </template>
    </div>
  </section>
</template>

<style scoped>
.delivery { border: 1px solid var(--st-table-line); border-radius: 8px; padding: 10px 14px; }
.delivery__toggle, .delivery__retry > button { display: block; border: 0; padding: 0; text-align: left; width: 100%; font: inherit; cursor: pointer; background: none; color: var(--st-text-1); }
button[aria-expanded]::before { content: ''; display: inline-block; margin-right: 8px; border: 4px solid transparent; border-right: 0; border-left: 6px solid currentColor; }
button[aria-expanded=true]::before { transform: rotate(90deg); }
.delivery__retry { border-top: 1px solid var(--st-table-line); padding-top: 6px; }
.delivery__retry > button { color: rgb(var(--primary-6)); min-height: 30px; }
.delivery__toggle span, small { font-size: 12px; color: var(--st-text-3); }
.delivery__toggle span { margin-left: 10px; }
.delivery__panel { display: grid; gap: 10px; margin-top: 8px; }
.delivery__bar { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 14px; }
.delivery__bar b { font-size: 18px; color: var(--st-text-1); }
.delivery__thin { color: var(--st-warning); }
.delivery__counts { display: grid; grid-template-columns: repeat(6, 1fr); font-size: 12px; background: var(--color-fill-1); border-radius: 6px; color: var(--st-text-3); }
.delivery__counts > * { padding: 6px 2px; text-align: center; }
.delivery__counts b { display: block; font-size: 15px; font-variant-numeric: tabular-nums; }
a { color: rgb(var(--primary-6)); }
a:hover { text-decoration: underline; }
.delivery__counts a { text-decoration: none; }
.delivery__counts a:hover { background: var(--color-fill-2); }
@media (max-width: 760px) {
  .delivery { padding: 10px 8px; }
  .delivery__bar { gap: 6px 8px; }
  .delivery__counts { grid-template-columns: repeat(3, 1fr); }
  .delivery__bar :deep(.arco-radio-button-content) { padding: 0 4px; font-size: 12px; white-space: nowrap; }
}
</style>
