<script setup lang="ts">
/**
 * 路由方式三选一卡片：智能均衡（默认）/ 低价优先 / 稳定优先，对应排序 balanced / price / stable。
 * 账号级（路由配置）与 Key 级（API Key 路由配置抽屉「单独设置」）共用；点选即由父组件保存。
 * current 为 null 表示当前用的是高级设置中的排序（首 Token 延迟优先 / 吞吐优先），不高亮任何卡片。
 */
import { ROUTE_MODES, type RouteMode } from '@/utils/routePrefs'

defineProps<{
  current: RouteMode | null
  /** 正在保存的那张卡片 */
  saving?: RouteMode | null
  disabled?: boolean
}>()
const emit = defineEmits<{ select: [mode: RouteMode] }>()
</script>

<template>
  <div class="rmc" role="radiogroup" aria-label="路由方式">
    <button
      v-for="m in ROUTE_MODES"
      :key="m.value"
      type="button"
      role="radio"
      class="rmc__card"
      :class="{ 'rmc__card--on': current === m.value }"
      :aria-checked="current === m.value"
      :disabled="disabled || !!saving"
      @click="current !== m.value && emit('select', m.value)"
    >
      <span class="rmc__dot" :class="{ 'rmc__dot--on': current === m.value }" />
      <span class="rmc__body">
        <span class="rmc__t">
          {{ m.label }}<span v-if="m.value === 'balanced'" class="rmc__def">（默认）</span>
          <a-spin v-if="saving === m.value" :size="12" class="rmc__spin" />
        </span>
        <span class="rmc__d">{{ m.desc }}</span>
      </span>
    </button>
  </div>
</template>

<style scoped>
.rmc { display: flex; flex-direction: column; gap: 10px; }
.rmc__card {
  display: flex; align-items: flex-start; gap: 12px; width: 100%; text-align: left; cursor: pointer;
  background: var(--st-bg-card, #fff); border: 1px solid var(--st-table-line); border-radius: var(--st-radius-card, 6px);
  padding: 14px 16px; font: inherit; color: inherit; transition: border-color 0.15s, background 0.15s;
}
.rmc__card:hover:not(:disabled) { border-color: var(--st-primary); }
.rmc__card:disabled { cursor: default; }
.rmc__card--on { border-color: var(--st-primary); background: var(--st-primary-light); }
.rmc__dot { flex: none; width: 14px; height: 14px; margin-top: 4px; border-radius: 50%; border: 1px solid var(--st-text-4, #c9cdd4); box-sizing: border-box; }
.rmc__dot--on { border: 4px solid var(--st-primary); }
.rmc__body { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.rmc__t { font-size: 14px; font-weight: 600; color: var(--st-text-1); display: flex; align-items: center; }
.rmc__def { font-weight: 400; color: var(--st-text-3); }
.rmc__spin { margin-left: 8px; }
.rmc__d { font-size: 13px; color: var(--st-text-2); line-height: 20px; }
</style>
