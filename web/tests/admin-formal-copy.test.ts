// 管理端正式文案：自动处理依据、审计动作、枚举设置项的中文写法；模型与价格页不再有「数据导入」页签。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { basisRows, objectTypeLabel } from '../src/utils/auto-basis.ts'
import { actionLabel } from '../src/utils/audit-action.ts'
import { SETTING_ENUMS, showSetting } from '../src/utils/settings-format.ts'
import type { SystemSetting } from '../src/api/admin/users.ts'

test('自动处理依据：认识的键按中文名与单位显示，其余留在原始数据', () => {
  const r = basisRows({ amount_micros: 12_340_000, check_ok: true, order_no: 'RC-1', weird_key: 1, nested: { a: 1 } })
  assert.deepEqual(r.rows, [
    { label: '金额', value: '¥12.34' },
    { label: '核对平衡', value: '是' },
    { label: '订单号', value: 'RC-1' },
  ])
  assert.equal(r.hasRaw, true)
  assert.deepEqual(basisRows(null), { rows: [], hasRaw: false })
  assert.equal(objectTypeLabel('recharge_refund'), '充值退款')
  assert.equal(objectTypeLabel('zz_new'), 'zz_new')
})

test('审计动作码：模块 · 操作', () => {
  assert.equal(actionLabel('settings.update'), '系统设置 · 修改')
  assert.equal(actionLabel('staff.create'), '后台账号 · 新增')
  assert.equal(actionLabel('listing.zz_unknown'), '挂牌 · 其他操作')
  assert.equal(actionLabel('不是动作码'), '不是动作码')
})

test('枚举类设置项显示中文', () => {
  const s = { key: 'content_safety_fail_mode', value: 'closed', default_value: 'closed_input_open_output', description: '' } as unknown as SystemSetting
  assert.equal(showSetting(s), '全部拦截')
  assert.ok(SETTING_ENUMS.content_safety_guard_mode.some((o) => o.label === '抽检'))
})

test('模型与价格：没有「数据导入」页签，?tab=imports 回落到模型目录', () => {
  const src = readFileSync(new URL('../src/views/admin/Models.vue', import.meta.url), 'utf8')
  assert.ok(!src.includes('ImportTab'))
  assert.ok(!src.includes("key=\"imports\""))
  assert.ok(src.includes('title="模型与价格"'))
  assert.ok(src.includes('title="待收录模型"'))
})

test('服务费率、官方端点：不显示导入自动生成的复核意见', () => {
  for (const f of ['FeeTab.vue', 'EndpointsTab.vue']) {
    const src = readFileSync(new URL(`../src/views/admin/Models/${f}`, import.meta.url), 'utf8')
    assert.ok(src.includes('(数据导入|初始化导入) imp_'), f)
    assert.ok(!src.includes('说明 / 复核意见'), f)
  }
})
