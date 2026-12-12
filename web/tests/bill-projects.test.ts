// 账单按项目拆分。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { projectFilterOptions, projectShares, statementUrl, UNASSIGNED } from '../src/utils/bill-projects.ts'

test('明细地址：整月不带 project_id，按项目 / 未分组带上', () => {
  assert.equal(statementUrl('2026-10'), '/api/console/billing/statement?month=2026-10')
  assert.equal(statementUrl('2026-10', ''), '/api/console/billing/statement?month=2026-10')
  assert.equal(statementUrl('2026-10', 'prj_abc'), '/api/console/billing/statement?month=2026-10&project_id=prj_abc')
  assert.equal(statementUrl('2026-10', UNASSIGNED), '/api/console/billing/statement?month=2026-10&project_id=none')
})

test('占比按当月合计算，合计为 0 时都是 0', () => {
  const rows = projectShares([
    { project_id: 'prj_a', project_name: '客服', consumed_micros: 5_000_000 },
    { project_id: null, project_name: '未分组', consumed_micros: 3_000_000 },
    { project_id: 'prj_b', project_name: '标注', consumed_micros: 2_000_000 },
  ])
  assert.deepEqual(rows.map((r) => r.share), [50, 30, 20])
  assert.deepEqual(projectShares([{ project_id: null, project_name: '未分组', consumed_micros: 0 }]).map((r) => r.share), [0])
})

test('筛选选项：全部在前，未分组放最后', () => {
  const opts = projectFilterOptions([
    { project_id: null, project_name: '未分组', consumed_micros: 9 },
    { project_id: 'prj_a', project_name: '客服', consumed_micros: 5 },
  ])
  assert.deepEqual(opts.map((o) => o.value), ['', 'prj_a', UNASSIGNED])
  assert.deepEqual(projectFilterOptions([]).map((o) => o.value), [''])
})
