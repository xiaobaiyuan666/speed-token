import assert from 'node:assert/strict'
import test from 'node:test'
import type { QualityItem } from '../src/api/console/sell-reports.ts'
import { appealLink, assetLink, failureWindow, inScope, limited, qualityLink, readScope, reportLink } from '../src/views/user/Quality/links.ts'

const listed = {
  listing_id: 'lst_1', asset_id: 'ast_1', short_code: 'demo01', model_code: 'deepseek-chat',
  status: 'listed', quality_tier: 'normal', metrics: [{ window: '24h', sample_n: 80 }],
} as QualityItem

test('流量档位以接口结果为准，暂停、未审核和低样本不直接归入降权', () => {
  assert.equal(limited({ ...listed, quality_tier: 'fallback' }), true)
  assert.equal(limited({ ...listed, quality_tier: 'degraded' }), true)
  assert.equal(limited({ ...listed, metrics: [] }), false)
  for (const status of ['paused', 'pending_review', 'rejected']) {
    const it = { ...listed, status, quality_tier: 'degraded', metrics: [] } as QualityItem
    assert.equal(inScope(it, 'limited', 50), false)
    assert.equal(inScope(it, 'thin', 50), false)
    assert.equal(inScope(it, 'paused', 50), status === 'paused')
  }
})

test('仅用 24 小时有效样本和动态门槛，未出指标时也能定位该挂牌', () => {
  assert.equal(inScope(listed, 'thin', 80), false)
  assert.equal(inScope(listed, 'thin', 81), true)
  assert.equal(inScope({ ...listed, metrics: [] }, 'thin', 50), true)
  assert.equal(inScope({ ...listed, metrics: [{ ...listed.metrics[0], window: '7d' }] }, 'thin', 50), true)
  assert.equal(readScope(['thin']), 'all')
  assert.equal(readScope('limited'), 'limited')
  assert.equal(readScope('unknown'), 'all')
})

test('同模型不同挂牌的资产、报告、申诉和返回原争议各自绑定，不依据模型猜测', () => {
  const other = { ...listed, listing_id: 'lst_2', short_code: 'demo02' }
  assert.equal(reportLink(listed), '/trust/demo01')
  assert.equal(reportLink(other), '/trust/demo02')
  assert.deepEqual(assetLink(other), { path: '/sell/assets/ast_1', query: { listing_id: 'lst_2', action: 'quality' } })
  assert.deepEqual(appealLink(listed, false)?.query, { tab: 'appeals', listing: 'lst_1', short: 'demo01' })
  assert.deepEqual(qualityLink('lst_2', 'limited', 'dsp_7').query, { listing_id: 'lst_2', scope: 'limited', dispute: 'dsp_7' })
})

test('无可管理资产时不提供自测，平台自营不申诉，审核中的挂牌不展示公开报告', () => {
  assert.equal(assetLink({ ...listed, asset_id: undefined }), null)
  assert.equal(appealLink(listed, true), null)
  assert.equal(appealLink({ ...listed, short_code: '' }, false), null)
  assert.equal(reportLink({ ...listed, status: 'pending_review' }), null)
  assert.equal(reportLink({ ...listed, status: 'paused' }), '/trust/demo01')
})

test('失败调用按报告时间截取完整 24 小时，保留小数秒并正确跨月', () => {
  const at = '2026-03-01T18:53:32.547628+08:00'
  assert.deepEqual(failureWindow(at), { from: '2026-02-28T10:53:32.547628Z', to: at })
  assert.equal(failureWindow('2026-11-01T00:00:00Z')?.from, '2026-10-31T00:00:00Z')
  for (const value of [undefined, '', '2026-01-01', '2026-01-01T00:00:00', 'text']) assert.equal(failureWindow(value), null)
})
