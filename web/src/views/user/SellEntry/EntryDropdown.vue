<script setup lang="ts">
/**
 * 页头「上架 ▾」下拉：卖家概览、我的挂牌的页头原来是「上架资产」主按钮 + 一个「导入上游平台」次按钮（或只有一个），
 * 合成一个下拉，两项各带一句适用说明。
 */
import { useRouter } from 'vue-router'
import { SELL_ENTRIES } from './entries'

defineProps<{ disabled?: boolean }>()
const router = useRouter()
function onSelect(v: string | number | Record<string, unknown> | undefined) {
  if (typeof v === 'string') void router.push(v)
}
</script>

<template>
  <a-dropdown trigger="click" position="br" @select="onSelect">
    <a-button type="primary" :disabled="disabled"><template #icon><icon-plus /></template>上架<icon-down class="sed__down" /></a-button>
    <template #content>
      <a-doption v-for="e in SELL_ENTRIES" :key="e.key" :value="e.path">
        <div class="sed__item">
          <div class="sed__title">{{ e.title }}</div>
          <div class="sed__fits">{{ e.fits }}</div>
        </div>
      </a-doption>
    </template>
  </a-dropdown>
</template>

<style scoped>
.sed__down { margin-left: 4px; }
.sed__item { max-width: 300px; padding: 4px 0; white-space: normal; line-height: 18px; }
.sed__title { font-weight: 500; color: var(--st-text-1); }
.sed__fits { font-size: 12px; color: var(--st-text-3); }
</style>
