<script setup lang="ts">
/**
 * 卖家等级与申诉（/admin/seller-grades，菜单「用户与卖家 › 卖家等级与申诉」；运营、超管）。
 * 原「卖家等级」（SellerGrades.vue）与「等级与报告申诉」（TrustAppeals.vue）两个菜单合成一页两个页签：
 * ?tab=grades 卖家等级（默认；?pending=true 看待审批的调整）/ appeals 申诉（?status= 申诉状态、?seller_id=、?id=tap_… 直达抽屉）。
 * 旧地址 /admin/trust-appeals?tab=<状态> 重定向到 ?tab=appeals&status=<状态>（utils/admin-nav.ts trustAppealsTarget）。
 * 两个页签放进 KeepAlive，首次打开才加载，切回来保留筛选与翻页（申诉页签切回时把 ?status= 写回地址栏）。
 */
import PageHeader from '@/components/PageHeader.vue'
import { useQueryTab } from '@/utils/route-query'
import { SELLER_TRUST_TABS } from '@/utils/admin-nav'
import SellerGrades from './SellerGrades.vue'
import TrustAppeals from './TrustAppeals.vue'

const tab = useQueryTab<(typeof SELLER_TRUST_TABS)[number]>(SELLER_TRUST_TABS, 'grades', { clear: ['id', 'status', 'pending', 'seller_id', 'keyword'] })
</script>

<template>
  <div class="st-page">
    <PageHeader description="卖家等级按公开规则每日评定，必要时可临时人工调整；卖家对等级与可信报告的申诉在「申诉」页签处理。" help="样本不足的指标不参与评级。申诉处理时限 5 个工作日，超期标红提醒。系统根据平台故障记录预填结论草案，供初审参考。" />
    <a-tabs v-model:active-key="tab" type="rounded">
      <a-tab-pane key="grades" title="卖家等级" />
      <a-tab-pane key="appeals" title="申诉" />
    </a-tabs>
    <KeepAlive>
      <SellerGrades v-if="tab === 'grades'" embedded />
      <TrustAppeals v-else embedded />
    </KeepAlive>
  </div>
</template>
