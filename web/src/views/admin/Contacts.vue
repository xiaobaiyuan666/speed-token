<script setup lang="ts">
/**
 * 用户留言（/admin/contacts；运营、超管）。原是「用户」页的页签，独立成页：
 * 平时收在侧栏「更多」，有待回复的留言时显示到「交易与售后」分组（layouts/admin-menu.ts fold）。
 * 旧地址 /admin/users?tab=contacts 由路由重定向（utils/admin-nav.ts legacyUsersTarget）。
 */
import PageHeader from '@/components/PageHeader.vue'
import ContactsTab from './Users/ContactsTab.vue'
</script>

<template>
  <div class="st-page">
    <PageHeader description="用户通过「联系平台」发来的留言：回复以站内信送达，重复或无效的写明原因后关闭。" />
    <div class="st-card">
      <ContactsTab />
    </div>
  </div>
</template>
