// 拆分「用户」页与合并页面后的旧地址重定向、功能模块开关、侧栏角标归并、
// 「提交并核对」接入的流程、业务规则校验提示不出现键名。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { ADMIN_MENU, ADMIN_MODULES, buildAdminMenu, MENU_PATH_MERGE, MORE_GROUP } from '../src/layouts/admin-menu.ts'
import {
  automationTarget,
  CONTENT_TABS,
  legacyUsersTarget,
  overviewEngineTarget,
  SELLER_TRUST_TABS,
  STAFF_TABS,
  statusIncidentsTarget,
  SYSTEM_STATUS_TABS,
  trustAppealsTarget,
  USERS_TABS,
} from '../src/utils/admin-nav.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')
const SUPER = { hasRole: () => true, countFor: () => 0, setupPending: false }

/* ---------------- 旧地址 ---------------- */
test('用户页旧页签：后台账号、审计日志、公告与协议转到新页；其余留在原页', () => {
  assert.deepEqual(legacyUsersTarget({ tab: 'staff' }), { path: '/admin/staff', query: { tab: 'staff' } })
  assert.deepEqual(legacyUsersTarget({ tab: 'audit', action: 'x' }), { path: '/admin/staff', query: { action: 'x', tab: 'audit' } })
  assert.deepEqual(legacyUsersTarget({ tab: ['content'] }), { path: '/admin/content', query: { tab: 'content' } })
  for (const t of [...USERS_TABS, 'settings', '']) assert.equal(legacyUsersTarget({ tab: t }), null, t)
  // 调账记录、用户留言移出成独立页，旧地址（待办、员工通知、书签）转过去，其余参数原样带上
  assert.deepEqual([...USERS_TABS], ['users', 'logs'])
  assert.deepEqual(legacyUsersTarget({ tab: 'adjustments', status: 'pending' }), { path: '/admin/adjustments', query: { status: 'pending' } })
  assert.deepEqual(legacyUsersTarget({ tab: 'adjustments' }), { path: '/admin/adjustments', query: {} })
  assert.deepEqual(legacyUsersTarget({ tab: 'contacts' }), { path: '/admin/contacts', query: {} })
  // 没有财务 / 运营角色的账号停在「用户」页（去掉 tab），不跳无权限页
  assert.deepEqual(legacyUsersTarget({ tab: 'adjustments', status: 'pending' }, 'ops'), { path: '/admin/users', query: { status: 'pending' } })
  assert.deepEqual(legacyUsersTarget({ tab: 'adjustments' }, 'finance'), { path: '/admin/adjustments', query: {} })
  assert.deepEqual(legacyUsersTarget({ tab: 'adjustments' }, 'super'), { path: '/admin/adjustments', query: {} })
  assert.deepEqual(legacyUsersTarget({ tab: 'contacts' }, 'finance'), { path: '/admin/users', query: {} })
  assert.deepEqual(legacyUsersTarget({ tab: 'contacts' }, 'ops'), { path: '/admin/contacts', query: {} })
})

test('状态公告、自动处理、引擎与对账、申诉的旧地址', () => {
  assert.deepEqual(statusIncidentsTarget({}), { path: '/admin/content', query: { tab: 'incidents' } })
  // 删除抽查页签：旧地址落到概况
  assert.deepEqual(automationTarget({ tab: 'samples' }), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(automationTarget({ tab: 'reviews' }), { path: '/admin/system-status', query: { tab: 'reviews' } })
  assert.deepEqual(automationTarget({ tab: 'log', rule: 'Z16' }), { path: '/admin/system-status', query: { rule: 'Z16', tab: 'log' } })
  assert.deepEqual(automationTarget({}), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(overviewEngineTarget({ tab: 'engine' }), { path: '/admin/system-status', query: { tab: 'engine' } })
  assert.equal(overviewEngineTarget({}), null)
  assert.equal(overviewEngineTarget({ tab: 'board' }), null)
  assert.deepEqual(trustAppealsTarget({ tab: 'pending' }), { path: '/admin/seller-grades', query: { tab: 'appeals', status: 'pending' } })
  assert.deepEqual(trustAppealsTarget({ tab: 'all', seller_id: 'usr_1', open: 'tap_1' }), {
    path: '/admin/seller-grades',
    query: { seller_id: 'usr_1', tab: 'appeals', status: 'all', id: 'tap_1' },
  })
  assert.deepEqual(trustAppealsTarget({}), { path: '/admin/seller-grades', query: { tab: 'appeals' } })
  assert.deepEqual([...SYSTEM_STATUS_TABS], ['engine', 'overview', 'reviews', 'log'])
  assert.deepEqual([...STAFF_TABS], ['staff', 'audit'])
  assert.deepEqual([...CONTENT_TABS], ['content', 'incidents'])
  assert.deepEqual([...SELLER_TRUST_TABS], ['grades', 'appeals'])
})

test('路由：新页面登记，旧地址保留为重定向', () => {
  const r = read('web/src/router/routes.ts')
  assert.match(r, /path: '\/admin\/staff',[\s\S]*?Staff\.vue[\s\S]*?roles: \['super'\]/)
  assert.match(r, /path: '\/admin\/content',[\s\S]*?Content\.vue[\s\S]*?roles: \['ops'\]/)
  assert.match(r, /path: '\/admin\/system-status',[\s\S]*?SystemStatus\.vue[\s\S]*?roles: \['ops', 'finance'\]/)
  assert.match(r, /path: '\/admin\/seller-grades',[\s\S]*?SellerTrust\.vue[\s\S]*?title: '卖家等级与申诉'/)
  assert.match(r, /path: '\/admin\/trust-appeals',[^\n]*redirect: \(to\) => trustAppealsTarget\(to\.query\)/)
  assert.match(r, /path: '\/admin\/status-incidents',[^\n]*redirect: \(to\) => statusIncidentsTarget\(to\.query\)/)
  assert.match(r, /path: '\/admin\/automation',[^\n]*redirect: \(to\) => automationTarget\(to\.query\)/)
  assert.match(r, /beforeEnter: \(to\) => overviewEngineTarget\(to\.query\) \?\? true/)
  // 用户页只剩两个页签（调账记录、用户留言独立成页）
  const u = read('web/src/views/admin/Users.vue')
  for (const c of ['StaffTab', 'AuditTab', 'ContentTab', 'ContactsTab', 'only="adjustments"']) assert.ok(!u.includes(c), c)
  assert.match(r, /path: '\/admin\/adjustments',[\s\S]*?Adjustments\.vue[\s\S]*?roles: \['finance'\]/)
  assert.match(r, /path: '\/admin\/contacts',[\s\S]*?Contacts\.vue[\s\S]*?roles: \['ops'\]/)
  // 嵌入的页签不再显示自己的页头；申诉嵌入时用 ?status= 记状态
  assert.match(read('web/src/views/admin/TrustAppeals.vue'), /const statusKey = props\.embedded \? 'status' : 'tab'/)
  for (const f of ['TrustAppeals.vue', 'SellerGrades.vue', 'StatusIncidents.vue']) assert.match(read(`web/src/views/admin/${f}`), /<PageHeader v-if="!embedded"/, f)
  // 页内跳转不再用旧地址
  for (const f of ['web/src/views/admin/Workbench.vue', 'web/src/views/admin/SellerGrades/GradeDrawer.vue'])
    assert.doesNotMatch(read(f), /'\/admin\/(automation|trust-appeals)\b|overview\?tab=engine/, f)
})

/* ---------------- 菜单与功能模块 ---------------- */
test('菜单：系统组有后台账号与审计、运行状态；自营托管及采购独立；运营含公告与协议', () => {
  const g = (name: string) => ADMIN_MENU.find((x) => x.group === name)!.items.map((i) => i.path)
  assert.deepEqual(g('系统'), ['/admin/settings', '/admin/staff', '/admin/system-status'])
  assert.deepEqual(g('用户与卖家'), ['/admin/users'])
  assert.deepEqual(g('自营与采购'), ['/admin/managed-accounts', '/admin/upstream-platforms'])
  // 卖家等级与申诉收在「更多」，有待办时回到「用户与卖家」
  assert.equal(ADMIN_MENU.find((x) => x.group === MORE_GROUP)!.items.find((i) => i.path === '/admin/seller-grades')!.fold, '用户与卖家')
  assert.ok(g('运营').includes('/admin/content'))
  const all = ADMIN_MENU.flatMap((x) => x.items)
  for (const p of ['/admin/trust-appeals', '/admin/automation', '/admin/status-incidents']) assert.ok(!all.some((i) => i.path === p), p)
})

test('功能模块：打开后常驻所属分组，关闭时收在「更多」（有待办仍显示）；默认全部关闭', () => {
  assert.deepEqual(ADMIN_MODULES.map((m) => m.title), ['平台采购与供应商', '会计分录', '银行文件', '关联账户', '违约认定'])
  const more = ADMIN_MENU.find((x) => x.group === MORE_GROUP)!.items
  for (const m of ADMIN_MODULES) assert.ok(more.some((i) => i.module === m.key), m.key)
  const off = buildAdminMenu(SUPER)
  assert.equal(off.at(-1)!.items.length, 10)
  const on = buildAdminMenu({ ...SUPER, moduleOn: (m) => m === 'procurement' || m === 'cases' })
  assert.deepEqual(on.find((x) => x.group === '自营与采购')!.items.slice(-2).map((i) => i.title), ['平台采购', '供应商入驻'])
  assert.equal(on.find((x) => x.group === '风控与安全')!.items.at(-1)!.title, '违约认定')
  assert.deepEqual(on.at(-1)!.items.map((i) => i.title), ['实名审核', '用户留言', '发票管理', '卖家等级与申诉', '会计分录', '银行文件', '关联账户'])
  // 关着的模块有待办时照旧显示到所属分组
  const pending = buildAdminMenu({ ...SUPER, countFor: (p) => (p === '/admin/accounting' ? 1 : 0) })
  assert.equal(pending.find((x) => x.group === '财务与结算')!.items.at(-1)!.title, '会计分录')
  const allOn = buildAdminMenu({ ...SUPER, moduleOn: () => true })
  assert.deepEqual(allOn.at(-1)!.items.map((i) => i.title), ['实名审核', '用户留言', '发票管理', '卖家等级与申诉'], '不属于功能模块的几项仍按待办')
  // 角色过滤仍然生效：运营看不到财务的模块
  const ops = buildAdminMenu({ ...SUPER, hasRole: (r) => !r || r.includes('ops'), moduleOn: () => true })
  assert.ok(!ops.flatMap((x) => x.items).some((i) => i.path === '/admin/accounting'))
})

test('功能模块：迁移默认全部关闭，设置分组为「审批与模块」，随登录信息下发', () => {
  const mig = read('server/migrations/archive/20261129000401_admin_modules.sql')
  assert.match(mig, /'admin_modules', '\{"procurement": false, "accounting": false, "bank_files": false, "account_links": false, "cases": false\}'/)
  const meta = read('server/internal/admin/settings_meta.go')
  assert.match(meta, /\{"approval", "审批与模块"\}/)
  assert.match(read('server/internal/admin/settings_registry.go'), /Key: "admin_modules",[^\n]*Group: "approval"/)
  assert.match(read('server/internal/admin/auth.go'), /Modules map\[string\]bool `json:"modules,omitempty"`/)
  const panel = read('web/src/views/admin/Settings/ApprovalPanel.vue')
  assert.ok(panel.includes('关闭时收在「更多」中，有待办时仍显示'))
  assert.ok(panel.includes('session.setModules'))
  assert.ok(read('web/src/layouts/AdminLayout.vue').includes('moduleOn: (m) => admin.modules[m] === true'))
})

test('侧栏角标：旧地址的待办归到合并后的新菜单', () => {
  assert.equal(MENU_PATH_MERGE['/admin/trust-appeals'], '/admin/seller-grades')
  assert.equal(MENU_PATH_MERGE['/admin/automation'], '/admin/system-status')
  assert.equal(MENU_PATH_MERGE['/admin/status-incidents'], '/admin/content')
  assert.ok(read('web/src/stores/admin-todos.ts').includes('MENU_PATH_MERGE[p] ?? p'))
})

test('侧栏角标：争议常驻，其余队列按待办显示，均可追到对应菜单', () => {
  const more = new Set(ADMIN_MENU.find((x) => x.group === MORE_GROUP)!.items.map((i) => i.path))
  const src = ['admin.go', 'todos_kyc_billing.go', 'todos_listing_dispute.go'].map((f) => read('server/internal/report/' + f)).join('\n')
  const targets = [...src.matchAll(/Target:\s*"([^"]+)"|\.Target = "([^"]+)"/g)].map((m) => m[1] ?? m[2])
  const menuPath = (t: string) => {
    const p = t.split('?')[0]
    return MENU_PATH_MERGE[p] ?? p
  }
  for (const want of ['/admin/kyc', '/admin/disputes', '/admin/buyer-invoices', '/admin/seller-grades']) {
    assert.equal(more.has(want), want !== '/admin/disputes', want)
    assert.ok(targets.some((t) => menuPath(t) === want), `没有待办落到 ${want}`)
  }
})

/* ---------------- 提交并核对 ---------------- */
test('提交并核对：两步流程在提交后调用 offerReview，确认时调用原有复核接口', () => {
  // 卖家档案修改、等级人工调整、认定程序结论在超管发起或单管理员模式下发起即生效，申诉出结论一次生效，
  // 这四处不再「提交后核对」（不再调 offerReview）
  for (const f of ['Users/ProfileModal.vue', 'SellerGrades/GradeDrawer.vue', 'TrustAppeals/AppealDrawer.vue', 'Cases/CaseDrawer.vue']) {
    assert.ok(!read('web/src/views/admin/' + f).includes('offerReview('), f)
  }
  const flows: [string, RegExp][] = [
    // 采购付款登记在单管理员模式下登记即生效，不再有核对复核这一步（RegisterPaymentModal 不再调 offerReview）
  ]
  for (const [f, re] of flows) {
    const src = read(f)
    assert.match(src, /import \{ offerReview \} from '\.\.\/admin2\/submit-review'/, f)
    assert.match(src, /offerReview\(\{/, f)
    assert.match(src, re, f)
  }
  const helper = read('web/src/views/admin/admin2/submit-review.ts')
  assert.ok(helper.includes("if (!useAdminSessionStore().singleAdmin) return Promise.resolve(false)"), '多人模式不弹')
  assert.ok(helper.includes("'我已核对'"))
  assert.ok(helper.includes("cancelText: '稍后核对'"))
})

/* ---------------- 业务规则的校验提示 ---------------- */
test('系统设置校验提示用设置项中文名，不出现键名', () => {
  const src = read('server/internal/admin/settings.go')
  for (const raw of ['allowed_ports 必须', 'staff_notify_webhook：', 'staff_notify_webhook 须为', 'content_safety_stream_overlap_chars 须', 'changes 须为', 'approve 必填', 'composite_price_weights 须为', '不能大于 hold_days_max', '须先调大 maximum_spend_logs_retention_period'])
    assert.ok(!src.includes(raw), raw)
  assert.ok(src.includes('settingName(key)'))
  assert.match(read('server/internal/admin/settings_meta.go'), /func settingName\(key string\) string/)
  assert.ok(!read('server/internal/admin/settings_legal.go').includes('operator_entity 须为'))
})

/* ---------------- 调账、对公入账一步完成 ---------------- */
test('调账、对公入账在单管理员模式下发起即生效：不再弹「提交后核对」', () => {
  for (const f of ['web/src/views/admin/Users/AdjustModal.vue', 'web/src/views/admin/RechargeOrders/OfflineConfirmModal.vue']) {
    const src = read(f)
    assert.ok(!src.includes('offerReview('), `${f} 不应再弹提交后核对`)
  }
  assert.ok(read('web/src/views/admin/RechargeOrders/OfflineConfirmModal.vue').includes("fourEyesText('提交复核', '确认入账')"))
  assert.ok(read('web/src/views/admin/Users/AdjustModal.vue').includes("session.singleAdmin ? '确认调账' : '提交复核'"))
})
