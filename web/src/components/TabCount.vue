<script setup lang="ts">
/* 页签计数统一区分记录总数和需要处理的待办数。 */
import { computed } from 'vue'

const props = withDefaults(defineProps<{ count: number | null | undefined; kind?: 'todo' | 'total'; max?: number }>(), { kind: 'todo', max: 999 })
const show = computed(() => props.count !== null && props.count !== undefined && (props.kind === 'total' || props.count > 0))
const text = computed(() => (props.count! > props.max ? `${props.max}+` : String(props.count)))
</script>

<template>
  <span v-if="show" class="st-tab-count" :class="{ 'st-tab-count--todo': kind === 'todo' }">{{ text }}</span>
</template>
