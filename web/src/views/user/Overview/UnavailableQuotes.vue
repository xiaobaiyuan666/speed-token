<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef, watch } from 'vue'
import { getAlternatives, type AlternativeReport } from '@/api/console/usage-compare'
import { formatNumber } from '@/utils/format'
import BatchCompare from '../Usage/BatchCompare.vue'
import { reasonLabel } from '../Usage/alternatives'

const props = defineProps<{ account?: string }>()
const emit = defineEmits<{ shown: [visible: boolean] }>()
const report = shallowRef<AlternativeReport>()
const loading = ref(false)
const failed = ref(false)
const page = ref(1)
const size = 3
let controller: AbortController | undefined
const items = computed(() => report.value?.items ?? [])
const shown = computed(() => items.value.slice((page.value - 1) * size, page.value * size))
watch(items, rows => emit('shown', rows.length > 0))
watch(() => props.account, () => {
  page.value = 1
  report.value = undefined
  void refresh()
}, { immediate: true })
onUnmounted(() => controller?.abort())

async function refresh() {
  controller?.abort()
  controller = new AbortController()
  const { signal } = controller
  failed.value = false
  loading.value = false
  if (!props.account) return
  loading.value = true
  try {
    const next = await getAlternatives(undefined, { silent: true, signal })
    if (signal.aborted) return
    report.value = next
    page.value = Math.min(page.value, Math.ceil(next.items.length / size) || 1)
  } catch {
    if (!signal.aborted) {
      report.value = undefined
      failed.value = true
    }
  } finally {
    if (!signal.aborted) loading.value = false
  }
}
</script>

<template>
  <section v-if="items.length || failed" class="st-card uq" aria-label="常用报价变动">
    <div class="uq__head">
      <h3 class="st-section-title">常用报价变动</h3>
      <span>{{ failed ? '暂时无法读取' : '近 7 天同一挂牌至少扣费 2 次（北京时间）' }}</span>
      <a-link :loading="loading" @click="refresh">{{ failed ? '重试' : '刷新' }}</a-link>
    </div>
    <div v-for="row in shown" :key="row.model_code + '@' + row.short_code + row.reason" class="uq__row">
      <div class="uq__line">
        <span class="uq__model">{{ row.model_code }}@{{ row.short_code }}</span>
        <span class="uq__reason">{{ reasonLabel[row.reason] }}</span>
      </div>
      <div class="uq__line">
        <span>扣费 {{ formatNumber(row.calls) }} 次</span>
        <BatchCompare :origin="row" :model="row.model_code" @stale="refresh" />
      </div>
    </div>
    <div class="uq__foot" v-if="items.length">
      <slot />
      <span v-if="report?.truncated">仅显示最近使用的 {{ items.length }} 份报价</span>
      <a-pagination v-if="items.length > size" v-model:current="page" :page-size="size" simple :total="items.length" />
    </div>
  </section>
</template>

<style scoped>
.uq { font-size: 13px; color: var(--st-text-2); line-height: 1.6; }
.uq__head, .uq__foot { display: flex; align-items: center; gap: 6px 12px; flex-wrap: wrap; }
.uq__head h3 { margin: 0; }
.uq__head :deep(.arco-link), .uq__foot :deep(.arco-pagination) { margin-left: auto; }
.uq__head { margin-bottom: 6px; }
.uq__row { display: grid; grid-template-columns: minmax(0, 1fr) 130px 125px auto; gap: 8px; align-items: center; padding: 10px 0; }
.uq__line { display: contents; }
.uq__row + .uq__row { border-top: 1px solid var(--st-table-line); }
.uq__model { font-weight: 500; color: var(--st-text-1); overflow-wrap: anywhere; }
.uq__reason { color: var(--st-warning); }
@media (max-width: 860px) {
  .uq__row { grid-template-columns: minmax(0, 1fr); }
  .uq__line { display: flex; gap: 8px; align-items: center; justify-content: space-between; }
  .uq__reason { flex: none; }
  .uq__head span { flex-basis: 100%; order: 1; }
}
</style>
