import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { ADMIN_MENU, buildAdminMenu } from '../src/layouts/admin-menu.ts'
import { managedEnterTarget, marginText, multText, perMText } from '../src/views/admin/UpstreamPlatforms/view.ts'
import { statusProblems, statusRows } from '../src/views/admin/Workbench/status.ts'
import { noticeDisplay } from '../src/utils/staff-notice.ts'
import { categoryOf } from '../src/utils/todo-view.ts'
import { SELLER_SECTIONS, tabVisible } from '../src/layouts/sections.ts'
import { isSelfOperated, SELF_OP_NA } from '../src/utils/self-operated.ts'
import { REVIEWS_DEFAULT_TAB, reviewsInitialTab } from '../src/views/admin/Reviews/tab-visibility.ts'
import { selfProfitFoot, selfProfitTip, showFeeCard, showSelfProfit } from '../src/views/admin/Overview/self-profit.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')
const all = ADMIN_MENU.flatMap((g) => g.items)

/* ---------------- 上游平台只读页 ---------------- */
test('「上游平台」在「模型与运营」分组、仅超管；路由存在', () => {
  const g = ADMIN_MENU.find((x) => x.group === '模型与运营')!
  const it = g.items.find((m) => m.path === '/admin/upstream-platforms')
  assert.ok(it)
  assert.equal(it!.title, '上游平台')
  assert.deepEqual(it!.roles, ['super'])
  const ops = buildAdminMenu({ hasRole: (r) => !r || r.includes('ops'), countFor: () => 0, setupPending: false })
  assert.ok(!ops.flatMap((x) => x.items).some((m) => m.path === '/admin/upstream-platforms'), '运营看不到')
  assert.match(read('web/src/router/routes.ts'), /path: '\/admin\/upstream-platforms'[\s\S]{0,200}roles: \['super'\]/)
  assert.equal(new Set(all.map((m) => m.icon)).size, all.length, '图标重复')
})

test('倍率、单价、净利润率、概况问题的文字', () => {
  assert.equal(multText(800_000), '×0.8')
  assert.equal(multText(1_234_500), '×1.2345')
  assert.equal(multText(null), '—')
  assert.equal(perMText(12_340_000), '¥12.34')
  assert.equal(perMText(1_234_500), '¥1.2345')
  assert.equal(perMText(null), '—')
  assert.equal(marginText(125_000), '12.5%')
  assert.equal(marginText(-30_000), '-3.0%')
  assert.equal(statusProblems({ low_balance: 0, sync_failed: 0, loss_paused: 0 }), '')
  assert.equal(statusProblems({ low_balance: 1, sync_failed: 2, loss_paused: 0 }), '余额低于提醒线 1 个平台；读取上游倍率失败 2 个分组')
  assert.equal(managedEnterTarget('usr_ab'), '/admin/managed-accounts?enter=usr_ab')
})

test('写操作只给「进入托管账号处理」，托管账号页按 ?enter= 打开两步验证弹窗（不绕过）', () => {
  const page = read('web/src/views/admin/UpstreamPlatforms.vue')
  assert.match(page, /进入托管账号处理/)
  assert.doesNotMatch(page, /patchPlatform|repricePlatform|applySuggestion|ackCostAnomaly/)
  const ma = read('web/src/views/admin/ManagedAccounts.vue')
  assert.match(ma, /route\.query\.enter/)
  assert.match(ma, /openEnter\(target\)/)
  assert.match(ma, /两步验证码/)
})

/* ---------------- 上游通知、待办、系统状态 ---------------- */
test('铃铛新类型「上游平台」，标题去掉重复前缀；待办「上游待确认」及分项名', () => {
  assert.match(read('web/src/api/admin/workbench.ts'), /upstream: '上游平台'/)
  assert.equal(noticeDisplay({ kind: 'upstream', title: '上游平台：上游余额不足：relayX' }, { upstream: '上游平台' }).title, '上游余额不足：relayX')
  const ov = read('web/src/api/admin/overview.ts')
  assert.match(ov, /upstream_pending: '上游待确认'/)
  assert.match(ov, /anomaly: '降幅异常待确认'/)
  assert.match(ov, /need_seller: '改价待确认'/)
  assert.equal(categoryOf('upstream_pending'), 'review')
  // 后端员工通知里的待办名与前端一致；迁移放开 staff_notifications.kind
  assert.match(read('server/internal/report/staffnotify.go'), /"upstream_pending": "上游待确认"/)
  assert.match(read('server/migrations/archive/20261204100101_ux2_supply_staff_notice_upstream.sql'), /'ops_alert', 'upstream'/)
})

test('工作台系统状态「上游平台」：有问题列异常、没读到列未能读取、没有平台或正常不列', () => {
  const base = { channels: [], engineHealthy: true, reconcileBad: false }
  assert.deepEqual(statusRows({ ...base, upstream: undefined }), [])
  assert.deepEqual(statusRows({ ...base, upstream: { platforms: 0, low_balance: 0, sync_failed: 0, loss_paused: 0 } }), [])
  assert.deepEqual(statusRows({ ...base, upstream: { platforms: 2, low_balance: 0, sync_failed: 0, loss_paused: 0 } }), [])
  const bad = statusRows({ ...base, upstream: { platforms: 1, low_balance: 1, sync_failed: 0, loss_paused: 2 } })
  assert.equal(bad.length, 1)
  assert.equal(bad[0].label, '上游平台')
  assert.equal(bad[0].text, '异常')
  assert.match(bad[0].tip, /余额低于提醒线 1 个平台；成本高于净收入已暂停 2 个挂牌/)
  assert.equal(statusRows({ ...base, upstream: null })[0].text, '未能读取')
  assert.match(read('web/src/views/admin/Workbench.vue'), /getAdminUpstreamSummary/)
})

/* ---------------- 自营身份下的卖家中心裁剪 ---------------- */
test('「成为平台供应商」在自营身份下不显示；其余规则不变', () => {
  const profile = SELLER_SECTIONS.find((s) => s.menu === '/sell/profile')!
  const become = profile.tabs.find((t) => t.title === '成为平台供应商')!
  const base = { isSupplier: false, hasCases: false, kycLevel: 2, selfOperated: false }
  assert.equal(tabVisible(become, base), true)
  assert.equal(tabVisible(become, { ...base, selfOperated: true }), false)
  assert.equal(tabVisible(become, { ...base, kycLevel: 1 }), false)
  assert.equal(tabVisible(profile.tabs.find((t) => t.title === '供应商资料')!, { ...base, isSupplier: true, selfOperated: true }), true)
  assert.match(read('web/src/layouts/SectionTabs.vue'), /tabVisible\(t, ctx\)/)
})

test('/me 带 self_operated；隐藏结算申请、收款账户、对账单、等级申诉，旧地址说明「自营身份不适用」', () => {
  assert.equal(isSelfOperated({ self_operated: true }), true)
  assert.equal(isSelfOperated({}), false)
  assert.equal(isSelfOperated(null), false)
  assert.equal(SELF_OP_NA, '自营身份不适用')
  assert.match(read('server/internal/account/profile.go'), /SelfOperated bool\s+`json:"self_operated"`/)
  const st = read('web/src/views/user/Statements.vue')
  assert.match(st, /<a-button v-if="!selfOp" @click="router.push\(PAYOUT_PAGE\)">收款账户<\/a-button>/) // 收款账户跳卖家资料
  assert.match(st, /<a-tab-pane v-if="!selfOp \|\| tab === 'statements'" key="statements"/)
  assert.match(st, /:self-operated="selfOp"/)
  assert.match(st, /if \(selfOp\.value\) return `\$\{SELF_OP_NA\}/)
  assert.match(read('web/src/views/user/Statements/MoneyPath.vue'), /v-if="!individual && !selfOperated"/)
  const sp = read('web/src/views/user/SellerProfile.vue')
  assert.match(sp, /v-for="t in shownTabs"/)
  assert.match(sp, /tab === 'payout' && selfOp/)
  assert.match(sp, /session\.kycLevel === 1 && !selfOp\.value/)
  assert.match(sp, /eligibility\?\.individual_settlement_enabled/)
  assert.match(sp, /personalSettlement === true/)
  assert.match(sp, /personalSettlement === false/)
  assert.match(sp, /个人卖家无需开票/)
  assert.doesNotMatch(sp, /个人卖家暂不支持结算申请/)
  const sg = read('web/src/views/user/SellerGrade.vue')
  assert.match(sg, /<a-button v-if="!selfOp" type="primary" @click="tab = 'appeals'; openCreate\(\)">发起申诉<\/a-button>/)
  assert.match(sg, /<a-tab-pane v-if="!selfOp \|\| tab === 'appeals'" key="appeals"/)
  assert.match(read('web/src/views/user/Supplier.vue'), /selfOp && !home\.profile && !home\.current/)
})

/* ---------------- 挂牌管理、结算与打款折叠 ---------------- */
test('「上架审核」改名「挂牌管理」，地址不变；默认打开在售，?tab=pending 与 ?id=rev_ 落待审核', () => {
  const it = all.find((m) => m.path === '/admin/reviews')!
  assert.equal(it.title, '挂牌管理')
  assert.equal(ADMIN_MENU.find((g) => g.group === '审核')!.items[0].path, '/admin/reviews')
  assert.equal(reviewsInitialTab({}), 'listed')
  assert.equal(REVIEWS_DEFAULT_TAB, 'listed')
  assert.equal(reviewsInitialTab({ tab: 'pending' }), 'pending')
  assert.equal(reviewsInitialTab({ tab: 'bogus' }), 'listed')
  assert.equal(reviewsInitialTab({ id: 'rev_abc' }), 'pending')
  assert.equal(reviewsInitialTab({ id: 'lst_abc' }), 'listed')
  // 待审核角标照常（页签与角标都还在）
  const src = read('web/src/views/admin/Reviews.vue')
  assert.match(src, /<a-tab-pane key="pending">\s*<template #title>待审核 <TabCount :count="pendingBadge" \/>/)
  assert.match(src, /PageHeader title="挂牌管理"/)
  assert.match(read('web/src/router/routes.ts'), /title: '挂牌管理'/)
  // 后端待办仍指向 ?tab=pending
  assert.match(read('server/internal/report/admin.go'), /Target: "\/admin\/reviews\?tab=pending"/)
})

test('「结算与打款」没有待办时收进「更多」，有待办回到「充值与退款」之后；多人模式常驻；成交额卡片照常直达', () => {
  const SUPER = { hasRole: () => true, countFor: () => 0, setupPending: false }
  const idle = buildAdminMenu(SUPER)
  assert.deepEqual(idle.find((g) => g.group === '交易与售后')!.items.map((i) => i.path), ['/admin/recharge-orders', '/admin/adjustments']) // 调账记录为常驻菜单
  assert.ok(idle.at(-1)!.items.some((i) => i.path === '/admin/settlements'))
  const busy = buildAdminMenu({ ...SUPER, countFor: (p) => (p === '/admin/settlements' || p === '/admin/disputes' ? 1 : 0) })
  assert.deepEqual(busy.find((g) => g.group === '交易与售后')!.items.map((i) => i.title), ['充值与退款', '结算与打款', '调账记录', '争议处理'])
  const multi = buildAdminMenu({ ...SUPER, singleAdmin: false })
  assert.ok(multi.find((g) => g.group === '交易与售后')!.items.some((i) => i.path === '/admin/settlements'))
  assert.match(read('web/src/views/admin/Overview/StatCards.vue'), /to: '\/admin\/settlements\?tab=entries'/)
  assert.match(read('web/src/router/routes.ts'), /path: '\/admin\/settlements'/)
})

/* ---------------- 自营毛利 ---------------- */
test('没有第三方成交时隐藏服务费卡；有自营成交时显示自营毛利，悬停写算法与未计入部分', () => {
  assert.equal(showFeeCard({ third_party_gross_micros: 0 }), false)
  assert.equal(showFeeCard({ third_party_gross_micros: null }), false)
  assert.equal(showFeeCard({ third_party_gross_micros: 1 }), true)
  const c = {
    third_party_gross_micros: 0, self_gross_micros: 1_500_000, self_costed_gross_micros: 1_200_000, self_cost_micros: 900_000,
    self_profit_micros: 300_000, self_margin_ppm: 250_000, self_cost_unknown_gross_micros: 300_000,
  }
  assert.equal(showSelfProfit(c), true)
  assert.equal(showSelfProfit({ ...c, self_gross_micros: 0 }), false)
  assert.equal(showSelfProfit({ third_party_gross_micros: 0 }), false, '旧后端没有字段')
  assert.equal(selfProfitFoot(c), '毛利率 25.0%')
  const yuan = (v: number) => `¥${(v / 1e6).toFixed(2)}`
  const tip = selfProfitTip(c, yuan)
  assert.match(tip, /自营成交额 ¥1\.20 − 上游成本 ¥0\.90/)
  assert.match(tip, /另有自营成交额 ¥0\.30 的挂牌成本未知/)
  assert.doesNotMatch(selfProfitTip({ ...c, self_cost_unknown_gross_micros: 0 }, yuan), /成本未知/)
  assert.equal(selfProfitFoot({ ...c, self_margin_ppm: null }), '毛利率 —')
  const sc = read('web/src/views/admin/Overview/StatCards.vue')
  assert.match(sc, /if \(showFeeCard\(c\)\)/)
  assert.match(sc, /label: '自营毛利'/)
})
