<script setup lang="ts">
// 按员工权限显示菜单和待办。标签页回到前台时补拉通知，避免后台轮询。
import { computed, onBeforeUnmount, onMounted, ref, watch, type Component } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  IconApps, IconArchive, IconBook, IconBug, IconCheckCircle, IconCloud, IconDashboard, IconDesktop, IconDown, IconDriveFile, IconEdit, IconFile, IconGift, IconIdcard, IconLink,
  IconLock, IconMenu, IconMessage, IconMenuFold, IconMenuUnfold, IconMindMapping, IconNotification, IconRobot, IconSafe, IconSchedule, IconSettings, IconStamp,
  IconStorage, IconSwap, IconTrophy, IconUser, IconUserAdd, IconUserGroup,
} from '@arco-design/web-vue/es/icon'
import BrandLogo from '@/components/BrandLogo.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { TODO_BREAKDOWN_LABEL, type AdminTodo } from '@/api/admin/overview'
import { listStaffNotices, readStaffNotices, NOTICE_KIND_LABEL, type StaffNotice } from '@/api/admin/workbench'
import { bellDanger, noticeDisplay } from '@/utils/staff-notice'
import { useAdminTodosStore } from '@/stores/admin-todos'
import { setAdminWriteHandler } from '@/api/http'
import { formatFromNow, formatTime } from '@/utils/format'
import ChangePasswordModal from './admin/ChangePasswordModal.vue'
import { ENV_LABEL, SOURCE_URL } from '@/config'
import SourceLink from '@/components/SourceLink.vue'
import { buildAdminMenu, MENU_ALIAS, MORE_GROUP } from './admin-menu'
import { useAdminSetupStore } from '@/stores/admin-setup'
import { staffTitle } from '@/utils/four-eyes'
import { pageRefreshKey } from '@/utils/page-refresh'
import { useIsMobile } from '@/composables/viewport'
import GlobalSearch from './admin/GlobalSearch.vue'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()

const store = useAdminTodosStore()
const setup = useAdminSetupStore()
const ICONS: Record<string, Component> = {
  IconApps, IconArchive, IconBook, IconBug, IconCheckCircle, IconCloud, IconDashboard, IconDesktop, IconDriveFile, IconEdit, IconFile, IconGift, IconIdcard, IconLink, IconLock,
  IconMessage, IconMindMapping, IconNotification, IconRobot, IconSafe, IconSchedule, IconSettings, IconStamp, IconStorage, IconSwap, IconTrophy, IconUser, IconUserAdd, IconUserGroup,
}
const allMenu = computed(() =>
  buildAdminMenu({ hasRole: (r) => admin.hasRole(r), countFor: (p) => store.countFor(p), setupPending: setup.showMenu, moduleOn: (m) => admin.modules[m] === true, singleAdmin: admin.singleAdmin }),
)
const menu = computed(() => allMenu.value.filter((g) => g.group !== MORE_GROUP))
const moreItems = computed(() => allMenu.value.find((g) => g.group === MORE_GROUP)?.items ?? [])
const activeMenu = computed(() => route.meta.menu ?? MENU_ALIAS[route.path] ?? route.path)
/** 点中、还在加载的菜单项：导航结束后清空，回到按路由计算的高亮 */
const pendingMenu = ref<string | null>(null)
const shownMenu = computed(() => pendingMenu.value ?? activeMenu.value)
/** 「更多」默认折叠；当前页在里面时展开 */
const openKeys = ref<string[]>([])
watch(
  () => activeMenu.value,
  (a) => {
    if (moreItems.value.some((m) => m.path === a) && !openKeys.value.includes('more')) openKeys.value = [...openKeys.value, 'more']
  },
  { immediate: true },
)
const userTitle = computed(() => staffTitle(admin.singleAdmin, admin.staff, admin.roleLabel))
const envLabel = computed(() => admin.staff?.env_label || ENV_LABEL)

const collapsed = ref(false)
let mq: MediaQueryList | null = null
const onMq = (e: MediaQueryListEvent | MediaQueryList) => (collapsed.value = e.matches)
onMounted(() => {
  mq = window.matchMedia('(max-width: 1199px)')
  onMq(mq)
  mq.addEventListener('change', onMq)
})
onBeforeUnmount(() => mq?.removeEventListener('change', onMq))

// 手机宽度：侧栏改抽屉（与用户控制台同一断点）
const isMobile = useIsMobile()
const drawerOpen = ref(false)
watch(() => route.fullPath, () => (drawerOpen.value = false))
watch(isMobile, (v) => !v && (drawerOpen.value = false))

// 待办：总数徽标 + 分组下拉。失败不提示，保留上一次的结果
const todos = computed(() => store.items)
const todoTotal = computed(() => store.total)
let timer: ReturnType<typeof setInterval> | null = null
let lastLoad = 0
/** force=false（切换路由、回到前台）时 10 秒内不重复拉 */
function loadTodos(force = false) {
  if (!admin.loggedIn) return
  const now = Date.now()
  if (!force && now - lastLoad < 10_000) return
  lastLoad = now
  void store.load()
  void loadNotices()
  if (admin.role === 'super') void setup.load()
}
watch(
  () => admin.loggedIn,
  (v) => {
    if (timer) clearInterval(timer)
    timer = null
    if (!v) {
      store.clear()
      setup.clear()
      notices.value = []
      unread.value = 0
      return
    }
    loadTodos(true)
    timer = setInterval(() => !document.hidden && loadTodos(true), 60_000) // 标签页在后台时不轮询
  },
  { immediate: true },
)
watch(() => route.path, () => loadTodos())
// 任何管理端写操作成功后防抖 1 秒刷新待办（顶栏徽标、侧栏角标、工作台共用 store）
setAdminWriteHandler(() => {
  if (admin.loggedIn) store.refreshSoon()
})
const onVisible = () => !document.hidden && loadTodos()
document.addEventListener('visibilitychange', onVisible)
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
  setAdminWriteHandler(null)
  document.removeEventListener('visibilitychange', onVisible)
})

const hasOverdue = computed(() => store.hasOverdue)

// 员工通知：铃铛未读数 + 最近 20 条
const notices = ref<StaffNotice[]>([])
const unread = ref(0)
const noticeOpen = ref(false)
// 管理端减负：类型标签与标题不重复、凭证包提醒标「提醒」（utils/staff-notice）；角标只在「核对不平」未读时用红色
const noticeRows = computed(() => notices.value.map((n) => ({ n, view: noticeDisplay(n, NOTICE_KIND_LABEL) })))
const bellRed = computed(() => bellDanger(notices.value))
async function loadNotices() {
  try {
    const r = await listStaffNotices({ page_size: 20 }, { silent: true, skipAuthRedirect: true })
    notices.value = r.items ?? []
    unread.value = r.unread ?? 0
  } catch {
    /* 下一轮再试 */
  }
}
async function openNotice(n: StaffNotice) {
  noticeOpen.value = false
  if (!n.read_at) {
    try {
      unread.value = (await readStaffNotices({ ids: [n.id] }, { silent: true })).unread
      n.read_at = new Date().toISOString()
    } catch {
      /* 忽略 */
    }
  }
  if (n.target) openTodo({ target: n.target } as AdminTodo)
}
async function readAll() {
  try {
    unread.value = (await readStaffNotices({ all: true }, { silent: true })).unread
    notices.value = notices.value.map((n) => ({ ...n, read_at: n.read_at ?? new Date().toISOString() }))
  } catch {
    /* 忽略 */
  }
}
const todoGroups = computed(() =>
  [
    { key: 'overdue', title: '已超期', items: todos.value.filter((t) => t.overdue) },
    { key: 'soon', title: '即将到期', items: todos.value.filter((t) => !t.overdue && t.due_soon) },
    { key: 'other', title: '其他', items: todos.value.filter((t) => !t.overdue && !t.due_soon) },
  ].filter((g) => g.items.length),
)
const todoOpen = ref(false)
function breakdownText(t: AdminTodo): string {
  const b = t.breakdown
  if (!b) return ''
  return Object.entries(b)
    .filter(([, n]) => n > 0)
    .map(([k, n]) => `${TODO_BREAKDOWN_LABEL[k] ?? k} ${n}`)
    .join(' · ')
}

/** 页面重新挂载用的键：顶栏待办点到当前页面（只是参数不同）时加一 */
const viewKey = ref(0)
function openTodo(t: Pick<AdminTodo, 'target'>) {
  todoOpen.value = false
  const target = router.resolve(t.target)
  if (target.path === route.path) {
    void router.replace(t.target).then(() => viewKey.value++)
  } else {
    void router.push(t.target)
  }
}

function go(path: string) {
  drawerOpen.value = false
  if (path === route.path) return
  pendingMenu.value = path
  // 菜单有角标时直达待办所在页签（原来总是打开默认页签，角标的待办可能在别的页签里，看着像「有数字但列表是空的」）
  const to = store.targetFor(path) ?? path
  void router.push(to).finally(() => pendingMenu.value === path && (pendingMenu.value = null)) // 连点两项时只由最后一次清空
}
const pwdVisible = ref(false)
// 仍是系统签发的初始密码时强制弹出改密（后端此时除 /auth/me、改密外一律 403 password_change_required）
const mustChangePwd = computed(() => !!admin.staff?.must_change_password)
watch(mustChangePwd, (v) => { if (v) pwdVisible.value = true }, { immediate: true })
async function onUserMenu(key: string | number | Record<string, unknown> | undefined) {
  if (key === 'password') pwdVisible.value = true
  if (key === 'logout') {
    await admin.logout()
    router.push('/admin/login')
  }
}
</script>

<template>
  <div class="st-console st-admin" :class="{ 'is-collapsed': collapsed && !isMobile, 'is-mobile': isMobile }">
    <header class="st-topbar">
      <div class="st-topbar__left">
        <button v-if="isMobile && admin.loggedIn" type="button" class="st-topbar__menu" aria-label="打开菜单" @click="drawerOpen = true"><IconMenu /></button>
        <BrandLogo admin to="/admin/workbench" />
        <GlobalSearch v-if="admin.loggedIn" :compact="isMobile" class="st-topbar__search" />
      </div>
      <div class="st-topbar__right">
        <a-trigger v-if="admin.loggedIn" v-model:popup-visible="todoOpen" trigger="click" position="br" :popup-translate="[0, 8]">
          <button type="button" class="st-todo-btn" :class="{ 'is-overdue': hasOverdue }" aria-label="待办">
            待办
            <span v-if="todoTotal" class="st-todo-badge" :class="{ 'is-overdue': hasOverdue }">{{ todoTotal > 999 ? '999+' : todoTotal }}</span>
          </button>
          <template #content>
            <div class="st-todo-pop">
              <div v-if="!todos.length" class="st-todo-empty">没有待办</div>
              <div v-for="g in todoGroups" :key="g.key" class="st-todo-group">
                <div class="st-todo-group__title" :class="`is-${g.key}`">{{ g.title }} {{ g.items.length }}</div>
                <a v-for="t in g.items" :key="t.type" class="st-todo-item" @click="openTodo(t)">
                  <span class="st-todo-item__label">{{ t.label }}</span>
                  <span class="st-todo-item__count">{{ t.count }}</span>
                  <span v-if="breakdownText(t) || t.due_at" class="st-todo-item__sub">
                    {{ breakdownText(t) }}<template v-if="breakdownText(t) && t.due_at"> · </template>
                    <template v-if="t.due_at">{{ t.overdue ? '最早一单已于' : '最早一单将于' }} {{ formatTime(t.due_at) }} 到期</template>
                  </span>
                </a>
              </div>
            </div>
          </template>
        </a-trigger>
        <a-trigger v-if="admin.loggedIn" v-model:popup-visible="noticeOpen" trigger="click" position="br" :popup-translate="[0, 8]">
          <button type="button" class="st-todo-btn st-bell" aria-label="通知">
            <icon-notification />
            <span v-if="unread" class="st-todo-badge" :class="{ 'is-overdue': bellRed }">{{ unread > 99 ? '99+' : unread }}</span>
          </button>
          <template #content>
            <div class="st-todo-pop">
              <div class="st-note-head">
                <span>通知</span>
                <a-link v-if="unread" size="mini" @click="readAll">全部标为已读</a-link>
              </div>
              <div v-if="!notices.length" class="st-todo-empty">没有通知</div>
              <a v-for="{ n, view } in noticeRows" :key="n.id" class="st-todo-item" :class="{ 'is-read': !!n.read_at }" @click="openNotice(n)">
                <span class="st-todo-item__label"><span class="st-note-kind" :class="`is-${view.tone}`">{{ view.label }}</span>{{ view.title }}</span>
                <span class="st-todo-item__sub">{{ n.body }}<template v-if="n.body"> · </template>{{ formatFromNow(n.created_at) }}</span>
              </a>
            </div>
          </template>
        </a-trigger>
        <span v-if="!isMobile" class="st-env">{{ envLabel }}</span>
        <a-dropdown trigger="click" position="br" @select="onUserMenu">
          <div class="st-user">
            <a-avatar :size="isMobile ? 29 : 35">{{ (admin.staff?.display_name || '管').slice(0, 1) }}</a-avatar>
            <span v-if="!isMobile" class="st-user__name">{{ userTitle }}</span>
            <IconDown v-if="!isMobile" />
          </div>
          <template #content>
            <a-doption v-if="isMobile" disabled class="st-user__menu-name">{{ userTitle }} · {{ envLabel }}</a-doption>
            <a-doption value="password">修改密码</a-doption>
            <a-doption value="logout">退出</a-doption>
          </template>
        </a-dropdown>
      </div>
    </header>

    <aside v-if="!isMobile" class="st-sider">
      <a-menu v-model:open-keys="openKeys" class="st-menu" :selected-keys="[shownMenu]" :collapsed="collapsed" :collapsed-width="64" @menu-item-click="go">
        <a-menu-item-group v-for="g in menu" :key="g.group" :title="g.group">
          <a-menu-item v-for="item in g.items" :key="item.path">
            <template #icon><component :is="ICONS[item.icon]" /></template>
            <span class="st-menu__title">{{ item.title }}</span>
            <span v-if="store.countFor(item.path)" class="st-menu__count" :class="{ 'is-overdue': store.overdueFor(item.path) }">{{ store.countFor(item.path) > 99 ? '99+' : store.countFor(item.path) }}</span>
          </a-menu-item>
        </a-menu-item-group>
        <a-sub-menu v-if="moreItems.length" key="more" title="更多">
          <template #icon><icon-more /></template>
          <a-menu-item v-for="item in moreItems" :key="item.path">
            <template #icon><component :is="ICONS[item.icon]" /></template>
            <span class="st-menu__title">{{ item.title }}</span>
          </a-menu-item>
        </a-sub-menu>
      </a-menu>
      <button type="button" class="st-sider__toggle" :aria-label="collapsed ? '展开侧栏' : '收起侧栏'" @click="collapsed = !collapsed">
        <IconMenuUnfold v-if="collapsed" /><IconMenuFold v-else />
      </button>
    </aside>
    <a-drawer
      v-if="isMobile"
      v-model:visible="drawerOpen"
      placement="left"
      :width="240"
      :header="false"
      :footer="false"
      unmount-on-close
      class="st-sider-drawer"
    >
      <a-menu v-model:open-keys="openKeys" class="st-menu st-menu--drawer" :selected-keys="[shownMenu]" :collapsed="false" @menu-item-click="go">
        <a-menu-item-group v-for="g in menu" :key="g.group" :title="g.group">
          <a-menu-item v-for="item in g.items" :key="item.path">
            <template #icon><component :is="ICONS[item.icon]" /></template>
            <span class="st-menu__title">{{ item.title }}</span>
            <span v-if="store.countFor(item.path)" class="st-menu__count" :class="{ 'is-overdue': store.overdueFor(item.path) }">{{ store.countFor(item.path) > 99 ? '99+' : store.countFor(item.path) }}</span>
          </a-menu-item>
        </a-menu-item-group>
        <a-sub-menu v-if="moreItems.length" key="more" title="更多">
          <template #icon><icon-more /></template>
          <a-menu-item v-for="item in moreItems" :key="item.path">
            <template #icon><component :is="ICONS[item.icon]" /></template>
            <span class="st-menu__title">{{ item.title }}</span>
          </a-menu-item>
        </a-sub-menu>
      </a-menu>
    </a-drawer>

    <ChangePasswordModal v-model:visible="pwdVisible" :forced="mustChangePwd" />

    <main class="st-content">
      <div class="st-content__inner">
        <router-view v-slot="{ Component }">
          <component :is="Component" :key="`${route.path}#${viewKey}#${pageRefreshKey}`" />
        </router-view>
      </div>
      <footer v-if="SOURCE_URL" class="st-source-foot"><SourceLink /></footer>
    </main>
  </div>
</template>

<style scoped>
.st-todo-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 28px;
  padding: 0 12px;
  border: 0;
  border-radius: 14px;
  background: rgba(255, 255, 255, .08);
  color: var(--st-topbar-text);
  font-size: 13px;
  cursor: pointer;
}
.st-todo-btn:hover { color: var(--st-primary-hover); }
.st-todo-badge {
  min-width: 18px;
  height: 18px;
  padding: 0 5px;
  border-radius: 9px;
  background: var(--st-primary);
  color: #fff;
  font-size: 12px;
  line-height: 18px;
  text-align: center;
}
.st-todo-badge.is-overdue { background: var(--st-danger, #f53f3f); }
.st-todo-pop {
  width: 340px;
  max-height: 70vh;
  overflow-y: auto;
  padding: 8px 0;
  background: var(--st-bg-card);
  border-radius: 8px;
  box-shadow: 0 4px 16px rgba(0, 0, 0, .12);
}
.st-todo-empty { padding: 16px; text-align: center; color: var(--st-text-3); font-size: 13px; }
.st-todo-group + .st-todo-group { border-top: 1px solid var(--st-table-line); margin-top: 4px; padding-top: 4px; }
.st-todo-group__title { padding: 4px 16px; font-size: 12px; color: var(--st-text-3); }
.st-todo-group__title.is-overdue { color: var(--st-danger, #f53f3f); }
.st-todo-group__title.is-soon { color: var(--st-warning, #ff7d00); }
.st-todo-item { display: flex; flex-wrap: wrap; align-items: center; padding: 6px 16px; cursor: pointer; color: var(--st-text-1); font-size: 13px; }
.st-todo-item:hover { background: var(--st-bg-page); }
.st-todo-item__label { flex: 1; }
.st-todo-item__count { font-weight: 600; }
.st-todo-item__sub { flex-basis: 100%; font-size: 12px; color: var(--st-text-3); }
.st-bell { padding: 0 10px; font-size: 15px; }
.st-note-head { display: flex; justify-content: space-between; align-items: center; padding: 4px 16px 8px; font-size: 13px; font-weight: 600; color: var(--st-text-1); }
.st-note-kind { display: inline-block; margin-right: 6px; padding: 0 4px; border-radius: 3px; font-size: 11px; background: var(--st-bg-page); color: var(--st-text-3); }
.st-note-kind.is-overdue, .st-note-kind.is-mismatch, .st-note-kind.is-ops_alert { color: var(--st-danger, #f53f3f); }
.st-todo-item.is-read { color: var(--st-text-3); }
.st-menu__title { flex: 1; }
.st-menu__count { float: right; min-width: 18px; padding: 0 5px; border-radius: 9px; background: var(--st-bg-page); color: var(--st-text-2); font-size: 12px; line-height: 18px; text-align: center; }
.st-menu__count.is-overdue { background: var(--st-danger, #f53f3f); color: #fff; }
.is-collapsed .st-menu__count { display: none; }
/* 窄屏：顶栏的「管理端」标签与「待办」不折行 */
.st-todo-btn { white-space: nowrap; flex: none; }
.st-admin.is-mobile :deep(.st-brand__admin) { white-space: nowrap; flex: none; }
</style>
