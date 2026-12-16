<script setup lang="ts">
import { computed, defineAsyncComponent, ref } from 'vue'
import type { GradeDisputeCase, GradeDisputes } from '@/api/admin/trust'
import type { SellerGrade } from '@/api/trust'
import { formatTime } from '@/utils/format'
import { ppmPct } from '@/utils/trust'
import { caseImpact, disputeImpact } from './dispute-impact'

const DisputeDrawer = defineAsyncComponent(() => import('../Disputes/DisputeDrawer.vue'))
const props = defineProps<{
  sellerId: string
  grade: SellerGrade
  live: boolean
  page?: GradeDisputes
  minDisputes: number
}>()
const emit = defineEmits<{ live: []; page: [number] }>()
const impact = computed(() => disputeImpact(props.grade.criteria ?? [], props.live ? props.page : undefined))
const selected = ref<GradeDisputeCase | null>(null)
const labels = { rejected: '已驳回', partial_refund: '部分退款', full_refund: '全额退款' }
const time = (at: string) => formatTime(at, 'YYYY-MM-DD HH:mm')
</script>

<template>
  <section v-if="impact" class="gd-cases" aria-label="售后争议">
    <div class="gd-row">
      <strong>售后争议</strong>
      <span>计入 {{ impact.counted }} 笔，成立 {{ impact.upheld }} 笔</span>
      <span v-if="impact.excluded">另剔除 {{ impact.excluded }} 笔</span>
      <span v-if="impact.rate !== null">成立比例 {{ ppmPct(impact.rate) }}</span>
      <span v-else class="muted">比例样本不足<template v-if="live && minDisputes">，满 {{ minDisputes }} 笔再判定</template></span>
      <span v-if="impact.hits" class="warn">{{ impact.hits }}触发观察线</span>
      <a-link v-if="!live && page" @click="emit('live')">查看实时案件</a-link>
    </div>
    <template v-if="live && page">
      <div class="muted">按结案时间统计　{{ time(page.from) }} 至 {{ time(page.to) }}</div>
      <ul v-if="page.items.length">
        <li v-for="item of page.items" :key="item.id">
          <a-link @click="selected = item">{{ item.dispute_no }}</a-link>
          <span>{{ labels[item.status] }}</span>
          <span :class="item.excluded_by ? 'muted' : ''">{{ caseImpact(item) }}</span>
          <time class="muted">{{ time(item.decided_at) }}</time>
        </li>
      </ul>
      <div v-else class="muted">{{ page.total ? '此页已无案件，请返回上一页。' : '此期间没有退款或驳回的结案。' }}</div>
      <div v-if="page.total > page.page_size || page.page > 1" class="gd-row">
        <a-pagination size="small" simple :current="page.page" :page-size="page.page_size" :total="page.total" @change="emit('page', $event)" />
        <span class="muted">共 {{ page.total }} 笔</span>
      </div>
      <DisputeDrawer v-if="selected" :key="selected.id" visible :dispute-id="selected.id"
        :grade-source="{ sellerId, status: selected.status, impact: caseImpact(selected) }" @update:visible="selected = null" />
    </template>
    <div v-else-if="!live && page" class="muted">每日评定只保留汇总，案件明细按实时评定查询。</div>
  </section>
</template>

<style scoped>
.gd-cases { margin: 0 0 12px; padding: 10px 12px; font-size: 13px; line-height: 1.8; background: var(--st-bg-page); border-radius: 6px; overflow-wrap: anywhere; }
.gd-row { display: flex; flex-wrap: wrap; gap: 0 14px; align-items: center; }
.muted { font-size: 12px; color: var(--st-text-3); }
.warn { color: var(--st-danger); }
ul { list-style: none; padding: 0; margin: 6px 0 0; }
li { display: grid; align-items: center; grid-template-columns: 1fr .5fr 1fr auto; gap: 0 12px; padding: 5px 0; border-top: 1px solid var(--st-table-line); }
li :deep(.arco-link) { justify-self: start; padding: 0; }
@media (max-width: 700px) {
  li { grid-template-columns: 1fr auto; gap: 0 6px; }
  li > :nth-child(even) { text-align: right; }
}
@media (max-width: 420px) {
  li > :last-child { grid-column: 1 / -1; text-align: left; }
  li > :nth-child(3) { grid-column: 1 / -1; }
}
</style>
