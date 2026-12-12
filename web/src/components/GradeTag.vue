<script setup lang="ts">
/**
 * 卖家等级标：优选 / 正常 / 观察 / 暂停，is_new 另加「新上架」。不出现「信用」二字。
 * manual：平台人工临时调整中，另加「人工调整」小字。
 * 传 to 时整个标是链接（报价表、卖家列表 → 可信报告页）。缺省（旧缓存没有 seller_grade）按「正常 + 新上架」显示，与后端口径一致。
 */
import { computed } from 'vue'
import type { RouteLocationRaw } from 'vue-router'
import type { GradeBadge } from '@/api/trust'
import { GRADE_HELP, GRADE_LABEL, GRADE_TONE, NEW_HELP } from '@/utils/trust'
import { formatTime } from '@/utils/format'

const props = withDefaults(defineProps<{ badge?: GradeBadge | null; to?: RouteLocationRaw; hideNew?: boolean; tip?: boolean }>(), {
  badge: null,
  to: undefined,
  hideNew: false,
  tip: true,
})

const b = computed<GradeBadge>(() => props.badge ?? { grade: 'normal', is_new: true, computed_at: null })
const tone = computed(() => GRADE_TONE[b.value.grade] ?? 'info')
const tipText = computed(() => {
  const parts = [`卖家等级「${GRADE_LABEL[b.value.grade] ?? b.value.grade}」：${GRADE_HELP[b.value.grade] ?? ''}`]
  if (b.value.is_new) parts.push(`新上架：${NEW_HELP}`)
  if (b.value.manual) parts.push('平台人工临时调整中（有效期最长 30 天，到期回到按公式计算的结果，规则见方法说明）')
  parts.push(b.value.computed_at ? `每天重算，本次 ${formatTime(b.value.computed_at, 'MM-DD HH:mm')}` : '还没算过等级')
  if (props.to) parts.push('点击查看可信报告')
  return parts.join('。')
})
</script>

<template>
  <a-tooltip v-if="tip" :content="tipText" mini>
    <component :is="to ? 'router-link' : 'span'" :to="to" class="gt" :class="{ 'is-link': !!to }" @click.stop>
      <span class="gt__g" :class="`is-${tone}`">{{ GRADE_LABEL[b.grade] ?? b.grade }}</span>
      <span v-if="b.is_new && !hideNew" class="gt__new">新上架</span>
      <span v-if="b.manual" class="gt__man">人工调整</span>
    </component>
  </a-tooltip>
  <component :is="to ? 'router-link' : 'span'" v-else :to="to" class="gt" :class="{ 'is-link': !!to }">
    <span class="gt__g" :class="`is-${tone}`">{{ GRADE_LABEL[b.grade] ?? b.grade }}</span>
    <span v-if="b.is_new && !hideNew" class="gt__new">新上架</span>
    <span v-if="b.manual" class="gt__man">人工调整</span>
  </component>
</template>

<style scoped>
.gt { display: inline-flex; align-items: center; gap: 4px; white-space: nowrap; text-decoration: none; }
.gt__g, .gt__new { font-size: 11px; line-height: 16px; padding: 0 5px; border-radius: 3px; border: 1px solid transparent; }
.gt__g.is-success { color: var(--st-success); background: var(--st-success-light); border-color: var(--st-success); }
.gt__g.is-info { color: var(--st-text-2); background: var(--st-info-light); }
.gt__g.is-warning { color: var(--st-warning); background: var(--st-warning-light); border-color: var(--st-warning); }
.gt__g.is-danger { color: var(--st-danger); background: var(--st-danger-light); border-color: var(--st-danger); }
.gt__new { color: var(--st-primary); background: var(--st-primary-light); }
.gt__man { font-size: 11px; line-height: 16px; color: var(--st-warning); }
.gt.is-link:hover .gt__g { text-decoration: underline; }
</style>
