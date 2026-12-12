// 结算发票当场校验（与后端同口径）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { checkInvoice, createTotalFollower, emptyInvoice, fenMicros } from '../src/views/user/Statements/invoice-check.ts'

const NOW = Date.parse('2026-11-16T04:00:00Z') // 北京时间 2026-11-16 12:00
const ok = { ...emptyInvoice(1_234_500_000), fileKey: 'invoice/a.pdf', files: [{ key: 'invoice/a.pdf', name: 'a.pdf' }], invoiceNo: '24110000000000000001', invoiceDate: '2026-11-16', tax: '69.88' }

test('价税合计默认填申请金额，字段齐全就能提交', () => {
  assert.equal(ok.total, '1234.50')
  const r = checkInvoice(ok, 1_234_500_000, NOW)
  assert.deepEqual(r.problems, [])
  assert.equal(r.totalMicros, 1_234_500_000)
  assert.equal(r.taxMicros, 69_880_000)
})

test('号码、日期、税额、文件缺一个都不能提交', () => {
  const r = checkInvoice({ ...emptyInvoice(1_000_000) }, 1_000_000, NOW)
  assert.equal(r.problems.length, 4)
})

test('价税合计与申请金额不一致、税额不小于价税合计、日期晚于今天、号码格式不对', () => {
  assert.match(checkInvoice({ ...ok, total: '1234.00' }, 1_234_500_000, NOW).problems.join(), /不一致/)
  assert.match(checkInvoice({ ...ok, tax: '1234.50' }, 1_234_500_000, NOW).problems.join(), /税额不能/)
  assert.match(checkInvoice({ ...ok, invoiceDate: '2026-11-17' }, 1_234_500_000, NOW).problems.join(), /晚于今天/)
  assert.match(checkInvoice({ ...ok, invoiceNo: 'No.1' }, 1_234_500_000, NOW).problems.join(), /8～20/)
  assert.deepEqual(checkInvoice({ ...ok, invoiceNo: ' 2411 0000 0000 0000 0001 ', tax: '0' }, 1_234_500_000, NOW).problems, [])
})

test('元转微元：最多两位小数', () => {
  assert.equal(fenMicros('12'), 12_000_000)
  assert.equal(fenMicros('12.3'), 12_300_000)
  assert.equal(fenMicros('1,234.56'), 1_234_560_000)
  assert.equal(fenMicros('1.234'), null)
  assert.equal(fenMicros('-1'), null)
  assert.equal(fenMicros(''), null)
})

test('发起结算申请弹窗重开时价税合计重新带出；卖家改过的不覆盖（审查修正）', () => {
  const f = createTotalFollower()
  let inv = f.reset(0)
  inv = f.follow(inv, 1_000_000_000) // 加载出对账单
  assert.equal(inv.total, '1000.00')
  // 关掉再打开：表单重置，合计没变也要带出
  inv = f.reset(1_000_000_000)
  assert.equal(inv.total, '1000.00')
  inv = f.follow(inv, 1_000_000_000)
  assert.equal(inv.total, '1000.00')
  // 再打开、合计变了
  inv = f.reset(1_000_000_000)
  inv = f.follow(inv, 2_000_000_000)
  assert.equal(inv.total, '2000.00')
  // 卖家手改后不覆盖
  inv = f.follow({ ...inv, total: '1999.00' }, 3_000_000_000)
  assert.equal(inv.total, '1999.00')
})
