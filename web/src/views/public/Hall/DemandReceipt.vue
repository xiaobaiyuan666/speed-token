<script setup lang="ts">
import { ref, shallowRef, watch } from 'vue'
import { getDemandCharges, type DemandCharge } from '@/api/console/demand-charges'
import type { Page } from '@/api/types'
import { formatMoneyTrim } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { beijingDay } from '@/utils/keyQueryApi'

const props = defineProps<{ id: string }>()
const page = ref(1)
const size = 5
const refresh = ref(0)
const failed = ref(false)
const result = shallowRef<Page<DemandCharge>>()

watch([() => props.id, page, refresh], async ([id, current], _, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  result.value = undefined
  try {
    const data = await getDemandCharges(id, current, size, { silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    if (!data.items.length && current > 1) page.value = 1
    else result.value = data
  } catch {
    if (!controller.signal.aborted) failed.value = true
  }
}, { immediate: true })

function receipt(row: DemandCharge) {
  return { path: '/buy/usage', query: { request_id: row.request_id, date: beijingDay(new Date(row.request_time)), detail: '1' } }
}
</script>

<template>
  <p v-if="failed" role="alert">暂时读不到扣费记录。<a-link @click="refresh++">重试</a-link></p>
  <details v-else-if="result?.total" class="demand-receipt" open>
    <summary>按回应报价扣费 {{ result.total }} 笔</summary>
    <small>近 30 天内，回应有效期内按同一挂牌和价格版本扣费。退款见请求详情。</small>
    <div v-for="row in result.items" :key="row.request_id">
      <span>{{ beijingShort(row.request_time) }} · @{{ row.short_code }}</span>
      <router-link :to="receipt(row)">{{ formatMoneyTrim(row.cost_micros) }} · 核对扣费 ›</router-link>
    </div>
    <a-pagination v-if="result.total > size" v-model:current="page" :page-size="size" :total="result.total" simple size="small" />
  </details>
</template>

<style scoped>
.demand-receipt { border-top: 1px solid var(--st-table-line); margin-top: 14px; padding-top: 12px; }
.demand-receipt summary { cursor: pointer; font-weight: 500; color: var(--st-text-1); }
.demand-receipt small { color: var(--st-text-3); }
.demand-receipt > div { display: flex; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; padding-top: 6px; }
.demand-receipt a { color: var(--st-primary-fill); }
</style>
