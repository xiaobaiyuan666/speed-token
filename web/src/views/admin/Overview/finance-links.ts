/**
 * 运行监控 › 运行与对账的「财务口径」入口（最小改）。
 * 运行与对账核对的是调用、计费与引擎记录是否一致（技术口径）；金额收支、结算、调账与记账按财务口径分散在下列页面，
 * 在这里集中给出入口，不改各页的位置与菜单。按角色过滤：运营只看到运营总览，财务、超管看到全部；会计分录只在功能模块打开时出现。
 */
import type { AdminRole } from '../../../api/types'

export interface FinanceLink {
  to: string
  label: string
  /** 悬停说明 */
  hint: string
}

export function financeLinks(hasRole: (roles?: AdminRole[]) => boolean, accountingOn: boolean): FinanceLink[] {
  const out: FinanceLink[] = [{ to: '/admin/overview', label: '运营总览', hint: '成交额、平台收入与用户、卖家趋势' }]
  if (!hasRole(['finance'])) return out
  out.push(
    { to: '/admin/recharge-orders', label: '充值与退款', hint: '充值入账、补单、原路退回与退款' },
    { to: '/admin/settlements?tab=statements', label: '对账单', hint: '卖家对账单与异议（结算与打款）' },
    { to: '/admin/settlements?tab=entries', label: '结算流水', hint: '卖出收入的结算与打款流水' },
    { to: '/admin/adjustments', label: '调账记录', hint: '余额与卖出收入的调账单' },
  )
  if (accountingOn) out.push({ to: '/admin/accounting', label: '会计分录', hint: '记账凭证、月度结账与导出' })
  return out
}
