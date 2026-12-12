<script setup lang="ts">
/**
 * 空状态：插画 + 标题 + 说明 + 操作按钮。
 * <EmptyState title="还没有在售的模型" description="…">
 *   <a-button type="primary">成为第一个卖家</a-button>
 * </EmptyState>
 */
withDefaults(defineProps<{ title?: string; description?: string; compact?: boolean }>(), {
  title: '暂无数据',
  compact: false,
})
</script>

<template>
  <div class="st-empty" :class="{ 'is-compact': compact }">
    <a-empty>
      <template #image><slot name="image" /></template>
      <div class="st-empty__title">{{ title }}</div>
      <div v-if="description" class="st-empty__desc">{{ description }}</div>
    </a-empty>
    <div v-if="$slots.default" class="st-empty__actions"><slot /></div>
  </div>
</template>

<style scoped>
.st-empty { padding: 48px 0; display: flex; flex-direction: column; align-items: center; }
.st-empty.is-compact { padding: 16px 0; }
.st-empty__title { font-size: 14px; color: var(--st-text-1); margin-top: 4px; }
.st-empty__desc { font-size: 12px; color: var(--st-text-3); margin-top: 4px; }
.st-empty__actions { max-width: 100%; margin-top: 16px; display: flex; gap: 8px; }
</style>
