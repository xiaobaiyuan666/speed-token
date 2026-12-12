/* 买家与卖家共用账号，按工作台分别生成菜单。卖家子页面由 sections.ts 映射到所属菜单，访问权限由路由守卫校验。 */
import type { Component } from 'vue'
import {
  IconApps,
  IconDashboard,
  IconExclamationCircle,
  IconFile,
  IconIdcard,
  IconList,
  IconSafe,
  IconFolder,
  IconUserGroup,
  IconHistory,
  IconCompass,
  IconGift,
  IconHome,
  IconUser,
  IconRobot,
  IconThunderbolt,
} from '@arco-design/web-vue/es/icon'
import type { AdminRole } from '@/api/types'

export interface MenuItem {
  path: string
  title: string
  icon: Component
  roles?: AdminRole[]
  /** 卖家中心：未开通卖出时置灰 */
  sellGated?: boolean
  /** 卖家中心：只给平台供应商 / 只给还不是供应商的 */
  supplier?: 'only' | 'not'
  /** 卖家中心：右侧角标（收到的争议待回应数、认定程序待申诉数；all-disputes = 两者之和，「争议与申诉」菜单用） */
  badge?: 'disputes' | 'cases' | 'all-disputes'
  /** 卖家中心：只在有相关记录时显示（cases：有过已披露的认定程序） */
  onlyWith?: 'cases'
}

export interface MenuGroup {
  group: string
  items: MenuItem[]
}

export type MenuEntry = MenuItem | MenuGroup

export const isGroup = (e: MenuEntry): e is MenuGroup => 'group' in e

export const BUYER_MENU: MenuEntry[] = [
  {
    group: '常用',
    items: [
      { path: '/me', title: '总览', icon: IconHome },
      { path: '/start', title: '快速开始', icon: IconThunderbolt }, // 评估 B8
      { path: '/hall', title: '模型', icon: IconApps },
      { path: '/buy/keys', title: 'API Key', icon: IconSafe },
      { path: '/buy/usage', title: '用量明细', icon: IconHistory },
    ],
  },
  {
    group: '工具',
    items: [
      { path: '/playground', title: '在线体验', icon: IconRobot },
      { path: '/buy/projects', title: '项目', icon: IconFolder },
      { path: '/buy/disputes', title: '争议记录', icon: IconExclamationCircle },
      { path: '/buy/routing', title: '路由配置', icon: IconCompass },
    ],
  },
  {
    group: '账户',
    items: [
      { path: '/wallet', title: '钱包', icon: IconGift },
      { path: '/account', title: '账号', icon: IconIdcard },
      { path: '/invite', title: '邀请好友', icon: IconUserGroup },
    ],
  },
]

export const SELLER_MENU: MenuEntry[] = [
  { path: '/sell', title: '卖家概览', icon: IconHome },
  { path: '/sell/listings', title: '我的挂牌', icon: IconList, sellGated: true },
  { path: '/sell/statements', title: '收入与结算', icon: IconFile, sellGated: true },
  { path: '/sell/quality', title: '质量与等级', icon: IconDashboard, sellGated: true },
  { path: '/sell/disputes', title: '争议与申诉', icon: IconExclamationCircle, sellGated: true, badge: 'all-disputes' },
  { path: '/sell/profile', title: '卖家资料', icon: IconUser },
]
