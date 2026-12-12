<script setup lang="ts">
/**
 * 「探测」小标：紧跟在一个数字后面，表示这个数字来自平台探测（存活探测与例行抽检），不是买家请求。
 * 买家请求样本达到下限后数字自动改用买家请求，小标消失。全站用这一个组件，写法一致。
 */
import { computed } from 'vue'

const props = defineProps<{ n?: number | null; window?: string }>()
const tip = computed(() => {
  const n = props.n ?? 0
  return `买家请求样本不足，这里是平台${props.window ?? '近 24 小时'}探测的结果${n > 0 ? `（共 ${n.toLocaleString('en-US')} 次探测）` : ''}；买家请求样本充足后改用买家请求的数据`
})
</script>

<template>
  <a-tooltip :content="tip" mini><span class="probe-mark">探测</span></a-tooltip>
</template>

<style scoped>
.probe-mark { margin-left: 4px; font-size: 11px; font-weight: 400; color: var(--st-text-3, var(--color-text-3)); border-bottom: 1px dotted currentColor; cursor: help; white-space: nowrap; }
</style>
