<script setup lang="ts">
import type { DeliveryCharges } from '@/api/listing-delivery'
import { formatNumber } from '@/utils/format'
import { chargeCount, chargeScopes, isChargeScope, type ChargeScope } from './delivery'

defineProps<{ charges: DeliveryCharges; scope: string }>()
defineEmits<{ select: [scope: ChargeScope | 'all'] }>()
</script>

<template>
  <div v-if="charges.incomplete" class="charge-review" role="group" aria-label="扣费核对">
    <div>
      <template v-for="(label, key) in chargeScopes" :key="key">
        <button v-if="chargeCount(charges, key) || scope === key" type="button" :aria-pressed="scope === key"
          @click="$emit('select', scope === key ? 'all' : key)">
          {{ label }} <b>{{ formatNumber(chargeCount(charges, key)) }}</b>
        </button>
      </template>
    </div>
    <small v-if="isChargeScope(scope)">
      按最终请求计数，退款以买家钱包到账为准。仍有扣费含部分退回，争议中可与退款重叠。
      <template v-if="charges.blocked">其中 {{ formatNumber(charges.blocked) }} 笔平台拦截不计交付率。</template>
      未完整交付不代表应退款。
    </small>
  </div>
</template>

<style scoped>
.charge-review { margin: 10px 0; color: var(--st-text-2); font-size: 12px; }
.charge-review div { display: flex; flex-wrap: wrap; gap: 4px 8px; }
.charge-review button { font: inherit; color: inherit; border: none; border-radius: 4px; padding: 3px 6px; background: var(--st-bg-page); cursor: pointer; }
.charge-review button:hover, .charge-review button[aria-pressed=true] { color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.charge-review small { display: block; color: var(--st-text-3); font: inherit; margin-top: 6px; }
</style>
