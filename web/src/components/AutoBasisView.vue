<script setup lang="ts">
/** 自动处理依据：认识的键按中文名列出，其余放进默认收起的「原始数据」（utils/auto-basis.ts）。 */
import { computed } from 'vue'
import { basisRows } from '@/utils/auto-basis'

const props = defineProps<{ basis: unknown; title?: string }>()
const view = computed(() => basisRows(props.basis))
const raw = computed(() => {
  try {
    return JSON.stringify(props.basis, null, 2)
  } catch {
    return String(props.basis)
  }
})
</script>

<template>
  <div class="ab">
    <div v-if="title" class="ab__title">{{ title }}</div>
    <a-descriptions v-if="view.rows.length" :column="{ xs: 1, md: 2, lg: 3 }" size="small" :data="view.rows" />
    <div v-else-if="!view.hasRaw" class="ab__sub">无</div>
    <a-collapse v-if="view.hasRaw" :bordered="false" class="ab__raw">
      <a-collapse-item key="raw" header="原始数据"><pre class="ab__json">{{ raw }}</pre></a-collapse-item>
    </a-collapse>
  </div>
</template>

<style scoped>
.ab__title { font-size: 12px; color: var(--st-text-3); margin-bottom: 4px; }
.ab__sub { font-size: 12px; color: var(--st-text-3); }
.ab__raw { margin-top: 4px; }
.ab__json { margin: 0; background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 4px; padding: 8px; font-size: 12px; font-family: var(--st-mono); white-space: pre-wrap; word-break: break-all; max-height: 240px; overflow: auto; }
</style>
