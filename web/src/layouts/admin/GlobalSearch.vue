<script setup lang="ts">
/**
 * 顶栏全局搜索：输入手机号、用户 ID、订单号、挂牌短码、各类单号、请求 ID，
 * 列出匹配结果（GET /api/admin/search，按角色过滤，最多 20 条），点一条（或回车）直达对应页面并打开详情抽屉（?id=）。
 * 快捷键：「/」或 Ctrl / ⌘ + K 聚焦；↑ ↓ 选择，回车打开，Esc 关闭。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconSearch } from '@arco-design/web-vue/es/icon'
import { searchAdmin, type SearchHit } from '@/api/admin/search'
import { isSearchShortcut, searchable, searchTarget, settingHits, SEARCH_HINT, SEARCH_TYPE_LABEL } from '@/utils/admin-search'
import { errMsg } from '@/views/admin/admin2/helpers'
import { getSettings, type SystemSetting } from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import { OWN_PAGE_GROUPS, OWN_PAGE_KEYS } from '@/utils/settings-nav'

const props = defineProps<{ compact?: boolean }>()
const emit = defineEmits<{ navigate: [] }>()
const router = useRouter()
const route = useRoute()

const q = ref('')
const open = ref(false)
const loading = ref(false)
const error = ref('')
const items = ref<SearchHit[]>([])
const active = ref(0)
const inputRef = ref<{ focus: () => void; blur: () => void } | null>(null)
let timer: ReturnType<typeof setTimeout> | null = null
let seq = 0

/* 超管搜索时一并匹配业务规则项（首次搜索时取一次设置列表，失败则不显示这一类） */
const session = useAdminSessionStore()
let settingsCache: Promise<SystemSetting[]> | null = null
function loadSettings(): Promise<SystemSetting[]> {
  if (session.role !== 'super') return Promise.resolve([])
  settingsCache ??= getSettings({ silent: true })
    .then((r) => (r.items ?? []).filter((x) => !OWN_PAGE_GROUPS.has(x.group) && !OWN_PAGE_KEYS.has(x.key)))
    .catch(() => {
      settingsCache = null
      return []
    })
  return settingsCache
}

async function run(text: string) {
  const my = ++seq
  if (!searchable(text)) {
    items.value = []
    loading.value = false
    error.value = ''
    return
  }
  loading.value = true
  error.value = ''
  const settingsP = loadSettings().then((list) => settingHits(list, text))
  try {
    const r = await searchAdmin(text.trim(), { silent: true })
    const sets = await settingsP
    if (my !== seq) return
    items.value = [...(r.items ?? []), ...sets]
    active.value = 0
  } catch (e) {
    const sets = await settingsP
    if (my !== seq) return
    items.value = sets
    active.value = 0
    error.value = sets.length ? '' : errMsg(e)
  } finally {
    if (my === seq) loading.value = false
  }
}

watch(q, (v) => {
  if (timer) clearTimeout(timer)
  open.value = true
  timer = setTimeout(() => void run(v), 250)
})

function go(h: SearchHit | undefined) {
  if (!h) return
  const to = searchTarget(h)
  open.value = false
  q.value = ''
  items.value = []
  inputRef.value?.blur()
  emit('navigate')
  if (router.resolve(to).fullPath !== route.fullPath) void router.push(to)
}

function onKey(e: KeyboardEvent) {
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    if (items.value.length) active.value = (active.value + 1) % items.value.length
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    if (items.value.length) active.value = (active.value - 1 + items.value.length) % items.value.length
  } else if (e.key === 'Enter') {
    e.preventDefault()
    if (timer) {
      // 还没等到防抖：立即查，查到一条直接打开
      clearTimeout(timer)
      timer = null
      void run(q.value).then(() => items.value.length && go(items.value[active.value]))
      return
    }
    go(items.value[active.value])
  } else if (e.key === 'Escape') {
    open.value = false
    inputRef.value?.blur()
  }
}

function onGlobalKey(e: KeyboardEvent) {
  if (!isSearchShortcut(e)) return
  e.preventDefault()
  inputRef.value?.focus()
  open.value = true
}
onMounted(() => window.addEventListener('keydown', onGlobalKey))
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onGlobalKey)
  if (timer) clearTimeout(timer)
})

const showPanel = computed(() => open.value && q.value.trim() !== '')
const isMac = typeof navigator !== 'undefined' && /Mac/i.test(navigator.platform)
const placeholder = computed(() => (props.compact ? '搜索' : `搜索手机号、ID、单号（/ 或 ${isMac ? '⌘' : 'Ctrl'} K）`))
</script>

<template>
  <a-trigger :popup-visible="showPanel" trigger="focus" position="bl" :popup-translate="[0, 6]" :unmount-on-close="false" @popup-visible-change="(v: boolean) => (open = v)">
    <div class="gs" :class="{ 'is-compact': compact }">
      <a-input
        ref="inputRef"
        v-model="q"
        size="small"
        allow-clear
        class="gs__input"
        :placeholder="placeholder"
        aria-label="全局搜索"
        @focus="open = true"
        @keydown="onKey"
      >
        <template #prefix><IconSearch /></template>
      </a-input>
    </div>
    <template #content>
      <div class="gs-pop" @mousedown.prevent>
        <div v-if="loading" class="gs-pop__tip"><a-spin :size="14" /> 搜索中…</div>
        <div v-else-if="error" class="gs-pop__tip gs-pop__tip--err">{{ error }}<a-link size="mini" @click="run(q)">重试</a-link></div>
        <div v-else-if="!searchable(q)" class="gs-pop__tip">{{ SEARCH_HINT }}</div>
        <div v-else-if="!items.length" class="gs-pop__tip">没有找到匹配的记录。{{ SEARCH_HINT }}</div>
        <a
          v-for="(h, i) in items"
          v-else
          :key="`${h.type}:${h.id}`"
          class="gs-item"
          :class="{ 'is-active': i === active }"
          @mouseenter="active = i"
          @click="go(h)"
        >
          <span class="gs-item__type">{{ SEARCH_TYPE_LABEL[h.type] ?? h.type }}</span>
          <span class="gs-item__title">{{ h.title }}</span>
          <span v-if="h.sub" class="gs-item__sub st-num">{{ h.sub }}</span>
        </a>
      </div>
    </template>
  </a-trigger>
</template>

<style scoped>
.gs { width: 300px; min-width: 0; }
@media (max-width: 1000px) { .gs { width: 170px; } }
.gs.is-compact { width: 132px; }
.gs .gs__input.arco-input-wrapper { height: 32px; background: #ffffff1a; border-color: #ffffff26; }
.gs .gs__input.arco-input-wrapper:focus-within { border-color: var(--st-primary-hover); }
.gs__input :deep(input) { color: var(--st-topbar-text); }
.gs__input :deep(input::placeholder) { color: var(--st-topbar-text-2); }
.gs__input :deep(.arco-input-prefix) { color: var(--st-topbar-text-2); }
.gs-pop {
  width: min(420px, calc(100vw - 32px));
  max-height: 60vh;
  overflow-y: auto;
  padding: 6px 0;
  background: var(--st-bg-card);
  border-radius: 8px;
  box-shadow: 0 4px 16px rgba(0, 0, 0, .12);
}
.gs-pop__tip { display: flex; align-items: center; gap: 8px; padding: 10px 14px; font-size: 12px; color: var(--st-text-3); line-height: 1.6; }
.gs-pop__tip--err { color: var(--st-danger, #f53f3f); }
.gs-item { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; padding: 7px 14px; cursor: pointer; color: var(--st-text-1); font-size: 13px; }
.gs-item.is-active { background: var(--st-bg-page); }
.gs-item__type { flex: none; min-width: 64px; font-size: 12px; color: var(--st-text-3); }
.gs-item__title { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.gs-item__sub { flex-basis: 100%; padding-left: 72px; font-size: 12px; color: var(--st-text-3); }
</style>
