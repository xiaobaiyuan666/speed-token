<script setup lang="ts">
// 买家与卖家共用布局。当前路由决定工作台，共用页沿用上次选择。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconMenuFold, IconMenuUnfold } from '@arco-design/web-vue/es/icon'
import { useSessionStore } from '@/stores/session'
import { showWorkbenchSwitch, useWorkbenchStore, WORKSPACE_HOME, WORKSPACE_LABEL, type Workspace } from '@/stores/workbench'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { useIsMobile } from '@/composables/viewport'
import { useTableCards } from '@/composables/table-cards'
import { DOCS_URL, SOURCE_URL } from '@/config'
import SourceLink from '@/components/SourceLink.vue'
import Money from '@/components/Money.vue'
import SiteBeian from '@/components/SiteBeian.vue'
import ContactPlatformModal from '@/components/ContactPlatformModal.vue'
import { openContact } from '@/composables/contact'
import ConsoleTopbar from './ConsoleTopbar.vue'
import { BUYER_MENU, SELLER_MENU, isGroup, type MenuItem } from './menus'
import { sellerMenuOf } from './sections'
import SectionTabs from './SectionTabs.vue'
import { pageRefreshKey } from '@/utils/page-refresh'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const workbench = useWorkbenchStore()

const guestMode = computed(() => !session.loggedIn)
/** 公开页（游客可进的页）：登录后也在底部显示备案号 */
const publicPage = computed(() => route.meta.access === 'guest')
const workspace = computed<Workspace>(() => route.meta.workspace ?? workbench.current)
const isSeller = computed(() => workspace.value === 'seller')
/** 侧栏工作台名与顶栏切换同一条件 */
const showWsName = computed(() => isSeller.value || showWorkbenchSwitch(session.account, route.path))
/** 游客页脚「成为卖家」：卖家中心要登录，先进验证码登录，登录后回 /sell（与模型列表「我要卖」同一去向，stores/workbench sellEntry） */
const becomeSellerLink = { path: '/login', query: { mode: 'code', redirect: WORKSPACE_HOME.seller } }
const sellerTodos = useSellerTodosStore()
const isSupplier = computed(() => !!sellerTodos.data?.is_supplier)
/** 卖家中心：按是否平台供应商筛菜单项；空分组不显示 */
const menu = computed(() => {
  if (!isSeller.value) return BUYER_MENU
  const keep = (m: MenuItem) =>
    (!m.supplier || (m.supplier === 'only' ? isSupplier.value : !isSupplier.value)) &&
    // 认定程序：只在有过记录时显示（停在该页时也显示，免得高亮落空）
    (m.onlyWith !== 'cases' || sellerTodos.hasCases || route.path === m.path)
  return SELLER_MENU.map((e) => (isGroup(e) ? { ...e, items: e.items.filter(keep) } : e)).filter((e) => !isGroup(e) || e.items.length)
})
const badgeOf = (m: MenuItem) => {
  const disputes = sellerTodos.data?.disputes_to_reply ?? 0
  if (m.badge === 'disputes') return disputes
  if (m.badge === 'cases') return sellerTodos.casesToAppeal()
  if (m.badge === 'all-disputes') return disputes + sellerTodos.casesToAppeal()
  return 0
}
/** 横幅（卖出冻结的沿用下面的 showFrozenBanner） */
const banners = computed(() => (isSeller.value && session.loggedIn ? (sellerTodos.data?.banners ?? []).filter((b) => b.type !== 'sell_frozen') : []))
function loadSellerTodos(force = false) {
  if (isSeller.value && session.loggedIn && (session.sellAccess || session.sellFrozen)) void sellerTodos.load(force)
}
const activeMenu = computed(() => (isSeller.value ? sellerMenuOf(route.path, route.meta.menu, route.query) : route.meta.menu ?? route.path))
/** 点中、还在加载的菜单项：导航结束后清空，回到按路由计算的高亮 */
const pendingMenu = ref<string | null>(null)
const shownMenu = computed(() => pendingMenu.value ?? activeMenu.value)
/** 平台托管账号：只能由超管从管理端进入，常驻提示当前身份 */
const managedSession = computed(() => session.loggedIn && !!session.account?.managed_by_platform)
/** 卖家中心未开通卖出：sellGated 的菜单项置灰 */
const itemDisabled = (item: MenuItem) => !!item.sellGated && !session.sellAccess
const showFrozenBanner = computed(() => isSeller.value && session.loggedIn && session.sellFrozen)

// 侧栏收起：窗口 < 1200px 自动收起（04 0.6），也可手动切换
const collapsed = ref(false)
let mq: MediaQueryList | null = null
const onMq = (e: MediaQueryListEvent | MediaQueryList) => (collapsed.value = e.matches)
onMounted(() => {
  mq = window.matchMedia('(max-width: 1199px)')
  onMq(mq)
  mq.addEventListener('change', onMq)
})
onBeforeUnmount(() => mq?.removeEventListener('change', onMq))

// 消息铃铛未读数（session.unread / session.sellUnread）：登录时随 /api/console/me 与消息列表拿到；之后每 60 秒、切换页面时静默刷新。
// 余额胶囊（session.balance）：切换页面时静默刷新，余额变化（充值、调用扣费）不用整页刷新。
let unreadTimer: ReturnType<typeof setInterval> | null = null
let lastRefresh = 0
function refreshTopbar(force = false) {
  if (!session.loggedIn) return
  const now = Date.now()
  if (!force && now - lastRefresh < 10_000) return // 快速切页时不重复请求
  lastRefresh = now
  session.refreshUnread()
  session.refreshWallet()
}
watch(
  () => session.loggedIn,
  (v) => {
    if (unreadTimer) clearInterval(unreadTimer)
    unreadTimer = v
      ? setInterval(() => {
          if (document.hidden) return // 标签页在后台时不轮询
          session.refreshUnread()
          loadSellerTodos(true)
        }, 60_000)
      : null
    if (!v) sellerTodos.clear()
  },
  { immediate: true },
)
watch(() => route.path, () => {
  refreshTopbar()
  loadSellerTodos()
})
// 进卖家中心时刷新一次账号（开通、冻结状态可能在别处变了），菜单置灰与守卫用最新的 can_sell
watch(isSeller, (v) => v && session.refreshAccount())
watch(
  () => [isSeller.value, session.sellAccess, session.sellFrozen] as const,
  () => loadSellerTodos(true),
  { immediate: true },
)
onBeforeUnmount(() => unreadTimer && clearInterval(unreadTimer))

function go(path: string) {
  drawerOpen.value = false
  if (path === '/hall') {
    // 侧栏「模型」与顶栏「模型」一样固定进简洁视图；市场视图走顶栏「市场」
    if (route.path !== '/hall' || route.query.view !== 'simple') nav(path, { path: '/hall', query: { view: 'simple' } })
    return
  }
  if (path !== route.path) nav(path, path)
}
/** 托管会话「返回管理端」：管理端会话独立（另一套 Cookie），直接回托管账号页 */
function backToAdmin() {
  void router.push('/admin/managed-accounts')
}
function nav(key: string, to: Parameters<typeof router.push>[0]) {
  pendingMenu.value = key
  void router.push(to).finally(() => pendingMenu.value === key && (pendingMenu.value = null)) // 连点两项时只由最后一次清空
}

// 手机宽度：侧栏改抽屉
const isMobile = useIsMobile()
const drawerOpen = ref(false)
watch(() => route.fullPath, () => (drawerOpen.value = false))
watch(isMobile, (v) => !v && (drawerOpen.value = false))
// 内容区表格在手机宽度改卡片（每格带列标题），弹窗、抽屉里的表格仍左右滑动
const contentEl = ref<HTMLElement | null>(null)
const stopCards = useTableCards(contentEl, isMobile)
onBeforeUnmount(stopCards)
const desktopHint = computed(() => (isMobile.value && !guestMode.value ? route.meta.desktopHint ?? '' : ''))
</script>

<template>
  <div class="st-console" :class="{ 'is-guest': guestMode, 'is-collapsed': collapsed && !isMobile, 'is-seller': isSeller, 'is-mobile': isMobile }">
    <ConsoleTopbar :workspace="workspace" :guest="guestMode" :mobile="isMobile" @open-menu="drawerOpen = true" />

    <aside v-if="!guestMode && !isMobile" class="st-sider" :aria-label="`${WORKSPACE_LABEL[workspace]}菜单`">
      <div v-if="showWsName" class="st-sider__ws" :class="{ 'is-seller': isSeller }">
        <span class="st-sider__ws-dot" />
        <span class="st-sider__ws-name">{{ WORKSPACE_LABEL[workspace] }}</span>
      </div>
      <a-menu class="st-menu" :selected-keys="[shownMenu]" :collapsed="collapsed" :collapsed-width="64" @menu-item-click="go">
        <template v-for="entry in menu" :key="isGroup(entry) ? entry.group : entry.path">
          <a-menu-item-group v-if="isGroup(entry)" :title="entry.group">
            <a-menu-item v-for="item in entry.items" :key="item.path" :disabled="itemDisabled(item)">
              <template #icon><component :is="item.icon" /></template>
              <a-tooltip v-if="itemDisabled(item)" content="开通卖出后可用" position="right"><span>{{ item.title }}</span></a-tooltip>
              <template v-else>
                {{ item.title }}<span v-if="badgeOf(item)" class="st-menu__badge">{{ badgeOf(item) }}</span>
              </template>
            </a-menu-item>
          </a-menu-item-group>
          <a-menu-item v-else :key="entry.path" :disabled="itemDisabled(entry)">
            <template #icon><component :is="entry.icon" /></template>
            <a-tooltip v-if="itemDisabled(entry)" content="开通卖出后可用" position="right"><span>{{ entry.title }}</span></a-tooltip>
            <template v-else>{{ entry.title }}<span v-if="badgeOf(entry)" class="st-menu__badge">{{ badgeOf(entry) }}</span></template>
          </a-menu-item>
        </template>
      </a-menu>
      <button type="button" class="st-sider__toggle" :aria-label="collapsed ? '展开侧栏' : '收起侧栏'" @click="collapsed = !collapsed">
        <IconMenuUnfold v-if="collapsed" /><IconMenuFold v-else />
      </button>
    </aside>
    <a-drawer
      v-if="!guestMode && isMobile"
      v-model:visible="drawerOpen"
      placement="left"
      :width="240"
      :header="false"
      :footer="false"
      unmount-on-close
      class="st-sider-drawer"
    >
      <div v-if="showWsName" class="st-sider__ws" :class="{ 'is-seller': isSeller }">
        <span class="st-sider__ws-dot" />
        <span class="st-sider__ws-name">{{ WORKSPACE_LABEL[workspace] }}</span>
      </div>
      <a-menu class="st-menu st-menu--drawer" :selected-keys="[shownMenu]" :collapsed="false" :collapsed-width="64" @menu-item-click="go">
        <template v-for="entry in menu" :key="isGroup(entry) ? entry.group : entry.path">
          <a-menu-item-group v-if="isGroup(entry)" :title="entry.group">
            <a-menu-item v-for="item in entry.items" :key="item.path" :disabled="itemDisabled(item)">
              <template #icon><component :is="item.icon" /></template>
              <a-tooltip v-if="itemDisabled(item)" content="开通卖出后可用" position="right"><span>{{ item.title }}</span></a-tooltip>
              <template v-else>
                {{ item.title }}<span v-if="badgeOf(item)" class="st-menu__badge">{{ badgeOf(item) }}</span>
              </template>
            </a-menu-item>
          </a-menu-item-group>
          <a-menu-item v-else :key="entry.path" :disabled="itemDisabled(entry)">
            <template #icon><component :is="entry.icon" /></template>
            <a-tooltip v-if="itemDisabled(entry)" content="开通卖出后可用" position="right"><span>{{ entry.title }}</span></a-tooltip>
            <template v-else>{{ entry.title }}<span v-if="badgeOf(entry)" class="st-menu__badge">{{ badgeOf(entry) }}</span></template>
          </a-menu-item>
        </template>
      </a-menu>
      <nav class="st-drawer-links">
        <router-link to="/pricing">实时价格</router-link>
        <router-link :to="{ path: '/hall', query: { view: 'market' } }">市场</router-link>
        <a :href="DOCS_URL" target="_blank" rel="noopener">文档</a>
        <router-link to="/help/billing">计费细则</router-link>
      </nav>
    </a-drawer>

    <main ref="contentEl" class="st-content" :class="{ 'st-m-cards': isMobile }">
      <div class="st-content__inner">
        <a-alert v-if="managedSession" type="warning" class="st-frozen-banner st-managed-banner">
          当前以 SpeedToken 自营身份操作
          <template #action>
            <a-button size="mini" @click="backToAdmin">返回管理端</a-button>
          </template>
        </a-alert>
        <a-alert v-if="desktopHint" type="info" class="st-frozen-banner st-desktop-hint">{{ desktopHint }}</a-alert>
        <a-alert
          v-if="showFrozenBanner"
          type="error"
          class="st-frozen-banner"
          :title="session.account?.sell_frozen_reason ? `卖出能力已冻结：${session.account.sell_frozen_reason}` : '卖出能力已冻结'"
        >
          卖家中心各页可以查看，暂不能上架、改价、结算或转入余额；调用模型不受影响。有疑问可以直接联系平台。
          <template #action>
            <a-button size="mini" @click="openContact({ topic: 'sell_frozen' })">联系平台</a-button>
          </template>
        </a-alert>
        <a-alert
          v-for="b in banners"
          :key="b.type"
          type="error"
          class="st-frozen-banner st-urgent-banner"
        >
          <template v-if="b.type === 'paused_by_system'">有 {{ b.count }} 个挂牌被系统暂停，买家调用不到；看每个挂牌的「怎么办」处理。</template>
          <template v-else-if="b.type === 'arrears'">有欠款 <Money :value="b.amount_micros ?? 0" />，每天自动从待结算收入抵扣；抵完前不能申请结算。</template>
          <template v-else-if="b.type === 'po_overdue'">有逾期的平台采购追偿款 <Money :value="b.amount_micros ?? 0" /><template v-if="b.due_at">（截止 {{ b.due_at.slice(5, 10) }}）</template>，开放市场收入相应暂挂；请尽快付款。</template>
          <template #action>
            <a-button size="mini" type="primary" status="danger" @click="router.push(b.target)">{{ b.type === 'paused_by_system' ? '去处理' : '查看明细' }}</a-button>
          </template>
        </a-alert>
        <SectionTabs v-if="isSeller && !guestMode" />
        <router-view v-slot="{ Component }">
          <component :is="Component" :key="pageRefreshKey" />
        </router-view>
      </div>
      <footer v-if="guestMode" class="st-guest-foot">
        © {{ new Date().getFullYear() }} SpeedToken · 价格单位 ¥ / 百万 tokens · <router-link to="/help/billing" class="st-guest-foot__link">计费细则</router-link>
        · <a :href="DOCS_URL" class="st-guest-foot__link">开发者文档</a>
        · <router-link :to="becomeSellerLink" class="st-guest-foot__link">成为卖家</router-link>
        <SiteBeian /><SourceLink />
      </footer>
      <!-- 已登录时公开页（模型、模型详情、文档、状态、帮助等 access=guest 的页）也在底部显示备案号 -->
      <footer v-else-if="publicPage" class="st-guest-foot st-beian-foot">
        © {{ new Date().getFullYear() }} SpeedToken<SiteBeian /><SourceLink />
      </footer>
      <footer v-else-if="SOURCE_URL" class="st-source-foot"><SourceLink /></footer>
    </main>
    <ContactPlatformModal v-if="!guestMode" />
  </div>
</template>

<style scoped>
.is-guest .st-content { margin-left: 0; display: flex; flex-direction: column; }
.is-guest .st-content__inner { width: 100%; max-width: 1280px; margin: 0 auto; box-sizing: border-box; flex: 1; }
.st-guest-foot__link { color: var(--st-text-2); margin-left: 4px; }
.st-guest-foot { min-height: 60px; display: flex; flex-wrap: wrap; align-items: center; justify-content: center; font-size: 12px; color: var(--st-text-3); padding: 0 12px; box-sizing: border-box; }
.st-guest-foot.st-beian-foot { min-height: 44px; }
.st-sider__ws {
  height: 40px;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 24px;
  font-size: 12px;
  color: var(--st-text-3);
  border-bottom: 1px solid var(--st-table-line);
  white-space: nowrap;
  overflow: hidden;
}
.st-sider__ws-dot { width: 6px; height: 6px; border-radius: 50%; flex: none; background: var(--st-text-4); }
.st-sider__ws.is-seller { color: var(--st-primary-active); }
.st-sider__ws.is-seller .st-sider__ws-dot { background: var(--st-primary-fill); }
.is-collapsed .st-sider__ws { justify-content: center; padding: 0; }
.is-collapsed .st-sider__ws-name { display: none; }
.st-frozen-banner { margin-top: 16px; }
.st-urgent-banner + .st-urgent-banner { margin-top: 8px; }
.st-managed-banner { font-weight: 600; }
.st-drawer-links { display: flex; flex-direction: column; padding: 8px 16px 16px; border-top: 1px solid var(--st-table-line); }
.st-drawer-links a { line-height: 40px; color: var(--st-text-2); text-decoration: none; font-size: 14px; padding-left: 8px; }
.st-menu__badge { margin-left: 6px; min-width: 16px; padding: 0 5px; border-radius: 8px; background: var(--st-danger, #f53f3f); color: #fff; font-size: 11px; line-height: 16px; display: inline-block; text-align: center; }
</style>
