<script setup lang="ts">
/**
 * 账号（买家端框架 C）。只保留买入侧：
 * 页签：基本资料、实名认证、通知设置、人工复核申请；当前页签记在 ?tab=（profile / kyc / notify / auto-reviews），
 * 「开票信息」（买入方）并入钱包「账单与发票」，?tab=invoice 由路由重定向过去（同页内切到该参数时这里再跳一次）。
 * 站内信「实名审核通过」等跳 /account?tab=kyc。
 * 「开通卖出」（卖家协议）与「收款账户」移到卖家中心卖家资料（/sell/profile，复用本目录的 KycTab、PayoutTab）；
 * 旧链接 ?tab=payout、?action=sign-seller-agreement 由路由重定向到 /sell/profile。
 * 子组件在 views/user/Account/。
 * 「人工复核申请」页签只在用得上时显示（有可申请复核的系统结论、有过申请、深链接 ?tab=auto-reviews 或本次进过），
 * 规则在 Account/tabs.ts；页签名称、key 与老地址不变。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { getAccount, listAutoReviewEligible, listMyAutoReviews, type Account } from '@/api/console/account'
import PageHeader from '@/components/PageHeader.vue'
import StatusTag from '@/components/StatusTag.vue'
import { useSessionStore } from '@/stores/session'
import KycTab from './Account/KycTab.vue'
import NotifyTab from './Account/NotifyTab.vue'
import ProfileTab from './Account/ProfileTab.vue'
import AutoReviewTab from './Account/AutoReviewTab.vue'
import { ACCOUNT_TABS as TABS, parseAccountTab, visibleAccountTabs, type AccountTabKey as TabKey, type AutoReviewPresence } from './Account/tabs'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const tab = computed<TabKey>(() => parseAccountTab(route.query.tab))
// 同页内改成 ?tab=invoice 时路由守卫不再触发，这里补一次跳转
watch(
  () => route.query.tab,
  (t) => {
    if (t === 'invoice') void router.replace({ path: '/wallet', query: { tab: 'bills', section: 'invoice' } })
  },
  { immediate: true },
)
const tabTitle = computed(() => TABS.find((t) => t.key === tab.value)?.title ?? '')

function goTab(k: string | number) {
  if (k === tab.value) return
  // 切页签时去掉一次性的 action 参数，保留 redirect（从上架向导跳转实名后回跳）
  const { action: _a, ...rest } = route.query
  void _a
  router.replace({ query: { ...rest, tab: String(k) } })
}

const account = ref<Account | null>(null)
const loading = ref(true)
async function loadAccount() {
  loading.value = true
  try {
    const a = await getAccount({ silent: true })
    account.value = a
    session.setAccount(a)
  } catch {
    account.value = session.account
  } finally {
    loading.value = false
  }
}

/* 「人工复核申请」页签是否显示。进页面时取一次计数（可申请的结论、过去的申请各取第 1 页），
   取回前不显示（深链接除外），取数失败按没有处理；进过这个页签后切走也保留。 */
const arPresence = ref<AutoReviewPresence>({ eligible: null, requests: null })
const arVisited = ref(false)
watch(
  tab,
  (k) => {
    if (k === 'auto-reviews') arVisited.value = true
  },
  { immediate: true },
)
function loadAutoReviewPresence() {
  listAutoReviewEligible({ silent: true })
    .then((r) => (arPresence.value = { ...arPresence.value, eligible: r.items?.length ?? 0 }))
    .catch(() => undefined)
  listMyAutoReviews(1, { silent: true })
    .then((r) => (arPresence.value = { ...arPresence.value, requests: r.total ?? r.items?.length ?? 0 }))
    .catch(() => undefined)
}
const shownTabs = computed(() => visibleAccountTabs(tab.value, arPresence.value, arVisited.value))

onMounted(() => {
  void loadAccount()
  loadAutoReviewPresence()
})

function onUpdated(a: Account) {
  account.value = a
}
async function onKycChanged() {
  await loadAccount()
}
</script>

<template>
  <div class="st-page">
    <PageHeader :breadcrumb="['账号', tabTitle]" description="管理账号资料、实名认证与通知设置；开票信息在钱包「账单与发票」。">
      <template #title-extra>
        <StatusTag v-if="account" kind="kyc" :value="account.kyc_status" :kyc-type="account.kyc_type" />
      </template>
    </PageHeader>

    <a-tabs :active-key="tab" class="acc-tabs" lazy-load @change="goTab">
      <a-tab-pane v-for="t in shownTabs" :key="t.key" :title="t.title" />
    </a-tabs>

    <ProfileTab v-if="tab === 'profile'" :account="account" :loading="loading" @updated="onUpdated" @go-tab="goTab" />
    <KycTab v-else-if="tab === 'kyc'" mode="account" @changed="onKycChanged" />
    <NotifyTab v-else-if="tab === 'notify'" :has-email="!!account?.email" @go-tab="goTab" />
    <AutoReviewTab v-else-if="tab === 'auto-reviews'" />
  </div>
</template>

<style scoped>
.acc-tabs { margin: 8px 0 16px; }
.acc-tabs :deep(.arco-tabs-content) { display: none; }
</style>
