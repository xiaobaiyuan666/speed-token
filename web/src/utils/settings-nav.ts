/**
 * 系统设置独立页（/admin/settings）的分区与旧地址重定向。
 * 旧地址：系统设置原是「用户管理」的页签 /admin/users?tab=settings&sub=all|automation|channels（待办、通知、书签里都有），
 * 路由层按下表转到新页的分区：sub=all 或不带 sub → 业务规则（原「按业务分组」，待复核的设置修改也在这里）。
 *
 * 旧版页签兼容规则
 * - 去掉「自动化」页签（内容与「运行监控 › 自动处理」相同）：旧地址 ?tab=automation 转到 /admin/system-status?tab=overview；
 * - 「访问凭证」页签并入「渠道」页底部：旧地址 ?tab=credentials 转到 ?tab=channels&section=credentials（定位到该区块）。
 */
export type SettingsTab = 'basic' | 'channels' | 'rules' | 'approval'

export const SETTINGS_TABS: { key: SettingsTab; title: string; sub: string }[] = [
  { key: 'basic', title: '基本信息', sub: '运营主体、收款账户、开票、备案' },
  { key: 'channels', title: '渠道', sub: '短信、支付、通知、邮件、内容安全，以及阿里云访问凭证' },
  { key: 'rules', title: '业务规则', sub: '交易、结算、风控等业务参数' },
  { key: 'approval', title: '审批与模块', sub: '单管理员模式、功能模块' },
]

/** 在「渠道」「基本信息」「审批与模块」页编辑的分组与设置项：业务规则页与全局搜索的「设置项」都不列 */
export const OWN_PAGE_GROUPS: ReadonlySet<string> = new Set(['sms', 'pay_online', 'alert', 'site', 'guard', 'email', 'approval'])
export const OWN_PAGE_KEYS: ReadonlySet<string> = new Set(['operator_entity', 'offline_payee', 'platform_invoice_info', 'invoice_buyer_name', 'invoice_buyer_tax_id'])

/** 直达「系统设置 › 业务规则」里某一项的地址（展开所在分组并高亮；edit 为 true 时直接打开修改） */
export function settingRuleLink(key: string, edit = false): { path: string; query: Record<string, string> } {
  return { path: '/admin/settings', query: { tab: 'rules', key, ...(edit ? { edit: '1' } : {}) } }
}

/** 运行监控里「自动处理」页签（SystemStatus.vue；utils/admin-nav.ts SYSTEM_STATUS_TABS 的 overview） */
export const AUTOMATION_TARGET = { path: '/admin/system-status', tab: 'overview' } as const
/** 渠道页底部「访问凭证」区块的定位参数（?section=） */
export const CREDENTIALS_SECTION = 'credentials'

type Target = { path: string; query: Record<string, string> }

const first = (v: unknown): string => (Array.isArray(v) ? (typeof v[0] === 'string' ? v[0] : '') : typeof v === 'string' ? v : '')

/** 已去掉的页签 → 新地址；仍在的页签返回 null。rest 是要保留的其余参数 */
function retiredTab(tab: string, rest: Record<string, string>): Target | null {
  if (tab === 'automation') return { path: AUTOMATION_TARGET.path, query: { tab: AUTOMATION_TARGET.tab } }
  if (tab === 'credentials') return { path: '/admin/settings', query: { ...rest, tab: 'channels', section: CREDENTIALS_SECTION } }
  return null
}

const LEGACY_SUB: Record<string, string> = { all: 'rules', automation: 'automation', channels: 'channels' }

/** /admin/users 的地址栏参数是旧的系统设置页签时，返回新地址；否则 null */
export function legacySettingsTarget(query: Record<string, unknown>): Target | null {
  if (first(query.tab) !== 'settings') return null
  const rest: Record<string, string> = {}
  for (const [k, v] of Object.entries(query)) if (k !== 'tab' && k !== 'sub' && first(v)) rest[k] = first(v)
  const tab = LEGACY_SUB[first(query.sub)] ?? 'rules'
  return retiredTab(tab, rest) ?? { path: '/admin/settings', query: { ...rest, tab } }
}

/** /admin/settings?tab= 是已去掉的页签（automation、credentials）时返回新地址，否则 null（Settings.vue 进页时调用） */
export function retiredSettingsTarget(query: Record<string, unknown>): Target | null {
  const rest: Record<string, string> = {}
  for (const [k, v] of Object.entries(query)) if (k !== 'tab' && k !== 'section' && first(v)) rest[k] = first(v)
  return retiredTab(first(query.tab), rest)
}
