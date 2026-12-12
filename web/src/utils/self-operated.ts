/**
 * 平台自营身份下的卖家中心裁剪。纯数据与函数，不依赖 Vue，便于 node --test（tests/ux2-supply.test.ts）。
 * 平台自营卖家（/me 的 self_operated；后端 seller_profiles.is_self_operated）的成交就是平台收入：不出对账单、不发起结算申请、
 * 不需要收款账户、不申请成为平台供应商、不参与等级申诉。卖家中心隐藏这些入口；旧地址（站内信、收藏、地址栏）打开时页面照常打开，
 * 在原位置说明「自营身份不适用」，不跳走、不报错。资金规则不变，后端接口的校验照旧。
 */

/** 页面里统一的说明标题 */
export const SELF_OP_NA = '自营身份不适用'

/** 各入口的说明小字（标签用正式术语，大白话只放这里） */
export const SELF_OP_HINT = {
  statements: '平台自营的成交即为平台收入，不出具对账单。',
  settlement: '平台自营的成交即为平台收入，不发起结算申请，也不需要收款账户。',
  payout: '平台自营账号不需要收款账户。',
  supplier: '平台自营账号就是平台本身，不需要申请成为平台供应商。',
  appeal: '平台自营挂牌不参与卖家等级申诉。',
} as const

/** 当前账号是不是平台自营（读 /me；旧后端没有这个字段时按否） */
export const isSelfOperated = (account: { self_operated?: boolean } | null | undefined): boolean => account?.self_operated === true
