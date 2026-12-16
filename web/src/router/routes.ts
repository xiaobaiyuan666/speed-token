/**
 * 按访问区域和工作台组织路由。
 * 每个页面一个视图文件 views/<区域>/<页面>.vue，区域：public（游客可看）、user（买家端与卖家中心）、admin（管理端）。
 * 用户侧两个工作台共用一个布局 UserLayout，按 meta.workspace 切换侧栏与顶栏标识。
 * meta 字段含义见 router/meta.d.ts。
 */
import type { LocationQuery, RouteLocationRaw, RouteRecordRaw } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useWorkbenchStore, WORKSPACE_HOME } from '@/stores/workbench'
// 三个布局懒加载：游客首屏不再带上管理端框架；同一布局的多条路由共用一个异步包
const AuthLayout = () => import('@/layouts/AuthLayout.vue')
const UserLayout = () => import('@/layouts/UserLayout.vue')
const AdminLayout = () => import('@/layouts/AdminLayout.vue')
import { legacySettingsTarget, retiredSettingsTarget } from '@/utils/settings-nav'
import { automationTarget, legacyUsersTarget, overviewEngineTarget, settingsAutomationTarget, statusIncidentsTarget, trustAppealsTarget } from '@/utils/admin-nav'

const authRoutes: RouteRecordRaw[] = [
  {
    path: '/login',
    name: 'login',
    component: () => import('@/views/public/Login.vue'),
    meta: { pageId: 'P01', title: '登录', access: 'guest', authAside: true },
  },
  {
    // 平台托管账号：管理端「托管账号 › 进入卖家中心」的一次性交接码换会话
    path: '/auth/handoff',
    name: 'auth-handoff',
    component: () => import('@/views/public/Handoff.vue'),
    meta: { title: '进入卖家中心', access: 'guest' },
  },
  {
    path: '/register',
    name: 'register',
    component: () => import('@/views/public/Register.vue'),
    meta: { pageId: 'P01', title: '注册', access: 'guest', authAside: true },
  },
  {
    path: '/forgot',
    name: 'forgot',
    component: () => import('@/views/public/ForgotPassword.vue'),
    meta: { pageId: 'P01', title: '找回密码', access: 'guest', authAside: true },
  },
  {
    path: '/admin/login',
    name: 'admin-login',
    component: () => import('@/views/admin/Login.vue'),
    meta: { pageId: 'P01', title: '管理端登录', access: 'guest', authAside: false, adminAuth: true },
  },
]

/** 带上原查询串（去掉若干键）的重定向目标 */
function moveTo(path: string, query: LocationQuery, drop: string[] = [], extra: Record<string, string> = {}): RouteLocationRaw {
  const q: LocationQuery = { ...query }
  for (const k of drop) delete q[k]
  return { path, query: { ...q, ...extra } }
}

/**
 * 买家端（默认工作台）。模型列表（/hall，原交易大厅）、模型详情游客可看：游客用框架 B，登录后用买家端框架 C。
 * 旧链接（站内信、书签）里指向已移到卖家中心的页签，在 beforeEnter 里重定向：
 *   /buy/disputes?tab=received → /sell/disputes；/wallet?tab=transfers、?action=transfer → /sell/statements（收入与结算）；
 *   /account?tab=payout、?action=sign-seller-agreement → /sell/profile。
 *   /account?tab=invoice → /wallet?tab=bills&section=invoice（开票信息并入钱包「账单与发票」）。
 */
const buyerRoutes: RouteRecordRaw[] = [
  {
    path: '/hall',
    name: 'hall',
    component: () => import('@/views/public/Hall.vue'),
    // 路径仍是 /hall，标题、面包屑改叫「模型」
    meta: { pageId: 'P02', title: '模型市场', access: 'guest', workspace: 'buyer' },
  },
  {
    path: '/hall/:modelCode',
    name: 'model-detail',
    component: () => import('@/views/public/ModelDetail.vue'),
    meta: { pageId: 'P03', title: '模型详情', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型市场', '模型详情'] },
  },
  {
    path: '/me',
    name: 'overview',
    component: () => import('@/views/user/Overview.vue'),
    meta: { pageId: 'P04', title: '总览', access: 'user', workspace: 'buyer' },
  },
  {
    path: '/start',
    name: 'quick-start',
    component: () => import('@/views/user/Start.vue'),
    meta: { pageId: 'P40', title: '快速开始', access: 'user', workspace: 'buyer', breadcrumb: ['常用', '快速开始'] },
  },
  // Playground（多轮对话、参数调节、最多 3 栏对比；用平台为买家建的专用 Key 调用，按正常价格计费）
  {
    path: '/playground',
    name: 'playground',
    component: () => import('@/views/user/Playground.vue'),
    meta: { pageId: 'PG01', title: '在线体验', access: 'user', workspace: 'buyer', breadcrumb: ['常用', '在线体验'], desktopHint: '建议在电脑端操作' },
  },
  {
    path: '/buy/keys',
    name: 'buy-keys',
    component: () => import('@/views/user/ApiKeys.vue'),
    meta: { pageId: 'P05', title: 'API Key', access: 'user', workspace: 'buyer', breadcrumb: ['常用', 'API Key'] },
  },
  // 项目（轻量团队管控：按项目分 Key、设周期预算与策略，用量按项目看）
  {
    path: '/buy/projects',
    name: 'buy-projects',
    component: () => import('@/views/user/Projects.vue'),
    meta: { pageId: 'PJ01', title: '项目', access: 'user', workspace: 'buyer', breadcrumb: ['工具', '项目'] },
  },
  {
    path: '/buy/usage',
    name: 'buy-usage',
    component: () => import('@/views/user/Usage.vue'),
    meta: { pageId: 'P06', title: '用量明细', access: 'user', workspace: 'buyer', breadcrumb: ['常用', '用量明细'] },
  },
  {
    path: '/buy/routing',
    name: 'buy-routing',
    component: () => import('@/views/user/Routing.vue'),
    meta: { pageId: 'P07', title: '路由配置', access: 'user', workspace: 'buyer', breadcrumb: ['工具', '路由配置'] },
  },
  {
    path: '/buy/disputes',
    name: 'buy-disputes',
    component: () => import('@/views/user/Disputes.vue'),
    // 只有「我发起的」；原「我收到的」页签移到卖家中心 /sell/disputes
    beforeEnter: (to) => (to.query.tab === 'received' ? moveTo('/sell/disputes', to.query, ['tab']) : true),
    meta: { pageId: 'P08', title: '争议记录', access: 'user', workspace: 'buyer', breadcrumb: ['工具', '争议记录'] },
  },
  {
    path: '/wallet',
    name: 'wallet',
    component: () => import('@/views/user/Wallet.vue'),
    beforeEnter: (to) => {
      if (to.query.tab === 'transfers') return moveTo('/sell/statements', to.query, ['tab'], { tab: 'transfers' })
      if (to.query.action === 'transfer') return moveTo('/sell/statements', to.query, [], { tab: 'transfers' })
      return true
    },
    meta: { pageId: 'P14', title: '钱包', access: 'user', workspace: 'buyer', tabs: ['资金流水', '充值记录', '账单与发票'] },
  },
  {
    path: '/account',
    name: 'account',
    component: () => import('@/views/user/Account.vue'),
    beforeEnter: (to) => {
      if (to.query.tab === 'payout') return moveTo('/sell/profile', to.query, ['tab'], { tab: 'payout' })
      if (to.query.action === 'sign-seller-agreement') return moveTo('/sell/profile', to.query, ['tab'])
      // 开票信息并入钱包「账单与发票」页签，旧链接落到那里
      if (to.query.tab === 'invoice') return moveTo('/wallet', to.query, ['tab'], { tab: 'bills', section: 'invoice' })
      return true
    },
    meta: { pageId: 'P15', title: '账号', access: 'user', workspace: 'buyer', tabs: ['基本资料', '实名认证', '通知设置', '人工复核申请'] },
  },
  // 邀请好友（一级邀请，双方首次实付后得赠送余额）
  {
    path: '/invite',
    name: 'invite',
    component: () => import('@/views/user/Invite.vue'),
    meta: { pageId: 'PR01', title: '邀请好友', access: 'user', workspace: 'buyer', breadcrumb: ['账户', '邀请好友'] },
  },
]

/**
 * 卖家中心（路由前缀 /sell）。`sellGate`：未开通卖出（且未冻结）时守卫跳回 /sell 的开通引导；
 * /sell（卖家概览 / 开通引导）、/sell/profile（卖家资料）不设。卖出能力冻结的用户可只读查看各页。
 */
const sellerRoutes: RouteRecordRaw[] = [
  {
    path: '/sell',
    name: 'sell-home',
    component: () => import('@/views/user/SellerOverview.vue'),
    meta: { pageId: 'P26', title: '卖家概览', access: 'user', workspace: 'seller', breadcrumb: ['卖家中心', '卖家概览'] },
  },
  {
    path: '/sell/listings',
    name: 'sell-listings',
    component: () => import('@/views/user/MyListings.vue'),
    meta: { pageId: 'P09', title: '我的挂牌', access: 'user', workspace: 'seller', sellGate: true, breadcrumb: ['卖家中心', '我的挂牌'] },
  },
  // 旧站内信地址：/sell/listings/{id} → 我的挂牌；/sell/assets/new → 上架资产（静态路径优先于 :id）
  { path: '/sell/listings/:id', redirect: '/sell/listings' },
  { path: '/sell/assets/new', redirect: (to) => ({ path: '/sell/new', query: to.query }) },
  {
    path: '/sell/assets/:id',
    name: 'sell-asset',
    component: () => import('@/views/user/AssetDetail.vue'),
    meta: {
      pageId: 'P10',
      title: '资产详情',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/listings',
      breadcrumb: ['卖家中心', '我的挂牌', '资产详情'],
    },
  },
  {
    path: '/sell/new',
    name: 'sell-new',
    component: () => import('@/views/user/NewAsset.vue'),
    // 未开通时也跳回开通引导，不再显示表单
    meta: { pageId: 'P11', title: '上架资产', access: 'user', workspace: 'seller', sellGate: true, sellDraft: true, breadcrumb: ['卖家中心', '上架资产'], desktopHint: '建议在电脑端操作' },
  },
  {
    path: '/sell/assets/:id/edit',
    name: 'sell-asset-edit',
    component: () => import('@/views/user/NewAsset.vue'),
    meta: {
      pageId: 'P11',
      title: '编辑资产',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      desktopHint: '建议在电脑端操作',
      menu: '/sell/listings',
      breadcrumb: ['卖家中心', '我的挂牌', '编辑资产'],
    },
  },
  // 上游平台：静态路径 import 写在 :id 之前
  {
    path: '/sell/platforms',
    name: 'sell-platforms',
    component: () => import('@/views/user/Platforms.vue'),
    meta: { pageId: 'P44', title: '上游平台', access: 'user', workspace: 'seller', sellGate: true, menu: '/sell/listings', breadcrumb: ['卖家中心', '上游平台'] },
  },
  {
    path: '/sell/platforms/import',
    name: 'sell-platform-import',
    component: () => import('@/views/user/PlatformImport.vue'),
    meta: {
      pageId: 'P45',
      title: '导入上游平台',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      sellDraft: true,
      desktopHint: '建议在电脑端操作',
      menu: '/sell/listings',
      breadcrumb: ['卖家中心', '上游平台', '导入上游平台'],
    },
  },
  {
    path: '/sell/platforms/:id',
    name: 'sell-platform',
    component: () => import('@/views/user/PlatformDetail.vue'),
    meta: { pageId: 'P46', title: '上游平台详情', access: 'user', workspace: 'seller', sellGate: true, menu: '/sell/listings', breadcrumb: ['卖家中心', '上游平台', '平台详情'] },
  },
  {
    path: '/sell/statements',
    name: 'sell-statements',
    component: () => import('@/views/user/Statements.vue'),
    meta: {
      pageId: 'P12',
      title: '收入与结算',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '收入与结算'],
      desktopHint: '建议在电脑端操作',
      tabs: ['对账单', '结算申请', '转入记录', '收入流水'],
    },
  },
  {
    path: '/sell/quality',
    name: 'sell-quality',
    component: () => import('@/views/user/Quality.vue'),
    meta: {
      pageId: 'P13',
      title: '质量报告',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '质量报告'],
      tabs: ['质量概况', '验真与抽检'],
    },
  },
  // 原「卖出收入」并入「收入与结算」；旧地址重定向（?tab=transfers 转入记录，?tab=ledger 收入流水按科目，?action=transfer 照常打开转入弹窗）
  {
    path: '/sell/income',
    redirect: (to) => {
      if (to.query.tab === 'ledger') return moveTo('/sell/statements', to.query, ['tab'], { tab: 'flow', view: 'ledger' })
      return moveTo('/sell/statements', to.query, ['tab'], { tab: 'transfers' })
    },
  },
  {
    path: '/sell/supplier',
    name: 'sell-supplier',
    // 平台供应商：申请成为平台供应商、资料变更；站内信 supplier_application 的落地页
    component: () => import('@/views/user/Supplier.vue'),
    meta: {
      pageId: 'P35',
      title: '平台供应商',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '平台供应商'],
    },
  },
  {
    path: '/sell/purchase-orders',
    name: 'sell-purchase-orders',
    // 平台集中采购：待确认 / 执行中 / 已关闭
    component: () => import('@/views/user/PurchaseOrders.vue'),
    meta: {
      title: '平台采购单',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '平台采购', '平台采购单'],
      tabs: ['待确认', '执行中', '已关闭'],
    },
  },
  {
    path: '/sell/purchase-orders/:id',
    name: 'sell-purchase-order',
    // 站内信「平台采购单待确认 / 付款 / 状态变化」的落地页
    component: () => import('@/views/user/PurchaseOrderDetail.vue'),
    meta: {
      title: '平台采购单详情',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/purchase-orders',
      breadcrumb: ['卖家中心', '平台采购单', '详情'],
    },
  },
  {
    path: '/sell/po-deductions',
    name: 'sell-po-deductions',
    // 平台采购质量扣款：申辩期内 / 已申辩 / 已生效 / 全部
    component: () => import('@/views/user/PODeductions.vue'),
    meta: {
      title: '平台采购扣款',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/purchase-orders',
      breadcrumb: ['卖家中心', '平台采购', '质量扣款'],
    },
  },
  {
    path: '/sell/po-deductions/:id',
    name: 'sell-po-deduction',
    // 站内信 po_deduction 的落地页：申辩、确认、追偿记录
    component: () => import('@/views/user/PODeductionDetail.vue'),
    meta: {
      title: '平台采购扣款详情',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/purchase-orders',
      breadcrumb: ['卖家中心', '平台采购', '质量扣款', '详情'],
    },
  },
  {
    path: '/sell/po-statements',
    name: 'sell-po-statements',
    // 后付采购对账单：待确认 / 全部
    component: () => import('@/views/user/POStatements.vue'),
    meta: {
      title: '采购对账单',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/purchase-orders',
      breadcrumb: ['卖家中心', '平台采购', '采购对账单'],
    },
  },
  {
    path: '/sell/po-statements/:id',
    name: 'sell-po-statement',
    // 站内信 po_statement 的落地页：确认、提异议、发票与付款状态
    component: () => import('@/views/user/POStatementDetail.vue'),
    meta: {
      title: '采购对账单详情',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      menu: '/sell/purchase-orders',
      breadcrumb: ['卖家中心', '平台采购', '采购对账单', '详情'],
    },
  },
  {
    path: '/sell/profile',
    name: 'sell-profile',
    component: () => import('@/views/user/SellerProfile.vue'),
    meta: {
      pageId: 'P28',
      title: '卖家资料',
      access: 'user',
      workspace: 'seller',
      breadcrumb: ['卖家中心', '卖家资料'],
      tabs: ['开通状态与协议', '收款账户', '卖家开票信息'],
    },
  },
  {
    path: '/sell/disputes',
    name: 'sell-disputes',
    // 争议记录的卖家视图（原「我收到的」页签）；在侧栏「挂牌」组，带待回应角标
    component: () => import('@/views/user/Disputes.vue'),
    meta: {
      pageId: 'P08',
      title: '收到的争议',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '收到的争议'],
    },
  },
  {
    path: '/sell/cases',
    name: 'sell-cases',
    // 认定程序卖家页：看已披露的证据包、截止前申诉、结案后看结论；?id=cas_… 打开详情（站内信落点）。
    // 不加 sellGate：卖出冻结、关闭后也要能看证据和申诉
    component: () => import('@/views/user/SellCases.vue'),
    meta: { pageId: 'P42', title: '认定程序', access: 'user', workspace: 'seller', breadcrumb: ['卖家中心', '认定程序'] },
  },
  {
    path: '/sell/auto-reviews',
    name: 'sell-auto-reviews',
    // 「争议与申诉 › 人工复核申请」，与买家端「账号 › 人工复核申请」（/account?tab=auto-reviews，旧地址照常）同一份内容；
    // 卖家不用切到买家端就能对系统自动结论（验真驳回、自动暂停等）申请人工复核。不加 sellGate：冻结后也要能申请
    component: () => import('@/views/user/SellAutoReviews.vue'),
    meta: { title: '人工复核申请', access: 'user', workspace: 'seller', breadcrumb: ['卖家中心', '争议与申诉', '人工复核申请'] },
  },
]

/** 两个工作台共用的页面（不写 workspace：沿用上次所在的工作台布局） */
const sharedRoutes: RouteRecordRaw[] = [
  {
    path: '/messages',
    name: 'messages',
    component: () => import('@/views/user/Messages.vue'),
    meta: { pageId: 'P16', title: '消息中心', access: 'user' },
  },
]

/**
 * 帮助中心（帮助中心）：游客可看。不写 workspace：登录后沿用上次所在的工作台布局，游客用框架 B。
 */
const helpRoutes: RouteRecordRaw[] = [
  { path: '/help', redirect: '/help/billing' },
  {
    path: '/help/billing',
    name: 'help-billing',
    component: () => import('@/views/public/HelpBilling.vue'),
    meta: { pageId: 'H01', title: '计费细则', access: 'guest', breadcrumb: ['帮助中心', '计费细则'] },
  },
  // 站内开发者文档（游客可看；页面标题由文档页按小节覆盖为「页面名 - 开发者文档 - SpeedToken」）
  {
    path: '/docs/:slug?',
    name: 'docs',
    component: () => import('@/views/public/Docs.vue'),
    meta: { pageId: 'DOC01', title: '开发者文档', access: 'guest', breadcrumb: ['开发者文档'] },
  },
]

/**
 * 可信报告与卖家等级：报告页、卖家列表游客可看，挂在买家端框架（侧栏高亮「模型」）；
 * 方法说明与帮助中心一样不写 workspace。后端报告里的 methodology_url 固定为 /trust/methodology（静态路径优先于 :shortCode）。
 */
const trustRoutes: RouteRecordRaw[] = [
  {
    path: '/trust/methodology',
    name: 'trust-methodology',
    component: () => import('@/views/public/TrustMethodology.vue'),
    meta: { pageId: 'H02', title: '可信报告方法说明', access: 'guest', breadcrumb: ['帮助中心', '可信报告方法说明'] },
  },
  {
    path: '/trust/:shortCode',
    name: 'trust-report',
    component: () => import('@/views/public/TrustReport.vue'),
    meta: { pageId: 'P29', title: '可信报告', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '可信报告'] },
  },
  {
    // 涨价预告（游客可看）
    path: '/price-changes',
    name: 'price-changes',
    component: () => import('@/views/public/PriceChanges.vue'),
    meta: { pageId: 'PC01', title: '涨价预告', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '涨价预告'] },
  },
  {
    path: '/sellers',
    name: 'sellers',
    component: () => import('@/views/public/Sellers.vue'),
    meta: { pageId: 'P30', title: '卖家列表', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '卖家列表'] },
  },
  {
    path: '/sellers/:sellerRef',
    name: 'seller-storefront',
    component: () => import('@/views/public/Storefront.vue'),
    meta: { pageId: 'P30A', title: '卖家店铺', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '卖家列表', '卖家店铺'] },
  },
  // 全站状态页、模型对比（游客可看）
  {
    path: '/status',
    name: 'status',
    component: () => import('@/views/public/Status.vue'),
    meta: { pageId: 'CM01', title: '服务状态', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '服务状态'] },
  },
  {
    // 实时价格（精选模型卡片 + 近 48 小时折扣走势），顶栏「实时价格」
    path: '/pricing',
    name: 'pricing',
    component: () => import('@/views/public/Pricing.vue'),
    meta: { pageId: 'CM04', title: '实时价格', access: 'guest', workspace: 'buyer', breadcrumb: ['实时价格'] },
  },
  {
    path: '/compare',
    name: 'compare',
    component: () => import('@/views/public/Compare.vue'),
    meta: { pageId: 'CM02', title: '模型对比', access: 'guest', workspace: 'buyer', menu: '/hall', breadcrumb: ['模型', '模型对比'] },
  },
  {
    path: '/sell/grade',
    name: 'sell-grade',
    component: () => import('@/views/user/SellerGrade.vue'),
    meta: {
      pageId: 'P31',
      title: '我的等级',
      access: 'user',
      workspace: 'seller',
      sellGate: true,
      breadcrumb: ['卖家中心', '我的等级'],
      tabs: ['等级与指标', '我的申诉'],
    },
  },
  {
    // 卖家经营分析（路由份额、同模型价格位置、失败原因、收入趋势；?days=7|30&model=…&listing=lst_…）
    path: '/sell/analytics',
    name: 'sell-analytics',
    component: () => import('@/views/user/SellerAnalytics.vue'),
    meta: { title: '经营分析', access: 'user', workspace: 'seller', sellGate: true, breadcrumb: ['卖家中心', '经营分析'] },
  },
]

/** 管理端（侧栏 9 组 + 折叠的「更多」，见 layouts/admin-menu.ts；角色白名单按权限矩阵，超管恒可见） */
const adminRoutes: RouteRecordRaw[] = [
  {
    path: '/admin/workbench',
    name: 'admin-workbench',
    // 工作台：上线准备进度、今日待处理、经营数据、系统状态；全部待处理 / 我发起、等别人 / 我的审批；登录后的首页
    // 「系统自动处理记录」页签取消，旧地址 ?tab=auto 转到运行监控 › 处理记录（Workbench.vue 内也兜底）
    component: () => import('@/views/admin/Workbench.vue'),
    beforeEnter: (to) => (to.query.tab === 'auto' ? { path: '/admin/system-status', query: { tab: 'log' } } : true),
    meta: { title: '工作台', access: 'admin', tabs: ['全部待处理', '我发起、等别人', '我的审批'] },
  },
  {
    path: '/admin/overview',
    name: 'admin-overview',
    component: () => import('@/views/admin/Overview.vue'),
    // 「引擎与对账」移到运行状态，旧地址 ?tab=engine 重定向
    beforeEnter: (to) => overviewEngineTarget(to.query) ?? true,
    meta: { pageId: 'P17', title: '运营总览', access: 'admin', tabs: ['大盘'] },
  },
  {
    path: '/admin/reviews',
    name: 'admin-reviews',
    component: () => import('@/views/admin/Reviews.vue'),
    meta: { pageId: 'P18', title: '挂牌管理', access: 'admin', roles: ['ops'], tabs: ['在售', '待审核', '已暂停', '已驳回与下架'] }, // 兼容旧版上架审核入口
  },
  {
    path: '/admin/kyc',
    name: 'admin-kyc',
    component: () => import('@/views/admin/Kyc.vue'),
    meta: { pageId: 'P19', title: '实名审核', access: 'admin', roles: ['ops'], tabs: ['待审核', '待补充', '已通过', '已驳回', '已失效'] },
  },
  {
    path: '/admin/models',
    name: 'admin-models',
    component: () => import('@/views/admin/Models.vue'),
    // 财务只能进「服务费率」页签
    meta: { pageId: 'P20', title: '模型与价格', access: 'admin', roles: ['ops', 'finance'], tabs: ['模型目录', '待收录模型', '模型价格表', '服务费率'] },
  },
  {
    path: '/admin/recharge-orders',
    name: 'admin-recharge-orders',
    component: () => import('@/views/admin/RechargeOrders.vue'),
    meta: {
      pageId: 'P21',
      title: '充值与退款',
      access: 'admin',
      roles: ['finance'],
      tabs: ['全部', '异常待处理', '对公待入账', '退款审核'],
    },
  },
  {
    path: '/admin/settlements',
    name: 'admin-settlements',
    component: () => import('@/views/admin/Settlements.vue'),
    meta: {
      pageId: 'P22',
      title: '结算与打款',
      access: 'admin',
      roles: ['finance'],
      tabs: ['结算申请', '对账单', '结算流水', '收款账户核验', '转入待复核'],
    },
  },
  {
    path: '/admin/disputes',
    name: 'admin-disputes',
    component: () => import('@/views/admin/Disputes.vue'),
    // 财务只读
    meta: { pageId: 'P23', title: '争议处理', access: 'admin', roles: ['ops', 'finance'] },
  },
  {
    path: '/admin/users',
    name: 'admin-users',
    // 系统设置独立成页，旧地址 ?tab=settings&sub=… 转到 /admin/settings 对应分区；
    // 后台账号、审计日志转到 /admin/staff，公告与协议转到 /admin/content（utils/admin-nav.ts）
    component: () => import('@/views/admin/Users.vue'),
    beforeEnter: (to) => legacySettingsTarget(to.query) ?? legacyUsersTarget(to.query, useAdminSessionStore().role) ?? true,
    // 没有财务 / 运营角色的账号打开旧地址 ?tab=adjustments|contacts 时停在本页（不跳到无权限提示）
    // 调账记录、用户留言移出成独立页，旧地址 ?tab=adjustments|contacts 转过去（legacyUsersTarget）
    meta: {
      pageId: 'P24',
      title: '用户',
      access: 'admin',
      tabs: ['用户', '调用查询'],
    },
  },
  // 调账记录（原「用户」页页签）独立成菜单项「交易与售后 › 调账记录」；财务、超管
  {
    path: '/admin/adjustments',
    name: 'admin-adjustments',
    component: () => import('@/views/admin/Adjustments.vue'),
    meta: { pageId: 'P24', title: '调账记录', access: 'admin', roles: ['finance'] },
  },
  // 用户留言（原「用户」页页签）独立成页；平时在「更多」，有待回复时显示到「交易与售后」；运营、超管
  {
    path: '/admin/contacts',
    name: 'admin-contacts',
    component: () => import('@/views/admin/Contacts.vue'),
    meta: { pageId: 'P24', title: '用户留言', access: 'admin', roles: ['ops'] },
  },
  // 后台账号与审计（原「用户」页的两个页签），仅超管
  {
    path: '/admin/staff',
    name: 'admin-staff',
    component: () => import('@/views/admin/Staff.vue'),
    meta: { title: '后台账号与审计', access: 'admin', roles: ['super'], tabs: ['后台账号', '审计日志'] },
  },
  // 公告与协议（原「用户」页的页签）+ 状态公告（原 /admin/status-incidents）；运营、超管
  {
    path: '/admin/content',
    name: 'admin-content',
    component: () => import('@/views/admin/Content.vue'),
    meta: { pageId: 'CM03', title: '公告与协议', access: 'admin', roles: ['ops'], tabs: ['站内公告与协议', '服务状态公告'] },
  },
  // 系统设置独立成页（原「用户管理 › 系统设置」页签）；左侧分区 ?tab=basic|channels|rules|approval
  {
    path: '/admin/managed-accounts',
    name: 'admin-managed-accounts',
    component: () => import('@/views/admin/ManagedAccounts.vue'),
    meta: { title: '托管账号', access: 'admin', roles: ['super'] },
  },
  // 平台自己货源的只读页（平台 → 分组 → 挂牌）；写操作经托管账号进入卖家中心
  {
    path: '/admin/upstream-platforms',
    name: 'admin-upstream-platforms',
    component: () => import('@/views/admin/UpstreamPlatforms.vue'),
    meta: { title: '上游平台', access: 'admin', roles: ['super'] },
  },
  {
    path: '/admin/settings',
    name: 'admin-settings',
    component: () => import('@/views/admin/Settings.vue'),
    // 「自动化」页签取消，旧地址 ?tab=automation 转到运行监控 › 自动处理；「访问凭证」并入渠道页，?tab=credentials 转到渠道页该区块
    // （utils/settings-nav.ts retiredSettingsTarget；已在本页时由 Settings.vue 的监听兜底）
    beforeEnter: (to) => settingsAutomationTarget(to.query) ?? retiredSettingsTarget(to.query) ?? true,
    meta: { title: '系统设置', access: 'admin', roles: ['super'], tabs: ['基本信息', '渠道', '业务规则', '审批与模块'] },
  },
  // 上线准备（12 项检查，全部完成后菜单不再显示，地址仍可打开）
  {
    path: '/admin/setup',
    name: 'admin-setup',
    component: () => import('@/views/admin/Setup.vue'),
    meta: { title: '上线准备', access: 'admin', roles: ['super'] },
  },
  {
    path: '/admin/risk',
    name: 'admin-risk',
    component: () => import('@/views/admin/Risk.vue'),
    // 财务只读风控事件；关联交易线索由财务发起确认或排除
    meta: { pageId: 'P25', title: '风控事件', access: 'admin', roles: ['ops', 'finance'] },
  },
  // 内容安全：命中记录、两人审批查看正文、复核、法律保全、护栏模式与词库。运营、超管；财务看不到
  {
    path: '/admin/content-safety',
    name: 'admin-content-safety',
    component: () => import('@/views/admin/ContentSafety.vue'),
    meta: { pageId: 'P43', title: '内容安全', access: 'admin', roles: ['ops'], tabs: ['命中记录', '查看申请', '词库'] },
  },
  // 认定程序：运营立案、取证、出结论，超管复核（按钮按角色与 can 再分）；?tab=conclude|review 是待办落点
  {
    path: '/admin/cases',
    name: 'admin-cases',
    component: () => import('@/views/admin/Cases.vue'),
    meta: { pageId: 'P41', title: '违约认定', access: 'admin', roles: ['ops'], tabs: ['待出结论', '待复核', '进行中', '全部'] },
  },
  // 卖家等级与申诉（合成一页）：?tab=grades|appeals；调整的审批、驳回只限超管（按钮按角色再分）
  {
    path: '/admin/seller-grades',
    name: 'admin-seller-grades',
    component: () => import('@/views/admin/SellerTrust.vue'),
    meta: { pageId: 'P33', title: '卖家等级与申诉', access: 'admin', roles: ['ops'], tabs: ['卖家等级', '申诉'] },
  },
  // 旧地址：申诉处理 → 卖家等级与申诉 › 申诉（?tab=<状态> 改记 ?status=，?open= 改记 ?id=）
  { path: '/admin/trust-appeals', name: 'admin-trust-appeals', redirect: (to) => trustAppealsTarget(to.query) },
  // 旧地址：状态公告 → 公告与协议 › 状态公告
  { path: '/admin/status-incidents', name: 'admin-status-incidents', redirect: (to) => statusIncidentsTarget(to.query) },
  // 关联账户：员工绑定、立即重建、判为公共信号只限超管（按钮按角色再分）
  {
    path: '/admin/account-links',
    name: 'admin-account-links',
    component: () => import('@/views/admin/AccountLinks.vue'),
    meta: { pageId: 'P34', title: '关联账户', access: 'admin', roles: ['ops', 'finance'] },
  },
  // 拉新活动（兑换码批次、邀请奖励记录）；建批次、停用只限运营与超管（按钮按角色再分）
  {
    path: '/admin/promotions',
    name: 'admin-promotions',
    component: () => import('@/views/admin/Promotions.vue'),
    meta: { pageId: 'PR02', title: '营销活动', access: 'admin', roles: ['ops', 'finance'] },
  },
  // 供应商入驻：初审（运营）→ 复核（财务）；生成采购单草稿只限运营（按钮按角色再分）
  {
    path: '/admin/suppliers',
    name: 'admin-suppliers',
    component: () => import('@/views/admin/Suppliers.vue'),
    meta: { pageId: 'P36', title: '供应商入驻', access: 'admin', roles: ['ops', 'finance'] },
  },
  // 会计分录：财务、超管
  {
    path: '/admin/accounting',
    name: 'admin-accounting',
    component: () => import('@/views/admin/Accounting.vue'),
    meta: { pageId: 'P37', title: '会计分录', access: 'admin', roles: ['finance'] },
  },
  // 银行文件：导出网银代发文件、导入回单 / 流水配对与一次提交、配不上的行、关单后到账、文件格式。财务、超管
  {
    path: '/admin/bank-files',
    name: 'admin-bank-files',
    component: () => import('@/views/admin/BankFiles.vue'),
    meta: { pageId: 'P39', title: '银行文件', access: 'admin', roles: ['finance'], tabs: ['导出代发文件', '导入回单 / 流水', '未匹配记录', '关单后到账款项', '文件格式'] },
  },
  // 买家开票：财务、超管
  {
    path: '/admin/buyer-invoices',
    name: 'admin-buyer-invoices',
    component: () => import('@/views/admin/BuyerInvoices.vue'),
    meta: { pageId: 'D60', title: '发票管理', access: 'admin', roles: ['finance'], tabs: ['已申请', '开票中', '已开具', '已退回', '需冲红', '全部'] },
  },
  // 运行监控：运行与对账（原运营总览页签）、自动处理概况、用户的自动处理复核申请、处理记录。
  // 页签与 utils/admin-nav.ts SYSTEM_STATUS_TABS、SystemStatus.vue 一致（删除「抽查」页签）
  {
    path: '/admin/system-status',
    name: 'admin-system-status',
    component: () => import('@/views/admin/SystemStatus.vue'),
    meta: { pageId: 'P38', title: '运行监控', access: 'admin', roles: ['ops', 'finance'], tabs: ['运行与对账', '自动处理', '自动处理复核申请', '处理记录'] },
  },
  // 旧地址：自动处理 → 运行状态（同名页签）
  { path: '/admin/automation', name: 'admin-automation', redirect: (to) => automationTarget(to.query) },
  // 平台采购
  {
    path: '/admin/procurement',
    name: 'admin-procurement',
    component: () => import('@/views/admin/Procurement.vue'),
    // 采购工作台页签仅运营、超管；其余页签运营、财务、超管（操作按钮按角色再分）
    meta: { title: '平台采购', access: 'admin', roles: ['ops', 'finance'], tabs: ['采购工作台', '采购单', '审批中心', '付款台账', '自营售价'] },
  },
  {
    path: '/admin/procurement/orders/new',
    name: 'admin-procurement-new',
    component: () => import('@/views/admin/ProcurementOrderEdit.vue'),
    meta: { title: '新建采购单', access: 'admin', roles: ['ops'], menu: '/admin/procurement', breadcrumb: ['平台采购', '新建采购单'] },
  },
  {
    path: '/admin/procurement/orders/:id/edit',
    name: 'admin-procurement-edit',
    component: () => import('@/views/admin/ProcurementOrderEdit.vue'),
    meta: { title: '编辑采购单', access: 'admin', roles: ['ops'], menu: '/admin/procurement', breadcrumb: ['平台采购', '编辑采购单'] },
  },
  {
    path: '/admin/procurement/orders/:id',
    name: 'admin-procurement-detail',
    component: () => import('@/views/admin/ProcurementOrderDetail.vue'),
    meta: { title: '采购单详情', access: 'admin', roles: ['ops', 'finance'], menu: '/admin/procurement', breadcrumb: ['平台采购', '采购单详情'] },
  },
]

/** 根路径：已登录用户按上次所在的工作台进入首页（买家端 /hall、卖家中心 /sell），游客进模型列表 */
const rootRoute: RouteRecordRaw = {
  path: '/',
  name: 'root',
  component: { render: () => null },
  beforeEnter: async () => {
    const session = useSessionStore()
    await session.ensureLoaded()
    return session.loggedIn && useWorkbenchStore().current === 'seller' ? WORKSPACE_HOME.seller : WORKSPACE_HOME.buyer
  },
}

export const routes: RouteRecordRaw[] = [
  rootRoute,
  { path: '/auth', component: AuthLayout, redirect: '/login', children: authRoutes },
  { path: '/console', component: UserLayout, redirect: '/hall', children: [...buyerRoutes, ...sellerRoutes, ...sharedRoutes, ...helpRoutes, ...trustRoutes] },
  { path: '/admin', component: AdminLayout, redirect: '/admin/workbench', children: adminRoutes },
  {
    path: '/:pathMatch(.*)*',
    component: UserLayout,
    children: [
      {
        path: '',
        name: 'not-found',
        component: () => import('@/views/public/NotFound.vue'),
        meta: { title: '页面不存在', access: 'guest' },
      },
    ],
  },
]

/** 页面编号与路由的映射 */
export function listPages(): { pageId: string; path: string; title: string; access: string; roles?: string[] }[] {
  const out: { pageId: string; path: string; title: string; access: string; roles?: string[] }[] = []
  for (const r of [...authRoutes, ...buyerRoutes, ...sellerRoutes, ...sharedRoutes, ...helpRoutes, ...trustRoutes, ...adminRoutes]) {
    if (r.meta?.pageId) out.push({ pageId: r.meta.pageId, path: r.path, title: r.meta.title ?? '', access: r.meta.access ?? 'guest', roles: r.meta.roles })
  }
  return out
}
