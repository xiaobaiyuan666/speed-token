<script setup lang="ts">
/**
 * 挂牌能力标记：工具调用 / 图片输入 / JSON 模式，按核实状态着色（已核实绿色、待核实蓝色、不支持红色）。
 * 报价表、可信报告、卖家挂牌列表共用。买家视角默认不列「不支持」，withUnsupported 时列出（卖家、可信报告）。
 * view 缺省（旧缓存、旧后端）时什么都不显示；empty 传文字时没有任何标记显示该文字。
 */
import { computed } from 'vue'
import { capBadges, type CapsView } from '@/utils/caps'

const props = withDefaults(defineProps<{ view?: CapsView | null; withUnsupported?: boolean; empty?: string; promise?: string }>(), {
  view: null,
  withUnsupported: false,
  empty: '',
  promise: '',
})
const items = computed(() => capBadges(props.view, props.withUnsupported))
</script>

<template>
  <span class="capb">
    <a-tooltip v-for="b in items" :key="b.key" :content="b.title" mini>
      <a-tag size="small" :color="b.color" :class="['capb__tag', `is-${b.state}`]">{{ b.label }}<template v-if="b.state === 'declared'">·待核实</template></a-tag>
    </a-tooltip>
    <span v-if="!items.length && empty" class="capb__empty">{{ empty }}</span>
    <span v-if="promise" class="capb__promise">{{ promise }}</span>
  </span>
</template>

<style scoped>
.capb { display: inline-flex; flex-wrap: wrap; gap: 4px; align-items: center; }
.capb__tag { margin: 0; }
.capb__tag.is-unsupported { text-decoration: line-through; }
.capb__empty, .capb__promise { font-size: 12px; color: var(--st-text-3); }
</style>
