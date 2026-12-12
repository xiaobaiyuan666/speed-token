/**
 * 模型列表（原交易大厅）、模型详情共用的小工具（只给这两页用）。
 * - 自选：浏览器本地一份；登录后与账号合并并同步（GET/PUT /api/console/hall/watchlist），标题旁的 ☆ 同此。
 * - 成功率：接口给 ppm（990000 = 99%），样本不足为 null 显示「—」。
 */
import { computed, ref, watch } from 'vue'
import { getNotices, PRIVACY_NOTICE_RELAY } from '@/api/market'
import { putWatchlist } from '@/api/console/hall'
import { useSessionStore } from '@/stores/session'
import { Message } from '@arco-design/web-vue'
import {
  MAX_WATCHLIST,
  WATCH_KEY,
  WATCH_OWNER_KEY,
  capWatchlist,
  localMergeable,
  parseStoredWatch,
  replayToggles,
  sameWatchlist,
  toggleWatchCapped,
} from '@/utils/watchlist'
import { EMPTY, formatPercent } from '@/utils/format'
import { RELAY_PRIVACY_NOTICE_VERSION, RELAY_PRIVACY_TEXT } from '@/utils/legal'

/* ---- 自选（登录后存到账号） ----
 * 本机始终存一份（localStorage st-hall-watchlist，游客也能用）；登录后第一次用到时把本机的并进账号（PUT merge = true），
 * 之后每次切换都整体写回账号（合并上一次的写请求，300 ms 防抖）。写账号失败不打扰，本机照常生效，下次登录再合并。
 * 审查修正：本机副本记归属（st-hall-watchlist-owner）。退出登录（会话变成游客）时清掉账号的副本，
 * 换个账号登录时不把上一个账号的自选并进去；只有游客时加的才并。本机列表最多 200 条（与后端一致）。
 * 合并请求在途时用户切换的星标记下来，合并回来后在服务端结果上重放并再写一次，不丢。 */

function readWatch(): string[] {
  try {
    return parseStoredWatch(localStorage.getItem(WATCH_KEY))
  } catch {
    return []
  }
}
function readOwner(): string | null {
  try {
    return localStorage.getItem(WATCH_OWNER_KEY)
  } catch {
    return null
  }
}
function writeOwner(owner: string | null) {
  try {
    if (owner) localStorage.setItem(WATCH_OWNER_KEY, owner)
    else localStorage.removeItem(WATCH_OWNER_KEY)
  } catch {
    /* 忽略 */
  }
}
function writeLocal(list: string[]) {
  try {
    localStorage.setItem(WATCH_KEY, JSON.stringify(capWatchlist(list)))
  } catch {
    /* 隐私模式等写不进去：只在本页内生效 */
  }
}

/** 全局共享一份，在模型列表和模型详情之间切换时状态一致 */
const watchlist = ref<string[]>(capWatchlist(readWatch()))
/** 已与账号合并过的账号 ID（换账号重新合并） */
let syncedFor: string | null = null
let syncing = false
let pushTimer: ReturnType<typeof setTimeout> | undefined
let syncStarted = false
/** 合并请求在途期间切换过的模型（回来后重放） */
let pendingToggles: string[] = []

/** 账号键：已登录 = 账号 ID；确定是游客 = null；会话还没读出来 = undefined（什么都不做） */
function accountKey(session: ReturnType<typeof useSessionStore>): string | null | undefined {
  if (session.loggedIn) return session.account?.id ?? 'me'
  return session.status === 'guest' ? null : undefined
}

/** 退出登录：本机的账号副本清掉（不留给下一个登录的人） */
function dropAccountCopy() {
  if (!readOwner()) return
  writeOwner(null)
  watchlist.value = []
  writeLocal([])
}

async function mergeWithAccount(key: string) {
  if (syncing) return
  syncing = true
  pendingToggles = []
  try {
    // 本机是别的账号的副本：不并进来，只取这个账号自己的
    const mine = localMergeable(readOwner(), key) ? capWatchlist(watchlist.value) : []
    const r = await putWatchlist(mine, true, { silent: true })
    syncedFor = key
    writeOwner(key)
    const { list: next, changed } = replayToggles(r.model_codes, watchlist.value, pendingToggles)
    pendingToggles = []
    if (!sameWatchlist(next, watchlist.value)) {
      watchlist.value = next
      writeLocal(next)
    }
    if (changed) pushToAccount()
  } catch {
    /* 失败不打扰：下次进入再合并 */
  } finally {
    syncing = false
  }
}

function startWatchSync() {
  if (syncStarted) return
  syncStarted = true
  const session = useSessionStore()
  watch(
    () => accountKey(session),
    (key) => {
      if (key === undefined) return
      if (key === null) {
        syncedFor = null
        dropAccountCopy()
        return
      }
      if (syncedFor !== key) void mergeWithAccount(key)
    },
    { immediate: true },
  )
}

function pushToAccount() {
  if (!syncedFor) return
  if (pushTimer) clearTimeout(pushTimer)
  pushTimer = setTimeout(() => {
    putWatchlist(watchlist.value, false, { silent: true }).catch(() => {})
  }, 300)
}

export function useWatchlist() {
  try {
    startWatchSync()
  } catch {
    /* 没有 Pinia（单测等）：只用本机 */
  }
  function isWatched(code: string) {
    return watchlist.value.includes(code)
  }
  function toggle(code: string) {
    const next = toggleWatchCapped(watchlist.value, code)
    if (!next) {
      Message.warning(`自选最多 ${MAX_WATCHLIST} 个，先取消一些再加`)
      return
    }
    watchlist.value = next
    writeLocal(next)
    if (syncing) pendingToggles.push(code)
    pushToAccount()
  }
  return { watchlist, isWatched, toggle }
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
