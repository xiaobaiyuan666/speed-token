import 'vue-router'
import type { AdminRole } from '@/api/types'

declare module 'vue-router' {
  interface RouteMeta {
    /** 页面编号，与路由清单中的 pageId 对应。 */
    pageId?: string
    /** 页面标题（同时作为浏览器标题、默认面包屑） */
    title?: string
    /** 需要的登录类型：guest 游客可看（不要求登录）；user 前台用户；admin 后台账号 */
    access?: 'guest' | 'user' | 'admin'
    /** 后台角色白名单（access=admin 时有效；超管恒可见；不写表示三个角色都可见） */
    roles?: AdminRole[]
    /** 面包屑；不写时用 [title] */
    breadcrumb?: string[]
    /** 侧栏高亮的菜单项（菜单路径）；不写时用当前路径 */
    menu?: string
    /**
     * 所属工作台：buyer 买家端、seller 卖家中心。决定侧栏菜单、顶栏工作台标签和切换控件的选中项，
     * 进入时记入「上次所在工作台」。不写（消息中心、404）表示两个工作台共用，沿用上次所在的工作台布局。
     */
    workspace?: 'buyer' | 'seller'
    /** 卖家中心里需要已开通卖出能力的页面：未开通（且未冻结）时守卫跳回 /sell 的开通引导；冻结时可只读进入 */
    sellGate?: boolean
    /** 实名审核中也能进（只填本地草稿） */
    sellDraft?: boolean
    /** 页面内的页签，供路由导航与页面清单使用 */
    tabs?: string[]
    /** 手机宽度（< 768px）时页面顶部的提示主语，后接「，建议在电脑上操作」（上架、结算） */
    desktopHint?: string
    /** 登录框架左侧卖点文案区是否显示（用户登录 / 注册显示，管理端不显示） */
    authAside?: boolean
    /** 管理端登录卡片 */
    adminAuth?: boolean
  }
}
