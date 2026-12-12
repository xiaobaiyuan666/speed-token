<script setup lang="ts">
/* 标明记录由系统自动处理，悬停时可查看原因。 */
import { computed } from 'vue'
import { basisRows } from '@/utils/auto-basis'

const props = defineProps<{
  /** 规则中文名（后端 auto_rule_label / rule_label），没有时显示规则名 */
  label?: string | null
  rule?: string | null
  /** 命中依据（auto_basis），展示成「键：值」 */
  basis?: Record<string, unknown> | null
  repeat?: boolean
  text?: string
}>()

const tip = computed(() => {
  const parts: string[] = []
  if (props.label || props.rule) parts.push(`规则：${props.label || props.rule}`)
  // 依据只列认识的键（中文名、按单位格式化）；其余在审计日志与「原始数据」里查看
  if (props.basis) for (const r of basisRows(props.basis).rows) parts.push(`${r.label}：${r.value}`)
  return parts.join('\n')
})
</script>

<template>
  <a-tooltip v-if="repeat" content="7 天内同类规则已自动处理多次，这一条转人工">
    <a-tag size="small" class="st-tag st-tag--red">反复出现</a-tag>
  </a-tooltip>
  <a-tooltip v-else :content="tip || '系统按规则自动处理，已记入审计日志'" position="top">
    <a-tag size="small" class="st-tag st-tag--blue">{{ text || '系统自动' }}</a-tag>
  </a-tooltip>
</template>
