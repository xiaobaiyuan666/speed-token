/**
 * 资产（分组）级批量操作的确认文案与可用条件（资产详情「更多 · 全部挂牌」与上游平台详情分组表「更多」共用）。
 * 纯函数，不依赖组件库，便于单测。
 */
export type AssetBulkKind = 'pause' | 'resume' | 'delist' | 'withdraw'

export interface AssetBulkText {
  title: string
  content: string
  verb: string
}

/** 作用对象：资产详情里是「该资产」；平台详情分组表里是具体分组（带分组名） */
export type AssetBulkScope = { type: 'asset' } | { type: 'group'; name: string }

const CONTENT: Record<AssetBulkKind, string> = {
  pause: '暂停后这些挂牌立即停止接新请求，在途请求照常完成并计费。',
  resume: '仅恢复卖家暂停的挂牌，系统或平台暂停的不受影响；恢复前将检测上游连通性。',
  delist: '下架后短码失效，已指定该挂牌的买家会收到通知。已产生的卖出收入照常结算。',
  withdraw: '撤回后回到草稿；进行中的接入配置变更也会一并放弃。',
}
const VERB: Record<AssetBulkKind, string> = { pause: '暂停', resume: '恢复', delist: '下架', withdraw: '撤回' }

export function assetBulkText(kind: AssetBulkKind, scope: AssetBulkScope = { type: 'asset' }): AssetBulkText {
  const who = scope.type === 'group' ? `分组「${scope.name}」` : '该资产'
  const title = {
    pause: `暂停${who}下全部在售挂牌？`,
    resume: `恢复${who}下全部卖家暂停的挂牌？`,
    delist: `下架${who}下全部挂牌？`,
    withdraw: `撤回${who}下全部审核中的挂牌？`,
  }[kind]
  return { title, content: CONTENT[kind], verb: VERB[kind] }
}

/** 分组表「更多」各项是否可用（listings 为平台详情分组行的挂牌计数） */
export interface GroupBulkCounts {
  total: number
  listed: number
  verifying: number
  paused: number
  rejected?: number
}
export interface GroupBulkAvail {
  pause: boolean
  resume: boolean
  /** 有验真中或待审的挂牌时才显示 */
  withdraw: boolean
  delist: boolean
}
export function groupBulkAvail(c: GroupBulkCounts): GroupBulkAvail {
  return {
    pause: c.listed > 0,
    resume: c.paused > 0,
    withdraw: c.verifying > 0,
    // 后端下架只处理在售与暂停的挂牌（草稿、验真中、待审、未通过的不能直接下架）
    delist: c.listed + c.paused > 0,
  }
}
