<script setup lang="ts">
/**
 * 模型单价：微元 / 百万 token → 「¥15.00 / 百万 tokens」。
 * 展示保留 2 位；卖家填了更多有效位时显示到 4 位（04 0.5）。
 * - bare：只显示数字（行情表列头已注明单位时用）
 * - strike：划线价（官方参考价，04 P02「参考价 21.60」）
 * - primary：主色（行情表价格列）
 * 不支持缓存的挂牌，缓存两列传 null，显示「—」。
 */
import { computed } from 'vue'
import { EMPTY, microToUnitPrice, type MicroInput } from '@/utils/format'

const props = withDefaults(
  defineProps<{
    value: MicroInput
    bare?: boolean
    strike?: boolean
    primary?: boolean
    /** 单位文字，默认「百万 tokens」 */
    unit?: string
  }>(),
  { bare: false, strike: false, primary: false, unit: '百万 tokens' },
)

const num = computed(() => microToUnitPrice(props.value))
const text = computed(() => {
  if (num.value === EMPTY) return EMPTY
  return props.bare ? num.value : `¥${num.value} / ${props.unit}`
})
</script>

<template>
  <span class="st-unit-price st-num" :class="{ 'is-strike': strike, 'is-primary': primary }">{{ text }}</span>
</template>

<style scoped>
.st-unit-price { white-space: nowrap; }
.is-primary { color: var(--st-primary-fill); }
.is-strike { text-decoration: line-through; color: var(--st-text-4); font-size: 11px; }
</style>
