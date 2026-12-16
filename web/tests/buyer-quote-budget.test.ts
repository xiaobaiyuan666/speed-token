import assert from 'node:assert/strict'
import { test } from 'node:test'
import { budgetAlternative } from '../src/views/user/Overview/BuyerQuoteBudget.ts'

const row = (id: string, total: bigint, upper: bigint | null = null) => ({ quote: { listing_id: id }, total, upper })
const others = new Set(['cheap', 'safe', 'another'])

test('预算不填或原报价仍在预算内时不催促更换', () => {
  const rows = [row('prior', 101n), row('cheap', 90n)]
  assert.equal(budgetAlternative(rows, 'prior', others, null), undefined)
  assert.equal(budgetAlternative(rows, 'prior', others, 101n), undefined)
  assert.equal(budgetAlternative(rows, 'prior', others, 100n), rows[1])
})

test('原报价不可比时只推荐其他卖家且核对附加费上限', () => {
  const rows = [row('same', 1n), row('cheap', 80n, 101n), row('another', 95n), row('safe', 90n, 100n)]
  assert.equal(budgetAlternative(rows, 'prior', others, 100n), rows[3])
  assert.equal(budgetAlternative(rows, 'prior', others, 94n), undefined)
  assert.equal(budgetAlternative([row('prior', 70n, 110n), ...rows], 'prior', others, 100n), rows[3])
})

test('大额预算的差额精确到一微元', () => {
  const max = 9223372036854775807n
  const rows = [row('prior', max + 1n), row('safe', max)]
  assert.equal(budgetAlternative(rows, 'prior', others, max), rows[1])
  assert.equal(budgetAlternative(rows, 'prior', others, max - 1n), undefined)
})
