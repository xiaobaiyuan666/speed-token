/**
 * 接入面板：「只用官方直连」与指定中转挂牌的冲突判断。
 * 网关口径（gateway：账号级与 Key 级任一开了只用官方直连即生效）：这时指定中转挂牌（model@短码或 X-ST-Listing）
 * 返回 403 route_preference_conflict。面板在买家照着示例调用之前就把冲突说清楚、给出改法；后端不改。
 */

/** key：只在当前 Key 上开了；account：只在账号设置开了；both：两处都开了；null：不冲突 */
export type PinConflict = 'key' | 'account' | 'both' | null

export interface PinConflictInput {
  /** 路由方式是「指定挂牌」 */
  pinned: boolean
  /** 所指定挂牌的来源标签；没选挂牌时为空 */
  source: 'official' | 'relay' | string | null | undefined
  /** 当前 Key 的 route_source = official_only */
  keyOfficial: boolean
  /** 账号设置的 route_source = official_only */
  accountOfficial: boolean
}

export function pinConflict(i: PinConflictInput): PinConflict {
  if (!i.pinned || !i.source || i.source === 'official') return null
  if (i.keyOfficial && i.accountOfficial) return 'both'
  if (i.keyOfficial) return 'key'
  if (i.accountOfficial) return 'account'
  return null
}

/** 冲突提示正文（改法写在后面，面板另给按钮） */
export function pinConflictText(c: PinConflict, keyName?: string | null): string {
  const k = keyName ? `API Key「${keyName}」` : '当前 API Key'
  switch (c) {
    case 'key':
      return `${k}已开启「只用官方直连挂牌」，当前指定的是中转挂牌，按示例调用将返回 403 route_preference_conflict。请改用官方直连挂牌，或关闭该 API Key 的「只用官方直连」。`
    case 'account':
      return '账号设置已开启「只用官方直连挂牌」，当前指定的是中转挂牌，按示例调用将返回 403 route_preference_conflict。请改用官方直连挂牌，或关闭账号设置中的「只用官方直连」。'
    case 'both':
      return `账号设置和${k}均已开启「只用官方直连挂牌」，当前指定的是中转挂牌，按示例调用将返回 403 route_preference_conflict。请改用官方直连挂牌；如需继续使用该中转挂牌，请同时关闭两处设置。`
    default:
      return ''
  }
}
