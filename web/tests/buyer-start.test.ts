// 注册后落地地址、快速开始页挑哪把 Key、「试调」能不能点。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { afterRegisterTarget } from '../src/views/public/Login/target.ts'
import { pickKey, tryBlockedReason } from '../src/views/user/Start/helpers.ts'

test('注册后一律先进 /start，来源页带在地址上；注册时的勾选不进地址栏', () => {
  assert.equal(afterRegisterTarget(undefined), '/start?new=1')
  assert.equal(afterRegisterTarget('/hall/gpt-4o'), '/start?new=1&from=%2Fhall%2Fgpt-4o')
  // 站外地址、协议相对地址、/start 自己都不当来源页
  assert.equal(afterRegisterTarget('https://evil.example'), '/start?new=1')
  assert.equal(afterRegisterTarget('//evil.example'), '/start?new=1')
  assert.equal(afterRegisterTarget('/start?x=1'), '/start?new=1')
})

const k = (o: Record<string, unknown>) => ({ status: 'enabled', expired: false, created_via: 'manual', created_at: '2026-11-01T00:00:00Z', ...o }) as any

test('快速开始页显示哪把 Key：优先一键创建的，其次最新的启用中的', () => {
  assert.equal(pickKey([]), null)
  assert.equal(pickKey([k({ id: 'a', status: 'disabled' }), k({ id: 'b', expired: true })]), null)
  assert.equal(pickKey([k({ id: 'a' }), k({ id: 'b', created_at: '2026-11-10T00:00:00Z' })])?.id, 'b')
  assert.equal(pickKey([k({ id: 'a', created_via: 'quick_buy' }), k({ id: 'b', created_at: '2026-11-10T00:00:00Z' })])?.id, 'a')
})

test('试调：要明文 Key、通道就绪，且充值余额 > 0 或体验额度 > 0 且是自营模型', () => {
  const base = { engineReady: true, hasSecret: true, cash: 0, gift: 0, selfOperated: false }
  assert.match(tryBlockedReason({ ...base, hasSecret: false })!, /可用的 Key/)
  // 没有明文但有 Key 时按 Key ID 代为试调，不再挡
  assert.equal(tryBlockedReason({ ...base, hasSecret: false, hasKey: true, cash: 1 }), null)
  assert.match(tryBlockedReason({ ...base, engineReady: false, cash: 1 })!, /开通中/)
  assert.equal(tryBlockedReason({ ...base, cash: 1 }), null)
  assert.match(tryBlockedReason({ ...base, gift: 1_000_000 })!, /仅限自营/)
  assert.equal(tryBlockedReason({ ...base, gift: 1_000_000, selfOperated: true }), null)
  assert.match(tryBlockedReason(base)!, /充值/)
})

test('只有体验额度、在售没有任何自营模型时，直接提示充值（不让用户去找不存在的标记）', () => {
  const base = { engineReady: true, hasSecret: true, cash: 0, gift: 1_000_000, selfOperated: false }
  assert.match(tryBlockedReason({ ...base, anySelfOperated: false }) ?? '', /当前没有在售的自营模型，充值后即可测试/)
  assert.match(tryBlockedReason({ ...base, anySelfOperated: true }) ?? '', /换成标有「可用体验额度」的模型/)
  assert.equal(tryBlockedReason({ ...base, selfOperated: true, anySelfOperated: true }), null)
})
