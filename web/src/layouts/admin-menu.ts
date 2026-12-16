/* 管理端菜单按角色过滤。模块启用、有待办或多人模式下需要常驻的项从「更多」移至所属分组。 */
import type { AdminRole } from '../api/types'

/** 可开关的功能模块（与 api/admin/auth.ts AdminModule、后端 admin/modules.go 一致） */
export type AdminModuleKey = 'procurement' | 'accounting' | 'bank_files' | 'account_links' | 'cases'

/** 功能模块开关的界面名称与说明（系统设置 › 审批与模块） */
export const ADMIN_MODULES: { key: AdminModuleKey; title: string; hint: string }[] = [
  { key: 'procurement', title: '平台采购与供应商', hint: '平台采购单、付款与对账，供应商入驻审核' },
  { key: 'accounting', title: '会计分录', hint: '记账凭证、月度结账与导出' },
  { key: 'bank_files', title: '银行文件', hint: '网银代发文件导出、回单与流水导入' },
  { key: 'account_links', title: '关联账户', hint: '疑似关联账户的确认与排除' },
  { key: 'cases', title: '违约认定', hint: '对卖家违约行为立案、取证与出具结论' },
]

export interface AdminMenuItem {
  path: string
  title: string
  /** 图标组件名，如 IconDashboard */
  icon: string
  roles?: AdminRole[]
  /** 收在「更多」里；有待办时显示到这个分组 */
  fold?: string
  /** 只在条件满足时显示：setup = 上线准备未完成 */
  onlyWhen?: 'setup'
  /** 所属功能模块：模块打开时常驻 fold 分组 */
  module?: AdminModuleKey
  /** 回到 fold 分组时排在这一项之后（回到原位置）；不填或该项不可见时排在分组末尾 */
  after?: string
  /** 多人模式（非单管理员）下常驻 fold 分组：其待办（如须另一人审批的等级调整）不在侧栏角标里，收起会没有提示 */
  pinMulti?: boolean
}

export interface AdminMenuGroup {
  group: string
  items: AdminMenuItem[]
}

export const MORE_GROUP = '更多'

export const ADMIN_MENU: AdminMenuGroup[] = [
  {
    group: '首页',
    items: [
      { path: '/admin/workbench', title: '工作台', icon: 'IconDashboard' },
      { path: '/admin/setup', title: '上线准备', icon: 'IconSchedule', roles: ['super'], onlyWhen: 'setup' },
    ],
  },
  {
    group: '市场管理',
    items: [
      { path: '/admin/reviews', title: '挂牌管理', icon: 'IconCheckCircle', roles: ['ops'] },
      { path: '/admin/models', title: '模型与价格', icon: 'IconApps', roles: ['ops', 'finance'] },
    ],
  },
  {
    group: '交易与售后',
    items: [
      { path: '/admin/disputes', title: '争议处理', icon: 'IconMindMapping', roles: ['ops', 'finance'] },
    ],
  },
  {
    group: '财务与结算',
    items: [
      { path: '/admin/recharge-orders', title: '充值与退款', icon: 'IconStorage', roles: ['finance'] },
      { path: '/admin/settlements', title: '结算与打款', icon: 'IconSwap', roles: ['finance'], pinMulti: true },
      { path: '/admin/adjustments', title: '调账记录', icon: 'IconEdit', roles: ['finance'] },
    ],
  },
  {
    group: '用户与卖家',
    items: [
      { path: '/admin/users', title: '用户与调用', icon: 'IconUser' },
    ],
  },
  {
    group: '自营与采购',
    items: [
      { path: '/admin/managed-accounts', title: '托管账号', icon: 'IconUserAdd', roles: ['super'] },
      { path: '/admin/upstream-platforms', title: '上游平台', icon: 'IconCloud', roles: ['super'] },
    ],
  },
  {
    group: '运营',
    items: [
      { path: '/admin/promotions', title: '营销活动', icon: 'IconGift', roles: ['ops', 'finance'] },
      { path: '/admin/content', title: '公告与协议', icon: 'IconNotification', roles: ['ops'] },
    ],
  },
  {
    group: '风控与安全',
    items: [
      { path: '/admin/risk', title: '风控事件', icon: 'IconBug', roles: ['ops', 'finance'] },
      { path: '/admin/content-safety', title: '内容安全', icon: 'IconSafe', roles: ['ops'] },
    ],
  },
  {
    group: '系统',
    items: [
      { path: '/admin/settings', title: '系统设置', icon: 'IconSettings', roles: ['super'] },
      { path: '/admin/staff', title: '后台账号与审计', icon: 'IconLock', roles: ['super'] },
      { path: '/admin/system-status', title: '运行监控', icon: 'IconDesktop', roles: ['ops', 'finance'] },
    ],
  },
  {
    group: MORE_GROUP,
    items: [
      { path: '/admin/kyc', title: '实名审核', icon: 'IconIdcard', roles: ['ops'], fold: '市场管理' },
      { path: '/admin/contacts', title: '用户留言', icon: 'IconMessage', roles: ['ops'], fold: '交易与售后' },
      { path: '/admin/buyer-invoices', title: '发票管理', icon: 'IconFile', roles: ['finance'], fold: '财务与结算' },
      // 多人模式下常驻：待审批的等级调整须由发起人以外的人审批，这类待办不进侧栏角标；回到原分组时仍排在「用户」之后
      { path: '/admin/seller-grades', title: '卖家等级与申诉', icon: 'IconTrophy', roles: ['ops'], fold: '用户与卖家', after: '/admin/users', pinMulti: true },
      { path: '/admin/procurement', title: '平台采购', icon: 'IconArchive', roles: ['ops', 'finance'], fold: '自营与采购', module: 'procurement' },
      { path: '/admin/suppliers', title: '供应商入驻', icon: 'IconUserGroup', roles: ['ops', 'finance'], fold: '自营与采购', module: 'procurement' },
      { path: '/admin/accounting', title: '会计分录', icon: 'IconBook', roles: ['finance'], fold: '财务与结算', module: 'accounting' },
      { path: '/admin/bank-files', title: '银行文件', icon: 'IconDriveFile', roles: ['finance'], fold: '财务与结算', module: 'bank_files' },
      { path: '/admin/account-links', title: '关联账户', icon: 'IconLink', roles: ['ops', 'finance'], fold: '风控与安全', module: 'account_links' },
      { path: '/admin/cases', title: '违约认定', icon: 'IconStamp', roles: ['ops'], fold: '风控与安全', module: 'cases' },
    ],
  },
]

export interface MenuContext {
  hasRole: (roles?: AdminRole[]) => boolean
  /** 侧栏角标：该菜单下的待办数 */
  countFor: (path: string) => number
  /** 上线准备还有未完成项 */
  setupPending: boolean
  /** 功能模块是否打开（不传 = 全部关闭） */
  moduleOn?: (m: AdminModuleKey) => boolean
  /** 单管理员模式（不传按单管理员处理；AdminLayout 按登录信息传入）。多人模式下 pinMulti 的项常驻所属分组 */
  singleAdmin?: boolean
}

/**
 * 按角色、待办、上线准备、功能模块得到要显示的菜单：「更多」里所属模块已打开、有待办或多人模式下常驻（pinMulti）的项移到所属分组（有 after 的回到原位置，否则在末尾）；「更多」没有剩余项时不显示该组。
 * 返回的组顺序与 ADMIN_MENU 一致，「更多」恒在最后。
 */
export function buildAdminMenu(ctx: MenuContext, menu: AdminMenuGroup[] = ADMIN_MENU): AdminMenuGroup[] {
  const visible = (m: AdminMenuItem) => ctx.hasRole(m.roles) && (m.onlyWhen !== 'setup' || ctx.setupPending)
  const more = menu.find((g) => g.group === MORE_GROUP)?.items.filter(visible) ?? []
  const multi = ctx.singleAdmin === false
  const promoted = more.filter(
    (m) => m.fold && ((m.module && ctx.moduleOn?.(m.module)) || ctx.countFor(m.path) > 0 || (multi && m.pinMulti)),
  )
  const out: AdminMenuGroup[] = []
  for (const g of menu) {
    if (g.group === MORE_GROUP) continue
    const items = g.items.filter(visible)
    for (const m of promoted.filter((x) => x.fold === g.group)) {
      // 有 after 的回到原位置；其余排在分组末尾（实名审核、发票管理原本就在分组末尾，按「更多」里的顺序追加即原顺序）
      const at = m.after ? items.findIndex((x) => x.path === m.after) : -1
      if (at >= 0) items.splice(at + 1, 0, m)
      else items.push(m)
    }
    if (items.length) out.push({ group: g.group, items })
  }
  const rest = more.filter((m) => !promoted.includes(m))
  if (rest.length) out.push({ group: MORE_GROUP, items: rest })
  return out
}

/** 不在菜单里的页面高亮哪一项（路由 meta.menu 优先；这里兜底） */
export const MENU_ALIAS: Record<string, string> = { '/admin/overview': '/admin/workbench' }

/**
 * 侧栏角标的路径归并：待办落点仍可能是旧地址（旧通知、未改的落点），按新菜单归到所在页。
 * 新旧页面合并后，旧地址的待办数记到新菜单项上。
 */
export const MENU_PATH_MERGE: Record<string, string> = {
  '/admin/trust-appeals': '/admin/seller-grades',
  '/admin/automation': '/admin/system-status',
  '/admin/status-incidents': '/admin/content',
}

/** 只整理已经过权限和模块过滤的菜单。待办、多人审批和首页入口不用展开分组。 */
export function compactAdminMenu(groups: AdminMenuGroup[], countFor: (path: string) => number, singleAdmin: boolean) {
  const primary: AdminMenuItem[] = []
  const sections: AdminMenuGroup[] = []
  for (const group of groups) {
    const rest: AdminMenuItem[] = []
    for (const item of group.items) {
      if (group.group === '首页' || countFor(item.path) > 0 || (item.pinMulti && !singleAdmin)) primary.push(item)
      else rest.push(item)
    }
    if (rest.length === 1) primary.push(rest[0])
    else if (rest.length) sections.push({ group: group.group, items: rest })
  }
  return { primary, sections }
}
