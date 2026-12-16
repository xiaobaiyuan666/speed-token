import assert from 'node:assert/strict'
import test from 'node:test'
import type { ListingAutoRetest } from '../src/api/console/sell-listings'
import { recoveryGuide, retestResult } from '../src/utils/todo-view.ts'

const auto: ListingAutoRetest = {
  enabled: true, attempts: 2, next_at: '2026-12-15T00:30:00Z', last_at: '2026-12-14T22:00:00Z', last_result: 'fail',
  budget_stopped_today: false, repeated: false, delist_at: '2099-12-19T20:00:00Z', needs_new_key: false, review_needed: false,
}
const row = { status: 'paused', pause_reason: 'low_success', paused_by: 'system', auto_retest: auto } as const

test('有本轮任务时展示进度，暂停状态下禁止重复发起重测和恢复', () => {
  for (const kind of ['resume', 'reverify'] as const) {
    for (const status of ['queued', 'running'] as const) {
      const g = recoveryGuide({ ...row, pause_reason: kind === 'resume' ? 'seller' : 'low_success', recovery_task: { id: 'x', status, kind } })
      assert.equal(g.stage, 'testing')
      assert.equal(g.action, 'none')
      assert.equal(g.next, undefined)
      assert.match(g.text, status === 'queued' ? /排队/ : /进行/)
    }
  }
  assert.equal(recoveryGuide({ ...row, status: 'listed' }).text, '')
  assert.equal(recoveryGuide({ ...row, auto_retest: { ...auto, last_result: 'running' } }).action, 'none')
})

test('指纹和附加量按实际复核状态处理，人工复核覆盖旧的重测时间', () => {
  for (const pause_reason of ['fingerprint', 'overhead']) {
    const pending = { ...row, pause_reason }
    assert.equal(recoveryGuide(pending).stage, 'scheduled')
    assert.equal(recoveryGuide(pending).next, auto.next_at)
    assert.equal(recoveryGuide(pending).action, 'retest')
    const g = recoveryGuide({ ...pending, auto_retest: { ...auto, review_needed: true, note_at: auto.last_at } })
    assert.equal(g.next, undefined)
    assert.equal(g.action, 'explain')
    assert.equal(g.label, '修改说明')
  }
  for (const pause_reason of ['reconcile', 'metering']) {
    assert.equal(recoveryGuide({ ...row, pause_reason, auto_retest: null }).action, 'explain')
  }
})

test('停测、预算、临近下架不共用自动恢复提示，结果存疑与平台无结论分开', () => {
  const repeated = recoveryGuide({ ...row, auto_retest: { ...auto, repeated: true } })
  assert.equal(repeated.action, 'retest')
  assert.equal(repeated.next, undefined)
  assert.match(repeated.text, /停止/)
  const budget = recoveryGuide({ ...row, auto_retest: { ...auto, budget_stopped_today: true } })
  assert.equal(budget.next, auto.next_at)
  assert.match(budget.text, /预算/)
  assert.equal(recoveryGuide({ ...row, auto_retest: { ...auto, next_at: auto.delist_at } }).next, undefined)
  const expired = recoveryGuide({ ...row, auto_retest: { ...auto, next_at: null, delist_at: '2000-01-01T00:00:00Z' } })
  assert.match(expired.text, /已到下架期限/)
  assert.equal(expired.action, 'none')
  assert.equal(retestResult.gray, '结果存疑')
  assert.equal(retestResult.error, '未出结论')
  assert.equal(retestResult.pass, '通过')
})

test('采购联动、人工和未知暂停不提供无效恢复入口', () => {
  for (const pause_reason of ['po_supplier', 'po_exhausted', 'po_exclusive']) {
    assert.equal(recoveryGuide({ ...row, pause_reason }).action, 'none')
  }
  assert.match(recoveryGuide({ ...row, pause_reason: 'po_exhausted' }).text, /续付/)
  for (const pause_reason of ['operator', 'unknown', null]) {
    assert.equal(recoveryGuide({ ...row, pause_reason }).action, 'contact')
  }
  assert.equal(recoveryGuide({ ...row, paused_by: 'operator' }).action, 'contact')
  assert.equal(recoveryGuide({ ...row, paused_by: 'risk' }).action, 'contact')
})

test('卖家恢复、改价、替换 Key 分路径，卖出能力冻结时不可启动操作', () => {
  for (const [pause_reason, action] of Object.entries({ upstream_auth: 'replace_key', upstream_cost: 'reprice', price_cap: 'lower_price', seller: 'resume', account_disabled: 'resume', seller_frozen: 'resume' })) {
    assert.equal(recoveryGuide({ ...row, pause_reason }).action, action)
    assert.equal(recoveryGuide({ ...row, pause_reason }, true).action, 'none')
  }
  const scheduled_price = { effective_from: '2026-12-16T09:00:00Z' } as NonNullable<Parameters<typeof recoveryGuide>[0]['scheduled_price']>
  assert.equal(recoveryGuide({ ...row, pause_reason: 'upstream_cost', scheduled_price }).action, 'none')
})

import type { SellerListing } from '../src/api/console/sell-listings'
import { recoverySummary, newlyRestored, followupSummary } from '../src/views/user/MyListings/recovery-result.ts'
import { fingerprintGap, recheckBlock, retestWarning } from '../src/views/user/AssetDetail/recheck-state.ts'

test('仅展示已归类的本轮恢复结果，客户端不回显未知上游报错', () => {
  const outcome = (result: string, kind: 'resume' | 'reverify' = 'resume', pause_reason = 'seller') =>
    recoverySummary({ ...row, pause_reason, recovery_result: { id: 'probe', kind, result, finished_at: '2026-12-14T23:00:00Z' } })
  assert.equal(outcome('auth_failed')?.replaceKey, true)
  assert.match(outcome('platform_error')!.text, /平台检测/)
  assert.equal(outcome('platform_error')!.replaceKey, false)
  assert.doesNotMatch(outcome('raw-private')!.text, /raw-private/)
  assert.doesNotMatch(outcome('constructor')!.text, /constructor/)
  assert.match(outcome('fail', 'reverify')!.text, /对照报告/)
  assert.match(outcome('pass', 'reverify', 'fingerprint')!.text, /至少 2 小时/)
  assert.equal(recoverySummary({ ...row, recovery_task: { id: 'r', status: 'running', kind: 'reverify' } }), undefined)
})

test('从当前页消失不代表恢复，须核对本人资产、模型、状态和恢复时间', () => {
  const old = { ...row, id: 'l', asset_id: 'a', seller_id: 's', model_code: 'model', paused_at: '2026-12-14T23:00:00Z',
    recovery_task: { kind: 'resume', status: 'queued', id: 'probe' } } as SellerListing
  const fresh = { ...old, status: 'listed', status_changed_at: '2026-12-14T23:01:00Z' } as SellerListing
  assert.deepEqual(newlyRestored([old], [fresh]), [fresh])
  assert.deepEqual(newlyRestored([old], []), [])
  for (const changed of [{ seller_id: 'x' }, { asset_id: 'x' }, { id: 'x' }, { model_code: 'x' }, { status: 'delisted' }, { status_changed_at: '2026-12-14T22:59:59Z' }]) {
    assert.deepEqual(newlyRestored([old], [{ ...fresh, ...changed } as SellerListing]), [])
  }
})

test('确认重测前核对暂停轮次和正在执行的报告，提示模型一致性的等待间隔', () => {
  const l = { ...row, paused_at: '2026-12-14T23:00:00.10111Z' }
  const state = { ...l, revision: 'ready', busy: false }
  assert.equal(recheckBlock(l, state), '')
  assert.match(recheckBlock(l, undefined), /刷新/)
  assert.match(recheckBlock(l, { ...state, busy: true }), /进度/)
  assert.match(recheckBlock(l, { ...state, status: 'listed' }), /变化/)
  assert.match(recheckBlock(l, { ...state, paused_at: '2026-12-14T23:00:00.10112Z' }), /变化/)
  assert.match(recheckBlock(l, { ...state, pause_reason: 'address' }), /变化/)
  assert.match(retestWarning({ ...l, pause_reason: 'fingerprint' }), /重新等待 2 小时/)
})

test('模型一致性只在本轮通过后不足两小时提醒，转人工后不误报', () => {
  const result = { id: 'v1', kind: 'reverify', result: 'pass', finished_at: '2026-12-16T01:40:21.458Z' } as const
  const l = { ...row, paused_at: '2026-12-16T01:00:00Z', pause_reason: 'fingerprint', recovery_result: result }
  const early = Date.parse('2026-12-16T03:40:21.450Z')
  assert.equal(fingerprintGap(l, early), Date.parse('2026-12-16T03:40:22Z'))
  assert.equal(fingerprintGap(l, early + 8), undefined)
  assert.equal(fingerprintGap({ ...l, auto_retest: { ...auto, review_needed: true } }, early), undefined)
  assert.equal(fingerprintGap({ ...l, recovery_result: { ...result, result: 'fail' } }, early), undefined)
  assert.equal(fingerprintGap({ ...l, pause_reason: 'unavailable' }, early), undefined)
  assert.match(retestWarning(l, '12-16 11:40:22'), /最早可于 12-16 11:40:22/)
})

test('恢复后按实际交付展示，暂无交易样本不判定恢复质量', () => {
  const base = {
    id: 'lst_x', asset_id: 'ast_1', asset_name: '线路', model_code: 'm', short_code: 'abc123',
    restored_at: '2026-12-14T09:00:00Z', recoveries: 1, previous_reason: 'unavailable',
    delivered: 0, failed: 0, limited: 0, disconnected: 0, interrupted: 0, other: 0,
  }
  assert.equal(followupSummary(base).label, '待观察')
  assert.equal(followupSummary({ ...base, delivered: 2 }).label, '有交付')
  const mixed = followupSummary({ ...base, delivered: 3, interrupted: 1, failed: 1, limited: 1 })
  assert.equal(mixed.label, '有异常')
  assert.match(mixed.result, /3 \/ 6/)
  assert.equal(mixed.details, '断流 1 · 服务异常 1 · 限流 1')
  const disconnected = followupSummary({ ...base, disconnected: 1 })
  assert.equal(disconnected.label, '未交付')
  assert.equal(disconnected.warning, false)
  assert.equal(followupSummary({ ...base, delivered: 8, paused_at: '2026-12-14T09:59:00Z' }).label, '再次暂停')
})
