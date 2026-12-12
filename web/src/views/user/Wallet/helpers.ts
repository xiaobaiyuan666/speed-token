/** 钱包（以及总览复用的弹窗）用到的小工具：错误文案、状态码大小写兼容、流水文案、北京日期。 */
import { isApiError } from '@/api/errors'
import { getStatusDef, type StatusKind } from '@/utils/status'
import { yuanToMicro } from '@/utils/format'

const CJK = /[一-鿿]/

/**
 * 给用户看的错误文案。后端 400 invalid_request / 409 conflict 的 message 是具体的中文原因（如「超过首次充值上限」），
 * 比 errors.ts 的通用映射（「请求参数有误」）更有用；有中文原因时优先用它，并附请求 ID。
 */
export function errText(e: unknown): string {
  if (!isApiError(e)) return '操作失败，请稍后再试'
  const generic = ['invalid_request', 'conflict', 'forbidden', 'not_found', 'kyc_required', 'too_many_requests', 'request_too_large']
  const msg = generic.includes(e.code) && e.serverMessage && CJK.test(e.serverMessage) ? e.serverMessage : e.message
  return e.requestId ? `${msg}（请求 ID：${e.requestId}）` : msg
}

/** 后端状态是小写英文码，utils/status.ts 目前是大写键；两种都试，保证 StatusTag 能找到定义。 */
export function tagValue(kind: StatusKind, v: string | null | undefined): string | undefined {
  if (!v) return undefined
  if (getStatusDef(kind, v)) return v
  const up = v.toUpperCase()
  return getStatusDef(kind, up) ? up : v
}

export const CHANNEL_LABEL: Record<string, string> = { wechat: '微信支付', alipay: '支付宝', offline: '对公转账' }

/** 资金流水「类型」（钱包流水 + 卖出收入台账，表格列） */
export const TX_TYPE_LABEL: Record<string, string> = {
  recharge: '充值',
  consume: '消费',
  refund: '退款',
  gift: '赠送',
  income_transfer: '收入转入',
  adjust_up: '调账',
  adjust_down: '调账',
  freeze: '退款冻结',
  unfreeze: '退款解冻',
  dispute_return: '争议退款',
  void_return: '关联交易退回',
  deal_posting: '卖出入账',
  release: '观察期届满转可用',
  transfer: '转入余额',
  request_hold: '结算申请占用',
  request_release: '结算申请退回',
  payout: '结算打款',
  reversal: '冲正',
  compensation: '补偿',
  deposit_in: '保证金转入',
  deposit_out: '保证金退回',
  adjustment: '调账',
}

/** 筛选下拉的类型选项（钱包与卖出收入分组） */
export const TX_TYPE_OPTIONS: { group: string; options: { label: string; value: string }[] }[] = [
  {
    group: '充值余额 / 赠送余额',
    options: [
      { label: '充值', value: 'recharge' },
      { label: '消费', value: 'consume' },
      { label: '退款', value: 'refund' },
      { label: '争议退款', value: 'dispute_return' },
      { label: '赠送', value: 'gift' },
      { label: '收入转入', value: 'income_transfer' },
      { label: '调账（调增）', value: 'adjust_up' },
      { label: '调账（调减）', value: 'adjust_down' },
      { label: '关联交易退回', value: 'void_return' },
      { label: '退款冻结', value: 'freeze' },
      { label: '退款解冻', value: 'unfreeze' },
    ],
  },
  {
    group: '卖出收入',
    options: [
      { label: '卖出入账', value: 'deal_posting' },
      { label: '观察期届满转可用', value: 'release' },
      { label: '转入余额', value: 'transfer' },
      { label: '结算打款', value: 'payout' },
      { label: '冲正', value: 'reversal' },
      { label: '调账', value: 'adjustment' },
    ],
  },
]

/** 资金流水「科目」 */
export function accountLabel(book: string, account: string): string {
  if (book === 'income') return account === 'pending' ? '卖出收入·待结算' : account === 'payable' ? '卖出收入·可用' : '卖出收入'
  switch (account) {
    case 'cash_refundable':
      return '充值余额'
    case 'cash_transferred':
      return '充值余额·收入转入'
    case 'gift':
      return '赠送余额'
    case 'frozen':
      return '退款处理中'
  }
  return account
}

export const TRANSFER_STATUS: Record<string, { label: string; color: string }> = {
  done: { label: '已到账', color: 'green' },
  pending_review: { label: '复核中', color: 'orange' },
  rejected: { label: '已驳回', color: 'red' },
}

/** 退款单阶段（等待在途结算 → 待财务审核（可退 ¥xx）→ 退款已发起） */
export const REFUND_STAGE: Record<string, string> = {
  settling: '等待在途结算',
  reviewing: '待财务审核',
  processing: '退款已发起',
  done: '已退款',
  rejected: '已驳回',
  canceled: '已取消',
}

/** 北京时间的日期 YYYY-MM-DD；offsetDays 为相对今天的偏移 */
export function bjDate(offsetDays = 0): string {
  const t = new Date(Date.now() + 8 * 3600_000 + offsetDays * 86400_000)
  return t.toISOString().slice(0, 10)
}

/** 用户输入的元 → 微元（number）。只接受非负、最多 2 位小数；非法返回 null。 */
export function parseYuanFen(input: string | number | undefined | null): number | null {
  if (input === undefined || input === null) return null
  const s = String(input).trim()
  if (!/^\d+(\.\d{1,2})?$/.test(s)) return null
  const m = yuanToMicro(s)
  if (m === null) return null
  return Number(m)
}

/** 微元 → 输入框里的元字符串（不带千分位） */
/** 向下取整到分（微元）：可退金额按分退，显示时也按分向下取，免得「此刻可退 ¥10.00」实际只能退 ¥9.99 */
export function floorFen(v: number): number {
  return Math.floor(v / 10_000) * 10_000
}

export function microToInput(v: number): string {
  const fen = Math.floor(v / 10_000)
  return (fen / 100).toFixed(2)
}

export const KYC_ENTERPRISE = (kyc: unknown) => kyc === 2 || kyc === 'enterprise'
export const KYC_ANY = (kyc: unknown) => kyc === 1 || kyc === 2 || kyc === 'individual' || kyc === 'enterprise'
