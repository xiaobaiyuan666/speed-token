import type { SellerListing, VerificationList } from '@/api/console/sell-listings'

type Listing = Pick<SellerListing, 'status' | 'pause_reason' | 'paused_at' | 'recovery_result' | 'auto_retest'>

export function recheckBlock(l: Listing, state: VerificationList['recheck']): string {
  if (!state?.revision) return '暂时无法核对挂牌，请刷新后再试'
  if (l.status !== state.status || l.pause_reason !== state.pause_reason || l.paused_at !== state.paused_at) {
    return '挂牌状态已变化，请核对最新结果'
  }
  return state.busy ? '已有验真任务，请先查看进度' : ''
}

// 指纹复核按两次完成时间计算。向上取整到秒，避免在间隔还差几毫秒时误报。
export function fingerprintGap(l: Listing, now = Date.now()): number | undefined {
  const last = l.recovery_result
  if (l.status !== 'paused' || l.pause_reason !== 'fingerprint' || l.auto_retest?.review_needed ||
    last?.kind !== 'reverify' || last.result !== 'pass') return
  const earliest = Date.parse(last.finished_at) + 2 * 3600_000
  return earliest > now ? Math.ceil(earliest / 1000) * 1000 : undefined
}

export function retestWarning(l: Listing, earliest?: string): string {
  if (l.status !== 'paused') return ''
  if (l.pause_reason === 'fingerprint') {
    const at = earliest ? `最早可于 ${earliest} 再次通过。` : ''
    return `模型一致性需连续两次全量通过且相隔至少 2 小时。${at}提前重测通过后需重新等待 2 小时。`
  }
  return '达到恢复条件后自动上架。'
}
