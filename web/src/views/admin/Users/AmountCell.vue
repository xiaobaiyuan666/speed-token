<script setup lang="ts">
/** 用户金额：财务、超管看原值（Money），运营看量级（金额脱敏）。 */
import Money from '@/components/Money.vue'
import type { MaskedAmounts } from '@/api/admin/users'
import { MAGNITUDE } from '../admin2/helpers'

defineProps<{ amounts: MaskedAmounts | null | undefined; k: string; signed?: boolean }>()
</script>

<template>
  <span v-if="!amounts">—</span>
  <span v-else-if="amounts.masked" class="ac-mag" title="金额按区间显示">{{ MAGNITUDE[amounts.magnitudes?.[k] ?? ''] ?? '—' }}</span>
  <Money v-else :value="amounts.values?.[k]" :signed="signed" />
</template>

<style scoped>
.ac-mag { font-size: 12px; color: var(--st-text-2); }
</style>
