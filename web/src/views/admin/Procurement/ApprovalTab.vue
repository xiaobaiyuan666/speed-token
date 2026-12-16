<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAdminTodosStore } from '@/stores/admin-todos'
import type { ProcurementTodo2 } from '@/api/admin/procurement'
import TabCount from '@/components/TabCount.vue'
import { visibleQueues, type procurementQueues } from './approvals'
import OrdersTab from './OrdersTab.vue'
import PaymentsTab from './PaymentsTab.vue'
import SalePricesTab from './SalePricesTab.vue'
import DeductionsPanel from './DeductionsPanel.vue'
import StatementsPanel from './StatementsPanel.vue'

const props = defineProps<{ todo: ProcurementTodo2 | null }>()
const emit = defineEmits<{ changed: [] }>()
const admin = useAdminSessionStore()
const todos = useAdminTodosStore()
const route = useRoute()
const router = useRouter()
const queues = computed(() => visibleQueues(admin))
const DED_TODO = { ded_review: 'review', ded_approve: 'approve', ded_appealed: 'appealed' } as const
const STMT_STATUS_OF = { stmt_disputed: 'disputed', stmt_invoice: 'confirmed', stmt_pay: 'invoiced' } as const
type Sub = typeof procurementQueues[number]['key'] | keyof typeof DED_TODO | keyof typeof STMT_STATUS_OF
const isDed = (s: Sub): s is keyof typeof DED_TODO => Object.hasOwn(DED_TODO, s)
const isStmt = (s: Sub): s is keyof typeof STMT_STATUS_OF => Object.hasOwn(STMT_STATUS_OF, s)
const dedTodo = (s: keyof typeof DED_TODO) => admin.singleAdmin && s === 'ded_review' ? 'decide' : DED_TODO[s]
const myCount = (type: string) => todos.items.find(t => t.type === type)?.count
const count = (k: keyof ProcurementTodo2) => props.todo?.[k]
const sub = ref<Sub>('ded_review')

// 来自工作台的链接和浏览器前进 / 后退都应定位到对应队列。
const preferred = computed<Sub>(() => {
  const next = queues.value.find(q => myCount(q.type))
  if (next) return next.key
  if (myCount('po_deductions_review')) return 'ded_review'
  if (myCount('po_deductions_appealed')) return 'ded_appealed'
  if (myCount('po_statements_disputed')) return 'stmt_disputed'
  if (myCount('po_statements_to_invoice')) return 'stmt_invoice'
  if (myCount('po_statements_to_pay')) return 'stmt_pay'
  return queues.value[0]?.key ?? 'ded_review'
})
watch([() => route.query.sub, queues, preferred], ([key]) => {
  const requested = String(key ?? '') as Sub
  if (requested === 'ded_review' || requested === 'ded_appealed' || isStmt(requested) || queues.value.some(q => q.key === requested)) {
    sub.value = requested
  } else {
    sub.value = preferred.value
  }
}, { immediate: true })
function switchQueue() {
  void router.replace({ query: { tab: 'approvals', sub: sub.value } })
}
</script>

<template>
  <div>
    <div class="ap-sub">
      <a-radio-group v-model="sub" type="button" @change="switchQueue">
        <a-radio v-for="q in queues" :key="q.key" :value="q.key">{{ q.title }}<TabCount :count="myCount(q.type)" /></a-radio>
        <a-radio value="ded_review">{{ admin.singleAdmin ? '扣款待确认' : '扣款复核' }}<TabCount :count="admin.singleAdmin ? count('deductions_review') : myCount('po_deductions_review')" /></a-radio>
        <a-radio value="ded_appealed">扣款申辩待裁定<TabCount :count="admin.singleAdmin ? count('deductions_appealed') : myCount('po_deductions_appealed')" /></a-radio>
        <a-radio value="stmt_disputed">对账单异议<TabCount :count="count('statements_disputed')" /></a-radio>
        <a-radio value="stmt_invoice">对账单逾期未开票<TabCount :count="count('statements_to_invoice')" /></a-radio>
        <a-radio value="stmt_pay">付款批次生成失败<TabCount :count="count('statements_to_pay')" /></a-radio>
      </a-radio-group>
    </div>

    <OrdersTab v-if="sub === 'review' || sub === 'approve'" :key="sub" :todo="sub" />
    <SalePricesTab v-else-if="sub === 'sale'" pending @changed="emit('changed')" />
    <PaymentsTab v-else-if="sub === 'payment' || sub === 'topup'" :key="sub" :todo="sub" @changed="emit('changed')" />
    <DeductionsPanel v-else-if="isDed(sub)" :key="sub" :todo="dedTodo(sub)" compact @changed="emit('changed')" />
    <StatementsPanel v-else-if="isStmt(sub)" :key="sub" :status="STMT_STATUS_OF[sub]" :only-unpaid="sub === 'stmt_pay'" compact @changed="emit('changed')" />
  </div>
</template>

<style scoped>
.ap-sub { margin-bottom: 12px; }
.ap-sub :deep(.arco-radio-group-button) { flex-wrap: wrap; row-gap: 4px; height: auto; }
</style>
