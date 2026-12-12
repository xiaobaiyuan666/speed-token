<script setup lang="ts">
/**
 * 模型列表简洁视图「7 天走势」小图：近 7 个北京时间自然日的当天最低综合单价（ticker 的 min_price_7d）。
 * 降价绿色、涨价橙色、持平灰色；悬停写首尾两天的综合单价与涨跌幅。数据不足两天显示「—」。
 */
import { computed } from 'vue'
import { microToUnitPrice } from '@/utils/format'
import { sparkPath, trendOf, trendText } from '@/utils/sparkline'

const props = defineProps<{ values?: (number | null)[] | null }>()
const W = 64
const H = 20
const spark = computed(() => sparkPath(props.values ?? [], W, H, 2))
const trend = computed(() => trendOf(props.values ?? []))
const tip = computed(() => {
  const t = trend.value
  if (!t) return '近 7 天最低价数据不足'
  return `近 7 天每日最低综合单价：¥${microToUnitPrice(t.first)} → ¥${microToUnitPrice(t.last)}（${trendText(props.values ?? [])}；综合单价 = 按比例折算的输入、输出价）`
})
</script>

<template>
  <a-tooltip :content="tip" mini>
    <span v-if="trend" class="spark" :class="`spark--${trend.dir}`">
      <svg :width="W" :height="H" :viewBox="`0 0 ${W} ${H}`" aria-hidden="true">
        <path :d="spark.d" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" />
        <circle v-if="spark.last" :cx="spark.last.x" :cy="spark.last.y" r="2" fill="currentColor" />
      </svg>
    </span>
    <span v-else class="spark spark--none">—</span>
  </a-tooltip>
</template>

<style scoped>
.spark { display: inline-flex; align-items: center; vertical-align: middle; }
.spark--down { color: var(--st-success); }
.spark--up { color: var(--st-warning); }
.spark--flat { color: var(--st-text-3); }
.spark--none { color: var(--st-text-4); }
</style>
