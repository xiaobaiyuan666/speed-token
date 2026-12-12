<script setup lang="ts">
/**
 * 来源标签（04 2.3）：蓝色「官方直连」、灰色「中转」。
 * selfOperated：另加灰色「自营」；mine：用户自己的挂牌另加主色「我的」。
 * <SourceTag source="relay" mine />
 */
import type { SourceTag } from '@/api/types'

withDefaults(defineProps<{ source: SourceTag | null | undefined; selfOperated?: boolean; mine?: boolean }>(), {
  selfOperated: false,
  mine: false,
})
</script>

<template>
  <span class="st-source">
    <a-tag v-if="source === 'official'" size="small" class="st-tag st-tag--blue">官方直连</a-tag>
    <a-tag v-else-if="source === 'relay'" size="small" class="st-tag st-tag--gray">中转</a-tag>
    <a-tag v-if="selfOperated" size="small" class="st-tag st-tag--gray">自营</a-tag>
    <a-tag v-if="mine" size="small" class="st-tag st-tag--primary">我的</a-tag>
  </span>
</template>

<style scoped>
.st-source { display: inline-flex; gap: 4px; align-items: center; }
</style>
