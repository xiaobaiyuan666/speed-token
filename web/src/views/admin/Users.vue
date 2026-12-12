<script setup lang="ts">
/**
 * 用户（运营、财务、超管）。
 * 页签：用户（含卖家档案修改）/ 调用查询。
 * 调账记录独立成页 /admin/adjustments（菜单「交易与售后」），用户留言独立成页 /admin/contacts（有待办时显示在「交易与售后」）；
 * 旧地址 ?tab=adjustments|contacts 由路由 beforeEnter 重定向（utils/admin-nav.ts legacyUsersTarget），停在本页时被改成旧地址也在这里转过去。
 * 后台账号、审计日志拆到 /admin/staff（后台账号与审计），公告与协议拆到 /admin/content；旧地址 ?tab=staff|audit|content 同样重定向。
 * 地址栏 ?tab= 进对应页签；调用查询带 ?user_id=usr_…（或 ?user=usr_…，用户详情「相关记录」）只看这个用户的调用。
 * 系统设置独立成页 /admin/settings；旧地址 ?tab=settings&sub=… 由路由 beforeEnter 重定向，停在本页时被改成旧地址（旧通知）也在这里转过去。
 */
import { watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { useQueryTab } from '@/utils/route-query'
import { legacySettingsTarget } from '@/utils/settings-nav'
import { legacyUsersTarget, USERS_TABS } from '@/utils/admin-nav'
import { useAdminSessionStore } from '@/stores/admin-session'
import UsersTab from './Users/UsersTab.vue'
import LogsTab from './Users/LogsTab.vue'

const route = useRoute()
type Tab = (typeof USERS_TABS)[number]
const router = useRouter()
const admin = useAdminSessionStore()
watch(
  () => route.query.tab,
  () => {
    const to = legacySettingsTarget(route.query) ?? legacyUsersTarget(route.query, admin.role)
    if (to && route.path === '/admin/users') void router.replace(to)
  },
)
const tab = useQueryTab<Tab>(USERS_TABS, 'users', { clear: ['status', 'sub', 'id'] })
</script>

<template>
  <div class="st-page">
    <PageHeader description="查用户（充值余额、赠送余额、卖出收入）、实名与卖出状态；禁用、冻结卖出、调账；按用户查调用记录。" />
    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="users" title="用户"><UsersTab /></a-tab-pane>
        <a-tab-pane key="logs" title="调用查询"><LogsTab /></a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>
