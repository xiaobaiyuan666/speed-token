import test from 'node:test'
import assert from 'node:assert/strict'
import { validReturns, type ModelReturns, type ReturnReport } from '../src/api/market-returns.ts'
import { rate } from '../src/views/admin/Models/delivery.ts'
import { returnGroups, returnRows, smallSample } from '../src/views/admin/Models/returns.ts'
import { beijingDay } from '../src/utils/keyQueryApi.ts'

const mixed: ModelReturns = {
  model_code: 'deepseek-chat', display_name: 'DeepSeek V3',
  buyers: 20, returned: 13, same_seller: 11, same_listing: 8, interrupted: 8, recovered: 4,
}
const failedOnly = {
  model_code: 'gpt-4o-mini', display_name: '小模型',
  buyers: 0, returned: 0, same_seller: 0, same_listing: 0, interrupted: 7, recovered: 1,
}
const fewFailures = { ...mixed, model_code: 'gpt-4o', display_name: 'GPT-4o', buyers: 13, interrupted: 2, recovered: 2 }
const fewBuyers = { ...failedOnly, model_code: 'qwen', display_name: '千问', buyers: 4, interrupted: 0, recovered: 0 }
const items = [fewFailures, mixed, failedOnly, fewBuyers]
const report: ReturnReport = {
  days: 7, from: '2026-12-26T16:00:00Z', to: '2027-01-03T00:00:00+08:00', as_of: '2027-01-10T02:00:00+08:00', items,
}

test('复购去向按原挂牌、原卖家其他挂牌、仅其他卖家依次去重，失败后成交独立计数', () => {
  const groups = returnGroups(mixed)
  assert.deepEqual(groups, { original: 8, alternative: 3, changed: 2, missed: 7, unresolved: 4 })
  assert.equal(groups.original + groups.alternative + groups.changed + groups.missed, mixed.buyers)
  assert.equal(rate(mixed.returned, mixed.buyers), '65.0%')
  assert.equal(rate(mixed.recovered, mixed.interrupted), '50.0%')
  assert.equal(rate(failedOnly.returned, failedOnly.buyers), '—')
  assert.equal(rate(fewBuyers.returned, fewBuyers.buyers), '0.0%')
  assert.deepEqual([0, 1, 4, 5].map(smallSample), [false, true, true, false])
})

test('模型和展示名可与各组筛选组合，优先显示对应人数较多的模型', () => {
  const codes = (scope: Parameters<typeof returnRows>[1], search = '') => returnRows(items, scope, search).map(r => r.model_code)
  assert.deepEqual(codes('all'), ['deepseek-chat', 'gpt-4o', 'qwen', 'gpt-4o-mini'])
  assert.deepEqual(codes('changed', ' V3 '), ['deepseek-chat'])
  assert.deepEqual(codes('changed', 'gPt'), ['gpt-4o'])
  assert.deepEqual(codes('missed'), ['deepseek-chat', 'qwen'])
  assert.deepEqual(codes('unresolved'), ['gpt-4o-mini', 'deepseek-chat'])
  assert.deepEqual(codes('small'), ['gpt-4o', 'qwen'])
  assert.deepEqual(codes('small', '小模型'), [])
  assert.equal(items[0], fewFailures)
})

test('基准期按北京时间显示含首尾的日期，拒绝时段错配或日期无效的响应', () => {
  assert.equal(validReturns(report, 7), true)
  assert.equal(validReturns({ ...report, items: [mixed, mixed] }, 7), false)
  assert.equal(beijingDay(new Date(report.from)), '2026-12-27')
  assert.equal(beijingDay(new Date(report.to), -1), '2027-01-02')
  assert.equal(validReturns(report, 30), false)
  assert.equal(validReturns({ ...report, days: 30 }, 30), false)
  assert.equal(validReturns({ ...report, from: 'invalid' }, 7), false)
  assert.equal(validReturns({ ...report, days: 30, from: '2026-12-04T00:00:00+08:00', items: [] }, 30), true)
})

test('无成交但有失败后成交仍可统计，缺失或矛盾的分组不能当作零', () => {
  assert.equal(validReturns({ ...report, items: [failedOnly] }, 7), true)
  for (const patch of [
    { model_code: '' }, { same_listing: -1 }, { same_listing: 12 }, { same_seller: 14 }, { returned: 21 },
    { interrupted: 3 }, { recovered: NaN }, { recovered: 1.5 }, { buyers: undefined },
  ]) {
    assert.equal(validReturns({ ...report, items: [{ ...mixed, ...patch } as ModelReturns] }, 7), false)
  }
})
