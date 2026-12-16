<script setup lang="ts">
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
</script>

<template>
  <div v-if="visible" class="ob">
    <div class="ob__body">
      <h2 class="ob__title">接入第一个模型</h2>
      <p>{{ data.has_key ? '已创建 API Key，按示例发送第一条请求。' : '创建 API Key，按示例完成首次调用。' }}</p>
    </div>
    <div class="ob__actions">
      <a-button type="primary" @click="router.push('/start')">快速开始 <icon-arrow-right /></a-button>
      <a-link class="ob__later" :hoverable="false" @click="hide">稍后再说</a-link>
    </div>
  </div>
</template>

<style scoped>
.ob { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 16px; padding: 4px 0 18px; margin-bottom: 16px; border-bottom: 1px solid var(--st-table-line); }
.ob__title { font-size: 17px; line-height: 24px; font-weight: 600; margin: 0; }
.ob__body p { margin: 5px 0 0; font-size: 13px; color: var(--st-text-2); }
.ob__actions { display: flex; align-items: center; gap: 16px; }
.ob__later { font-size: 13px; color: var(--st-text-3); }
</style>
