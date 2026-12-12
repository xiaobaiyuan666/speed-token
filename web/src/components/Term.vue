<script setup lang="ts">
/**
 * 「这是什么」：专业词带虚下划线，悬停（手机点一下）出一句大白话解释，解释统一来自 utils/glossary.ts。
 * <Term k="挂牌" />                 显示「挂牌」
 * <Term k="智能路由">自动选卖家</Term>  显示插槽里的说法，悬停解释「智能路由」
 * <Term k="验真" audience="seller" />  卖家中心用卖家版解释（谁承担费用等说法不同）；默认买家版
 * 词表里没有的词原样显示，不加下划线。
 */
import { computed } from 'vue'
import { glossaryText, type GlossaryAudience, type TermKey } from '@/utils/glossary'

const props = defineProps<{ k: TermKey; audience?: GlossaryAudience }>()
const text = computed(() => glossaryText(props.k, props.audience))
</script>

<template>
  <a-popover v-if="text" :content="text" trigger="hover" position="top" :content-style="{ maxWidth: '300px', fontSize: '13px', lineHeight: '20px' }">
    <span class="st-term" tabindex="0" :aria-label="`${k}：${text}`"><slot>{{ k }}</slot></span>
  </a-popover>
  <span v-else><slot>{{ k }}</slot></span>
</template>

<style scoped>
.st-term { text-decoration: underline dotted var(--st-text-4); text-underline-offset: 3px; cursor: help; }
.st-term:focus-visible { outline: 2px solid var(--st-primary-light); border-radius: 2px; }
</style>
