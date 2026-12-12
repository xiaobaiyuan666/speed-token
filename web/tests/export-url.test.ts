// CSV 导出地址与文件名。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { EXPORT_MAX_ROWS, exportCapHint, exportFileName, exportUrl } from '../src/utils/export-url.ts'

test('去掉分页与空值，其余原样带上', () => {
  assert.equal(
    exportUrl('/api/console/buy/logs/export', { page: 3, page_size: 20, from: '2026-11-01', to: '2026-11-18', model: '', tag: undefined, status: 'failed', untagged: null }),
    '/api/console/buy/logs/export?from=2026-11-01&to=2026-11-18&status=failed',
  )
  assert.equal(exportUrl('/api/console/wallet/transactions/export'), '/api/console/wallet/transactions/export')
  assert.equal(exportUrl('/x', { page: 1 }), '/x')
})

test('中文与特殊字符编码；数组重复参数；布尔与数字转字符串', () => {
  assert.equal(exportUrl('/x', { tag: '团队A&b' }), '/x?tag=%E5%9B%A2%E9%98%9FA%26b')
  assert.equal(exportUrl('/x', { k: ['a', 'b'], n: 0, f: false }), '/x?k=a&k=b&n=0&f=false')
})

test('兜底文件名用北京时间', () => {
  assert.equal(exportFileName('用量明细', new Date('2026-11-17T16:00:01Z')), '用量明细_20261118-000001.csv')
})

test('超过上限提前提示', () => {
  assert.equal(exportCapHint(undefined), '')
  assert.equal(exportCapHint(EXPORT_MAX_ROWS), '')
  assert.match(exportCapHint(EXPORT_MAX_ROWS + 1), /超过单次导出上限/)
})
