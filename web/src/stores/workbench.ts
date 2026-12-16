/**
 * 工作台（「工作台规则」）：同一个账号的两个界面入口——买家端（默认）与卖家中心（/sell）。
 * - 当前工作台由路由 meta.workspace 决定（buyer / seller）；共用页（消息中心、404）沿用上次所在的工作台。
 * - 记住上次所在工作台（localStorage `st-workbench`）和各工作台上次所在页（`st-workbench-last`），
 * 顶栏切换时回到对方工作台的上次所在页；已登录用户打开 `/` 时按记录进入对应工作台首页。
 * - 登录成功后一律进买家端（由登录页的默认回跳 /hall 保证，不读这里的记录）。
 * 本地存储读写一律包 try/catch，失败按买家端处理，不影响页面。
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { RouteLocationRaw } from 'vue-router'

export type Workspace = 'buyer' | 'seller'

const KEY = 'st-workbench'
const KEY_LAST = 'st-workbench-last'
/** 记录属于哪个账号：会话过期（401）后换另一个账号登录时不走退出流程，靠它发现换了人 */
const KEY_OWNER = 'st-workbench-owner'

function readWs(): Workspace {
  try {
    return localStorage.getItem(KEY) === 'seller' ? 'seller' : 'buyer'
  } catch {
    return 'buyer'
  }
}

function readLast(): Partial<Record<Workspace, string>> {
  try {
    const raw = localStorage.getItem(KEY_LAST)
    const o = raw ? (JSON.parse(raw) as unknown) : null
    if (!o || typeof o !== 'object') return {}
    const out: Partial<Record<Workspace, string>> = {}
    for (const k of ['buyer', 'seller'] as const) {
      const v = (o as Record<string, unknown>)[k]
      if (typeof v === 'string' && v.startsWith('/') && !v.startsWith('//')) out[k] = v
    }
    return out
  } catch {
    return {}
  }
}

/** 各工作台的首页 */
export const WORKSPACE_HOME: Record<Workspace, string> = { buyer: '/hall', seller: '/sell' }
export const WORKSPACE_LABEL: Record<Workspace, string> = { buyer: '买家端', seller: '卖家中心' }

/** 切换到某个工作台的菜单项文字（顶栏切换、手机头像菜单同一叫法「买家端 / 卖家中心」） */
export const switchToLabel = (ws: Workspace) => `切换至${WORKSPACE_LABEL[ws]}`

/**
 * 顶栏金额胶囊：买家端显示「余额」+「充值」；卖家中心显示卖出收入的「可用收入」+「收入与结算」。
 * 卖家中心读不到卖出收入（未开通、旧接口）时退回显示余额，但标成「买入余额」，免得和收入混淆。
 * income 是钱包接口的 income（WalletIncome 的子集，payable_micros = 可用）。
 */
export type TopbarMoney =
  | { kind: 'balance'; label: '余额' | '买入余额'; action: '充值' }
  | { kind: 'income'; label: '可用收入'; action: '收入与结算'; to: string; micros: number }
export function topbarMoney(ws: Workspace, income: { payable_micros?: number | null } | null | undefined): TopbarMoney {
  if (ws === 'seller') {
    const v = income?.payable_micros
    if (typeof v === 'number') return { kind: 'income', label: '可用收入', action: '收入与结算', to: '/sell/statements', micros: v }
    return { kind: 'balance', label: '买入余额', action: '充值' }
  }
  return { kind: 'balance', label: '余额', action: '充值' }
}

/** 判断工作台切换要用的账号字段（Account 的子集，便于单测与游客传 null） */
export interface SellState {
  can_sell?: boolean
  sell_status?: string | null
}

/**
 * 从没开通过卖出：can_sell=false 且 sell_status 为 none。
 * sell_status 缺省（开发模拟数据、旧接口）时按「开通过」处理，宁可多显示切换也不把卖家的入口藏掉。
 */
export function neverSold(acc: SellState | null | undefined): boolean {
  if (!acc || acc.can_sell) return false
  return String(acc.sell_status ?? '').toLowerCase() === 'none'
}

/** 当前地址在卖家中心下（/sell、/sell/...）：开通引导页也算，在那里照旧显示切换，保证能回买家端 */
export function inSellPath(path: string): boolean {
  return path === WORKSPACE_HOME.seller || path.startsWith(`${WORKSPACE_HOME.seller}/`)
}

/**
 * 顶栏「买家端 | 卖家中心」切换、「买家端」标签、手机头像菜单「切到卖家中心」是否显示：
 * 只对开通过卖出、或当前正在卖家中心的用户显示；从没开通过的买家改在头像菜单给「开通卖家中心」。
 */
export function showWorkbenchSwitch(acc: SellState | null | undefined, path: string): boolean {
  return !neverSold(acc) || inSellPath(path)
}

/** 指定模型的卖出入口在开通前后保留目标。没有指定模型时让卖家自主选择接入方式。 */
export function sellEntry(canSell: boolean, model?: string, trial?: string): RouteLocationRaw {
  if (!model) return { path: WORKSPACE_HOME.seller, query: { entry: 'choose' } }
  const query = trial ? { model, trial } : { model }
  if (!canSell) return { path: WORKSPACE_HOME.seller, query: { entry: 'single', ...query } }
  return { path: '/sell/new', query }
}

/** 只允许恢复这两条上架路径，不从查询参数接收跳转地址。 */
export function resumeSellEntry(query: { entry?: unknown; model?: unknown; trial?: unknown }): RouteLocationRaw | null {
  const trial = typeof query.trial === 'string' ? query.trial : undefined
  const model = typeof query.model === 'string' ? query.model.trim() : ''
  if (query.entry === 'platform') return trial && model
    ? { path: '/sell/platforms/import', query: { model, trial } }
    : { path: '/sell/platforms/import' }
  if (query.entry !== 'single') return null
  return model ? sellEntry(true, model, trial) : { path: '/sell/new' }
}

export const useWorkbenchStore = defineStore('workbench', () => {
  const current = ref<Workspace>(readWs())
  const last = ref<Partial<Record<Workspace, string>>>(readLast())
  let memOwner: string | null = null

  /** 进入某个工作台的页面时记录（路由 afterEach 调用） */
  function enter(ws: Workspace, fullPath: string) {
    current.value = ws
    last.value = { ...last.value, [ws]: fullPath }
    try {
      localStorage.setItem(KEY, ws)
      localStorage.setItem(KEY_LAST, JSON.stringify(last.value))
    } catch {
      /* 存不了就只在本次会话内生效 */
    }
  }

  /** 切到某个工作台时去哪：卖家中心固定进 /sell，买家端回上次所在页，没有记录进模型列表（/hall） */
  function targetOf(ws: Workspace): string {
    if (ws === 'seller') return WORKSPACE_HOME.seller
    return last.value.buyer ?? WORKSPACE_HOME.buyer
  }

  /** 退出登录时清掉：工作台记忆不分账号，换人登录不应沿用上一个人的位置 */
  function reset() {
    current.value = 'buyer'
    last.value = {}
    memOwner = null
    try {
      localStorage.removeItem(KEY)
      localStorage.removeItem(KEY_LAST)
      localStorage.removeItem(KEY_OWNER)
    } catch {
      /* 忽略 */
    }
  }

  /**
   * 会话探测到当前账号后调用（stores/session.ts 的 load）：记录属于别的账号时先清掉再记到当前账号名下。
   * 覆盖「会话过期后直接换号登录」「另一个标签页换了号」这类不经过退出登录的切换；没有归属记录的旧数据直接认领。
   */
  function bindUser(userId: string) {
    if (!userId) return
    // 内存里也记一份：localStorage 不可用时，同一标签页里会话过期后换号登录也能发现
    let owner: string | null = memOwner
    try {
      owner = localStorage.getItem(KEY_OWNER) ?? memOwner
    } catch {
      /* 读不了就只按内存判断 */
    }
    if (owner && owner !== userId) reset()
    memOwner = userId
    try {
      localStorage.setItem(KEY_OWNER, userId)
    } catch {
      /* 忽略 */
    }
  }

  return { current, last, enter, targetOf, reset, bindUser }
})
