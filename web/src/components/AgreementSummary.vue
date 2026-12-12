<script setup lang="ts">
/**
 * 展示当前协议的重点条款。
 * 放在协议勾选框旁边；签署时把 AGREEMENT_SUMMARY_VERSION 一起提交，签署记录存「展示的摘要版本」。
 * 文案在 utils/legal.ts（以协议正文为准，待律师复核）。
 */
import { AGREEMENT_SUMMARY, type SummaryKind } from '@/utils/legal'

defineProps<{ kind: SummaryKind }>()
</script>

<template>
  <div class="as">
    <div class="as__title">重点条款提示（以协议正文为准）</div>
    <ul class="as__list">
      <li v-for="(t, i) in AGREEMENT_SUMMARY[kind]" :key="i"><b>{{ t }}</b></li>
    </ul>
  </div>
</template>

<style scoped>
.as { background: var(--st-bg-subtle, var(--color-fill-2)); border-radius: 4px; padding: 8px 12px; font-size: 12px; color: var(--st-text-2); text-align: left; }
.as__title { color: var(--st-text-1); margin-bottom: 4px; }
.as__list { margin: 0; padding-left: 18px; display: grid; gap: 2px; }
.as__list b { font-weight: 600; }
</style>
