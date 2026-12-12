<script setup lang="ts">
/**
 * 批量操作条（方案 T-O9）：表格勾选后出现在表格上方，显示已选几条（资金类另显示合计金额）和批量按钮（放在默认插槽）。
 * <BatchBar :count="sel.length" :total-micros="sum" @clear="sel = []"><a-button …>批量复核</a-button></BatchBar>
 * 一次最多 50 条（后端同一上限）；超过时按钮应禁用，这里给出提示。
 */
import Money from './Money.vue'
import { BATCH_MAX } from '@/api/admin/batch'

defineProps<{ count: number; totalMicros?: number | null; hint?: string }>()
const emit = defineEmits<{ clear: [] }>()
</script>

<template>
  <div v-if="count > 0" class="bb">
    <span>已选 <strong class="st-num">{{ count }}</strong> 条</span>
    <span v-if="totalMicros !== undefined && totalMicros !== null" class="bb-sum">合计 <Money :value="totalMicros" /></span>
    <span v-if="count > BATCH_MAX" class="bb-warn">一次最多 {{ BATCH_MAX }} 条，请少选一些</span>
    <span v-else-if="hint" class="bb-hint">{{ hint }}</span>
    <span class="bb-grow" />
    <slot />
    <a-button size="small" @click="emit('clear')">取消选择</a-button>
  </div>
</template>

<style scoped>
.bb { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; padding: 8px 12px; margin-bottom: 8px; border-radius: 4px; background: var(--st-bg-page); border: 1px solid var(--st-table-line); }
.bb-sum { color: var(--st-text-2); }
.bb-warn { color: var(--st-danger); font-size: 12px; }
.bb-hint { color: var(--st-text-3); font-size: 12px; }
.bb-grow { flex: 1; }
</style>
