import test from 'node:test'
import assert from 'node:assert/strict'
import type { PurchaseCosts } from '../src/api/admin/procurement'
import { purchaseCostLink } from '../src/views/admin/Overview/trade-report.ts'
import { selfProfitFoot, selfProfitTip } from '../src/views/admin/Overview/self-profit.ts'
import { readPurchaseFocus, purchaseDifferences, purchaseStatus } from '../src/views/admin/Procurement/costs.ts'

const report: PurchaseCosts = {
  records: 2, usage_cost_micros: 80_000, missing_cost_records: 0, service_fee_records: 0,
  prepaid_micros: 50_000, payable_micros: 20_000, overshoot_micros: 10_000, ledger_cost_micros: 80_000,
  ledger_prepay_balance_micros: 0, ledger_payable_balance_micros: 10_000,
  order_prepay_balance_micros: 0, order_payable_balance_micros: 10_000,
}

test('采购联查保留用量 ID 和原始微秒时间，不能用部分参数定位', () => {
  const ts = '2026-12-14T16:00:00.000023Z'
  const link = purchaseCostLink({ order_id: 'po_1', usage_id: 'use_2', po_no: 'P123', cost_micros: 40000 }, ts)
  assert.deepEqual(link.params, { id: 'po_1' })
  assert.deepEqual(readPurchaseFocus(link.query), { usage_id: 'use_2', request_time: ts })
  assert.equal(readPurchaseFocus({ costs: '1' }), undefined)
  assert.equal(readPurchaseFocus({ usage_id: 'use_1' }), null)
  assert.equal(readPurchaseFocus({ usage_id: ['use_2'], request_time: ts }), null)
})

test('采购调用与台账成本核对，累计应付与尚未结清余额分开', () => {
  assert.equal(purchaseStatus(report), '金额一致')
  assert.deepEqual(purchaseDifferences(report).map(x => x.delta), [0, 0, 0])
  const mismatch = { ...report, usage_cost_micros: 80200, ledger_prepay_balance_micros: 1, ledger_payable_balance_micros: 9800 }
  assert.equal(purchaseStatus(mismatch), '待核查')
  assert.deepEqual(purchaseDifferences(mismatch).map(x => x.delta), [200, -1, 200])
  assert.equal(purchaseStatus({ ...report, missing_cost_records: 1 }), '待核查')
  assert.equal(purchaseStatus({ ...report, service_fee_records: 1 }), '待核查')
  const empty = { ...report, records: 0, usage_cost_micros: 0, ledger_cost_micros: 0 }
  assert.equal(purchaseStatus(empty), '暂无采购调用')
  assert.equal(purchaseStatus({ ...empty, ledger_cost_micros: 1 }), '待核查')
})

test('纯采购成交指向采购单核算，避免将采购成本显示为零或无法计算', () => {
  const c = { third_party_gross_micros: 0, self_gross_micros: 72_000, self_costed_gross_micros: 0, self_cost_unknown_by_reason: { po_item: 72_000 } }
  assert.equal(selfProfitFoot(c), '采购毛利按单核算')
  assert.match(selfProfitTip(c, String), /平台采购/)
  assert.doesNotMatch(selfProfitTip(c, String), /都未知|暂无法计算/)
})
