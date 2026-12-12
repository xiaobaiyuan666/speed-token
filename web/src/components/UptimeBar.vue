<script setup lang="ts">
/**
 * 24 小时可用性色条：24 格，每格 1 小时（时间升序，最后一格是当前小时），按成功率着色：
 * 绿 ≥ 95%、橙 80%～95%、红 < 80%、浅红 = 这一小时有请求但全部被限流（429）、灰 = 这一小时没有请求。
 * 成功率 = 成功 ÷（请求 − 429），和报价表同口径；悬停显示时段、请求数（其中 429 数）、成功率。
 * 某一小时买家请求少于平台探测次数（含没有买家请求）时，这一格按平台探测的成功率着色，悬停写明「平台探测」。
 * 成功率向下取一位小数（94.9999% 显示 94.9%，不会出现「95.0%」却是橙色）。
 */
import type { UptimeSlot } from '@/api/market'
import { formatTime } from '@/utils/format'
import { uptimeTipText } from '@/utils/uptime'

defineProps<{ slots?: UptimeSlot[] | null }>()

function tip(s: UptimeSlot): string {
  return uptimeTipText(s, formatTime(s.t, 'MM-DD HH:00'))
}
</script>

<template>
  <div v-if="slots?.length" class="ub" role="img" :aria-label="`近 24 小时可用性，共 ${slots.length} 格`">
    <a-tooltip v-for="s in slots" :key="s.t" :content="tip(s)" mini>
      <i class="ub__cell" :class="`is-${s.level}`" />
    </a-tooltip>
  </div>
  <span v-else class="ub__none">—</span>
</template>

<style scoped>
.ub { display: inline-flex; gap: 1px; align-items: stretch; height: 16px; }
.ub__cell { display: block; width: 3px; border-radius: 1px; background: var(--st-table-line); }
.ub__cell.is-ok { background: var(--st-success); }
.ub__cell.is-degraded { background: var(--st-warning); }
.ub__cell.is-down { background: var(--st-danger); }
.ub__cell.is-limited { background: var(--st-danger); opacity: .35; }
.ub__none { color: var(--st-text-4); }
</style>
