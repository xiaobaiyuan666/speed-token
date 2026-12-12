<script setup lang="ts">
// 切换工作台时同步切换余额、待办和消息的统计范围。
import { computed, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconDown, IconMenu, IconNotification } from '@arco-design/web-vue/es/icon'
import BrandLogo from '@/components/BrandLogo.vue'
import Money from '@/components/Money.vue'
import { useSessionStore } from '@/stores/session'
import { showWorkbenchSwitch, switchToLabel, topbarMoney, useWorkbenchStore, WORKSPACE_LABEL, type Workspace } from '@/stores/workbench'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { sellerTodoText } from '@/utils/seller-todo-text'
import { DOCS_URL } from '@/config'
import { openContact } from '@/composables/contact'

const props = defineProps<{ workspace: Workspace; guest: boolean; mobile?: boolean }>()
const emit = defineEmits<{ (e: 'open-menu'): void }>()

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const workbench = useWorkbenchStore()

const isSeller = computed(() => props.workspace === 'seller')
const activeNav = computed(() => {
  if (route.path === '/hall' && route.query.view === 'market') return 'market'
  if (route.path === '/pricing') return '/pricing' // 实时价格
  return route.path.startsWith('/hall') ? '/hall' : ''
})
/**
 * 工作台切换与「买家端」标签：从没开通过卖出、又不在 /sell 下的用户不显示。
 * 当前工作台是卖家中心时（含从 /sell 进共用页：消息中心、404）照旧显示，保证能切回买家端。
 */
const showSwitch = computed(() => isSeller.value || showWorkbenchSwitch(session.account, route.path))
const bellCount = computed(() => (isSeller.value ? session.sellUnread : session.unread))
const bellLabel = computed(() => (isSeller.value ? '消息中心（卖出类未读）' : '消息中心'))
const kycNone = computed(() => session.kycLevel === 0)
const sellerTodos = useSellerTodosStore()
const showSellTodo = computed(() => isSeller.value && !props.guest && session.sellAccess)
const sellTodoList = computed(() => sellerTodos.data?.todos ?? [])
const sellTodoUrgent = computed(() => sellTodoList.value.some((t) => t.level === 'danger' || (t.days_left !== undefined && t.days_left <= 3)))
const sellTodoOpen = ref(false)
function openSellTodo(target: string) {
  sellTodoOpen.value = false
  router.push(target)
}

function switchTo(ws: Workspace) {
  if (ws === props.workspace) return
  router.push(workbench.targetOf(ws))
}
/** 金额胶囊：卖家中心显示可用收入 */
const refundSettling = computed(() => !!(session.wallet as { refund_settling?: boolean } | null)?.refund_settling)
const money = computed(() => topbarMoney(props.workspace, session.income as { payable_micros?: number } | null))
function goRecharge() {
  // 两个工作台共用买家钱包的充值入口。
  router.push({ path: '/wallet', query: { action: 'recharge' } })
}
const helpActive = computed(() => route.path.startsWith('/help') || route.path === '/status')
/** 「帮助」下拉 */
function onHelp(key: string | number | Record<string, unknown> | undefined) {
  if (key === 'docs') window.open(DOCS_URL, '_blank', 'noopener')
  if (key === 'billing') router.push('/help/billing')
  if (key === 'status') router.push('/status')
  if (key === 'contact') {
    if (props.guest) router.push({ path: '/login', query: { redirect: route.fullPath } })
    else openContact()
  }
}
function goMessages() {
  router.push(isSeller.value ? { path: '/messages', query: { side: 'sell' } } : { path: '/messages' })
}
async function onUserMenu(key: string | number | Record<string, unknown> | undefined) {
  if (key === 'account') router.push('/account')
  if (key === 'seller-profile') router.push('/sell/profile')
  if (key === 'ws-buyer') switchTo('buyer')
  if (key === 'ws-seller') switchTo('seller')
  if (key === 'open-sell') router.push(workbench.targetOf('seller'))
  if (key === 'help-billing') router.push('/help/billing')
  if (key === 'contact') openContact()
  if (key === 'logout') {
    await session.logout()
    Message.success('已退出登录')
    router.push('/hall')
  }
}
</script>

<template>
  <header class="st-topbar" :class="{ 'is-seller': isSeller && !guest, 'is-mobile': mobile }">
    <div class="st-topbar__left">
      <button v-if="mobile && !guest" type="button" class="st-topbar__menu" aria-label="打开菜单" @click="emit('open-menu')"><IconMenu /></button>
      <div class="st-topbar__brand">
        <BrandLogo />
        <span v-if="!guest && showSwitch" class="st-ws-tag" :class="isSeller ? 'is-seller' : 'is-buyer'">{{ WORKSPACE_LABEL[workspace] }}</span>
      </div>
      <nav v-if="!(mobile && !guest)" class="st-topbar__nav">
        <router-link :to="{ path: '/hall', query: { view: 'simple' } }" :class="{ active: activeNav === '/hall' }">模型</router-link>
        <router-link to="/pricing" :class="{ active: activeNav === '/pricing' }">实时价格</router-link>
        <router-link :to="{ path: '/hall', query: { view: 'market' } }" :class="{ active: activeNav === 'market' }">市场</router-link>
        <!-- 触屏没有悬停，点击也能打开 -->
        <a-dropdown :trigger="['hover', 'click']" position="bl" @select="onHelp">
          <button type="button" class="st-topbar__help" :class="{ active: helpActive }" aria-haspopup="menu">帮助<IconDown class="st-topbar__help-icon" /></button>
          <template #content>
            <a-doption value="docs">文档</a-doption>
            <a-doption value="billing">计费细则</a-doption>
            <a-doption value="status">服务状态</a-doption>
            <a-doption value="contact">{{ guest ? '联系平台（需登录）' : '联系平台' }}</a-doption>
          </template>
        </a-dropdown>
      </nav>
    </div>

    <div v-if="guest" class="st-topbar__right">
      <a-button type="text" class="st-topbar__text-btn" @click="router.push({ path: '/login', query: { redirect: route.fullPath } })">登录</a-button>
      <a-button type="primary" @click="router.push('/register')">注册</a-button>
    </div>

    <div v-else class="st-topbar__right">
      <div v-if="!mobile && showSwitch" class="st-ws-switch" role="tablist" aria-label="切换工作台">
        <button
          v-for="ws in (['buyer', 'seller'] as const)"
          :key="ws"
          type="button"
          role="tab"
          class="st-ws-switch__item"
          :class="{ 'is-active': workspace === ws }"
          :aria-selected="workspace === ws"
          @click="switchTo(ws)"
        >
          {{ WORKSPACE_LABEL[ws] }}
        </button>
      </div>
      <!-- 卖家中心显示的是可用收入，买入余额为负（欠费、Key 被拦截）时另显示红色「已欠费」胶囊 -->
      <div v-if="money.kind === 'income' && session.inArrears" class="st-balance is-debt">
        已欠费<span class="st-balance__detail">，充值后恢复调用</span>
        <button type="button" class="st-balance__recharge" @click="goRecharge">充值</button>
      </div>
      <div v-if="money.kind === 'income'" class="st-balance">
        <a-tooltip content="已过观察期的卖出收入，可转入余额或申请结算" position="bottom">
          <span><span class="st-balance__detail">{{ money.label }} </span><Money :value="money.micros" /></span>
        </a-tooltip>
        <router-link class="st-balance__recharge" :to="money.to">{{ mobile ? '结算' : money.action }}</router-link>
      </div>
      <div v-else class="st-balance" :class="{ 'is-debt': session.inArrears }">
        <template v-if="session.inArrears">已欠费<span class="st-balance__detail">，充值后恢复调用</span></template>
        <template v-else><span class="st-balance__detail">{{ money.label }} </span><Money :value="session.balance" /></template>
        <!-- 退款等待在途结算时暂停调用。 -->
        <a-tooltip v-if="refundSettling" content="退款等待在途结算，期间 Key 暂停调用、余额暂不可用" position="bottom">
          <span class="st-balance__refund">退款中</span>
        </a-tooltip>
        <button type="button" class="st-balance__recharge" @click="goRecharge">充值</button>
      </div>
      <a-trigger v-if="showSellTodo" v-model:popup-visible="sellTodoOpen" trigger="click" position="br" :popup-translate="[0, 8]">
        <button type="button" class="st-sell-todo" :aria-label="`待办 ${sellTodoList.length}`">
          待办<span v-if="sellTodoList.length" class="st-sell-todo__n" :class="{ 'is-urgent': sellTodoUrgent }">{{ sellTodoList.length }}</span>
        </button>
        <template #content>
          <div class="st-sell-todo__pop">
            <div v-if="!sellTodoList.length" class="st-sell-todo__empty">暂无待办</div>
            <a v-for="t in sellTodoList" :key="t.type" class="st-sell-todo__item" :class="{ 'is-urgent': t.level === 'danger' }" @click="openSellTodo(t.target)">
              {{ sellerTodoText(t) }}
            </a>
            <a class="st-sell-todo__all" @click="openSellTodo('/sell')">查看全部</a>
          </div>
        </template>
      </a-trigger>
      <a-tooltip :content="isSeller ? '只计卖出类未读' : ''" :disabled="!isSeller" position="bottom">
        <a-badge :count="bellCount" :max-count="99" :dot-style="{ boxShadow: 'none' }">
          <a-button type="text" class="st-topbar__icon" :aria-label="bellLabel" @click="goMessages">
            <template #icon><IconNotification /></template>
          </a-button>
        </a-badge>
      </a-tooltip>
      <a-dropdown trigger="click" position="br" @select="onUserMenu">
        <div class="st-user">
          <a-avatar :size="mobile ? 29 : 35" :image-url="session.account?.avatar_url ?? undefined">{{ session.nickname.slice(0, 1) }}</a-avatar>
          <span class="st-user__name">{{ session.nickname }}</span>
          <span class="st-user__kyc" :class="{ 'is-none': kycNone }">{{ session.kycMark }}</span>
          <IconDown />
        </div>
        <template #content>
          <template v-if="mobile">
            <div class="st-user__pop-head">{{ session.nickname }} · {{ session.kycMark }}</div>
            <template v-if="showSwitch">
              <a-doption v-if="isSeller" value="ws-buyer">{{ switchToLabel('buyer') }}</a-doption>
              <a-doption v-else value="ws-seller">{{ switchToLabel('seller') }}</a-doption>
            </template>
          </template>
          <!-- 从没开通过卖出的买家：卖出入口放这里，进 /sell 开通引导 -->
          <a-doption v-if="!showSwitch" value="open-sell">开通卖家中心</a-doption>
          <a-doption value="account">账号</a-doption>
          <!-- 手机宽度顶栏不显示导航：帮助入口放头像菜单 -->
          <template v-if="mobile">
            <a-doption value="help-billing">计费细则</a-doption>
            <a-doption value="contact">联系平台</a-doption>
          </template>
          <a-doption v-if="isSeller" value="seller-profile">卖家资料</a-doption>
          <a-doption value="logout">退出登录</a-doption>
        </template>
      </a-dropdown>
    </div>
  </header>
</template>

<style scoped>
.st-sell-todo { display: inline-flex; align-items: center; gap: 6px; height: 28px; padding: 0 12px; border: 0; border-radius: 14px; background: rgba(255, 255, 255, .12); color: inherit; font-size: 13px; cursor: pointer; }
.st-sell-todo__n { min-width: 18px; height: 18px; padding: 0 5px; border-radius: 9px; background: var(--st-primary); color: #fff; font-size: 12px; line-height: 18px; text-align: center; }
.st-sell-todo__n.is-urgent { background: var(--st-danger, #f53f3f); }
.st-sell-todo__pop { width: min(340px, calc(100vw - 24px)); max-height: 70vh; overflow-y: auto; padding: 8px 0; background: var(--st-bg-card); border-radius: 8px; box-shadow: 0 4px 16px rgba(0, 0, 0, .12); }
.st-sell-todo__empty { padding: 16px; text-align: center; color: var(--st-text-3); font-size: 13px; }
.st-sell-todo__item { display: block; padding: 8px 16px; color: var(--st-text-1); font-size: 13px; cursor: pointer; }
.st-sell-todo__item:hover { background: var(--st-bg-page); }
.st-sell-todo__item.is-urgent { color: var(--st-danger, #f53f3f); }
.st-sell-todo__all { display: block; padding: 8px 16px 4px; border-top: 1px solid var(--st-table-line); font-size: 12px; color: var(--st-primary); cursor: pointer; }
.st-topbar__brand { display: flex; align-items: center; gap: 10px; }
.st-ws-tag.is-seller { border-color: var(--st-primary-fill); background: var(--st-primary-fill); }
.st-topbar__nav { display: flex; align-items: center; gap: 4px; min-width: 0; overflow-x: auto; scrollbar-width: none; }
.st-topbar__nav::-webkit-scrollbar { display: none; }
.st-topbar__nav a, .st-topbar__help {
  display: inline-flex;
  align-items: center;
  flex: none;
  padding: 0 12px;
  border: none;
  border-radius: 5px;
  background: transparent;
  color: var(--st-topbar-text-2);
  font-size: 14px;
  line-height: 32px;
  text-decoration: none;
  white-space: nowrap;
  cursor: pointer;
}
.st-topbar__nav :focus-visible { outline-offset: -2px; }
.st-topbar__nav a:hover, .st-topbar__help:hover { color: #fff; background: #ffffff14; }
.st-topbar__nav .active { background: var(--st-primary-light); color: var(--st-tag-blue); }
.st-topbar__help { gap: 4px; }
.st-topbar__help-icon { font-size: 12px; }
.st-topbar__text-btn.arco-btn { color: var(--st-topbar-text); }
.st-topbar__icon.arco-btn { color: var(--st-topbar-text-2); }

/* 工作台切换：分段控件，当前项高亮 */
.st-ws-switch { display: flex; height: 28px; padding: 2px; border-radius: 14px; background: rgba(255, 255, 255, .08); box-sizing: border-box; }
.st-ws-switch__item {
  border: 0;
  background: transparent;
  color: var(--st-topbar-text-2);
  font-size: 13px;
  padding: 0 12px;
  border-radius: 12px;
  cursor: pointer;
  white-space: nowrap;
  transition: background .15s, color .15s;
}
.st-ws-switch__item:hover { color: var(--st-topbar-text); }
.st-ws-switch__item.is-active { background: var(--st-primary-fill); color: #fff; cursor: default; }
.st-ws-switch__item:focus-visible { outline: 2px solid var(--st-primary-hover); outline-offset: 1px; }

.st-balance {
  display: flex;
  align-items: center;
  gap: 10px;
  height: 28px;
  padding: 0 12px;
  border-radius: 14px;
  background: rgba(255, 255, 255, .08);
  font-size: 13px;
  color: var(--st-topbar-text);
}
.st-balance.is-debt { background: var(--st-danger); }
.st-balance__recharge { color: #93c9ff; background: none; cursor: pointer; border: none; padding: 0; font: inherit; text-decoration: none; }
.st-balance__recharge:hover { text-decoration: underline; }
.st-balance.is-debt .st-balance__recharge { color: #fff; text-decoration: underline; }
.st-user__kyc { font-size: 12px; padding: 0 6px; border-radius: 4px; background: rgba(103, 169, 67, .25); color: #B7E19A; }
.st-user__kyc.is-none { background: rgba(255, 255, 255, .12); color: var(--st-topbar-text-2); }
/* 平板仍展示导航和工作台切换，避免卖家余额和待办挤掉左侧入口。 */
@media (max-width: 1199px) {
  .st-ws-tag, .st-user__name, .st-balance__detail { display: none; }
  .st-topbar__nav a, .st-topbar__help { padding: 0 7px; font-size: 13px; }
  .st-user__kyc { display: none; }
}
@media (min-width: 768px) and (max-width: 1019px) {
  .st-topbar { padding-inline: 14px; gap: 8px; }
  .st-topbar__brand :deep(.st-brand__name) { display: none; }
  .st-topbar__right { gap: 6px; }
  .st-topbar__nav { gap: 0; }
  .st-ws-switch__item, .st-sell-todo { padding-inline: 7px; }
  .st-balance { padding-inline: 8px; gap: 5px; }
}
@media (max-width: 767px) {
  .st-topbar__text-btn.arco-btn { padding: 0 8px; }
  .st-topbar__brand { flex-shrink: 0; }
  .st-topbar__nav { gap: 0; }
}

.st-topbar.is-mobile .st-balance { gap: 6px; padding: 0 10px; }
.st-topbar.is-mobile .st-sell-todo { padding: 0 8px; }
.st-topbar.is-mobile .st-user .arco-icon-down { display: none; }
@media (max-width: 380px) {
  .st-topbar.is-mobile .st-topbar__right { gap: 3px; }
  .st-topbar.is-mobile .st-balance, .st-topbar.is-mobile .st-sell-todo { gap: 4px; padding-inline: 6px; font-size: 12px; }
}
.st-topbar.is-mobile .st-topbar__right { min-width: 0; flex-shrink: 1; overflow-x: auto; scrollbar-width: none; padding-block: 8px; }
.st-topbar.is-mobile .st-topbar__left:has(.st-topbar__menu), .st-topbar.is-mobile .st-user { flex-shrink: 0; }
.st-user__pop-head { padding: 6px 12px; font-size: 12px; color: var(--st-text-3); border-bottom: 1px solid var(--st-table-line); max-width: 220px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.st-balance__refund { margin-left: 6px; font-size: 12px; color: var(--st-warning); }
</style>
