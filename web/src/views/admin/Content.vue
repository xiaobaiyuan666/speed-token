<script setup lang="ts">
/**
 * 公告与协议（/admin/content，菜单「模型与运营 › 公告与协议」；运营、超管）。
 * ?tab=content 公告与协议（原「用户」页的页签，Users/ContentTab.vue）/ incidents 状态公告（原 /admin/status-incidents，StatusIncidents.vue）。
 * 旧地址 /admin/users?tab=content、/admin/status-incidents 重定向到这里（utils/admin-nav.ts）。
 * 两个页签首次打开才加载，之后用 v-show 切换，保留各自的筛选与翻页。
 */
import { reactive, watchEffect } from 'vue'
import PageHeader from '@/components/PageHeader.vue'
import { useQueryTab } from '@/utils/route-query'
import { CONTENT_TABS } from '@/utils/admin-nav'
import ContentTab from './Users/ContentTab.vue'
import StatusIncidents from './StatusIncidents.vue'

const tab = useQueryTab<(typeof CONTENT_TABS)[number]>(CONTENT_TABS, 'content', { clear: ['id'] })
/** 打开过的页签（打开过才挂载，之后不再卸载） */
const seen = reactive<Record<string, boolean>>({})
watchEffect(() => (seen[tab.value] = true))
</script>

<template>
  <div class="st-page">
    <PageHeader description="站内公告、用户协议与规则的版本发布；服务状态页的事故公告。" />
    <a-tabs v-model:active-key="tab" type="rounded">
      <a-tab-pane key="content" title="站内公告与协议" />
      <a-tab-pane key="incidents" title="服务状态公告" />
    </a-tabs>
    <div v-if="seen.content" v-show="tab === 'content'" class="st-card"><ContentTab /></div>
    <StatusIncidents v-if="seen.incidents" v-show="tab === 'incidents'" embedded />
  </div>
</template>
