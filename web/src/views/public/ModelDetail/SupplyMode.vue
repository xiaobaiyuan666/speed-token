<script setup lang="ts">
import { SORT_SUFFIXES, platform, type SupplyChoice } from './supply'

defineProps<{
  choice: SupplyChoice
  pinnedLabel: string
  callable: number
}>()
const emit = defineEmits<{ choose: [choice: SupplyChoice]; browse: [] }>()
</script>

<template>
  <div class="sm">
    <div class="sm__grid" role="group" aria-label="选择报价方式">
      <button type="button" class="sm__card" :aria-pressed="choice.kind === 'platform'" @click="choice.kind !== 'platform' && emit('choose', platform())">
        <span class="sm__name">平台选择</span>
        <span class="sm__desc">按你的设置从可用报价中选择，按实际成交价计费。</span>
      </button>
      <button type="button" class="sm__card" :aria-pressed="choice.kind !== 'platform'" @click="emit('browse')">
        <span class="sm__name">自己选报价</span>
        <span class="sm__desc">{{ pinnedLabel || (callable ? '比较价格与质量，选定一条报价。' : '暂无可选报价，可查看供应情况。') }}</span>
      </button>
    </div>
    <div v-if="choice.kind === 'platform'" class="sm__options">
      <a-radio-group :model-value="choice.priority" @change="(v) => emit('choose', platform(v))">
        <a-radio value="">沿用默认</a-radio>
        <a-radio v-for="s in SORT_SUFFIXES" :key="s.suffix" :value="s.suffix">{{ s.label }}</a-radio>
      </a-radio-group>
      <span class="sm__desc">仅影响本次体验和接入示例。<router-link to="/buy/routing">管理长期偏好</router-link></span>
    </div>
    <p v-else-if="choice.kind === 'pick' && callable" class="sm__desc">点击下方报价的「选用」后再体验或接入。</p>
  </div>
</template>

<style scoped>
.sm { display: grid; gap: 10px; }
.sm__grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
.sm__card {
  display: flex; flex-direction: column; gap: 3px; text-align: left; padding: 10px 12px; border-radius: 6px; cursor: pointer;
  background: var(--st-bg-card); border: 1px solid var(--st-table-line); color: var(--st-text-1); font: inherit; min-width: 0;
}
.sm__card[aria-pressed="true"] { border-color: var(--st-primary-fill); box-shadow: inset 0 0 0 1px var(--st-primary-fill); }
.sm__name { font-size: 14px; font-weight: 600; }
.sm__desc { margin: 0; font-size: 12px; line-height: 18px; color: var(--st-text-3); overflow-wrap: anywhere; }
.sm__options { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 16px; }
.sm__options :deep(.arco-radio-group) { display: flex; flex-wrap: wrap; row-gap: 6px; }
.sm__options a { color: var(--st-primary-active); text-decoration: none; }
</style>
