// 账号页「人工复核申请」页签只在用得上时显示。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { parseAccountTab, showAutoReviewTab, visibleAccountTabs } from '../src/views/user/Account/tabs.ts'

const none = { eligible: 0, requests: 0 }
const loading = { eligible: null, requests: null }

test('老参数照旧落页签', () => {
  assert.equal(parseAccountTab('auto-reviews'), 'auto-reviews')
  assert.equal(parseAccountTab('kyc'), 'kyc')
  assert.equal(parseAccountTab(undefined), 'profile')
  assert.equal(parseAccountTab('payout'), 'profile')
})

test('没有结论也没有记录时不显示', () => {
  assert.equal(showAutoReviewTab('profile', none, false), false)
  assert.deepEqual(
    visibleAccountTabs('profile', none, false).map((t) => t.key),
    ['profile', 'kyc', 'notify'],
  )
})

test('有可申请的结论或有过申请时显示', () => {
  assert.equal(showAutoReviewTab('profile', { eligible: 1, requests: 0 }, false), true)
  assert.equal(showAutoReviewTab('profile', { eligible: 0, requests: 3 }, false), true)
  assert.equal(showAutoReviewTab('profile', { eligible: null, requests: 2 }, false), true)
})

test('计数加载中或失败时不显示，深链接除外', () => {
  assert.equal(showAutoReviewTab('profile', loading, false), false)
  assert.equal(showAutoReviewTab('auto-reviews', loading, false), true)
  assert.equal(showAutoReviewTab('auto-reviews', none, false), true)
})

test('进过这个页签后切走不消失，顺序不变', () => {
  assert.equal(showAutoReviewTab('kyc', none, true), true)
  assert.deepEqual(
    visibleAccountTabs('kyc', none, true).map((t) => t.key),
    ['profile', 'kyc', 'notify', 'auto-reviews'],
  )
})
