/**
 * 价格卡用的「预计单价区间」来源：
 * 游客用报价接口 GET /api/market/models/{code}/quotes 的 smart_range；
 * 登录用户用面板接口 GET /api/console/hall/quick-buy 的 smart_range_any / smart_range_official
 * （已按账号的只用官方直连、附加提示词偏好算好，market/quickbuy.go:172-176；面板再按当前 Key 的来源偏好二选一）。
 */
import type { PriceRange } from '@/api/market'
import type { QuickBuyPriceRange } from '@/api/console/hall'

export type AnyPriceRange = QuickBuyPriceRange | PriceRange

/** 区间为空的原因（面板按账号与当前 Key 的设置判断）：key_official 当前 Key 开了只用官方直连；account_official 账号开了；
 * overhead 只剩附加提示词计入的挂牌而没允许；none 其他 */
export type EmptyCause = 'key_official' | 'account_official' | 'overhead' | 'none'

/** 面板 range-change 事件：loaded=false 表示面板还没读到（游客或加载中） */
export interface PanelRangeState {
  loaded: boolean
  range: AnyPriceRange | null
  cause?: EmptyCause
}

export interface ShownRange {
  range: AnyPriceRange | null
  /** true：按登录用户自己的设置算的（为空时提示「按当前设置暂无可用挂牌」并给「修改设置」） */
  personal: boolean
}

/** 登录且面板已读到 → 用面板区间；否则（游客、面板加载中）用报价接口的区间 */
export function pickShownRange(loggedIn: boolean, panel: PanelRangeState | null, guest: PriceRange | null): ShownRange {
  if (loggedIn && panel?.loaded) return { range: panel.range, personal: true }
  return { range: guest, personal: false }
}

/** 价格卡区间为空时的说法与「改设置」去处；onlyMine：报价里的在售挂牌全是本人的（本人挂牌不参与自己的路由） */
export function emptyRangeHint(onlyMine: boolean, cause: EmptyCause | undefined): { text: string; to: string | null; link: string } {
  if (onlyMine) return { text: '除你自己的挂牌外暂无可用挂牌（不能调用自己的挂牌）', to: null, link: '' }
  switch (cause) {
    case 'key_official':
      return { text: '当前 API Key 已开启「只用官方直连」，该模型暂无官方直连挂牌', to: '/buy/keys', link: '修改 API Key 设置' }
    case 'account_official':
      return { text: '账号已开启「只用官方直连」，该模型暂无官方直连挂牌', to: '/buy/routing', link: '修改设置' }
    case 'overhead':
      return { text: '该模型仅有附加提示词计费的挂牌，当前未允许', to: '/buy/routing?adv=1', link: '修改设置' }
    default:
      return { text: '按当前设置暂无可用挂牌', to: '/buy/routing', link: '修改设置' }
  }
}
