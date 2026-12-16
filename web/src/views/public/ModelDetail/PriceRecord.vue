<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { PublicListingDetail } from '@/api/market'
import { formatTime, microToUnitPrice } from '@/utils/format'
import { isEmbedLike } from '@/utils/model-kind'
import { priceRecord } from './priceRecord'
import { priceSummary } from './offerHistory'

const props = defineProps<{ detail: PublicListingDetail; kind?: string | null }>()
const emit = defineEmits<{ expired: [] }>()
const expanded = ref(false)
const expired = ref(false)
const record = computed(() => priceRecord(props.detail.prices))
const rows = computed(() => {
  const { active, scheduled, past } = record.value
  return [...(active ? [active] : []), ...scheduled, ...(expanded.value ? past : [])]
})
const fields = [
  { key: 'price_in_micros_per_m', title: '输入' },
  { key: 'price_out_micros_per_m', title: '输出' },
  { key: 'price_cache_read_micros_per_m', title: '缓存读' },
  { key: 'price_cache_write_micros_per_m', title: '缓存写' },
] as const

watch(() => props.detail.listing_id, () => { expanded.value = false })
watch(() => record.value.expires, (at, _, clean) => {
  expired.value = at !== null && at <= Date.now()
  if (at === null || expired.value) return
  let timer: ReturnType<typeof setTimeout>
  const check = () => {
    const delay = at - Date.now()
    if (delay > 0) timer = setTimeout(check, Math.min(delay, 2_147_483_647))
    else {
      expired.value = true
      emit('expired')
    }
  }
  check()
  clean(() => clearTimeout(timer))
}, { immediate: true })
</script>

<template>
  <section class="prices" aria-label="价格记录">
    <header><strong>价格记录</strong><span>元 / 百万 tokens</span></header>
    <p v-if="expired">已到调价时间，请刷新报价。</p>
    <template v-else>
      <p v-if="detail.history" class="prices__changes">{{ priceSummary(detail.history.prices) }}</p>
      <p v-if="!record.active">暂时无法确认现价</p>
      <div v-for="row in rows" :key="row.effective_from" class="prices__row">
        <div class="prices__date">
          <span :class="{ pending: row.scheduled }">{{ row.current ? '当前价' : row.scheduled ? '待生效' : '历史价' }}</span>
          <time :datetime="row.effective_from">{{ formatTime(row.effective_from) }} 起</time>
        </div>
        <dl>
          <div v-for="field in fields" :key="field.key">
            <dt>{{ field.title }}</dt>
            <dd v-if="field.key === 'price_out_micros_per_m' && isEmbedLike(kind)">不计费</dd>
            <dd v-else class="st-num" :class="{ pending: row.scheduled && record.active && row[field.key] !== record.active[field.key] }">
              {{ microToUnitPrice(row[field.key]) }}
            </dd>
          </div>
        </dl>
      </div>
      <button v-if="record.past.length" type="button" :aria-expanded="expanded" @click="expanded = !expanded">
        {{ expanded ? '收起历史价格' : `查看最近 ${record.past.length} 份历史价` }}
      </button>
    </template>
  </section>
</template>

<style scoped>
.prices { container-type: inline-size; font-size: 12px; color: var(--st-text-3); }
header, .prices__date { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 4px 8px; }
strong { color: var(--st-text-1); font-size: 15px; }
.prices__row { padding: 10px 0; }
.prices__changes { margin: 9px 0 0; color: var(--st-text-2); line-height: 1.6; }
.prices__row + .prices__row { border-top: 1px solid var(--st-table-line); }
.prices__date span { color: var(--st-text-2); font-weight: 500; }
dl { margin: 6px 0 0; display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 6px; }
dd { margin: 2px 0 0; font-size: 13px; color: var(--st-text-1); overflow-wrap: anywhere; }
.prices .pending { color: var(--st-warning); }
button { padding: 4px 0; border: 0; cursor: pointer; font: inherit; background: none; color: var(--st-primary-fill); }
@container (max-width: 275px) { dl { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
</style>
