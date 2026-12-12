<script setup lang="ts">
/** 审核抽屉底部的「上一条 / 下一条」与「处理后自动打开下一条」，快捷键 J / K。 */
import { autoNext, useNavKeys } from './drawer-nav'

const props = defineProps<{ visible: boolean; hasPrev?: boolean; hasNext?: boolean; showAuto?: boolean }>()
const emit = defineEmits<{ prev: []; next: [] }>()

useNavKeys(
  () => props.visible,
  () => props.hasPrev && emit('prev'),
  () => props.hasNext && emit('next'),
)
</script>

<template>
  <div class="dn">
    <a-button size="small" :disabled="!hasPrev" @click="emit('prev')">上一条</a-button>
    <a-button size="small" :disabled="!hasNext" @click="emit('next')">下一条</a-button>
    <span class="dn__hint">快捷键 K / J</span>
    <a-checkbox v-if="showAuto !== false" v-model="autoNext" class="dn__auto">处理后自动打开下一条</a-checkbox>
  </div>
</template>

<style scoped>
.dn { display: flex; align-items: center; gap: 8px; }
.dn__hint { font-size: 12px; color: var(--st-text-4); }
.dn__auto { margin-left: auto; }
.dn__auto :deep(.arco-checkbox-label) { font-size: 12px; }
</style>
