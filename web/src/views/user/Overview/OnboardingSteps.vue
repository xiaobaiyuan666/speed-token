<script setup lang="ts">
/**
 * 总览顶部「快速开始」卡片（取代原「三步开始调用」）：
 * 指向 /start，一行写当前进度（有没有 Key、调没调通过）。进度由后端按事实判断（hall/overview 的 buy.onboarding），
 * 建过 Key 且调通过（done）后自动不再显示。「稍后再说」只在本浏览器隐藏 3 天（localStorage，读写失败就照常显示）。
 */
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import type { BuyerOnboarding } from '@/api/console/overview'

const props = defineProps<{ data: BuyerOnboarding; userId: string }>()
const router = useRouter()

const HIDE_DAYS = 3
const storeKey = computed(() => `st_onboarding_later_${props.userId}`)
function readLater(): boolean {
  try {
    const v = Number(localStorage.getItem(storeKey.value) || 0)
    return v > 0 && Date.now() - v < HIDE_DAYS * 86_400_000
  } catch {
    return false
  }
}
const later = ref(readLater())
function hide() {
  later.value = true
  try {
    localStorage.setItem(storeKey.value, String(Date.now()))
  } catch {
    // 存不了就只在本次隐藏
  }
}

const visible = computed(() => !props.data.done && !later.value)
const progress = computed(() => {
  if (!props.data.has_key) return '创建 API Key 并完成首次调用。'
  if (!props.data.called) return '尚未完成首次调用，请参考快速开始完成接入。'
  return ''
})
</script>

<template>
  <div v-if="visible" class="ob st-card">
    <div class="ob__body">
      <div class="ob__title">快速开始</div>
      <div class="ob__desc">{{ progress }}</div>
    </div>
    <a-button type="primary" size="small" @click="router.push('/start')">快速开始</a-button>
    <a-link class="ob__later" :hoverable="false" @click="hide">暂不处理</a-link>
  </div>
</template>

<style scoped>
.ob { padding: 14px 18px; margin-bottom: 16px; display: flex; align-items: center; gap: 16px; flex-wrap: wrap; }
.ob__body { flex: 1; min-width: 200px; display: flex; flex-direction: column; gap: 4px; }
.ob__title { font-size: 15px; font-weight: 600; }
.ob__desc { font-size: 13px; color: var(--st-text-3); line-height: 20px; }
.ob__later { font-size: 12px; color: var(--st-text-3); }
</style>
