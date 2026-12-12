<script setup lang="ts">
/**
 * 上架方式二选一卡片：单个接口 → 上架资产；有多个分组的中转平台 → 导入上游平台，写清两者的区别。
 * 开通引导（未开通，只作说明，不放按钮）、卖家概览与我的挂牌的空状态（放按钮）共用。
 */
import { useRouter } from 'vue-router'
import { SELL_ENTRIES } from './entries'

/** full：铺满父容器（开通引导里单独一块）；缺省按空状态里居中的 720px */
withDefaults(defineProps<{ actions?: boolean; disabled?: boolean; full?: boolean }>(), { actions: true, disabled: false, full: false })
const router = useRouter()
</script>

<template>
  <div class="sec" :class="{ 'is-full': full }">
    <div v-for="e in SELL_ENTRIES" :key="e.key" class="sec__card">
      <div class="sec__title">{{ e.title }}</div>
      <p class="sec__fits">{{ e.fits }}</p>
      <ul class="sec__points">
        <li v-for="p in e.points" :key="p">{{ p }}</li>
      </ul>
      <a-button v-if="actions" :type="e.key === 'single' ? 'primary' : 'outline'" :disabled="disabled" @click="router.push(e.path)">{{ e.action }}</a-button>
    </div>
  </div>
</template>

<style scoped>
.sec { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; width: 720px; max-width: 100%; min-width: 0; text-align: left; }
.sec.is-full { width: 100%; max-width: none; }
.sec__card { display: flex; flex-direction: column; align-items: flex-start; gap: 8px; padding: 18px 20px; border: 1px solid var(--st-table-line); border-radius: 10px; background: var(--st-bg-card); }
.sec__title { font-size: 15px; font-weight: 600; color: var(--st-text-1); }
.sec__fits { margin: 0; font-size: 13px; line-height: 20px; color: var(--st-text-2); }
.sec__points { margin: 0 0 4px; padding-left: 18px; display: grid; gap: 4px; font-size: 12px; line-height: 18px; color: var(--st-text-3); flex: 1; }
@media (max-width: 767px) {
  .sec { grid-template-columns: 1fr; }
}
</style>
