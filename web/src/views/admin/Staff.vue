<script setup lang="ts">
/**
 * 后台账号与审计（/admin/staff，菜单「系统 › 后台账号与审计」；仅超管）。
 * 原在「用户」页的两个页签，拆成独立页：?tab=staff 后台账号 / audit 审计日志。旧地址 /admin/users?tab=staff|audit 重定向到这里。
 */
import PageHeader from '@/components/PageHeader.vue'
import { useQueryTab } from '@/utils/route-query'
import { STAFF_TABS } from '@/utils/admin-nav'
import StaffTab from './Users/StaffTab.vue'
import AuditTab from './Users/AuditTab.vue'

const tab = useQueryTab<(typeof STAFF_TABS)[number]>(STAFF_TABS, 'staff', { clear: ['id'] })
</script>

<template>
  <div class="st-page">
    <PageHeader description="管理后台账号、角色与两步验证，查询操作审计日志。" />
    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="staff" title="后台账号"><StaffTab /></a-tab-pane>
        <a-tab-pane key="audit" title="审计日志"><AuditTab /></a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>
