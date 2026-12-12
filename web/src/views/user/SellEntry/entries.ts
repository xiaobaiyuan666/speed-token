/**
 * 两条上架路：单个接口走「上架资产」，有多个分组的中转平台走「导入上游平台」。
 * 开通引导、卖家概览、我的挂牌的二选一卡片（EntryChooser.vue）与页头「上架 ▾」下拉（EntryDropdown.vue）共用这份文案。
 * 纯数据，便于 node --test。
 */
export interface SellEntry {
  key: 'single' | 'platform'
  /** 卡片标题、下拉项文字 */
  title: string
  /** 适用的上游（一句话） */
  fits: string
  /** 区别要点 */
  points: string[]
  path: string
  /** 卡片按钮 */
  action: string
}

export const SELL_ENTRIES: SellEntry[] = [
  {
    key: 'single',
    title: '上架单个接口',
    fits: '模型厂商的官方接口，或你自己的一个中转地址：一个接口地址加一个 Key。',
    points: ['逐个勾选模型并定价', '价格由你维护，可设自动调价规则（跟随本站最低价或指导价）'],
    path: '/sell/new',
    action: '上架资产',
  },
  {
    key: 'platform',
    title: '导入上游平台',
    fits: '上游是分了多个分组的中转站（按分组倍率计费）：一次导入多个分组，每个分组成为一个资产。',
    points: ['按上游倍率同步成本，给出建议售价', '可开启「跟随上游成本」，上游改倍率后由系统代你改价'],
    path: '/sell/platforms/import',
    action: '导入上游平台',
  },
]
