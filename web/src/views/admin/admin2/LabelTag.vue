<script setup lang="ts">
/** 本组页面的状态标签（StatusTag 对照表里没有的状态机：退款单、转入、调账、风控…），配色沿用 theme.css 的 st-tag。 */
import { computed } from 'vue'
import type { LabelMap } from './helpers'

const props = defineProps<{ map: LabelMap; value: string | null | undefined; strike?: boolean }>()
const def = computed(() => (props.value ? props.map[props.value] : undefined))
</script>

<template>
  <a-tag size="small" class="st-tag" :class="[`st-tag--${def?.color ?? 'gray'}`, { 'st-tag--strike': strike }]">
    {{ def?.label ?? value ?? '—' }}
  </a-tag>
</template>
