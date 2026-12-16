import { test } from 'node:test'
import assert from 'node:assert/strict'
import { eligibleAlternatives, originIssue, preferPeers, sellerRelation } from '../src/views/user/Usage/alternatives.ts'
import type { AlternativeReport, UnavailableListing } from '../src/api/console/usage-compare.ts'

const source: UnavailableListing = {
  short_code: 'demo01', seller_fold_key: 'seller-a', model_code: 'demo-chat',
  reason: 'paused', calls: 3, last_used: '2026-12-14T00:00:00Z',
}
const report: AlternativeReport = { items: [source], truncated: false, eligible: ['demo02', 'demo03'] }
const offer = { short_code: 'demo02', seller_fold_key: 'seller-b', mine: false, can_buy: true,
  verify_status: 'verified', quality_tier: 'normal' } as const

test('已恢复、换卖家、失效原因变更或模型不一致时丢弃历史推荐', () => {
  assert.equal(originIssue(source, report), '')
  for (const items of [[], [{ ...source, seller_fold_key: 'seller-b' }], [{ ...source, model_code: 'other' }],
    [{ ...source, short_code: 'demo03' }], [{ ...source, reason: 'delisted' as const }], [source, source],
    [{ ...source, calls: source.calls + 1 }], [{ ...source, last_used: '2026-12-15T00:00:00Z' }]]) {
    assert.match(originIssue(source, { ...report, items }), /已变更/)
    assert.deepEqual(eligibleAlternatives(source, { ...report, items }, [offer]), [])
  }
})

test('公开行情还保留旧挂牌时，只接受当前账号能买的已验真、质量正常的候选', () => {
  const same = { ...offer, short_code: 'demo03', seller_fold_key: source.seller_fold_key }
  const filtered = eligibleAlternatives(source, { ...report, eligible: ['demo01', 'demo02', 'demo03'] }, [
    offer, same, { ...offer, short_code: 'demo01' }, { ...offer, short_code: 'demo04' }, { ...offer, can_buy: false },
    { ...offer, mine: true }, { ...offer, verify_status: 'rechecking' }, { ...offer, quality_tier: 'fallback' },
    { ...offer, quality_tier: 'degraded' },
  ])
  assert.deepEqual(filtered, [offer, same])
  assert.deepEqual(eligibleAlternatives(source, { ...report, eligible: undefined }, [offer]), [])
})

test('优先其他卖家，同组仍按试算价排列，缺失标识时不宣称是其他卖家', () => {
  const sorted = [{ quote: source }, { quote: offer }, { quote: { ...offer, short_code: 'demo03' } }]
  assert.deepEqual(preferPeers(source, sorted), [sorted[1], sorted[2], sorted[0]])
  assert.equal(sellerRelation(source, offer), '其他卖家')
  assert.equal(sellerRelation(source, source), '同一卖家')
  assert.equal(sellerRelation(source, { seller_fold_key: '' }), '卖家待确认')
})
