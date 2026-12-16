<script setup lang="ts">
/**
 * 页面头（04 1.1 框架 C）：面包屑（12px）+ 页面标题（20px/600）+ 右侧页面级主操作 + 一句说明。
 * 说明只写一行；较长的流程说明放 help，标题旁显示「?」，悬停或点击查看。
 * 默认标题、面包屑取路由 meta（title、breadcrumb），也可用 props 覆盖。
 *
 * <PageHeader description="一句话说明">
 *   <template #extra><a-button type="primary">我要卖</a-button></template>
 * </PageHeader>
 */
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { IconQuestionCircle } from '@arco-design/web-vue/es/icon'

const props = defineProps<{
  title?: string
  description?: string
  /** 面包屑默认取路由元数据，单独重复标题时省略 */
  breadcrumb?: string[]
  /** 不显示面包屑 */
  noBreadcrumb?: boolean
  /** 较长的流程说明：标题旁「?」悬停查看 */
  help?: string
}>()

const route = useRoute()
const title = computed(() => props.title ?? (route.meta.title as string | undefined) ?? '')
const crumbs = computed(() => {
  const items = props.breadcrumb ?? route.meta.breadcrumb ?? []
  const parentIsWorkspace = items.length === 2 && items[0] === '卖家中心'
  return (items.length === 1 || parentIsWorkspace) && items.at(-1) === title.value ? [] : items
})
</script>

<template>
  <div class="st-page-header">
    <a-breadcrumb v-if="!noBreadcrumb && crumbs.length" class="st-page-header__crumb">
      <a-breadcrumb-item v-for="c in crumbs" :key="c">{{ c }}</a-breadcrumb-item>
    </a-breadcrumb>
    <div class="st-page-header__row">
      <div class="st-page-header__main">
        <h1 class="st-page-title">{{ title }}</h1>
        <a-popover v-if="help || $slots.help" trigger="hover" position="bl" :content-style="{ maxWidth: '420px' }">
          <button type="button" class="st-page-header__help" aria-label="说明"><IconQuestionCircle /></button>
          <template #content><div class="st-page-header__help-text"><slot name="help">{{ help }}</slot></div></template>
        </a-popover>
        <slot name="title-extra" />
      </div>
      <div v-if="$slots.extra" class="st-page-header__extra"><slot name="extra" /></div>
    </div>
    <p v-if="description || $slots.description" class="st-page-header__desc">
      <slot name="description">{{ description }}</slot>
    </p>
  </div>
</template>

<style scoped>
.st-page-header { padding-top: 12px; }
.st-page-header:has(.st-page-header__crumb) { padding-top: 0; }
.st-page-header__crumb { height: 40px; display: flex; align-items: center; }
.st-page-header__crumb :deep(.arco-breadcrumb-item) { font-size: 12px; color: var(--st-text-3); }
.st-page-header__row { min-height: 48px; display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.st-page-header__main { display: flex; align-items: center; gap: 8px; }
.st-page-header__extra { display: flex; gap: 8px; align-items: center; }
.st-page-header__desc { margin: 0; font-size: 13px; color: var(--st-text-3); }
.st-page-header__help { display: inline-flex; align-items: center; padding: 0; border: 0; background: transparent; color: var(--st-text-3); font-size: 16px; cursor: pointer; }
.st-page-header__help:hover { color: var(--st-primary); }
.st-page-header__help-text { font-size: 13px; line-height: 1.7; color: var(--st-text-2); white-space: pre-line; }
/* 手机宽度：标题不折行，右侧按钮换到下一行、可换行 */
@media (max-width: 767px) {
  .st-page-header { padding-top: 0; }
  .st-page-header__crumb { display: none; }
  .st-page-header__row { flex-wrap: wrap; gap: 8px; padding-top: 12px; }
  .st-page-header__main { flex-wrap: wrap; min-width: 0; }
  .st-page-header__main .st-page-title { white-space: nowrap; }
  .st-page-header__extra { flex-wrap: wrap; max-width: 100%; }
}
</style>
