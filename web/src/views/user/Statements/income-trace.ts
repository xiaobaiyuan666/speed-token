import type { IncomeTrace, TraceEntry, TraceStatement } from '@/api/console/sell-statements'

export const REVERSAL_REASON: Record<string, string> = {
  related_party: '关联交易确认', self_purchase: '卖家自购', finance_void: '财务判定不结算', dispute: '争议处理',
  chargeback: '支付争议', overdraft_unpaid: '欠费未补', investigation: '违约认定成立', other: '其他',
}

// 买家已退取钱包实际退回，卖家应结按分录相加。冲正可能不退买家，服务费也会单独冲回。
export function summarizeTrace(entries: TraceEntry[]) {
  const original = entries.find(e => e.type !== 'reversal')
  if (!original) return null
  const statements = new Map<string, TraceStatement>()
  let refunded = 0, income = 0, fee = 0
  for (const e of entries) {
    refunded += e.refunded_micros
    income += e.seller_income_micros
    fee += e.platform_fee_micros
    if (e.statement) statements.set(e.statement.id, e.statement)
  }
  return { original, refunded, income, fee, statements: [...statements.values()] }
}

export function traceStatus(e: TraceEntry) {
  if (e.status === 'reversed') return '已全额冲正'
  if (e.hold_flags.length) return '暂停结算'
  if (!e.posted) return '待入账'
  if (e.statement) return e.statement.status === 'paid' ? '已结清' : '已出对账单'
  if (e.type === 'reversal') return '已扣回'
  return e.released_at ? '已过观察期' : '观察期中'
}

export function payoutLabel(statement: TraceStatement) {
  if (statement.status !== 'paid') return '整单应结'
  if (statement.paid_via === 'settlement') return '整单银行打款'
  if (statement.paid_via === 'transfer') return '整单转入余额'
  return '整单已结清'
}

export function splitLines(split: TraceEntry['split']) {
  if (!split) return []
  return [
    { label: '扣待结算', amount: split.from_pending_micros },
    { label: '扣可用', amount: split.from_payable_micros },
    { label: '扣保证金', amount: split.from_deposit_micros },
    { label: '记为欠款', amount: split.to_debt_micros },
  ].filter(line => line.amount > 0)
}

export function meterLines(t: Pick<IncomeTrace, 'in_tokens' | 'out_tokens' | 'cache_read_tokens' | 'cache_write_tokens' |
  'price_in' | 'price_out' | 'price_cache_read' | 'price_cache_write'>) {
  return [
    { label: '输入', count: t.in_tokens, price: t.price_in },
    { label: '输出', count: t.out_tokens, price: t.price_out },
    { label: '缓存读取', count: t.cache_read_tokens, price: t.price_cache_read },
    { label: '缓存写入', count: t.cache_write_tokens, price: t.price_cache_write },
  ].filter(line => line.count > 0)
}
