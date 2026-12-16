import { test } from 'node:test'
import assert from 'node:assert/strict'
import { validWatchAlerts, watchAlertChange } from '../src/views/public/Hall/watch-alerts.ts'
import { initialWatchChanges, reconcileWatchlist, splitWatchChanges } from '../src/utils/watchlist.ts'

const current = { supply_enabled: true, drop_enabled: true, drop_percent: 5 }

test('未读取自选提醒或设置未改变时不发起写入', () => {
  assert.equal(watchAlertChange(null, true, true, '5').settings, null)
  assert.equal(watchAlertChange(current, true, true, '05').settings, null)
  assert.equal(validWatchAlerts(undefined), false)
  assert.equal(validWatchAlerts(current), true)
  for (const drop_percent of [-1, 0, NaN, 2.5, 101, Infinity]) {
    assert.equal(validWatchAlerts({ ...current, drop_percent }), false)
  }
  assert.equal(validWatchAlerts(JSON.parse('{"supply_enabled":"false","drop_enabled":true,"drop_percent":1}')), false)
})

test('恢复供应和降价可独立设置，关闭降价时保留上次保存的有效门槛', () => {
  assert.deepEqual(watchAlertChange(current, false, true, '5').settings, { ...current, supply_enabled: false })
  assert.deepEqual(watchAlertChange(current, true, false, '').settings, { ...current, drop_enabled: false })
  const bothOff = { ...current, supply_enabled: false, drop_enabled: false }
  assert.deepEqual(watchAlertChange(current, false, false, '12').settings, bothOff)
  assert.deepEqual(watchAlertChange(bothOff, false, true, '9').settings, { ...bothOff, drop_enabled: true, drop_percent: 9 })
  assert.equal(watchAlertChange(bothOff, false, false, '').settings, null)
})

test('降幅只接受 1 到 100 的整数百分比，不自动四舍五入或截断', () => {
  for (const p of ['1', ' 10 ', '100']) {
    assert.deepEqual(watchAlertChange(current, true, true, p), { settings: { ...current, drop_percent: Number(p) }, error: '' })
  }
  for (const p of ['', ' ', '0', '-1', '1.8', '1e1', '101', '10%', '1,0', '0x2']) {
    const change = watchAlertChange(current, false, true, p)
    assert.equal(change.settings, null)
    assert.ok(change.error)
  }
})

test('游客登录合并一次，账号缓存不会恢复其他设备已取消的模型或覆盖新自选', () => {
  const list = ['added-by-guest', 'old']
  assert.deepEqual(splitWatchChanges(initialWatchChanges('u1', null, list, null)), { add: list, remove: [] })
  const same = initialWatchChanges('u1', 'u1', list, null)
  assert.equal(same.size, 0)
  assert.deepEqual(reconcileWatchlist(['other-device'], same, new Map()).list, ['other-device'])
  assert.equal(initialWatchChanges('u2', 'u1', list, null).size, 0)
})

test('重新打开时只恢复本账号未确认的增删，不恢复只读副本里的星标', () => {
  const raw = JSON.stringify({ owner: 'u1', changes: [['a', true], ['b', true], ['a', false]] })
  const pending = initialWatchChanges('u1', 'u1', ['old'], raw)
  assert.deepEqual(splitWatchChanges(pending), { add: ['b'], remove: ['a'] })
  assert.deepEqual(reconcileWatchlist(['other-device', 'a'], pending, new Map()).list, ['other-device', 'b'])
  assert.equal(initialWatchChanges('u2', 'u2', ['old'], raw).size, 0)
  assert.equal(initialWatchChanges('u2', 'u1', ['old'], raw).size, 0)
  assert.equal(initialWatchChanges('u1', 'u1', ['old'], '{').size, 0)
  assert.equal(initialWatchChanges('u1', 'u1', [], '{"owner":"u1","changes":[null,[1,2],["a","false"]]}').size, 0)
})

test('账号回包只确认已发送的改动，保留在途反选和其他新改动，重试不会反转星标', () => {
  const sent = new Map([['a', true], ['b', false], ['c', true]])
  const current = new Map([['a', false], ['b', true], ['c', true], ['d', true]])
  const { list, remaining } = reconcileWatchlist(['a', 'c', 'other-device'], current, sent)
  assert.deepEqual(list, ['c', 'other-device', 'b', 'd'])
  assert.deepEqual(splitWatchChanges(remaining), { add: ['b', 'd'], remove: ['a'] })
  assert.deepEqual(reconcileWatchlist(list, remaining, new Map()).list, list)
  assert.equal(reconcileWatchlist(list, remaining, remaining).remaining.size, 0)
  assert.equal(current.size, 4)
})
