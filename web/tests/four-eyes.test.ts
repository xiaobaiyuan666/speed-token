// 单管理员模式下的界面文案切换：多人模式原文与单管理员写法按会话开关二选一。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { pickFourEyes, staffTitle } from '../src/utils/four-eyes.ts'

const admin = join(dirname(fileURLToPath(import.meta.url)), '..', 'src', 'views', 'admin')
const read = (p: string) => readFileSync(join(admin, p), 'utf8')

const FILES = [
  'RechargeOrders.vue',
  'RechargeOrders/OfflineConfirmModal.vue',
  'RechargeOrders/OrderDrawer.vue',
  'TrustAppeals.vue',
  'TrustAppeals/AppealDrawer.vue',
  'ContentSafety.vue',
  'ContentSafety/HitDrawer.vue',
  'BankFiles.vue',
  'Procurement/RegisterPaymentModal.vue',
  'Procurement/DeductionDrawer.vue',
  'Procurement/ApprovalTab.vue',
  'Users/StaffTab.vue',
  'Users/SettingEditModal.vue',
  'Users/UserDrawer.vue',
  'Users/UsersTab.vue',
  'AccountLinks.vue',
  'Cases/CaseDrawer.vue',
  'Settlements/StatementsTab.vue',
  'Settlements/ReviewDrawer.vue',
  'Risk.vue',
  'Models/EndpointsTab.vue',
]

/** 去掉注释行（块注释 / 行注释 / HTML 注释），只看可见文案 */
function visibleLines(src: string): Array<[number, string]> {
  const out: Array<[number, string]> = []
  let inBlock = false
  src.split('\n').forEach((line, i) => {
    const t = line.trim()
    if (inBlock) {
      if (t.includes('*/')) inBlock = false
      return
    }
    if (t.startsWith('/*')) {
      if (!t.includes('*/')) inBlock = true
      return
    }
    if (t.startsWith('//') || t.startsWith('*') || t.startsWith('<!--')) return
    out.push([i + 1, line])
  })
  return out
}

test('pickFourEyes：开关开时取单管理员写法，关时取多人原文', () => {
  assert.equal(pickFourEyes(false, '另一人复核', '复核通过后生效'), '另一人复核')
  assert.equal(pickFourEyes(true, '另一人复核', '复核通过后生效'), '复核通过后生效')
  assert.equal(pickFourEyes(true, 'x', ''), '')
})

test('staffTitle：单管理员显示「管理员 · 姓名」，多人模式显示「角色-登录名」或显示名', () => {
  assert.equal(staffTitle(true, { display_name: '张三', username: 'zs' }, '超管'), '管理员 · 张三')
  assert.equal(staffTitle(true, { username: 'zs' }, '超管'), '管理员 · zs')
  assert.equal(staffTitle(true, null, '超管'), '管理员')
  assert.equal(staffTitle(false, { display_name: '张三', username: 'zs' }, '超管'), '张三')
  assert.equal(staffTitle(false, { username: 'zs' }, '财务'), '财务-zs')
  assert.equal(staffTitle(false, undefined, '财务'), '财务-')
})

test('管理端页面：「另一名 / 另一位 / 另一人 / 第二人 / 双人复核」只出现在按开关切换的文案里', () => {
  const re = /另一名|另一位|另一人|第二人|双人复核|两人复核|另一个财务/
  const bad: string[] = []
  for (const f of FILES) {
    for (const [n, line] of visibleLines(read(f))) {
      if (re.test(line) && !line.includes('fourEyesText(') && !line.includes('singleAdmin')) bad.push(`${f}:${n} ${line.trim()}`)
    }
  }
  assert.deepEqual(bad, [], `以下文案没有按单管理员开关切换：\n${bad.join('\n')}`)
})

test('管理端页面：可见文案不再写「单管理员模式下可自行…」这类括注，改为按开关切换', () => {
  for (const f of ['ContentSafety.vue', 'Cases/CaseDrawer.vue', 'RechargeOrders/OfflineConfirmModal.vue', 'TrustAppeals/AppealDrawer.vue']) {
    for (const [n, line] of visibleLines(read(f))) {
      assert.ok(!/单管理员模式下/.test(line), `${f}:${n} 仍写着「单管理员模式下」`)
    }
  }
})

test('充值订单批量复核：「本人经办的订单不能由本人复核」只在多人模式下显示', () => {
  const lines = read('RechargeOrders.vue').split('\n').filter((l) => l.includes('本人经办的订单不能由本人复核'))
  assert.ok(lines.length > 0)
  for (const l of lines) assert.ok(l.includes('fourEyesText('), '「本人经办的订单不能由本人复核」没有包在 fourEyesText 里')
  const m = lines[0].match(/fourEyesText\('([^']*)', '([^']*)'\)/)
  assert.ok(m, '批量复核提示解析失败')
  assert.ok(m[1].includes('本人经办的订单不能由本人复核'))
  assert.ok(!m[2].includes('本人经办'))
})
