/**
 * 快速开始页（/start）的纯逻辑：挑哪把 Key 显示、「试调」能不能点。
 */
import type { ApiKey } from '@/api/console/keys'

/** 显示哪把 Key：优先一键创建的「默认 Key」，其次最近创建的启用中的 Key；都没有返回 null */
export function pickKey(keys: ApiKey[]): ApiKey | null {
  // Playground 专用 Key 没有可给买家的明文，不作为接入用的 Key
  const usable = keys.filter((k) => k.status === 'enabled' && !k.expired && k.created_via !== 'playground')
  if (!usable.length) return null
  const byNew = [...usable].sort((a, b) => String(b.created_at).localeCompare(String(a.created_at)))
  return byNew.find((k) => k.created_via === 'quick_buy') ?? byNew[0]
}

export interface TryGateInput {
  engineReady: boolean
  /** 有明文 Key（刚创建 / 重置时） */
  hasSecret: boolean
  /** 有可用的 Key（没有明文时按 Key ID 由平台代为试调）；不传按没有 */
  hasKey?: boolean
  /** 充值余额（微元） */
  cash: number
  /** 赠送余额（微元，含体验额度） */
  gift: number
  /** 所选模型有在售的自营挂牌 */
  selfOperated: boolean
  /** 在售模型里有没有任何自营的（没有时体验额度用不上，提示直接说充值）；不传按有 */
  anySelfOperated?: boolean
  /** 「只用官方直连」从哪来：账户设置 / 这把 Key 的来源偏好；都没开为 null。不传按没开 */
  officialOnly?: OfficialSource | null
  /** 所选模型的官方直连挂牌数（行情表 official_count）；不知道时不传，不据此挡 */
  modelOfficialCount?: number | null
}

export type OfficialSource = 'account' | 'key'

/** 「只用官方直连」开着、所选模型却没有官方直连挂牌：返回设置来源（快速开始页据此给「改为不限来源」按钮或路由配置链接），否则 null */
export function officialBlock(i: Pick<TryGateInput, 'officialOnly' | 'modelOfficialCount'>): OfficialSource | null {
  if (!i.officialOnly) return null
  if (typeof i.modelOfficialCount !== 'number' || i.modelOfficialCount > 0) return null
  return i.officialOnly
}

/**
 * 「试调」要「充值余额 > 0，或赠送余额 > 0 且所选是自营模型」且通道就绪、有 Key 才亮（4.3 第 3 条；不再要求明文，没有明文按 Key ID 代为试调）。
 * 开了「只用官方直连」而所选模型没有官方直连挂牌时也不能试调（调了必返回 no_official_listing），写明原因。
 * 返回 null 表示可以点；否则返回灰色时写在旁边的原因（缺哪一样）。
 */
export function tryBlockedReason(i: TryGateInput): string | null {
  if (!i.hasSecret && !i.hasKey) return '测试调用需要一把可用的 Key，请先创建'
  if (!i.engineReady) return '调用服务开通中，预计 1 分钟内可用'
  const ob = officialBlock(i)
  if (ob === 'key') return '当前 Key 仅使用官方直连挂牌，所选模型暂无官方直连挂牌'
  if (ob === 'account') return '账户已开启「只用官方直连挂牌」，所选模型暂无官方直连挂牌'
  if (i.cash > 0) return null
  if (i.gift > 0) {
    if (i.selfOperated) return null
    if (i.anySelfOperated === false) return '体验额度仅限自营模型，当前没有在售的自营模型，充值后即可测试'
    return '体验额度仅限自营模型，请在「测试模型」里换成标有「可用体验额度」的模型，或充值'
  }
  return '余额不足，请充值后测试'
}
