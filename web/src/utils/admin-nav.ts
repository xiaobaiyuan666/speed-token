/**
 * 管理端页面拆分与合并后的旧地址重定向。纯函数，便于 node --test；路由 beforeEnter 与页内 watch 调用。
 * 旧地址都在待办、员工通知、书签里，必须能打开：
 * - /admin/users?tab=staff|audit            → /admin/staff?tab=staff|audit（后台账号与审计）
 * - /admin/users?tab=content                → /admin/content?tab=content（公告与协议）
 * - /admin/users?tab=settings&sub=…         → /admin/settings（utils/settings-nav.ts legacySettingsTarget）
 * - /admin/status-incidents                 → /admin/content?tab=incidents
 * - /admin/automation?tab=…                 → /admin/system-status?tab=…（同名页签）
 * - /admin/settings?tab=automation          → /admin/system-status?tab=overview（系统设置移除「自动化」页签）
 * - /admin/overview?tab=engine              → /admin/system-status?tab=engine
 * - /admin/trust-appeals?tab=<状态>&…       → /admin/seller-grades?tab=appeals&status=<状态>&…（旧 ?open= 记为 ?id=）
 * - /admin/users?tab=adjustments&status=…   → /admin/adjustments?status=…（调账记录独立成菜单项）
 * - /admin/users?tab=contacts               → /admin/contacts（用户留言独立成页，有待办时显示在「交易与售后」）
 * 其余参数原样带过去。调账记录（财务）、用户留言（运营）传入当前角色且没有该页权限时停在「用户」页（去掉 tab），不跳到无权限提示。
 */
// 不 import 其他模块（node --test 认不了无扩展名的相对路径）；tab=settings 由调用方先交给 settings-nav.ts legacySettingsTarget

export type NavTarget = { path: string; query: Record<string, string> }

const first = (v: unknown): string => (Array.isArray(v) ? (typeof v[0] === 'string' ? v[0] : '') : typeof v === 'string' ? v : '')

/** 去掉指定参数后的其余参数（空值丢弃） */
function rest(query: Record<string, unknown>, drop: string[]): Record<string, string> {
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(query)) if (!drop.includes(k) && first(v)) out[k] = first(v)
  return out
}

/** 「用户」页保留的页签（调账记录、用户留言移出成独立页，旧页签由 legacyUsersTarget 转过去） */
export const USERS_TABS = ['users', 'logs'] as const
/** 后台账号与审计的页签 */
export const STAFF_TABS = ['staff', 'audit'] as const
/** 公告与协议的页签 */
export const CONTENT_TABS = ['content', 'incidents'] as const
/** 运行状态的页签：引擎与对账 + 自动处理概况、复核申请、处理记录（删除抽查页签） */
export const SYSTEM_STATUS_TABS = ['engine', 'overview', 'reviews', 'log'] as const
/** 卖家等级与申诉的页签 */
export const SELLER_TRUST_TABS = ['grades', 'appeals'] as const

/** 从「用户」页拆出的独立页所需角色（与 routes.ts meta.roles 一致；超管都能进） */
const SPLIT_PAGE_ROLES: Record<'adjustments' | 'contacts', readonly string[]> = { adjustments: ['finance'], contacts: ['ops'] }

/**
 * /admin/users 的旧页签（后台账号、审计日志、公告与协议、调账记录、用户留言）→ 新地址；仍属「用户」页的返回 null。系统设置旧页签见 legacySettingsTarget。
 * role：当前后台角色（可省略，省略时不做权限判断）。调账记录 / 用户留言没有权限的，停在「用户」页并去掉 tab。
 */
export function legacyUsersTarget(query: Record<string, unknown>, role?: string | null): NavTarget | null {
  const tab = first(query.tab)
  if (tab === 'staff' || tab === 'audit') return { path: '/admin/staff', query: { ...rest(query, ['tab']), tab } }
  if (tab === 'content') return { path: '/admin/content', query: { ...rest(query, ['tab']), tab: 'content' } }
  if (tab === 'adjustments' || tab === 'contacts') {
    if (role != null && role !== 'super' && !SPLIT_PAGE_ROLES[tab].includes(role)) return { path: '/admin/users', query: rest(query, ['tab']) }
    return { path: `/admin/${tab}`, query: rest(query, ['tab']) }
  }
  return null
}

export function statusIncidentsTarget(query: Record<string, unknown>): NavTarget {
  return { path: '/admin/content', query: { ...rest(query, ['tab']), tab: 'incidents' } }
}

export function automationTarget(query: Record<string, unknown>): NavTarget {
  const tab = first(query.tab)
  return { path: '/admin/system-status', query: { ...rest(query, ['tab']), tab: (SYSTEM_STATUS_TABS as readonly string[]).includes(tab) ? tab : 'overview' } }
}

/**
 * 「系统设置 › 自动化」页签取消（内容与运行监控 › 自动处理相同），旧地址 /admin/settings?tab=automation → /admin/system-status?tab=overview；
 * 其余页签留在系统设置返回 null。其余参数原样带过去。
 */
export function settingsAutomationTarget(query: Record<string, unknown>): NavTarget | null {
  if (first(query.tab) !== 'automation') return null
  return { path: '/admin/system-status', query: { ...rest(query, ['tab']), tab: 'overview' } }
}

/** /admin/overview?tab=engine → 运行状态；其余（大盘）留在原页返回 null */
export function overviewEngineTarget(query: Record<string, unknown>): NavTarget | null {
  if (first(query.tab) !== 'engine') return null
  return { path: '/admin/system-status', query: { ...rest(query, ['tab']), tab: 'engine' } }
}

export function trustAppealsTarget(query: Record<string, unknown>): NavTarget {
  const q = rest(query, ['tab', 'open', 'status'])
  const status = first(query.tab) || first(query.status)
  const id = first(query.id) || first(query.open)
  return { path: '/admin/seller-grades', query: { ...q, tab: 'appeals', ...(status ? { status } : {}), ...(id ? { id } : {}) } }
}
