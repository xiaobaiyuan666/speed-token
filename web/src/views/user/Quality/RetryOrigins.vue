<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import type { QualityItem } from '@/api/console/sell-reports'
import { getSellerRetryOrigins, type ListingDeliveryReport, type ListingWindow, type SellerRetryOrigin } from '@/api/listing-delivery'
import { formatNumber } from '@/utils/format'
import { retryAdvice, retryOrigin } from './delivery'
import { assetLink } from './links'

const props = defineProps<{ item: QualityItem; report: ListingDeliveryReport; window: ListingWindow }>()
const asset = computed(() => assetLink(props.item))
const origin = shallowRef<SellerRetryOrigin>()
const failed = ref(false)
const refresh = ref(0)

watch([() => props.report, refresh], async ([report], _, cleanup) => {
  origin.value = undefined
  failed.value = false
  const controller = new AbortController()
  cleanup(() => controller.abort())
  const { signal } = controller
  try {
    const data = await getSellerRetryOrigins(props.item.listing_id, props.window, report.as_of, { silent: true, signal })
    if (signal.aborted) return
    origin.value = retryOrigin(data, report)
    failed.value = !origin.value
  } catch {
    if (!signal.aborted) failed.value = true
  }
}, { immediate: true })
</script>

<template>
  <div v-if="failed" role="alert">暂时无法核对重试结果，<a-link @click="refresh++">重试</a-link>或刷新上方时段。</div>
  <div v-else-if="!origin" role="status">正在核对重试结果…</div>
  <div v-else-if="!origin.retried">该时段没有记录到从本挂牌发起的重试。</div>
  <div v-else class="retry">
    <div><b>{{ formatNumber(origin.retried) }}</b> 次请求触发重试，最终完整交付
      <b>{{ formatNumber(origin.recovered) }}</b> 次，仍未完整交付 <b>{{ formatNumber(origin.retried - origin.recovered) }}</b> 次。
    </div>
    <div class="retry__reasons">
      <span>首轮限流 <b>{{ formatNumber(origin.limited) }}</b></span>
      <span>服务异常 <b>{{ formatNumber(origin.service_errors) }}</b></span>
      <span>其他 <b>{{ formatNumber(origin.other) }}</b></span>
    </div>
    <div>
      {{ retryAdvice(origin) }}
      <router-link v-if="asset" :to="asset">查看挂牌</router-link>
    </div>
    <small>按首轮挂牌统计，不能与上方次数相加。重试可能换线，完整交付不代表本店成交。</small>
  </div>
</template>

<style scoped>
.retry { display: grid; gap: 6px; margin-top: 4px; }
.retry__reasons { display: flex; flex-wrap: wrap; gap: 4px 16px; }
b { color: var(--st-text-1); font-variant-numeric: tabular-nums; }
a { color: rgb(var(--primary-6)); }
a:hover { text-decoration: underline; }
small { font-size: 12px; color: var(--st-text-3); }
</style>
