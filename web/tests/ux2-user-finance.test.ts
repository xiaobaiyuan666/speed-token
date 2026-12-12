import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { financeLinks } from '../src/views/admin/Overview/finance-links.ts'
import { drawerTitle, relatedLinks } from '../src/views/admin/Users/related-links.ts'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(web, p), 'utf8')

/* ---------------- 运行与对账的财务口径入口 ---------------- */
test('财务口径入口：运营只有运营总览；财务看到充值、对账单、结算流水、调账记录；会计分录随模块', () => {
  const ops = financeLinks((r) => !r || r.includes('ops'), true)
  assert.deepEqual(ops.map((l) => l.label), ['运营总览'])
  const fin = financeLinks((r) => !r || r.includes('finance'), false)
  assert.deepEqual(fin.map((l) => l.label), ['运营总览', '充值与退款', '对账单', '结算流水', '调账记录'])
  assert.equal(fin.find((l) => l.label === '对账单')!.to, '/admin/settlements?tab=statements')
  assert.equal(fin.find((l) => l.label === '调账记录')!.to, '/admin/adjustments')
  assert.equal(financeLinks(() => true, true).at(-1)!.to, '/admin/accounting')
  for (const l of financeLinks(() => true, true)) assert.ok(l.hint, l.label)
  const page = read('src/views/admin/SystemStatus.vue')
  assert.match(page, /<span class="au-fin__label">财务口径<\/span>/)
  assert.match(page, /tab === 'engine'/)
})

/* ---------------- 退款须由用户在钱包发起（只写说明） ---------------- */
test('退款页签与发起调账写明：退款须由用户在钱包发起，调账不会原路退回', () => {
  const ro = read('src/views/admin/RechargeOrders.vue')
  assert.ok(ro.includes('退款须由用户在「钱包 › 充值记录」中对该笔充值申请退款'))
  assert.ok(ro.includes('不能代用户发起'))
  assert.ok(read('src/views/admin/Users/UserDrawer.vue').includes('原路退款须由用户在钱包中对充值申请退款'))
})

/* ---------------- 用户详情「相关记录」与各页读取 ?user= ---------------- */
test('相关记录：按目标页角色过滤，链接都带 user 参数', () => {
  const uid = 'usr_abc123'
  const sup = relatedLinks(uid, () => true)
  assert.deepEqual(sup.map((l) => l.label), ['充值记录', '退款记录', '调用记录', '争议', '风控事件', '调账记录'])
  for (const l of sup) assert.match(l.to, /[?&]user=usr_abc123(&|$)/, l.label)
  assert.equal(sup.find((l) => l.key === 'refunds')!.to, '/admin/recharge-orders?tab=refunds&user=usr_abc123')
  assert.equal(sup.find((l) => l.key === 'logs')!.to, '/admin/users?tab=logs&user=usr_abc123')
  assert.equal(sup.find((l) => l.key === 'risk')!.to, '/admin/risk?view=all&user=usr_abc123')
  const ops = relatedLinks(uid, (r) => !r || r.includes('ops'))
  assert.deepEqual(ops.map((l) => l.key), ['logs', 'disputes', 'risk'])
  const fin = relatedLinks(uid, (r) => !r || r.includes('finance'))
  assert.deepEqual(fin.map((l) => l.key), ['recharge', 'refunds', 'logs', 'disputes', 'risk', 'adjustments'])
  // 卖家再给「作为卖家被调用的记录」（调用查询按卖家筛）
  const seller = relatedLinks(uid, () => true, { isSeller: true })
  assert.equal(seller.find((l) => l.key === 'logs')!.label, '作为买家的调用记录')
  assert.deepEqual(seller.find((l) => l.key === 'seller_logs'), { key: 'seller_logs', label: '作为卖家被调用的记录', to: '/admin/users?tab=logs&seller=usr_abc123' })
  assert.match(read('src/views/admin/Users/LogsTab.vue'), /queryStr\(route\.query\.seller\)/)
})

test('抽屉标题：企业名称优先，其次脱敏手机号', () => {
  assert.equal(drawerTitle({ enterprise_name: '示例科技有限公司', phone_masked: '138****0000' }), '示例科技有限公司')
  assert.equal(drawerTitle({ enterprise_name: null, phone_masked: '138****0000' }), '138****0000')
  assert.equal(drawerTitle(null), '用户详情')
  const drawer = read('src/views/admin/Users/UserDrawer.vue')
  assert.match(drawer, /\{\{ drawerTitle\(u\) \}\}/)
  assert.match(drawer, /<span class="ud-related__label">相关记录<\/span>/)
})

test('各页初始化读取地址栏 user 参数作为筛选', () => {
  const ro = read('src/views/admin/RechargeOrders.vue')
  assert.match(ro, /const qUser = queryStr\(route\.query\.user\)/)
  assert.match(ro, /q: qUser,/)
  assert.match(ro, /keyword: qUser/)
  assert.match(ro, /qUser \? '' : 'reviewing'/)
  const logs = read('src/views/admin/Users/LogsTab.vue')
  assert.match(logs, /function applyUserLink\(\)/)
  assert.match(logs, /filters\.user_id = uid/)
  const dp = read('src/views/admin/Disputes.vue')
  assert.match(dp, /useQueryTab<Quick>\(QUICKS, qUser \? 'all' : 'open'/)
  assert.match(dp, /user_id: filters\.user_id\.trim\(\) \|\| undefined/)
  assert.match(dp, /<UserPicker v-model="filters\.user_id" query-key="user" \/>/)
  const rk = read('src/views/admin/Risk.vue')
  assert.match(rk, /qUser !== '' \|\| \['status', 'human', 'rule_code'\]/)
  assert.match(rk, /<UserPicker v-model="ef\.user_id" query-key="user"/)
  assert.equal((rk.match(/user_id: ef\.user_id \|\| undefined/g) ?? []).length, 2)
  assert.match(read('src/views/admin/Adjustments.vue'), /:user="user\.startsWith\('usr_'\) \? user : undefined"/)
  assert.match(read('src/views/admin/Users/UsersTab.vue'), /const adjUser = ref\(props\.user \?\? ''\)/)
  // 后端：风控事件按所属用户、争议按买卖任一方筛
  assert.match(read('../server/internal/risk/module.go'), /ParseOptionalID\(r, "user_id", ids\.User\)[\s\S]*?eventOwnerSQL\+" = \?"/)
  assert.match(read('../server/internal/dispute/module.go'), /\(buyer_id = "\+n\+" OR seller_id = "\+n\+"\)/)
})
