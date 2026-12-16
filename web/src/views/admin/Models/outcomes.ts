import type { WatchOutcome } from '../../../api/admin/models'

export const alertNames = {
  all: '全部提醒',
  watch_supply: '恢复供应',
  watch_price_drop: '降价',
} as const

// 同一个账号可能关注多个模型，也可能收到两类提醒。使用后端分别去重后的汇总行。
export function outcomeTotals(items: WatchOutcome[], observing: boolean) {
  return (Object.keys(alertNames) as WatchOutcome['kind'][]).map(kind => {
    const total = items.find(row => row.observing === observing && row.kind === kind && !row.model_code)
    return { kind, label: alertNames[kind], messages: total?.messages ?? 0, recipients: total?.recipients ?? 0,
      buyers: total?.buyers ?? 0, rate: total ? outcomeRate(total) : null }
  })
}

export function outcomeRate(row: WatchOutcome): number | null {
  return row.observing || !row.recipients ? null : row.buyers / row.recipients
}

export function outcomeModels(items: WatchOutcome[], observing: boolean, kind: WatchOutcome['kind'], search: string) {
  const term = search.trim().toLowerCase()
  return items.filter(row => row.observing === observing && row.kind === kind &&
    row.model_code && row.model_code.toLowerCase().includes(term))
}

export function initialWindow(items: WatchOutcome[]) {
  return items.length > 0 && items.every(row => row.observing) ? 'observing' : 'complete'
}
