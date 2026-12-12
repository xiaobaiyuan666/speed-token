<script setup lang="ts">
/**
 * 可复制文本：等宽显示 + 右侧复制图标（04 2.3 Key 显示、挂牌短码、请求 ID）。
 * - text：复制的内容；display：显示的内容（如脱敏 Key），不传则显示 text。
 * <CopyText text="k3f9x2" />
 * <CopyText :text="plainKey" display="sk-st-****a8F3" />
 */
import { ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { copyToClipboard } from '@/utils/clipboard'
import { IconCopy, IconCheck } from '@arco-design/web-vue/es/icon'

const props = withDefaults(defineProps<{ text: string; display?: string; mono?: boolean; successText?: string }>(), {
  mono: true,
  successText: '已复制',
})

const copied = ref(false)

async function copy() {
  if (await copyToClipboard(props.text)) {
    copied.value = true
    Message.success(props.successText)
    setTimeout(() => (copied.value = false), 1500)
  } else Message.error('复制失败，请手动选择复制')
}
</script>

<template>
  <span class="st-copy">
    <span class="st-copy__text" :class="{ 'st-num': mono }">{{ display ?? text }}</span>
    <a-button size="mini" type="text" class="st-copy__btn" :aria-label="'复制'" @click.stop="copy">
      <template #icon><IconCheck v-if="copied" /><IconCopy v-else /></template>
    </a-button>
  </span>
</template>

<style scoped>
.st-copy { display: inline-flex; align-items: center; gap: 2px; max-width: 100%; }
.st-copy__text { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.st-copy__btn { color: var(--st-text-3); }
</style>
