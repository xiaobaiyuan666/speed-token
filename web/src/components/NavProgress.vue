<script setup lang="ts">
/**
 * 页面顶部 2px 路由进度条：切换页面超过 150ms 还没完成（多半在下载页面代码）时出现，
 * 进行中缓慢推进到 85%，完成后走满并淡出。状态来自 router/nav-progress.ts。
 */
import { onBeforeUnmount, ref, watch } from 'vue'
import { navigating } from '@/router/nav-progress'

const SHOW_DELAY = 150
const visible = ref(false)
const width = ref(0)
let showTimer: ReturnType<typeof setTimeout> | null = null
let tickTimer: ReturnType<typeof setInterval> | null = null
let hideTimer: ReturnType<typeof setTimeout> | null = null

function clearTimers() {
  if (showTimer) clearTimeout(showTimer)
  if (tickTimer) clearInterval(tickTimer)
  if (hideTimer) clearTimeout(hideTimer)
  showTimer = tickTimer = hideTimer = null
}

watch(navigating, (on) => {
  if (on) {
    clearTimers()
    showTimer = setTimeout(() => {
      visible.value = true
      width.value = 10
      tickTimer = setInterval(() => {
        width.value = Math.min(85, width.value + (85 - width.value) * 0.12)
      }, 200)
    }, SHOW_DELAY)
    return
  }
  const wasVisible = visible.value
  clearTimers()
  if (!wasVisible) return
  width.value = 100
  hideTimer = setTimeout(() => {
    visible.value = false
    width.value = 0
  }, 300)
})
onBeforeUnmount(clearTimers)
</script>

<template>
  <div v-show="visible" class="st-nav-progress" aria-hidden="true">
    <div class="st-nav-progress__bar" :style="{ width: `${width}%`, opacity: width >= 100 ? 0 : 1 }" />
  </div>
</template>

<style scoped>
.st-nav-progress { position: fixed; inset: 0 0 auto 0; height: 2px; z-index: 2000; pointer-events: none; }
.st-nav-progress__bar { height: 100%; background: var(--st-primary); transition: width .2s ease, opacity .25s ease .05s; }
</style>
