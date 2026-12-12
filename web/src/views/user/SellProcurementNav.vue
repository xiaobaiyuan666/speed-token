<script setup lang="ts">
/**
 * 卖家中心「平台采购」一页三个页签：平台采购单、质量扣款、采购对账单。
 * 三个页面仍是各自的路由（站内信、待办直达的地址不变），顶部用这一排页签切换，侧栏只有一项「平台采购」。
 * 页签旁的数字来自卖家统一待办（待确认的采购单、申辩期内的扣款、待确认的采购对账单）。
 */
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useSellerTodosStore } from '@/stores/seller-todos'

const route = useRoute()
const router = useRouter()
const st = useSellerTodosStore()
const countOf = (type: string) => st.data?.todos.find((t) => t.type === type)?.count ?? 0
const tabs = computed(() => [
  { path: '/sell/purchase-orders', title: '平台采购单', n: countOf('po_to_confirm') },
  { path: '/sell/po-deductions', title: '质量扣款', n: countOf('po_deductions_appeal') + countOf('po_recovery_open') },
  { path: '/sell/po-statements', title: '采购对账单', n: countOf('po_statements_confirm') + countOf('po_statements_to_invoice') + countOf('po_invoice_rejected') },
])
</script>

<template>
  <div class="spn" role="tablist" aria-label="平台采购">
    <button
      v-for="t in tabs"
      :key="t.path"
      type="button"
      role="tab"
      class="spn__tab"
      :class="{ 'is-active': route.path === t.path }"
      :aria-selected="route.path === t.path"
      @click="route.path !== t.path && router.push(t.path)"
    >
      {{ t.title }}<span v-if="t.n" class="spn__n">{{ t.n }}</span>
    </button>
  </div>
</template>

<style scoped>
.spn { display: flex; gap: 4px; margin-bottom: 12px; border-bottom: 1px solid var(--st-table-line); }
.spn__tab { padding: 8px 16px; border: 0; border-bottom: 2px solid transparent; background: transparent; color: var(--st-text-2); font-size: 14px; cursor: pointer; }
.spn__tab.is-active { color: var(--st-primary-active); border-bottom-color: var(--st-primary-fill); font-weight: 600; }
.spn__n { margin-left: 6px; min-width: 16px; padding: 0 5px; border-radius: 8px; background: var(--st-danger, #f53f3f); color: #fff; font-size: 11px; line-height: 16px; display: inline-block; }
</style>
