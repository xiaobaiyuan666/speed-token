<script setup lang="ts">
/**
 * 审批中心：平台采购里真正要人处理的例外。
 * 单管理员模式下采购单提交即发给供应商、付款登记即生效、追加预付发起即转待付款、售价调整发起即生效、
 * 扣款发起即通知供应商、供应商申请初审通过即通过，这些不再有复核 / 审批队列。这里只剩：
 * - 扣款待确认：系统转人工的例外（身份组失败的掉包、金额超门槛或 30 天内第 3 次起的可用率扣款）；
 * - 扣款申辩待裁定、对账单异议（与外部供应商的争议，保留人工）；
 * - 对账单逾期未开票（确认超过 30 天供应商仍没开票）、付款批次生成失败（登记发票后系统没建成付款批次）。
 */
import { ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useAdminSessionStore } from '@/stores/admin-session'
import type { ProcurementTodo2 } from '@/api/admin/procurement'
import TabCount from '@/components/TabCount.vue'
import DeductionsPanel from './DeductionsPanel.vue'
import StatementsPanel from './StatementsPanel.vue'

const props = defineProps<{ todo: ProcurementTodo2 | null }>()
const emit = defineEmits<{ changed: [] }>()
const admin = useAdminSessionStore()

type Sub = 'ded_review' | 'ded_appealed' | 'stmt_disputed' | 'stmt_invoice' | 'stmt_pay'
const DED_TODO = { ded_review: 'review', ded_appealed: 'appealed' } as const
/** 单管理员模式：扣款「待复核」与存量的「待超管审批」合并为一个「待确认」队列 */
const dedTodo = (s: keyof typeof DED_TODO) => (admin.singleAdmin && s === 'ded_review' ? 'decide' : DED_TODO[s])
const STMT_STATUS_OF = { stmt_disputed: 'disputed', stmt_invoice: 'confirmed', stmt_pay: 'invoiced' } as const
const isDed = (s: Sub): s is keyof typeof DED_TODO => s in DED_TODO
const isStmt = (s: Sub): s is keyof typeof STMT_STATUS_OF => s in STMT_STATUS_OF
// 地址栏 ?sub= 预选子队列（财务待办直达）；前的旧子页签（采购单、售价、付款登记、追加预付、扣款超管）落到扣款待确认
const SUBS: Sub[] = ['ded_review', 'ded_appealed', 'stmt_disputed', 'stmt_invoice', 'stmt_pay']
const route = useRoute()
const qSub = String(route.query.sub ?? '') as Sub
const sub = ref<Sub>(SUBS.includes(qSub) ? qSub : 'ded_review')
watch(sub, () => emit('changed'))

const count = (k: keyof ProcurementTodo2) => props.todo?.[k]
</script>

<template>
  <div>
    <div class="ap-sub">
      <a-radio-group v-model="sub" type="button">
        <a-radio value="ded_review">扣款待确认<TabCount :count="count('deductions_review')" /></a-radio>
        <a-radio value="ded_appealed">扣款申辩待裁定<TabCount :count="count('deductions_appealed')" /></a-radio>
        <a-radio value="stmt_disputed">对账单异议<TabCount :count="count('statements_disputed')" /></a-radio>
        <a-radio value="stmt_invoice">对账单逾期未开票<TabCount :count="count('statements_to_invoice')" /></a-radio>
        <a-radio value="stmt_pay">付款批次生成失败<TabCount :count="count('statements_to_pay')" /></a-radio>
      </a-radio-group>
    </div>

    <DeductionsPanel v-if="isDed(sub)" :key="sub" :todo="dedTodo(sub)" compact @changed="emit('changed')" />
    <StatementsPanel v-else-if="isStmt(sub)" :key="sub" :status="STMT_STATUS_OF[sub]" :only-unpaid="sub === 'stmt_pay'" compact @changed="emit('changed')" />
  </div>
</template>

<style scoped>
.ap-sub { margin-bottom: 12px; }
.ap-sub :deep(.arco-radio-group-button) { flex-wrap: wrap; }
</style>
