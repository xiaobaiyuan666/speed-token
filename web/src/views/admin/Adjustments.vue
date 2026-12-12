<script setup lang="ts">
/**
 * 调账记录（/admin/adjustments，菜单「交易与售后 › 调账记录」；财务、超管）。
 * 原是「用户」页的页签，独立成菜单项；旧地址 /admin/users?tab=adjustments&status=… 由路由重定向（utils/admin-nav.ts legacyUsersTarget）。
 * 列表复用 Users/UsersTab.vue（only = 'adjustments'）：默认显示全部状态，?status=pending|approved|rejected 按状态筛（工作台「调账复核」直达），
 * ?user=usr_… 只看这个用户的调账单（用户详情「相关记录」）。发起调账仍在用户详情里（财务发起、超管复核）。
 */
import { useRoute } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { queryStr } from '@/utils/route-query'
import UsersTab from './Users/UsersTab.vue'

const route = useRoute()
const status = queryStr(route.query.status)
const user = queryStr(route.query.user)
</script>

<template>
  <div class="st-page">
    <PageHeader description="调账单的查询与复核；发起调账在用户详情中操作。" help="调账记入余额或卖出收入科目，不会原路退回到用户的支付账户。" />
    <div class="st-card">
      <UsersTab only="adjustments" :status="status || undefined" :user="user.startsWith('usr_') ? user : undefined" />
    </div>
  </div>
</template>
