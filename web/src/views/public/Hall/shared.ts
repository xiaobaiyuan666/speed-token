/**
 * 模型列表（原交易大厅）、模型详情共用的小工具（只给这两页用）。
 * - 自选：浏览器本地一份；登录后与账号合并并同步（GET/PUT /api/console/hall/watchlist），标题旁的 ☆ 同此。
 * - 成功率：接口给 ppm（990000 = 99%），样本不足为 null 显示「—」。
 */
import { computed, effectScope, ref, watch } from 'vue'
import { getNotices, PRIVACY_NOTICE_RELAY } from '@/api/market'
import { isApiError } from '@/api/errors'
import { getWatchlist, putWatchlist } from '@/api/console/hall'
import { useSessionStore } from '@/stores/session'
import { Message } from '@arco-design/web-vue'
import {
  MAX_WATCHLIST,
  WATCH_KEY,
  WATCH_OWNER_KEY,
  WATCH_PENDING_KEY,
  capWatchlist,
  localMergeable,
  parseStoredWatch,
  initialWatchChanges,
  reconcileWatchlist,
  splitWatchChanges,
  type WatchChanges,
  sameWatchlist,
  toggleWatchCapped,
} from '@/utils/watchlist'
import { EMPTY, formatPercent } from '@/utils/format'
import { RELAY_PRIVACY_NOTICE_VERSION, RELAY_PRIVACY_TEXT } from '@/utils/legal'

// 游客自选首次登录时合并。账号副本仅用于显示，未确认的增删单独保存，刷新后可重试。
function readLocal(key: string): string | null {
  try { return localStorage.getItem(key) } catch { return null }
}
function storeLocal(key: string, value: string | null) {
  try {
    if (value === null) localStorage.removeItem(key)
    else localStorage.setItem(key, value)
  } catch { /* 存储不可用时仍能在当前页面操作 */ }
}
function writeLocal(list: string[]) {
  storeLocal(WATCH_KEY, JSON.stringify(capWatchlist(list)))
}

/** 自选跨页面共享。每次切换账号重建同步上下文，旧请求和延时写入不能作用于新账号。 */
const watchlist = ref<string[]>(capWatchlist(parseStoredWatch(readLocal(WATCH_KEY))))
const syncState = ref<'guest' | 'checking' | 'loading' | 'pending' | 'saved' | 'failed'>('guest')
const syncing = computed(() => syncState.value === 'loading' || syncState.value === 'checking')
export const watchSyncFailed = computed(() => syncState.value === 'failed')
const storageText = computed(() => ({
  guest: '自选保存在本浏览器，登录后同步到账号',
  checking: '正在读取登录状态',
  loading: '正在读取账号自选',
  pending: '自选正在同步到账号',
  saved: '自选已同步到当前账号',
  failed: '账号同步失败，自选仅保存在本浏览器',
})[syncState.value])

interface AccountSync {
  pending: WatchChanges
  controller: AbortController
  timer?: ReturnType<typeof setTimeout>
  busy?: boolean
}

let active: AccountSync | undefined
let owner = readLocal(WATCH_OWNER_KEY)
let syncStarted = false

function saveChanges(sync: AccountSync) {
  const changes = [...sync.pending]
  storeLocal(WATCH_PENDING_KEY, changes.length ? JSON.stringify({ owner, changes }) : null)
}

function queueChanges(sync: AccountSync) {
  if (sync.busy) return
  clearTimeout(sync.timer)
  syncState.value = 'pending'
  sync.timer = setTimeout(() => syncAccount(sync), 300)
}

async function syncAccount(sync: AccountSync) {
  if (active !== sync || sync.busy) return
  sync.busy = true
  const sent = new Map(sync.pending)
  const opts = { silent: true, skipAuthRedirect: true, signal: sync.controller.signal }
  try {
    const { add, remove } = splitWatchChanges(sent)
    const r = sent.size
      ? await putWatchlist(add, true, opts, remove)
      : await getWatchlist(opts)
    if (active !== sync) return
    if (!Array.isArray(r.model_codes)) throw new Error()
    const { list, remaining } = reconcileWatchlist(r.model_codes, sync.pending, sent)
    sync.pending = remaining
    if (sent.size) saveChanges(sync)
    if (!sameWatchlist(list, watchlist.value)) {
      watchlist.value = list
      writeLocal(list)
    }
    syncState.value = 'saved'
  } catch (e) {
    if (active !== sync) return
    syncState.value = 'failed'
    if (isApiError(e) && e.status === 400) Message.warning(e.serverMessage || e.message)
  } finally {
    sync.busy = false
    if (active === sync && sync.pending.size && !watchSyncFailed.value) queueChanges(sync)
  }
}

export function retryWatchSync() {
  if (!active || !watchSyncFailed.value) return
  syncState.value = 'loading'
  void syncAccount(active)
}

function startWatchSync() {
  if (syncStarted) return retryWatchSync()
  const session = useSessionStore()
  syncStarted = true
  // 生命周期跟随会话，离开首次访问的页面后仍需响应退出登录。
  effectScope(true).run(() => watch(
    () => session.loggedIn ? session.account?.id : session.status === 'guest' ? null : undefined,
    key => {
      clearTimeout(active?.timer)
      active?.controller.abort()
      active = undefined
      if (key === undefined) {
        syncState.value = 'checking'
        return
      }
      if (owner && (!key || !localMergeable(owner, key))) {
        watchlist.value = []
        writeLocal([])
        storeLocal(WATCH_PENDING_KEY, null)
      }
      if (!key) {
        owner = null
        storeLocal(WATCH_OWNER_KEY, null)
        storeLocal(WATCH_PENDING_KEY, null)
        syncState.value = 'guest'
        return
      }
      const pending = initialWatchChanges(key, owner, watchlist.value, readLocal(WATCH_PENDING_KEY))
      owner = key
      storeLocal(WATCH_OWNER_KEY, key)
      active = { pending, controller: new AbortController() }
      if (pending.size) saveChanges(active)
      syncState.value = 'loading'
      void syncAccount(active)
    },
    { immediate: true, flush: 'sync' },
  ))
}

export function useWatchlist() {
  try {
    startWatchSync()
  } catch {
    /* 没有 Pinia（单测等）：只用本机 */
  }
  const visible = computed(() => syncState.value === 'checking' ? [] : watchlist.value)
  function isWatched(code: string) {
    return visible.value.includes(code)
  }
  function toggle(code: string) {
    if (syncState.value === 'checking') return
    const next = toggleWatchCapped(watchlist.value, code)
    if (!next) {
      Message.warning(`自选最多 ${MAX_WATCHLIST} 个，先取消一些再加`)
      return
    }
    watchlist.value = next
    if (active) {
      active.pending.set(code, next.includes(code))
      saveChanges(active)
      queueChanges(active)
    }
    writeLocal(next)
  }
  return { watchlist: visible, isWatched, toggle, storageText, syncing }
}

/** ppm → 「99.3%」；null →「—」 */
export function ppmPercent(ppm: number | null | undefined, digits = 1): string {
  if (ppm === null || ppm === undefined) return EMPTY
  return formatPercent(ppm / 1_000_000, digits)
}

/** 降权阈值：近窗口成功率低于 95% 标橙（≥ 95% 正常，80%–95% 降权） */
export const DEGRADE_PPM = 950_000

/** 厂商首字母图标的底色（按厂商名稳定取色；不写死品牌色） */
export function vendorInitial(vendor: string): string {
  return (vendor || '?').trim().charAt(0).toUpperCase()
}

export const ORIGIN_LABEL: Record<string, string> = { domestic: '境内', overseas: '境外' }

/** 隐私提示条的兜底文案（/api/market/notices 读不到时用；隐私提示条） */
export const RELAY_PRIVACY_FALLBACK = RELAY_PRIVACY_TEXT

/* ---- 隐私提示条：文案读 GET /api/market/notices?code=relay_privacy；收起状态按版本记在浏览器本地，模型列表和详情共用 ---- */

const PRIVACY_KEY = 'st-hall-privacy-closed'
const privacyText = ref(RELAY_PRIVACY_FALLBACK)
const privacyVersion = ref(RELAY_PRIVACY_NOTICE_VERSION)
const privacyReady = ref(false)
const privacyClosedVer = ref<string | null>(null)
try {
  privacyClosedVer.value = localStorage.getItem(PRIVACY_KEY)
} catch {
  /* 忽略 */
}
let privacyLoading: Promise<void> | null = null

export function usePrivacyNotice() {
  if (!privacyReady.value && !privacyLoading) {
    privacyLoading = getNotices(PRIVACY_NOTICE_RELAY, { silent: true })
      .then((r) => {
        const n = r.items.find((x) => x.code === PRIVACY_NOTICE_RELAY)
        if (n?.content) {
          privacyText.value = n.content
          privacyVersion.value = n.version || RELAY_PRIVACY_NOTICE_VERSION
        }
      })
      .catch(() => {})
      .finally(() => {
        privacyReady.value = true
        privacyLoading = null
      })
  }
  const show = computed(() => privacyReady.value && privacyClosedVer.value !== privacyVersion.value)
  const collapsed = computed(() => privacyReady.value && privacyClosedVer.value === privacyVersion.value)
  function close() {
    privacyClosedVer.value = privacyVersion.value
    try {
      localStorage.setItem(PRIVACY_KEY, privacyVersion.value)
    } catch {
      /* 忽略 */
    }
  }
  function reopen() {
    privacyClosedVer.value = null
    try {
      localStorage.removeItem(PRIVACY_KEY)
    } catch {
      /* 忽略 */
    }
  }
  return { text: privacyText, show, collapsed, close, reopen }
}

/* 「较官方价省 x%」已改为「X 折」：口径与文字见 utils/discount.ts。 */

/** 输出吞吐：token/s × 1000 →「53.8 tok/s」；null →「—」 */
export function tpsText(milli: number | null | undefined): string {
  if (milli === null || milli === undefined) return EMPTY
  const v = milli / 1000
  return `${v >= 100 ? v.toFixed(0) : v.toFixed(1)}`
}

/** 吞吐口径（报价表列头悬停、趋势图说明共用） */
export const TPS_HELP =
  '每秒输出的 token 数，按平台计数，只统计成功的流式请求，不含首字等待时间。完整口径见可信报告方法说明。'
