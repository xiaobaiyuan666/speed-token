<script setup lang="ts">
/**
 * 等级公式明细表（申诉详情、等级详情共用）：逐项当前 / 样本 / 观察线 / 离观察线 / 优选线 / 距优选线。
 * 口径与卖家中心的等级页一致（utils/trust.ts criterionView）；申诉剔除与主导买家调整写在当前值后面。
 */
import { computed } from 'vue'
import type { GradeCriterion } from '@/api/trust'
import { formatNumber } from '@/utils/format'
import { CRITERION_LABEL, INSUFFICIENT, criterionView, unitValue } from '@/utils/trust'

const props = defineProps<{ criteria: GradeCriterion[] | null | undefined }>()
const NO_SAMPLE_COL = new Set(['violations', 'listed_days', 'requests', 'listed_now', 'buyers', 'pending_risk'])
const rows = computed(() =>
  (props.criteria ?? []).map((c) => (c.key === 'listed_now' || c.key === 'buyers' ? { ...c, unit: 'listings' as GradeCriterion['unit'] } : c)),
)
function valText(c: GradeCriterion) {
  const notes: string[] = []
  if (c.excluded_listings) notes.push(`申诉剔除 ${c.excluded_listings} 个挂牌`)
  if (c.excluded_periods) notes.push(`申诉剔除 ${c.excluded_periods} 段`)
  if (c.dominant_adjusted) notes.push('已按去掉主导买家的值')
  const tail = notes.length ? `（${notes.join('；')}）` : ''
  return (c.insufficient ? INSUFFICIENT : unitValue(c.value, c.unit)) + tail
}
function th(v: number | null, c: GradeCriterion, side: 'watch' | 'preferred') {
  if (v === null || v === undefined) return '—'
  const op = side === 'watch' ? (c.better === 'higher' ? '低于' : '高于') : c.better === 'higher' ? '≥' : '≤'
  return `${op} ${unitValue(v, c.unit)}`
}
</script>

<template>
  <div class="ct-scroll">
    <table class="ct">
      <thead>
        <tr><th>指标</th><th class="is-r">当前</th><th class="is-r">样本</th><th>观察线</th><th>离观察线</th><th>优选线</th><th>距优选线</th></tr>
      </thead>
      <tbody>
        <tr v-for="c in rows" :key="c.key" :class="{ 'is-hitrow': criterionView(c).watchState === 'hit' }">
          <td>{{ CRITERION_LABEL[c.key] ?? c.key }}</td>
          <td class="is-r" :class="{ 'is-muted': c.insufficient }">{{ valText(c) }}</td>
          <td class="is-r is-muted">{{ c.sample_n && !NO_SAMPLE_COL.has(c.key) ? formatNumber(c.sample_n) : '—' }}</td>
          <td class="is-muted">{{ th(c.watch_threshold, c, 'watch') }}</td>
          <td :class="`is-${criterionView(c).watchState}`">{{ criterionView(c).watchText }}</td>
          <td class="is-muted">{{ th(c.preferred_threshold, c, 'preferred') }}</td>
          <td :class="`is-${criterionView(c).preferredState}`">{{ criterionView(c).preferredText }}</td>
        </tr>
        <tr v-if="!rows.length"><td colspan="7" class="is-muted">暂无指标</td></tr>
      </tbody>
    </table>
  </div>
</template>

<style scoped>
.ct-scroll { overflow-x: auto; -webkit-overflow-scrolling: touch; }
.ct { width: 100%; min-width: 760px; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.ct th, .ct td { border-bottom: 1px solid var(--st-table-line); padding: 6px 8px; text-align: left; vertical-align: top; }
.ct th { background: var(--st-bg-page); color: var(--st-text-2); font-weight: 600; white-space: nowrap; }
.ct .is-r { text-align: right; white-space: nowrap; }
.ct .is-muted, .ct .is-none { color: var(--st-text-3); }
.ct .is-safe, .ct .is-met { color: var(--st-success); }
.ct .is-hit { color: var(--st-danger); }
.ct .is-gap { color: var(--st-warning); }
.ct tr.is-hitrow td:first-child { color: var(--st-danger); font-weight: 600; }
</style>
