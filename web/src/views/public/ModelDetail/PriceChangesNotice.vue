<script setup lang="ts">
/**
 * 模型详情「涨价预告」提示条：本模型在售挂牌里已登记、尚未生效的涨价（GET /api/market/price-changes?model=）。
 * 没有时不占位；加载失败静默（不影响详情页其他内容）。全部列表见 /price-changes。
 */
import { ref, watch } from 'vue'
import { getUpcomingRaises, type UpcomingRaise } from '@/api/price-changes'
import { formatTime } from '@/utils/format'
import { priceDiffText, untilText } from '@/utils/price-change'

/**
 * compact：页面上方只占一行、次要颜色，点「查看」切到「卖家报价」页签看明细（明细条放在那个页签里），
 * 不再在第一屏放整块橙色提示（原来与隐私提示、路由设置、计费说明挤在一起）。
 */
const props = defineProps<{ modelCode: string; compact?: boolean }>()
const emit = defineEmits<{ open: [] }>()
const items = ref<UpcomingRaise[]>([])
const total = ref(0)
const SHOW = 5

async function load(code: string) {
  items.value = []
  total.value = 0
  if (!code) return
  try {
    const r = await getUpcomingRaises({ model: code, page_size: SHOW }, { silent: true })
    items.value = r?.items ?? []
    total.value = r?.total ?? 0
  } catch {
    // 静默：涨价预告只是附加信息
  }
}
watch(() => props.modelCode, load, { immediate: true })
</script>

<template>
  <p v-if="compact && items.length" class="pcn-line">
    {{ total }} 个挂牌将调价，最早 {{ formatTime(items[0].effective_from, 'MM-DD HH:mm') }} 起，生效前仍按原价计费。
    <a-link :hoverable="false" class="pcn-line__link" @click="emit('open')">查看</a-link>
  </p>
  <a-alert v-else-if="items.length" type="warning" class="pcn">
    <template #title>涨价预告：{{ total }} 个挂牌将涨价</template>
    <ul class="pcn__list">
      <li v-for="it in items" :key="it.short_code + it.effective_from">
        <router-link :to="`/trust/${encodeURIComponent(it.short_code)}`" class="pcn__lst">{{ it.short_code }}</router-link>
        {{ priceDiffText(it.current, it.next) }}，{{ formatTime(it.effective_from, 'MM-DD HH:mm') }} 起（{{ untilText(it.effective_from) }}）
      </li>
    </ul>
    <div class="pcn__foot">
      生效前仍按原价计费。
      <router-link :to="{ path: '/price-changes', query: { model: modelCode } }">查看全部涨价预告</router-link>
    </div>
  </a-alert>
</template>

<style scoped>
.pcn { margin-bottom: 12px; }
.pcn-line { margin: 0 0 12px; font-size: 12px; color: var(--st-text-3); }
.pcn-line__link { font-size: 12px; }
.pcn__list { margin: 4px 0; padding-left: 18px; font-size: 13px; }
.pcn__list li { margin: 2px 0; word-break: break-all; }
.pcn__lst { font-family: var(--st-mono); font-size: 12px; margin-right: 6px; }
.pcn__foot { font-size: 12px; color: var(--st-text-3); }
</style>
