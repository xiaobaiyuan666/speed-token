<script setup lang="ts">
/**
 * 采购里的供应商卖家等级标（四档；等级联动）：沿用 GradeTag 的样式，提示换成采购口径（预付上限系数、观察要复核、暂停要终止）。
 * 传等级码即可；changedAt 有值时提示里带「等级变化时间」。
 */
import { computed } from 'vue'
import GradeTag from '@/components/GradeTag.vue'
import type { GradeBadge, SellerGradeCode } from '@/api/trust'
import { formatTime } from '@/utils/format'
import { GRADE_HINT } from './labels'

const props = defineProps<{ grade?: string | null; isNew?: boolean; changedAt?: string | null }>()
const badge = computed<GradeBadge>(() => ({ grade: ((props.grade || 'normal') as SellerGradeCode), is_new: !!props.isNew, computed_at: null }))
const tip = computed(() => {
  const parts = [GRADE_HINT[badge.value.grade] ?? '']
  if (props.isNew) parts.push('新上架卖家按正常处理')
  if (props.changedAt) parts.push(`等级 ${formatTime(props.changedAt, 'YYYY-MM-DD HH:mm')} 变为当前档`)
  return parts.filter(Boolean).join('；')
})
</script>

<template>
  <a-tooltip :content="tip" mini>
    <span><GradeTag :badge="badge" :tip="false" /></span>
  </a-tooltip>
</template>
