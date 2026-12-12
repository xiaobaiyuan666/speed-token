<script setup lang="ts">
/**
 * 系统设置 › 审批与模块（/admin/settings?tab=approval；仅超管）。
 * 单管理员模式开关 approval_single_admin：改动走通用设置接口（写审计），保存后同步到会话，各页复核按钮与文案立即跟随（SettingEditModal 负责）。
 * 功能模块（系统设置 admin_modules）：平台采购与供应商、会计分录、银行文件、关联账户、违约认定五个开关，
 * 打开后菜单常驻所属分组，关闭时收在「更多」中（有待办时仍显示）；切换即保存（原因按「调整功能模块」记审计），同步到会话让侧栏立即跟随。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import { getSettings, putSettings, type SystemSetting } from '@/api/admin/users'
import { ADMIN_MODULES, type AdminModuleKey } from '@/layouts/admin-menu'
import { toastErr } from '../admin2/helpers'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import SettingEditModal from '../Users/SettingEditModal.vue'

const KEY = 'approval_single_admin'
const MODULES_KEY = 'admin_modules'
const session = useAdminSessionStore()
const setting = ref<SystemSetting | null>(null)
const modulesSetting = ref<SystemSetting | null>(null)
const mods = reactive<Record<AdminModuleKey, boolean>>({ procurement: false, accounting: false, bank_files: false, account_links: false, cases: false })
const savingMod = ref<AdminModuleKey | ''>('')
function syncMods(s: SystemSetting | null) {
  modulesSetting.value = s
  const v = (s?.value ?? {}) as Partial<Record<AdminModuleKey, boolean>>
  for (const m of ADMIN_MODULES) mods[m.key] = v[m.key] === true
}
async function toggleModule(key: AdminModuleKey, on: boolean) {
  const next = { ...mods, [key]: on }
  savingMod.value = key
  try {
    const r = await putSettings({ changes: [{ key: MODULES_KEY, value: next }], reason: '调整功能模块' }, { silent: true })
    syncMods(r.items?.find((x) => x.key === MODULES_KEY) ?? { ...modulesSetting.value!, value: next })
    session.setModules({ ...mods })
    Message.success(on ? '已打开，菜单常驻所属分组' : '已关闭，菜单收在「更多」中')
  } catch (e) {
    toastErr(e)
  } finally {
    savingMod.value = ''
  }
}
const loading = ref(false)
const error = ref(false)
async function load() {
  loading.value = true
  error.value = false
  try {
    const items = (await getSettings()).items ?? []
    setting.value = items.find((s) => s.key === KEY) ?? null
    syncMods(items.find((s) => s.key === MODULES_KEY) ?? null)
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}
onMounted(load)
const on = computed(() => setting.value?.value === true)
const editVisible = ref(false)
function onSaved(list: SystemSetting[]) {
  setting.value = list.find((s) => s.key === KEY) ?? setting.value
}
</script>

<template>
  <div>
    <div v-if="loading && !setting" class="ap-loading"><a-spin /></div>
    <EmptyState v-else-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
    <a-card v-else-if="setting" class="ap-card" title="单管理员模式">
      <template #extra><span class="ap-sub">最近修改 {{ formatTime(setting.updated_at) }}</span></template>
      <div class="ap-row">
        <a-switch :model-value="on" @click.prevent="editVisible = true" />
        <span class="ap-state">{{ on ? '已开启' : '已关闭' }}</span>
        <a-button size="small" @click="editVisible = true">{{ on ? '关闭' : '开启' }}</a-button>
      </div>
      <p class="ap-desc">开启后，同一管理员可发起并复核，操作均记入审计日志；关闭后发起人与复核人须为不同人员。增加管理员后建议关闭。</p>
    </a-card>
    <a-card v-if="modulesSetting" class="ap-card" title="功能模块">
      <template #extra><span class="ap-sub">最近修改 {{ formatTime(modulesSetting.updated_at) }}</span></template>
      <p class="ap-desc">打开的模块在菜单所属分组中常驻显示。关闭时收在「更多」中，有待办时仍显示。仅影响菜单展示，不影响权限与功能。</p>
      <div v-for="m in ADMIN_MODULES" :key="m.key" class="ap-mod">
        <a-switch :model-value="mods[m.key]" :loading="savingMod === m.key" :disabled="!!savingMod && savingMod !== m.key" @change="(v) => toggleModule(m.key, v === true)" />
        <div>
          <div class="ap-state">{{ m.title }}</div>
          <div class="ap-sub">{{ m.hint }}</div>
        </div>
      </div>
    </a-card>
    <SettingEditModal v-model:visible="editVisible" :setting="setting" :preset="!on" @saved="onSaved" />
  </div>
</template>

<style scoped>
.ap-loading { padding: 40px; text-align: center; }
.ap-card { margin-bottom: 16px; }
.ap-row { display: flex; align-items: center; gap: 12px; margin-bottom: 12px; }
.ap-state { font-weight: 600; }
.ap-desc { font-size: 13px; color: var(--st-text-2); margin: 0 0 8px; line-height: 1.7; }
.ap-mod { display: flex; align-items: flex-start; gap: 12px; padding: 8px 0; border-top: 1px solid var(--st-table-line); }
.ap-mod:first-of-type { border-top: 0; }
.ap-sub { font-size: 12px; color: var(--st-text-3); margin: 0; }
</style>
