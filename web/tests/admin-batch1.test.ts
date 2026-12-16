// 上线准备判定、菜单分组与「更多」、系统设置旧地址重定向、待办四大类、基本信息表单拼装、信用代码校验。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { channelReady, progressText, setupItems, setupProgress, type SetupInput } from '../src/utils/setup-check.ts'
import { ADMIN_MENU, buildAdminMenu, MORE_GROUP } from '../src/layouts/admin-menu.ts'
import { legacySettingsTarget, SETTINGS_TABS } from '../src/utils/settings-nav.ts'
import { categoryOf, summarizeTodos } from '../src/utils/todo-view.ts'
import { invoiceChanges, invoiceFrom, operatorValue, overseasCode, payeeFrom, reasonOrDefault, sameEntityProblem, urlProblem } from '../src/utils/basic-info.ts'
import { usccProblem } from '../src/utils/uscc.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

/* ---------------- 上线准备 ---------------- */
const ch = (code: string, o: Partial<{ enabled: boolean; source: 'db' | 'env' | 'none'; error: string; has_enabled: boolean; values: Record<string, string> }> = {}) => ({
  code, enabled: false, source: 'none' as const, error: '', has_enabled: true, ...o,
})
const READY: SetupInput = {
  settings: {
    operator_entity: { name: '江苏某某科技有限公司', uscc: '91320100MA1XXXXXXX', address: '南京市', phone: '025-1', email: '' },
    offline_payee: { name: '', bank: '工行', account: '123' },
    platform_invoice_info: { name: '江苏某某科技有限公司', tax_no: '91320100MA1XXXXXXX', address_phone: '南京 025', bank_account: '工行 123' },
  },
  channels: [
    ch('site', { has_enabled: false, values: { icp_no: '苏ICP备1号', vats_no: '苏B2-1' } }),
    ch('robots', { enabled: true, source: 'db' }),
    ch('sms', { source: 'env' }),
    ch('wechat_pay'), ch('alipay'), ch('email'), ch('guard'),
  ],
  enabledModels: 3,
  platformFeeInEffect: true,
  listedListings: 2,
  staff: [{ status: 'active', totp_bound: true, must_change_password: false }, { status: 'disabled', totp_bound: false }],
}

test('上线准备：12 项、顺序固定，必做项齐全时完成，可选项不挡', () => {
  const items = setupItems(READY)
  assert.deepEqual(items.map((i) => i.title), ['运营主体', '对公收款账户', '平台开票信息', '备案与许可', '告警机器人', '短信', '在线支付', '邮件', 'AI 安全护栏', '模型目录与服务费', '在售挂牌', '后台账号安全'])
  const st = Object.fromEntries(items.map((i) => [i.key, i.status]))
  assert.equal(st.payment, 'optional')
  assert.equal(st.email, 'optional')
  assert.equal(st.guard, 'optional')
  assert.equal(st.payee, 'done', '户名为空回落到运营主体全称')
  assert.equal(st.staff, 'done', '停用账号不计')
  const p = setupProgress(items)
  assert.equal(p.complete, true)
  assert.equal(p.ready, 12)
  assert.match(progressText(p), /12\/12 · 已全部完成/)
})

test('上线准备：缺项时未完成，后果一句话，去填写直达表单', () => {
  const items = setupItems({
    ...READY,
    settings: { ...READY.settings, offline_payee: { name: '', bank: '', account: '' } },
    channels: READY.channels!.map((c) => (c.code === 'sms' ? ch('sms') : c)),
    staff: [{ status: 'active', totp_bound: true, must_change_password: true }],
  })
  const by = Object.fromEntries(items.map((i) => [i.key, i]))
  assert.equal(by.payee.status, 'todo')
  assert.equal(by.payee.to, '/admin/settings?tab=basic&section=payee')
  assert.equal(by.sms.status, 'todo')
  assert.match(by.sms.note, /新用户无法注册/)
  assert.equal(by.sms.to, '/admin/settings?tab=channels&channel=sms')
  assert.equal(by.staff.status, 'todo')
  assert.match(by.staff.note, /1 个后台账号/)
  assert.equal(by.staff.to, '/admin/staff')
  const p = setupProgress(items)
  assert.equal(p.complete, false)
  assert.equal(p.ready, 9)
  assert.equal(progressText(p), '上线准备 9/12 · 还差：对公收款账户、短信、后台账号安全')
  assert.equal(progressText({ ...p, missing: [...p.missing, by.robots] }, 3).endsWith('…'), true)
})

test('上线准备：数据没读到时按未完成并注明；目录有模型但费率未生效时去费率页签', () => {
  const items = setupItems({ ...READY, settings: null, channels: null, platformFeeInEffect: false })
  const by = Object.fromEntries(items.map((i) => [i.key, i]))
  for (const k of ['operator', 'payee', 'invoice', 'filing', 'robots', 'sms', 'payment']) {
    assert.equal(by[k].status, 'todo', k)
    assert.match(by[k].note, /未能读取/)
  }
  assert.equal(by.catalog.status, 'todo')
  assert.equal(by.catalog.to, '/admin/models?tab=fees')
  assert.equal(setupItems({ ...READY, enabledModels: 0 }).find((i) => i.key === 'catalog')!.to, '/admin/models')
})

test('上线准备：以后端统一接口为准，接口失败才回落到前端判定；后端与前端 12 项的 key、标题、去填写地址一致', () => {
  const store = read('web/src/stores/admin-setup.ts')
  assert.match(store, /getSetupStatus\(silent\)/)
  assert.ok(store.indexOf('getSetupStatus(silent)') < store.indexOf('setupItems(input)'), '先读统一接口')
  const go = read('server/internal/admin/setup_status.go')
  for (const it of setupItems(READY)) {
    assert.ok(go.includes(`push("${it.key}", "${it.title}"`), it.key)
    if (it.key !== 'payment') assert.ok(go.includes(`"${it.to}"`), `${it.key} ${it.to}`)
    if (it.key !== 'listings') assert.ok(go.includes(`"${it.note}"`), `${it.key} 说明一致`)
  }
  assert.match(read('server/internal/admin/module.go'), /GET \/api\/admin\/setup-status", app\.SuperOnly/)
})

test('渠道可用：后台打开且无错误，或沿用服务器环境变量', () => {
  assert.equal(channelReady(ch('sms', { enabled: true, source: 'db' })), true)
  assert.equal(channelReady(ch('sms', { enabled: true, source: 'db', error: '证书不对' })), false)
  assert.equal(channelReady(ch('sms', { enabled: true, source: 'env' })), false, '后台打开却用不了')
  assert.equal(channelReady(ch('sms', { source: 'env' })), true)
  assert.equal(channelReady(ch('sms')), false)
  assert.equal(channelReady(undefined), false)
})

/* ---------------- 菜单 ---------------- */
const SUPER = { hasRole: () => true, countFor: () => 0, setupPending: false }
const all = ADMIN_MENU.flatMap((g) => g.items)

test('菜单：交易、结算和自营采购分组独立；每项图标不重复、地址不重复', () => {
  assert.deepEqual(ADMIN_MENU.map((g) => g.group), ['首页', '市场管理', '交易与售后', '财务与结算', '用户与卖家', '自营与采购', '运营', '风控与安全', '系统', MORE_GROUP])
  const titles = all.map((m) => m.title)
  // 「卖家等级」「等级与报告申诉」合成「卖家等级与申诉」，「状态公告」并入「公告与协议」，新增「后台账号与审计」
  for (const t of ['工作台', '充值与退款', '结算与打款', '争议处理', '发票管理', '营销活动', '违约认定', '卖家等级与申诉', '公告与协议', '后台账号与审计', '模型与价格', '用户与调用', '运行监控', '系统设置', '上线准备'])
    assert.ok(titles.includes(t), t)
  for (const t of ['统一待办', '充值订单', '结算申请审核', '争议裁决', '买家开票', '拉新活动', '认定程序', '申诉处理', '模型目录', '用户管理', '自动处理', '运营总览'])
    assert.ok(!titles.includes(t), t)
  assert.equal(new Set(all.map((m) => m.icon)).size, all.length, '图标重复')
  assert.equal(new Set(all.map((m) => m.path)).size, all.length, '地址重复')
  // 实名审核、用户留言、发票管理、卖家等级与申诉收进「更多」（按待办回到原分组，不设功能模块）
  const more = ADMIN_MENU.find((g) => g.group === MORE_GROUP)!.items
  assert.deepEqual(more.map((m) => m.title), ['实名审核', '用户留言', '发票管理', '卖家等级与申诉', '平台采购', '供应商入驻', '会计分录', '银行文件', '关联账户', '违约认定'])
  for (const m of more) assert.ok(m.fold, m.title)
  for (const m of more.slice(0, 4)) assert.equal(m.module, undefined, m.title)
  assert.deepEqual(more.slice(0, 4).map((m) => m.fold), ['市场管理', '交易与售后', '财务与结算', '用户与卖家'])
  // AdminLayout 的图标表覆盖全部菜单图标
  const layout = read('web/src/layouts/AdminLayout.vue')
  const iconTable = layout.slice(layout.indexOf('const ICONS'), layout.indexOf('}', layout.indexOf('const ICONS')))
  for (const m of all) assert.match(iconTable, new RegExp(`\\b${m.icon}\\b`), m.icon)
})

test('菜单：「更多」默认收着，有待办的项显示到所属分组；上线准备只在未完成时出现', () => {
  const m0 = buildAdminMenu(SUPER)
  assert.equal(m0.at(-1)!.group, MORE_GROUP)
  assert.equal(m0.at(-1)!.items.length, 10)
  assert.ok(!m0[0].items.some((i) => i.path === '/admin/setup'))
  assert.deepEqual(m0.find((g) => g.group === '市场管理')!.items.map((i) => i.title), ['挂牌管理', '模型与价格'])
  assert.deepEqual(m0.find((g) => g.group === '交易与售后')!.items.map((i) => i.title), ['争议处理'])
  assert.deepEqual(m0.find((g) => g.group === '用户与卖家')!.items.map((i) => i.title), ['用户与调用'])
  const m1 = buildAdminMenu({ ...SUPER, setupPending: true, countFor: (p) => (p === '/admin/bank-files' || p === '/admin/cases' ? 2 : 0) })
  assert.deepEqual(m1[0].items.map((i) => i.title), ['工作台', '上线准备'])
  assert.equal(m1.find((g) => g.group === '财务与结算')!.items.at(-1)!.title, '银行文件')
  assert.equal(m1.find((g) => g.group === '风控与安全')!.items.at(-1)!.title, '违约认定')
  assert.deepEqual(m1.at(-1)!.items.map((i) => i.title), ['实名审核', '用户留言', '发票管理', '卖家等级与申诉', '平台采购', '供应商入驻', '会计分录', '关联账户'])
  // 四项收起的业务队列：有待办时回到原分组（原顺序）并带数字
  const busy = new Set(['/admin/kyc', '/admin/settlements', '/admin/disputes', '/admin/contacts', '/admin/buyer-invoices', '/admin/seller-grades'])
  const m2 = buildAdminMenu({ ...SUPER, countFor: (p) => (busy.has(p) ? 1 : 0) })
  assert.deepEqual(m2.find((g) => g.group === '市场管理')!.items.map((i) => i.title), ['挂牌管理', '模型与价格', '实名审核'])
  assert.deepEqual(m2.find((g) => g.group === '交易与售后')!.items.map((i) => i.title), ['争议处理', '用户留言'])
  assert.deepEqual(m2.find((g) => g.group === '财务与结算')!.items.map((i) => i.title), ['充值与退款', '结算与打款', '调账记录', '发票管理'])
  assert.deepEqual(m2.find((g) => g.group === '用户与卖家')!.items.map((i) => i.title), ['用户与调用', '卖家等级与申诉'])
  assert.equal(m2.at(-1)!.items.length, 6)
  // 打开功能模块不会让这四项常驻（只看待办）
  const m3 = buildAdminMenu({ ...SUPER, moduleOn: () => true })
  assert.deepEqual(m3.at(-1)!.items.map((i) => i.title), ['实名审核', '用户留言', '发票管理', '卖家等级与申诉'])
  const allPromoted = buildAdminMenu({ ...SUPER, countFor: () => 1 })
  assert.ok(!allPromoted.some((g) => g.group === MORE_GROUP), '全部有待办时不显示「更多」')
})

test('菜单：多人模式按角色过滤（运营看不到财务菜单与系统设置、上线准备）', () => {
  const ops = buildAdminMenu({ hasRole: (r) => !r || r.length === 0 || (r as string[]).includes('ops'), countFor: () => 0, setupPending: true })
  const t = ops.flatMap((g) => g.items.map((i) => i.title))
  assert.ok(t.includes('挂牌管理') && t.includes('争议处理') && t.includes('违约认定'))
  for (const x of ['充值与退款', '结算与打款', '发票管理', '系统设置', '上线准备', '会计分录', '银行文件']) assert.ok(!t.includes(x), x)
})

test('路由：新页面登记、运营总览高亮工作台、改名后的页面标题', () => {
  const r = read('web/src/router/routes.ts')
  assert.match(r, /path: '\/admin\/settings',\s*name: 'admin-settings',[\s\S]*?roles: \['super'\]/)
  assert.match(r, /path: '\/admin\/setup',\s*name: 'admin-setup'/)
  assert.match(r, /beforeEnter: \(to\) => legacySettingsTarget\(to\.query\) \?\? legacyUsersTarget\(to\.query, useAdminSessionStore\(\)\.role\) \?\? true/)
  for (const t of ['工作台', '充值与退款', '结算与打款', '争议处理', '发票管理', '营销活动', '违约认定', '卖家等级与申诉', '模型与价格', '运行监控']) assert.match(r, new RegExp(`title: '${t}'`), t)
  assert.match(read('web/src/layouts/admin-menu.ts'), /'\/admin\/overview': '\/admin\/workbench'/)
})

/* ---------------- 系统设置旧地址 ---------------- */
test('系统设置：旧地址 /admin/users?tab=settings&sub=… 转到新页对应分区，其余参数保留', () => {
  assert.deepEqual(legacySettingsTarget({ tab: 'settings' }), { path: '/admin/settings', query: { tab: 'rules' } })
  assert.deepEqual(legacySettingsTarget({ tab: 'settings', sub: 'all' }), { path: '/admin/settings', query: { tab: 'rules' } })
  // 「自动化」页签已去掉，旧地址直接转到运行监控 › 自动处理
  assert.deepEqual(legacySettingsTarget({ tab: 'settings', sub: 'automation' }), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(legacySettingsTarget({ tab: 'settings', sub: 'channels', x: '1' }), { path: '/admin/settings', query: { x: '1', tab: 'channels' } })
  assert.deepEqual(legacySettingsTarget({ tab: ['settings'], sub: ['bogus'] }), { path: '/admin/settings', query: { tab: 'rules' } })
  assert.equal(legacySettingsTarget({ tab: 'staff' }), null)
  assert.equal(legacySettingsTarget({}), null)
  // 访问凭证并入渠道页底部，自动化页签去掉
  assert.deepEqual(SETTINGS_TABS.map((t) => t.title), ['基本信息', '渠道', '业务规则', '审批与模块'])
})

test('后端待办与通知的落点改到新地址，e2e 落点表同步', () => {
  for (const f of ['server/internal/report/workbench.go', 'server/internal/report/staffnotify.go']) {
    const src = read(f)
    assert.ok(!src.includes('/admin/users?tab=settings'), f)
  }
  // 系统设置复核不再进工作台（单管理员模式下保存即生效）；「你发起的单被复核」通知仍指向新地址
  assert.ok(read('server/internal/report/staffnotify.go').includes('/admin/settings?tab=rules'))
  // e2e 落点表的系统设置页签与页面一致；工作台不再有 auto 页签
  const e2e = read('verify/e2e.py')
  assert.match(e2e, /"\/admin\/settings": \{"tab": \{"basic", "channels", "rules", "approval"\}\}/)
  assert.match(e2e, /"\/admin\/workbench": \{"tab": \{"mine", "waiting", "approvals"\}\}/)
  assert.ok(!/\/admin\/users\?tab=settings/.test(read('web/src/views/admin/Workbench.vue')))
})

/* ---------------- 待办四大类 ---------------- */
test('待办：每个已登记的类型都归到四大类之一；汇总件数、超期类数、最早一单、落点', () => {
  const src = read('web/src/api/admin/overview.ts')
  const block = src.slice(src.indexOf('export const TODO_LABEL'), src.indexOf('}', src.indexOf('export const TODO_LABEL')))
  const types = [...block.matchAll(/^\s+([a-z_0-9]+):/gm)].map((m) => m[1])
  assert.ok(types.length > 40) // 删掉了一批两步复核与抽查类待办
  const viewSrc = read('web/src/utils/todo-view.ts')
  for (const t of types) assert.match(viewSrc, new RegExp(`\\b${t}: '(review|funds|service|alert)'`), `${t} 没归类`)
  assert.equal(categoryOf('listing_reviews'), 'review')
  assert.equal(categoryOf('settlement_payouts'), 'funds')
  assert.equal(categoryOf('disputes'), 'service')
  assert.equal(categoryOf('invariant_mismatches'), 'alert')
  assert.equal(categoryOf('brand_new_type'), 'review')
  const s = summarizeTodos([
    { type: 'disputes', count: 2, overdue: true, oldest_at: '2026-11-20T00:00:00Z', target: '/admin/disputes?tab=open' },
    { type: 'refund_reviews', count: 1, oldest_at: '2026-11-19T00:00:00Z', target: '/admin/recharge-orders?tab=refunds' },
    { type: 'risk_events', count: 4, target: '/admin/risk?tab=events' },
    { type: 'kyc_reviews', count: 0, target: '/admin/kyc' },
  ])
  const by = Object.fromEntries(s.map((c) => [c.key, c]))
  assert.deepEqual(s.map((c) => c.title), ['审核', '资金', '售后', '告警'])
  assert.equal(by.service.count, 3)
  assert.equal(by.service.overdueTypes, 1)
  assert.equal(by.service.oldestAt, '2026-11-19T00:00:00Z')
  assert.equal(by.service.target, '/admin/workbench?tab=mine&cat=service')
  assert.equal(by.alert.target, '/admin/risk?tab=events', '只有一类时直达')
  assert.equal(by.review.count, 0)
})

test('工作台：单管理员模式合并待办与审批、隐藏「我发起、等别人」与视角切换', () => {
  const src = read('web/src/views/admin/Workbench.vue')
  assert.match(src, /single \? '全部待处理' : '待我处理'/)
  assert.match(src, /<a-tab-pane v-if="!single" key="waiting">/)
  assert.match(src, /<a-tab-pane v-if="!single" key="approvals">/)
  assert.match(src, /v-if="isSuper && !single" v-model="role"/)
  assert.match(src, /v-if="single && approvals\.length"/)
  assert.match(src, /<StatCards v-else-if="board" :data="board" variant="workbench" \/>/)
  assert.match(src, /查看报表/)
})

/* ---------------- 基本信息 ---------------- */
test('基本信息：开票信息一次写齐三个键，名称税号默认带出运营主体', () => {
  const op = { name: '江苏某某科技有限公司', uscc: '91320100MA1XXXXXXX' }
  const f = invoiceFrom({ name: '', tax_no: '', address_phone: '', bank_account: '' }, '', '', op)
  assert.equal(f.name, op.name)
  assert.equal(f.tax_no, op.uscc)
  const ch = invoiceChanges({ ...f, tax_no: ' 91320100ma1xxxxxxx ', address_phone: ' 南京 ', bank_account: '工行' })
  assert.deepEqual(ch.map((c) => c.key), ['platform_invoice_info', 'invoice_buyer_name', 'invoice_buyer_tax_id'])
  assert.deepEqual(ch[0].value, { name: op.name, tax_no: '91320100MA1XXXXXXX', address_phone: '南京', bank_account: '工行' })
  assert.equal(ch[2].value, '91320100MA1XXXXXXX')
  assert.equal(payeeFrom({ name: '', bank: 'b', account: 'a' }, op.name).name, op.name)
  assert.deepEqual(operatorValue({ name: ' 甲 ', uscc: ' 9132 0100 ', address: '', phone: '', email: ' A@B.CN ' }), { name: '甲', uscc: '91320100', address: '', phone: '', email: 'a@b.cn' })
  assert.equal(reasonOrDefault('  '), '更新基本信息')
  assert.equal(reasonOrDefault('换开户行'), '换开户行')
  assert.equal(sameEntityProblem('户名', '别家公司', op.name), `户名须与运营主体全称「${op.name}」一致`)
  assert.equal(sameEntityProblem('户名', '', op.name), null)
  assert.equal(urlProblem('/rules', true), null)
  assert.equal(urlProblem('/rules'), '请填写 http(s) 地址')
  assert.equal(urlProblem('https://x.cn/a'), null)
})

test('统一社会信用代码：与后端 kyc.ValidUSCC 同算法同文案；港澳台登记机关提示', () => {
  assert.equal(usccProblem('91110000802100433B'), null)
  assert.equal(usccProblem('91110000802100433C'), '统一社会信用代码校验位不对')
  assert.equal(usccProblem('9111000080210043'), '统一社会信用代码应为 18 位')
  assert.equal(usccProblem('9111000080210043IO'), '统一社会信用代码含非法字符')
  const go = read('server/internal/kyc/validate.go')
  for (const m of ['统一社会信用代码应为 18 位', '统一社会信用代码含非法字符', '统一社会信用代码校验位不对']) assert.ok(go.includes(m), m)
  assert.match(overseasCode('91810000XXXXXXXXXX') ?? '', /港澳台/)
  assert.equal(overseasCode('91320100MA1XXXXXXX'), null)
  // 实名表单仍用同一个校验
  assert.match(read('web/src/views/user/Account/validators.ts'), /export \{ usccProblem \} from '@\/utils\/uscc'/)
})
