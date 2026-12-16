import type { PayoutHistoryItem } from '../api/generated/settlement'

export interface PayoutEvidence {
  id: string
  account_no_tail: string
  status: string
  verify_method: string | null
  verified_at: string | null
  changed_at: string
  in_cooldown: boolean
  cooldown_until: string
  channel_source?: string | null
  channel_outcome?: string | null
  channel_checked_at?: string | null
  channel_note?: string | null
  name_matches?: boolean | null
}

export const PAYOUT_METHODS = [
  { value: 'voucher', label: '查询回单' },
  { value: 'phone', label: '电话核实' },
  { value: 'first_payment', label: '首笔打款验证' },
] as const

/** 最终依据取自实际处理方式。即使有先前的渠道结果，也不能覆盖财务结论。 */
export function payoutBasis(method?: string | null, source?: string | null) {
  if (method === 'kyc_name_match') return '实名资料匹配'
  if (method === 'channel') {
    if (source === 'fake') return '模拟渠道核验'
    if (source === 'provider') return '外部渠道核验'
    return '渠道来源未记录'
  }
  if (method === 'manual') return '财务人工核验'
  const m = PAYOUT_METHODS.find((item) => item.value === method)
  return m ? '财务核验 · ' + m.label : '核验方式未记录'
}

export function payoutChannel(source?: string | null, outcome?: string | null, timedOut = false) {
  if (!outcome) return '暂无渠道回执'
  if (source === 'unconfigured') return '银行账户核验渠道未接入'
  const label = source === 'fake' ? '模拟渠道' : source === 'provider' ? '外部渠道' : '历史渠道（来源未记录）'
  const results: Record<string, string> = {
    matched: '返回一致',
    mismatched: '户名与账号不一致',
    bounced: '打款退票或账户状态异常',
    unavailable: timedOut ? '核验超时' : '暂时不可用',
  }
  return label + ' · ' + (results[outcome] ?? '结果未知')
}

export function payoutSummary(account: PayoutEvidence) {
  if (account.status.toLowerCase() !== 'pending') return payoutBasis(account.verify_method, account.channel_source)
  return payoutChannel(account.channel_source, account.channel_outcome, account.channel_note === '核验渠道超时')
}

export function payoutNext(account: PayoutEvidence, finance = false) {
  switch (account.status.toLowerCase()) {
    case 'disabled': return '账户已停用。'
    case 'failed': return finance ? '等待卖家更正资料，或取得新凭据后重新核验。' : '请根据退回原因修改后重提。'
    case 'pending':
      if (!finance) return '等待财务核验。如资料有误，请更正后重新提交。'
      if (account.name_matches === false) return '户名与当前实名主体不一致，请退回更正。'
      if (account.channel_outcome === 'mismatched') return '请核对户名与账号，无法确认账户归属时退回更正。'
      if (account.channel_outcome === 'bounced') return '请核对账户收款状态及退票原因，再人工核验。'
      return '请通过回单、电话或首笔打款核实账户归属，再登记结论。'
  }
  if (account.verify_method === 'kyc_name_match') return '仅核对户名和账户类型，未取得银行归属确认。'
  if (account.verify_method === 'channel' && account.channel_source === 'fake') return '模拟结果仅供演示，未核实真实银行账户。'
  if (account.verify_method === 'channel' && account.channel_source !== 'provider') return '历史记录未注明渠道来源，无法确认是否取得真实银行回执。'
  return ''
}

export function payoutEvent(item: PayoutHistoryItem) {
  const events: Record<string, string> = {
    created: '新增账户，提交核验',
    changed: '资料已变更，重新提交核验',
    submitted: '再次提交核验',
    disabled: '账户已停用',
    review: '转财务核验',
    verified: '核验通过',
    failed: '核验未通过',
  }
  const reasons: Record<string, string> = {
    number_missing: '本次未重新填写账号',
    holder_mismatch: '户名与实名主体不一致',
    kind_mismatch: '账户类型与实名资料不符',
    repeated_failures: '账户多次付款失败',
  }
  const details = [
    item.event === 'verified' || item.event === 'failed' ? payoutBasis(item.method, item.channel_source) : '',
    item.channel_outcome ? payoutChannel(item.channel_source, item.channel_outcome, item.timed_out) : '',
    reasons[item.reason],
  ].filter(Boolean)
  return { title: events[item.event] ?? '核验记录', detail: details.join(' · ') }
}
