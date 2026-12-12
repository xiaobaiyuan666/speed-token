import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { autoObjectTarget, settingHits } from '../src/utils/admin-search.ts'
import { OWN_PAGE_GROUPS, settingRuleLink } from '../src/utils/settings-nav.ts'

const src = join(dirname(fileURLToPath(import.meta.url)), '..', 'src')
const admin = join(src, 'views', 'admin')
const read = (p: string) => readFileSync(p, 'utf8')

test('全局搜索的设置项：名称命中在前、说明命中在后，最多 5 条；纯数字和单字不匹配', () => {
  const items = [
    { key: 'a', label: '退款观察天数', description: '' },
    { key: 'b', label: '结算周期', description: '影响退款的期限' },
    { key: 'c', label: '充值下限', description: '' },
  ]
  assert.deepEqual(settingHits(items, '退款').map((h) => h.id), ['a', 'b'])
  assert.equal(settingHits(items, '退款')[0].type, 'setting')
  assert.deepEqual(settingHits(items, '退'), [])
  assert.deepEqual(settingHits(items, '1234'), [])
  const many = Array.from({ length: 9 }, (_, i) => ({ key: `k${i}`, label: `上限${i}`, description: '' }))
  assert.equal(settingHits(many, '上限').length, 5)
})

test('业务规则直达地址：?tab=rules&key=，可选 edit=1；渠道等分区的项不在业务规则里', () => {
  assert.deepEqual(settingRuleLink('referral_inviter_reward'), { path: '/admin/settings', query: { tab: 'rules', key: 'referral_inviter_reward' } })
  assert.deepEqual(settingRuleLink('x', true), { path: '/admin/settings', query: { tab: 'rules', key: 'x', edit: '1' } })
  assert.ok(OWN_PAGE_GROUPS.has('sms') && !OWN_PAGE_GROUPS.has('refund'))
  const settings = read(join(admin, 'Settings.vue'))
  assert.match(settings, /: 'rules'\), \{ clear: \[/, '系统设置不带 ?tab= 时默认打开业务规则')
  const rules = read(join(admin, 'Settings/RulesPanel.vue'))
  assert.ok(rules.includes('route.query.key') && rules.includes(':focus-key="focusKey"'), '业务规则页认 ?key= 并高亮')
  assert.ok(read(join(admin, 'Promotions.vue')).includes("settingRuleLink('referral_inviter_reward')"), '营销活动的说明改为直达链接')
  assert.ok(read(join(admin, 'SystemStatus.vue')).includes('settingRuleLink('), '运行监控的说明改为直达链接')
})

test('调账弹窗显示是谁与当前余额，记账后用户详情刷新', () => {
  const drawer = read(join(admin, 'Users/UserDrawer.vue'))
  assert.match(drawer, /<AdjustModal[^>]*:user="u"[^>]*@done="load\(\); emit\('changed'\)"/)
  const modal = read(join(admin, 'Users/AdjustModal.vue'))
  assert.ok(modal.includes('enterprise_name') && modal.includes('phone_masked'), '显示企业名或手机号')
  assert.ok(modal.includes('当前 ') && modal.includes('→ 调账后') && modal.includes("'aj-neg': afterMicros < 0"), '当前 → 调账后，负数标红')
})

test('运行监控对象编号直达办理页；没有办理页的类型不给链接', () => {
  assert.equal(autoObjectTarget('dispute', 'dsp_1'), '/admin/disputes?id=dsp_1')
  assert.equal(autoObjectTarget('recharge_order', 'RC1'), '/admin/recharge-orders?id=RC1')
  assert.equal(autoObjectTarget('recharge_refund', 'rcr_1'), '/admin/recharge-orders?tab=refunds&id=rcr_1')
  assert.equal(autoObjectTarget('identity_verification', 'kyc_1'), '/admin/kyc?id=kyc_1')
  assert.equal(autoObjectTarget('wallet', 'usr_1'), '/admin/users?id=usr_1')
  assert.equal(autoObjectTarget('acct_month', '2026-10'), null)
  assert.equal(autoObjectTarget('dispute', ''), null)
  const page = read(join(admin, 'SystemStatus.vue'))
  assert.ok(page.includes('objLink(record.object_type, record.object_id)'), '复核申请、处理记录的对象编号是链接')
  assert.ok(page.includes("'去办理'"), '改判成功提示带「去办理」')
})

test('两种复核申请分别命名，待办标签同步', () => {
  assert.ok(read(join(admin, 'Disputes.vue')).includes('<template #title>争议复核申请<TabCount'))
  assert.ok(read(join(admin, 'SystemStatus.vue')).includes('<template #title>自动处理复核申请 <TabCount'))
  const ov = read(join(src, 'api', 'admin', 'overview.ts'))
  assert.ok(ov.includes("auto_reviews: '自动处理复核申请'") && ov.includes("appeal: '争议复核申请'"))
})

test('运营总览的说明指向「运行监控 › 运行与对账」', () => {
  const ov = read(join(admin, 'Overview.vue'))
  assert.ok(ov.includes('「运行监控 › 运行与对账」') && !ov.includes('「运行状态 › 引擎与对账」'))
})

test('管理端写操作成功后防抖 1 秒刷新待办', () => {
  const http = read(join(src, 'api', 'http.ts'))
  assert.match(http, /scope === 'admin' && !SAFE_METHODS\.has\(upper\) && !url\.startsWith\('\/api\/admin\/auth\/'\)\) adminWriteHandler\?\.\(\)/)
  const store = read(join(src, 'stores', 'admin-todos.ts'))
  assert.ok(store.includes('export const REFRESH_DEBOUNCE_MS = 1000') && store.includes('function refreshSoon('))
  const layout = read(join(src, 'layouts', 'AdminLayout.vue'))
  assert.ok(layout.includes('setAdminWriteHandler(() =>') && layout.includes('store.refreshSoon()') && layout.includes('setAdminWriteHandler(null)'))
})
