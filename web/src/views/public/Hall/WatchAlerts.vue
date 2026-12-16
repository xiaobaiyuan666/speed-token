<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconNotification } from '@arco-design/web-vue/es/icon'
import { getWatchAlerts, putWatchAlerts, type WatchAlertSettings } from '@/api/console/hall'
import { useSessionStore } from '@/stores/session'
import { errMsg } from '../Login/helpers'
import { validWatchAlerts, watchAlertChange } from './watch-alerts'

defineProps<{ label?: string }>()
const session = useSessionStore()
const route = useRoute()
const router = useRouter()
const visible = ref(false)
const saving = ref(false)
const saved = ref<WatchAlertSettings | null>(null)
const error = ref('')
const supply = ref(false)
const drop = ref(false)
const percent = ref('')
const changes = computed(() => watchAlertChange(saved.value, supply.value, drop.value, percent.value))
let request: AbortController | undefined

// 只在手动展开时读取，关闭或切换账号后忽略迟到的结果。
function close() {
  request?.abort()
  visible.value = false
  saving.value = false
  saved.value = null
  error.value = ''
}
watch(() => session.account?.id, close, { flush: 'sync' })
onBeforeUnmount(close)

async function open() {
  visible.value = true
  if (!session.loggedIn) return
  request?.abort()
  request = new AbortController()
  const { signal } = request
  error.value = ''
  try {
    const s = await getWatchAlerts({ signal, silent: true })
    if (signal.aborted) return
    if (!validWatchAlerts(s)) throw new Error()
    supply.value = s.supply_enabled
    drop.value = s.drop_enabled
    percent.value = String(s.drop_percent)
    saved.value = s
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '暂时无法读取自选提醒设置')
  }
}

async function save() {
  const next = changes.value.settings
  if (!next || saving.value || !session.loggedIn || !request) return
  const { signal } = request
  saving.value = true
  error.value = ''
  try {
    const s = await putWatchAlerts(next, { signal, silent: true })
    if (signal.aborted) return
    if (!validWatchAlerts(s) || s.supply_enabled !== next.supply_enabled || s.drop_enabled !== next.drop_enabled ||
        s.drop_percent !== next.drop_percent) throw new Error()
    close()
    Message.success('自选提醒已保存')
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '未能确认设置，请重试')
  } finally {
    if (!signal.aborted) saving.value = false
  }
}

function login() {
  close()
  void router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })
}
</script>

<template>
  <button type="button" class="wa-link" aria-haspopup="dialog" :disabled="!session.loggedIn && session.status !== 'guest'" @click="open">
    <IconNotification aria-hidden="true" />{{ label ?? '自选提醒' }}
  </button>
  <a-modal :visible="visible" title="自选提醒" :width="460" :mask-closable="false" :closable="!saving"
    :esc-to-close="!saving" unmount-on-close @cancel="close">
    <div class="wa">
      <p v-if="!session.loggedIn">游客自选只保存在当前浏览器。登录并同步到账号后，可在自选模型恢复供应或降价时收到站内信。</p>
      <template v-else-if="saved">
        <p>站内信提醒适用于已同步的自选模型，取消自选后停止提醒。</p>
        <div class="wa__row">
          <strong>恢复供应</strong>
          <a-switch v-model="supply" aria-label="恢复供应" :disabled="saving" />
          <p>暂无供应的模型重新有报价时通知我。</p>
        </div>
        <div class="wa__row">
          <strong>降价提醒</strong>
          <a-switch v-model="drop" aria-label="降价提醒" :disabled="saving" />
          <p>比较本次与上次检查时的纯净计费最低综合单价。</p>
          <label v-if="drop" class="wa__threshold">
            降幅至少
            <a-input v-model="percent" class="wa__number" :input-attrs="{ inputmode: 'numeric', autocomplete: 'off' }"
              :disabled="saving" :error="!!changes.error">
              <template #suffix>%</template>
            </a-input>
          </label>
          <div v-if="changes.error" class="wa__error" role="alert">{{ changes.error }}</div>
        </div>
        <p class="wa__note">只看其他卖家已验证且价格生效的在售报价。开启提醒或修改降幅后，从当前行情开始比较。</p>
      </template>
      <a-skeleton v-else-if="!error" animation><a-skeleton-line :rows="5" /></a-skeleton>
      <a-alert v-if="error" type="error" class="wa__failure">{{ error }}</a-alert>
    </div>
    <template #footer>
      <a-button :disabled="saving" @click="close">{{ changes.settings ? '取消' : '关闭' }}</a-button>
      <a-button v-if="!session.loggedIn" type="primary" @click="login">登录后设置</a-button>
      <a-button v-else-if="saved" type="primary" :loading="saving" :disabled="!changes.settings" @click="save">保存</a-button>
      <a-button v-else-if="error" type="primary" @click="open">重试</a-button>
    </template>
  </a-modal>
</template>

<style scoped>
.wa-link { display: inline-flex; align-items: center; gap: 4px; padding: 3px 0; background: none; border: none; color: var(--st-primary-active); font-size: 13px; line-height: 20px; white-space: nowrap; cursor: pointer; }
.wa-link:hover { text-decoration: underline; }
.wa-link:disabled { color: var(--st-text-3); cursor: default; }
.wa p { margin: 0; line-height: 1.65; font-size: 13px; color: var(--st-text-2); }
.wa__row { display: grid; grid-template-columns: 1fr auto; align-items: center; gap: 6px 12px; border-top: 1px solid var(--st-table-line); margin-top: 15px; padding-top: 15px; }
.wa__row p, .wa__threshold, .wa__error { grid-column: 1 / -1; }
.wa__threshold { display: flex; align-items: center; gap: 10px; margin-top: 4px; font-size: 13px; }
.wa__number { width: 94px; }
.wa__error { color: var(--st-danger); font-size: 13px; }
.wa .wa__note { margin-top: 16px; color: var(--st-text-3); font-size: 12px; }
.wa__failure { margin-top: 12px; }
</style>
