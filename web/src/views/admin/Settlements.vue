<script setup lang="ts">
/**
 * 结算申请审核（财务、超管）。
 * 页签：结算申请（含转入待复核、转入记录）/ 对账单 / 结算流水 / 收款账户核验。
 * 本页是线下月结的过渡实现；所有审核、打款登记、对账单锁定与重出都写审计日志（后端负责）。
 */
import TabCount from '@/components/TabCount.vue'
import { ref } from 'vue'
import { useQueryTab } from '@/utils/route-query'
import PageHeader from '@/components/PageHeader.vue'
import RequestsTab from './Settlements/RequestsTab.vue'
import StatementsTab from './Settlements/StatementsTab.vue'
import EntriesTab from './Settlements/EntriesTab.vue'
import PayoutTab from './Settlements/PayoutTab.vue'

// 地址栏 ?tab= 进对应页签，页签里再读 ?sub=（结算申请子页签）、?status=（对账单、收款账户的状态筛选）；切页签时清掉这两个
const TABS = ['requests', 'statements', 'entries', 'payouts'] as const
const tab = useQueryTab(TABS, 'requests', { clear: ['sub', 'status', 'id', 'request_id'] })
const reqCount = ref(0)
const payoutCount = ref(0)
</script>

<template>
  <div class="st-page">
    <PageHeader description="结算申请审核与付款，对账单、结算流水与收款账户管理。" />
    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="requests">
          <template #title>结算申请 <TabCount :count="reqCount" /></template>
          <RequestsTab @counts="reqCount = $event" />
        </a-tab-pane>
        <a-tab-pane key="statements" title="对账单"><StatementsTab /></a-tab-pane>
        <a-tab-pane key="entries" title="结算流水"><EntriesTab /></a-tab-pane>
        <a-tab-pane key="payouts">
          <template #title>收款账户核验 <TabCount :count="payoutCount" /></template>
          <PayoutTab @counts="payoutCount = $event" />
        </a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>

<style scoped>
</style>
