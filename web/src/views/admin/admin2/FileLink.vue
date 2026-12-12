<script setup lang="ts">
/**
 * 凭证 / 发票预览链接：对象键里能解析出文件 ID 的走管理端鉴权下载（新窗口），否则只显示原文。
 * 多个文件（凭证、发票、调账凭证最多 3 个）传 file-keys，依次显示「预览 1」「预览 2」…；为空时退回 file-key。
 */
import { computed } from 'vue'
import { adminFileUrl } from './helpers'

const props = withDefaults(defineProps<{ fileKey?: string | null; fileKeys?: string[] | null; text?: string }>(), { text: '预览' })
const keys = computed(() => {
  const list = (props.fileKeys ?? []).filter(Boolean)
  return list.length ? list : props.fileKey ? [props.fileKey] : []
})
const items = computed(() =>
  keys.value.map((k, i) => ({ key: k, url: adminFileUrl(k), text: keys.value.length > 1 ? `${props.text} ${i + 1}` : props.text })),
)
</script>

<template>
  <span v-if="items.length" class="fl-list">
    <template v-for="it in items" :key="it.key">
      <a v-if="it.url" :href="it.url" target="_blank" rel="noopener" class="fl-link"><icon-file /> {{ it.text }}</a>
      <span v-else class="st-num fl-raw">{{ it.key }}</span>
    </template>
  </span>
  <span v-else class="fl-none">—</span>
</template>

<style scoped>
.fl-list { display: inline-flex; flex-wrap: wrap; gap: 4px 10px; }
.fl-link { color: var(--st-primary); text-decoration: none; }
.fl-link:hover { color: var(--st-primary-hover); }
.fl-raw { font-size: 12px; color: var(--st-text-2); word-break: break-all; }
.fl-none { color: var(--st-text-4); }
</style>
