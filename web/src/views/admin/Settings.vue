<script setup lang="ts">
/**
 * 系统设置（/admin/settings，菜单「系统 › 系统设置」；仅超管）。原在「用户管理」第 6 个页签，独立成页。
 * 顶部分区页签（地址栏 ?tab=；不带 ?tab= 时默认打开「业务规则」）：
 * - basic 基本信息：运营主体、对公收款账户、平台开票信息、备案与公示（表单，不写 JSON；?section= 定位到某张表单）
 * - channels 渠道：短信、微信支付、支付宝、告警机器人、邮件、AI 安全护栏（?channel= 定位到某个渠道），
 *   页底是阿里云访问凭证（由原「访问凭证」页签并入；?section=credentials 定位到该区块）
 * - rules 业务规则：全部系统设置按业务分组；?key= 直达某一项（展开所在分组并高亮，加 &edit=1 直接打开修改），?group= 展开某一组
 * - approval 审批与模块：单管理员模式；功能模块开关
 * 移除「自动化」页签（与「运行监控 › 自动处理」内容相同）。已去掉的页签旧地址在进页时转走（utils/settings-nav.ts retiredSettingsTarget）：
 * ?tab=automation → /admin/system-status?tab=overview；?tab=credentials → ?tab=channels&section=credentials。
 * 旧地址 /admin/users?tab=settings&sub=all|automation|channels 由路由重定向（utils/settings-nav.ts legacySettingsTarget，router/routes.ts 与 Users.vue 调用）。
 */
import { computed, watch } from 'vue'
import PageHeader from '@/components/PageHeader.vue'
import { onBeforeRouteUpdate, useRoute, useRouter } from 'vue-router'
import { pickQuery, queryStr, useQueryTab } from '@/utils/route-query'
import { retiredSettingsTarget, SETTINGS_TABS, type SettingsTab } from '@/utils/settings-nav'
import { useAdminSetupStore } from '@/stores/admin-setup'
import BasicInfoPanel from './Settings/BasicInfoPanel.vue'
import ChannelsPanel from './Settings/ChannelsPanel.vue'
import RulesPanel from './Settings/RulesPanel.vue'
import ApprovalPanel from './Settings/ApprovalPanel.vue'
import { anyUnsaved, confirmDiscard, confirmIfUnsaved } from '@/composables/unsaved'

const route = useRoute()
const router = useRouter()
// 已去掉的页签（自动化、访问凭证）的旧地址：转到新位置，不先渲染默认页签
const retired = retiredSettingsTarget(route.query)
/** 转到别的页面（自动化 → 运行监控）时本页不渲染内容 */
const leaving = !!retired && retired.path !== route.path
if (retired) void router.replace(retired)
const setup = useAdminSetupStore()
const tab = useQueryTab<SettingsTab>(SETTINGS_TABS.map((t) => t.key), () => (retired && !leaving ? (retired.query.tab as SettingsTab) : 'rules'), { clear: ['section', 'channel', 'key', 'group', 'edit'] })
const section = computed(() => queryStr(route.query.section))
// 停在本页时地址栏被改成已去掉的页签（顶栏待办、书签）：同样转走
watch(
  () => route.query.tab,
  () => {
    const t = route.path === '/admin/settings' ? retiredSettingsTarget(route.query) : null
    if (t) void router.replace(t)
  },
)
const channel = queryStr(route.query.channel)
/** 当前分区有改过未保存的表单时，切换分区前先确认 */
async function switchTab(k: SettingsTab) {
  if (k === tab.value) return
  if (await confirmIfUnsaved()) tab.value = k
}
/** 经地址栏切分区（站内链接、浏览器后退 / 前进）：目标分区与当前不同且有未保存改动时同样先确认 */
onBeforeRouteUpdate((to) => {
  if (to.path !== route.path || to.query.tab === undefined) return true
  const next = pickQuery<SettingsTab>(to.query.tab, SETTINGS_TABS.map((t) => t.key), tab.value)
  if (next === tab.value || !anyUnsaved()) return true
  return confirmDiscard()
})
</script>

<template>
  <div class="st-page">
    <PageHeader title="系统设置" description="平台运营主体与公示信息、短信与支付等渠道、业务规则与审批方式。修改均记入审计日志。" />
    <nav class="sys__tabs" aria-label="系统设置分区">
      <a-tooltip v-for="t in SETTINGS_TABS" :key="t.key" :content="t.sub" position="bottom" mini>
        <button type="button" class="sys__tab" :class="{ 'is-active': tab === t.key }" @click="switchTab(t.key)">{{ t.title }}</button>
      </a-tooltip>
    </nav>
    <div class="sys__sub">{{ SETTINGS_TABS.find((t) => t.key === tab)?.sub }}</div>
    <div v-if="!leaving" class="sys__body">
      <BasicInfoPanel v-if="tab === 'basic'" :focus="section" @saved="setup.load(true)" />
      <ChannelsPanel v-else-if="tab === 'channels'" :focus="channel" :section="section" />
      <div v-else-if="tab === 'rules'" class="st-card sys__card"><RulesPanel /></div>
      <ApprovalPanel v-else-if="tab === 'approval'" />
    </div>
  </div>
</template>

<style scoped>
.sys__tabs { display: flex; gap: 4px; border-bottom: 1px solid var(--st-border); margin-bottom: 8px; overflow-x: auto; scrollbar-width: none; }
.sys__tab { flex-shrink: 0; padding: 10px 16px; border: 0; border-bottom: 2px solid transparent; margin-bottom: -1px; background: transparent;
  font-size: 14px; color: var(--st-text-2); cursor: pointer; white-space: nowrap; }
.sys__tab:hover { color: var(--st-text-1); }
.sys__tab.is-active { color: var(--st-primary); border-bottom-color: var(--st-primary); font-weight: 600; }
.sys__sub { font-size: 12px; color: var(--st-text-3); margin-bottom: 16px; }
.sys__body { min-width: 0; }
.sys__card { min-width: 0; }
</style>
