// 审计哈希链面板文案。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { bjDay, checkRange, rangeDays, shortHash, verifySummary } from '../src/views/admin/Users/audit-chain.ts'
import type { AuditChainVerify } from '../src/api/admin/audit-chain.ts'

const base: AuditChainVerify = {
  from: '2026-11-01', to: '2026-11-03', ok: true, rows_checked: 7, anchor_seq: 0, first_seq: 1, last_seq: 7, unsealed_in_range: 0,
  breaks: [], breaks_truncated: false, days: [], checked_at: '2026-11-04T00:00:00Z',
}

test('区间天数与预检', () => {
  assert.equal(rangeDays('2026-11-01', '2026-11-01'), 1)
  assert.equal(rangeDays('2026-11-01', '2026-11-30'), 30)
  assert.equal(rangeDays('2026-11-02', '2026-11-01'), 0)
  assert.equal(rangeDays('bad', '2026-11-01'), 0)
  assert.equal(checkRange('', ''), '请选择校验区间')
  assert.equal(checkRange('2026-11-02', '2026-11-01'), '结束日期不能早于开始日期')
  assert.match(checkRange('2026-01-01', '2026-12-31'), /最多校验 92 天/)
  assert.equal(checkRange('2026-11-01', '2026-11-18'), '')
})

test('北京日期', () => {
  assert.equal(bjDay(0, new Date('2026-11-17T16:30:00Z')), '2026-11-18')
  assert.equal(bjDay(-1, new Date('2026-11-17T16:30:00Z')), '2026-11-17')
})

test('结论文案', () => {
  assert.match(verifySummary(base), /^校验通过：.*共 7 条/)
  assert.match(verifySummary({ ...base, unsealed_in_range: 2 }), /另有 2 条新记录尚未存证/)
  const bad = verifySummary({
    ...base,
    ok: false,
    breaks: [
      { chain_seq: 5, audit_id: 'aud_1', kind: 'hash_mismatch', detail: '' },
      { chain_seq: 3, audit_id: 'aud_2', kind: 'gap', detail: '' },
      { chain_seq: 3, audit_id: 'aud_2', kind: 'prev_mismatch', detail: '' },
    ],
    breaks_truncated: true,
    days: [{ day: '2026-11-03', row_count: 4, last_seq: 7, recomputed_root: 'a', stored_root: 'b', stored_match: false, storage: 'ok', ok: false, stored_row_count: 4 }],
  })
  assert.equal(bad, '校验未通过：内容被修改 1 处；记录衔接异常 1 处；记录缺失 1 处；校验值不一致的日期：2026-11-03（仅列出前 50 处）')
})

test('哈希缩写', () => {
  assert.equal(shortHash(null), '—')
  assert.equal(shortHash('abc'), 'abc')
  assert.equal(shortHash('0123456789abcdef0123456789'), '0123456789…456789')
})
