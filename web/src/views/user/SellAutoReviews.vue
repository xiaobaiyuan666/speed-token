<script setup lang="ts">
/**
 * 卖家中心「争议与申诉 › 人工复核申请」（路由 /sell/auto-reviews）：
 * 内容就是账号页的「人工复核申请」页签（Account/AutoReviewTab.vue，同一组接口 /api/console/auto-reviews），
 * 放进卖家中心是为了卖家对验真驳回、自动暂停等系统结论申请复核时不用切到买家端。原地址 /account?tab=auto-reviews 照常可用，
 * 站内信带的 ?object_type=…&object_id=… 在这里同样生效。
 */
import PageHeader from '@/components/PageHeader.vue'
import AutoReviewTab from './Account/AutoReviewTab.vue'
</script>

<template>
  <div class="st-page">
    <PageHeader description="系统自动作出对你不利的结论（如验真自动驳回、自动暂停）后 30 天内，可以申请工作人员人工复核，结论以人工复核为准。" />
    <AutoReviewTab />
  </div>
</template>
