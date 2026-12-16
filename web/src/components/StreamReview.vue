<script setup lang="ts">
import { computed } from 'vue'
import { formatNumber, formatPpm, formatTime } from '@/utils/format'
import { streamReview } from './streamReview'

const props = defineProps<{ evidence: unknown; listingId: string; seller?: boolean; closed?: boolean }>()
const detail = computed(() => streamReview(props.evidence, props.listingId))
const logs = (from: string, until: string) => ({
  path: '/sell/quality',
  query: { tab: 'logs', listing_id: props.listingId, delivery_window: '1h', delivery_from: from, delivery_until: until, delivery_outcome: 'stream_errors' },
})
</script>

<template>
  <section v-if="detail" class="stream-review" aria-label="流式交付复查">
    <div class="stream-review__head">
      <strong :class="{ recovered: detail.phase === 'recovered' }">{{ detail.label }}</strong>
      <span v-if="detail.manual && !closed">{{ seller ? '等待平台复核' : '需人工复核' }}</span>
      <span v-else-if="!detail.phase && !closed">告警后再观察两个小时</span>
    </div>
    <div v-for="row in detail.rows" :key="row.name" class="stream-review__row">
      <span>{{ row.name }}</span>
      <div v-for="h in row.hours" :key="h.from" class="stream-review__hour">
        <span>{{ formatTime(h.from, 'MM-DD HH:mm') }} – {{ formatTime(h.until, 'HH:mm') }}</span>
        <router-link v-if="seller && h.errors" :to="logs(h.from, h.until)" :aria-label="formatTime(h.from, 'MM-DD HH:mm') + ' 起的断流明细'">
          {{ formatNumber(h.errors) }} / {{ formatNumber(h.count) }}
        </router-link>
        <b v-else>{{ h.count ? formatNumber(h.errors) + ' / ' + formatNumber(h.count) : '暂无样本' }}</b>
      </div>
    </div>
    <div class="stream-review__hint">上游中断次数 / 有效扣费流式请求<span v-if="detail.minimum"> · 每小时至少 {{ formatNumber(detail.minimum) }} 次</span> · 连续两小时高于 {{ formatPpm(detail.limit) }} 触发</div>
  </section>
</template>

<style scoped>
.stream-review { background: var(--color-fill-1); padding: 12px 14px; border-radius: 6px; margin: 12px 0; font-size: 13px; line-height: 1.55; color: var(--color-text-2); }
.stream-review__head { display: flex; flex-wrap: wrap; gap: 4px 12px; align-items: baseline; }
.stream-review__head strong { color: rgb(var(--orange-6)); font-size: 14px; }
.stream-review__head strong.recovered { color: rgb(var(--green-6)); }
.stream-review__row { display: flex; align-items: center; gap: 8px 18px; flex-wrap: wrap; margin-top: 9px; padding-top: 9px; border-top: 1px solid var(--color-fill-3); }
.stream-review__hour { display: flex; gap: 4px 10px; flex-wrap: wrap; font-variant-numeric: tabular-nums; }
.stream-review__hour a { color: rgb(var(--primary-6)); font-weight: 600; }
.stream-review__hour b { color: var(--color-text-1); }
.stream-review__hint { font-size: 12px; color: var(--color-text-3); margin-top: 10px; }
@media (max-width: 750px) {
  .stream-review__row { display: grid; gap: 3px; }
  .stream-review__hour { justify-content: space-between; }
}
</style>
