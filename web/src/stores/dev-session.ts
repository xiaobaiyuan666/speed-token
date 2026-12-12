/**
 * 仅开发环境：后端还没有会话接口时，用浏览器本地开关模拟登录态，方便各页面并行开发。
 * 生产构建里 import.meta.env.DEV 为 false，这段代码不会生效。
 *
 * 在浏览器控制台执行：
 *   localStorage.setItem('st-dev-user', 'buyer')    // 模拟已登录、未开通卖出
 *   localStorage.setItem('st-dev-user', 'seller')   // 模拟已登录、已开通卖出（企业实名）
 *   localStorage.setItem('st-dev-admin', 'ops')     // 模拟后台账号：ops / finance / super
 *   localStorage.removeItem('st-dev-user')          // 取消模拟，走真实接口
 */
import type { Account } from '@/api/console/account'
import type { Wallet } from '@/api/console/wallet'
import type { Staff } from '@/api/admin/auth'
import type { AdminRole } from '@/api/types'

function read(key: string): string | null {
  if (!import.meta.env.DEV) return null
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}

export function devUser(): { account: Account; wallet: Wallet } | null {
  const mode = read('st-dev-user')
  if (mode !== 'buyer' && mode !== 'seller') return null
  const seller = mode === 'seller'
  return {
    account: {
      id: '10001',
      phone: '138****5678',
      nickname: seller ? '云栈科技' : '开发用户',
      avatar_url: null,
      email: null,
      status: 'active',
      kyc_type: seller ? 2 : 0,
      kyc_status: seller ? 'APPROVED' : 'NONE',
      kyc_verified_at: null,
      can_sell: seller,
      sell_frozen_reason: null,
      created_at: '2026-11-01T10:00:00+08:00',
    },
    wallet: {
      cash_micros: 1_186_400_000,
      cash_refundable_micros: 1_000_000_000,
      cash_transferred_micros: 186_400_000,
      refundable_micros: 1_000_000_000,
      gift_micros: 100_000_000,
      frozen_micros: 0,
      debt_micros: 0,
      alert_threshold_micros: null,
      refund_settling: false,
      outflow_frozen: false,
      engine_budget_synced: true,
      income: seller
        ? {
            pending_micros: 3_210_500_000,
            payable_micros: 1_520_000_000,
            requested_micros: 0,
            settled_micros: 0,
            transferred_micros: 0,
            debt_micros: 0,
            deposit_micros: 0,
            transfer: {
              transferable_micros: 1_204_160_000,
              released_unstated_micros: 1_204_160_000,
              pending_transfers_micros: 0,
              in_statements_micros: 315_840_000,
              payable_micros: 1_520_000_000,
              daily_max_micros: 5_000_000_000,
              daily_used_micros: 0,
              daily_remaining_micros: 5_000_000_000,
              min_micros: 1_000_000,
            },
            hold_days: 8,
          }
        : null,
      updated_at: '2026-11-11T06:32:00Z',
    },
  }
}

export function devStaff(): Staff | null {
  const role = read('st-dev-admin') as AdminRole | null
  if (role !== 'ops' && role !== 'finance' && role !== 'super') return null
  const names: Record<AdminRole, string> = { ops: '运营-李娜', finance: '财务-王敏', super: '超管-张强' }
  return { id: '1', username: role, display_name: names[role], role, last_login_at: null, env_label: '开发' }
}
