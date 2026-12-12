/**
 * 用户会话（前台账号）：登录态、账号摘要、余额摘要、能否卖出（含冻结只读）、未读消息数（总数与按工作台口径）。
 *
 * 登录态判断：GET /api/console/me 成功即已登录，401 即游客（server/internal/account/module.go，与 /console/account 同一处理函数）。
 * 浏览器里没有登录标记（CSRF Cookie st_csrf，utils/session-mark.ts）时直接按游客，不发 /me，游客控制台不再报 401；
 * /me 返回 401 时删掉标记。
 * 余额胶囊口径：余额 = 充值余额（cash_micros = cash_refundable + cash_transferred）+ 赠送余额，不含卖出收入。
 * 钱包字段以后端为准（server/internal/wallet/module.go：*_micros）；这里按字段名宽松读取，兼容开发模拟数据的旧字段名，
 * 不依赖 api/console/wallet.ts 的 Wallet 类型细节（维护）。
 */
import { useWorkbenchStore } from './workbench'
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import * as authApi from '@/api/auth'
import type { RequestOptions } from '@/api/http'
import { getMe, type Account } from '@/api/console/account'
import { listMessages, type UnreadBySide } from '@/api/console/messages'
import { getWallet, type Wallet } from '@/api/console/wallet'
import { useFreshKeyStore } from './freshKey'
import { isApiError } from '@/api/errors'
import { kycTypeLabel, kycTypeNum } from '@/utils/status'
import { devUser } from './dev-session'
import { dropSessionMark, hasSessionMark } from '@/utils/session-mark'

export type SessionStatus = 'unknown' | 'loading' | 'user' | 'guest'

/** 从钱包响应里按候选字段名取第一个数字 */
function pick(w: unknown, ...keys: string[]): number | null {
  if (!w || typeof w !== 'object') return null
  const o = w as Record<string, unknown>
  for (const k of keys) {
    const v = o[k]
    if (typeof v === 'number' && Number.isFinite(v)) return v
  }
  return null
}

export const useSessionStore = defineStore('session', () => {
  const status = ref<SessionStatus>('unknown')
  const account = ref<Account | null>(null)
  const wallet = ref<Wallet | null>(null)
  /** 未读站内信数（买家端顶栏铃铛：全部未读） */
  const unread = ref(0)
  /** 按工作台口径的未读数（卖家中心铃铛读 sell）；后端没返回时为 null */
  const unreadBySide = ref<UnreadBySide | null>(null)
  let pending: Promise<void> | null = null

  const loggedIn = computed(() => status.value === 'user' && !!account.value)
  const canSell = computed(() => !!account.value?.can_sell)
  /** 卖出能力已冻结（can_sell 为 false，但卖家中心各页可只读查看） */
  const sellFrozen = computed(() => String(account.value?.sell_status ?? '').toLowerCase() === 'frozen')
  /** 能进卖家中心除开通引导、卖家资料外的页面：已开通，或已冻结（只读） */
  const sellAccess = computed(() => canSell.value || sellFrozen.value)
  /** 卖家中心铃铛：卖出类未读 */
  const sellUnread = computed(() => unreadBySide.value?.sell ?? 0)
  const nickname = computed(() => account.value?.nickname || account.value?.phone || '')
  /** 0 未实名、1 个人、2 企业 */
  const kycLevel = computed(() => kycTypeNum(account.value?.kyc_type))
  /** 顶栏实名标记：未实名 / 个人 / 企业 */
  const kycMark = computed(() => kycTypeLabel(account.value?.kyc_type))
  /** 充值余额（微元）= 充值所得 + 收入转入 */
  const cashBalance = computed<number | null>(() => {
    const w = wallet.value
    if (!w) return null
    const total = pick(w, 'cash_micros')
    if (total !== null) return total
    const a = pick(w, 'cash_refundable_micros', 'cash_refundable')
    const b = pick(w, 'cash_transferred_micros', 'cash_transferred')
    return a === null && b === null ? null : (a ?? 0) + (b ?? 0)
  })
  const giftBalance = computed<number | null>(() => (wallet.value ? pick(wallet.value, 'gift_micros', 'gift') : null))
  /** 顶栏「余额」= 充值余额 + 赠送余额（微元） */
  const balance = computed(() => (cashBalance.value === null ? null : cashBalance.value + (giftBalance.value ?? 0)))
  /** 余额为负：顶栏胶囊变红「已欠费，充值后恢复调用」 */
  const inArrears = computed(() => (cashBalance.value ?? 0) < 0)
  /** 卖出收入：未开通卖出时为 null */
  const income = computed(() => (wallet.value as { income?: unknown } | null)?.income ?? null)

  async function load(): Promise<void> {
    const dev = devUser()
    if (dev) {
      account.value = dev.account
      wallet.value = dev.wallet
      status.value = 'user'
      return
    }
    if (!hasSessionMark()) {
      setGuest()
      return
    }
    status.value = 'loading'
    try {
      account.value = await getMe({ silent: true, skipAuthRedirect: true })
      unread.value = account.value.unread_messages ?? 0
      useWorkbenchStore().bindUser(String(account.value.id ?? ''))
      status.value = 'user'
    } catch (e) {
      setGuest()
      if (isApiError(e) && e.status === 401) dropSessionMark()
      else if (isApiError(e) && e.status !== 0) console.warn('[session] 读取账号失败', e.code)
      return
    }
    void refreshUnread() // /me 只有总数，按工作台口径的未读数从消息列表取
    void refreshWallet() // 余额不阻塞进页：顶栏胶囊先显示「—」，读到后自动更新
  }

  function setGuest() {
    account.value = null
    wallet.value = null
    unread.value = 0
    unreadBySide.value = null
    status.value = 'guest'
  }

  /** 首次进入时探测登录态；并发调用共用一个请求 */
  function ensureLoaded(): Promise<void> {
    if (status.value === 'user' || status.value === 'guest') return Promise.resolve()
    if (!pending) pending = load().finally(() => (pending = null))
    return pending
  }

  /** 登录、注册成功后重新探测会话 */
  function reload(): Promise<void> {
    status.value = 'unknown'
    return ensureLoaded()
  }

  /** 账号资料变化后（改展示名、实名、开通卖出）刷新顶栏 */
  async function refreshAccount(): Promise<void> {
    if (devUser() || !loggedIn.value) return
    try {
      account.value = await getMe({ silent: true })
      unread.value = account.value.unread_messages ?? unread.value
    } catch {
      /* 401 由 http 的 401 处理器清会话 */
    }
  }

  /** 页面里已拿到最新账号（如 PATCH 的响应）时直接写入 */
  function setAccount(a: Account) {
    account.value = a
    if (typeof a.unread_messages === 'number') unread.value = a.unread_messages
  }

  /** 进行中的余额请求：登录探测、切页刷新、页面自己补读同时发生时共用一个 */
  let walletPending: Promise<Wallet> | null = null
  /**
   * 读余额并写进会话：钱包、收入与结算、卖家概览等页面也用它，与顶栏胶囊同一个请求、同一份数据，不再各读各的。
   * 失败时抛出（页面自己显示错误）；只要顶栏刷新、不关心结果的用 refreshWallet。
   */
  function fetchWallet(): Promise<Wallet> {
    const dev = devUser()
    if (dev) return Promise.resolve(dev.wallet as Wallet)
    if (!walletPending) {
      walletPending = getWallet({ silent: true })
        .then((w) => {
          if (status.value === 'user') wallet.value = w
          return w
        })
        .finally(() => (walletPending = null))
    }
    return walletPending
  }
  function refreshWallet(): Promise<void> {
    return fetchWallet().then(
      () => undefined,
      () => {
        /* 余额读取失败不影响登录态；胶囊显示「—」 */
      },
    )
  }

  /** 铃铛未读数：静默读取，失败保持原值 */
  async function refreshUnread(): Promise<void> {
    if (devUser() || !loggedIn.value) return
    try {
      const r = await listMessages({ page: 1, page_size: 1 }, { silent: true, skipAuthRedirect: true })
      unread.value = r?.unread_count ?? 0
      unreadBySide.value = r?.unread_by_side ?? null
    } catch {
      /* 忽略 */
    }
  }

  /** 页面里拿到最新未读数时直接写入（消息列表、标为已读的响应带 unread_by_side 时一起传） */
  function setUnread(n: number, bySide?: UnreadBySide | null) {
    unread.value = Math.max(0, n)
    if (bySide) unreadBySide.value = bySide
  }

  async function login(req: authApi.LoginReq, opts?: RequestOptions): Promise<void> {
    await authApi.login(req, opts)
    await reload()
  }

  async function logout(): Promise<void> {
    try {
      await authApi.logout()
    } finally {
      clear()
      useWorkbenchStore().reset()
      useFreshKeyStore().clear() // 刚建的 Key 明文只在内存里，退出即清
    }
  }

  /** 401 或退出后清空 */
  function clear() {
    account.value = null
    wallet.value = null
    unread.value = 0
    unreadBySide.value = null
    status.value = 'guest'
  }

  return {
    status,
    account,
    wallet,
    unread,
    unreadBySide,
    sellUnread,
    loggedIn,
    canSell,
    sellFrozen,
    sellAccess,
    nickname,
    kycLevel,
    kycMark,
    cashBalance,
    giftBalance,
    balance,
    inArrears,
    income,
    load,
    ensureLoaded,
    reload,
    refreshAccount,
    setAccount,
    fetchWallet,
    refreshWallet,
    refreshUnread,
    setUnread,
    login,
    logout,
    clear,
  }
})
