// 买家项目：表单校验与提交体、预算进度、策略摘要、归档前检查、用量页跳转参数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  UNASSIGNED, archiveBlocker, blankProjectForm, budgetProgress, formFromProject, policyText, projectName, projectPatch, projectPayload, projectQuery, usageLink,
  validateProject, yuanToMicros,
} from '../src/utils/projects.ts'

test('校验：名称必填、设了周期必须填预算', () => {
  const f = blankProjectForm()
  assert.match(validateProject(f).name, /请填写/)
  f.name = '研发'
  assert.deepEqual(validateProject(f), {})
  f.period = 'month'
  assert.match(validateProject(f).limit, /请填写/)
  f.limitYuan = '0'
  assert.match(validateProject(f).limit, /大于 0/)
  f.limitYuan = '1.234'
  assert.match(validateProject(f).limit, /格式/)
  f.limitYuan = '500'
  assert.deepEqual(validateProject(f), {})
  f.name = 'x'.repeat(41)
  assert.match(validateProject(f).name, /40/)
  assert.equal(yuanToMicros('12.5'), 12_500_000n)
})

test('提交体：不设周期时预算为 null；阈值转 ppm；模型去重，空 = 不限', () => {
  const f = { ...blankProjectForm(), name: ' 研发 ', note: ' ', thresholds: [100, 80, 80], models: ['a', 'a'] }
  assert.deepEqual(projectPayload(f), {
    name: '研发', note: null, budget_period: 'none', budget_limit_micros: null, alert_thresholds_ppm: [800_000, 1_000_000],
    official_only: false, self_only: false, model_scope: ['a'],
  })
  const g = { ...f, period: 'week' as const, limitYuan: '1,000', models: [] }
  const p = projectPayload(g)
  assert.equal(p.budget_limit_micros, 1_000_000_000)
  assert.equal(p.model_scope, null)
})

test('回填表单', () => {
  const f = formFromProject({ name: 'P', note: null, budget: { period: 'day', limit_micros: 12_500_000, alert_thresholds_ppm: [500_000] },
    official_only: true, self_only: false, model_scope: null })
  assert.equal(f.limitYuan, '12.5')
  assert.deepEqual(f.thresholds, [50])
  assert.equal(f.officialOnly, true)
  assert.deepEqual(f.models, [])
})

test('预算进度与策略摘要', () => {
  assert.equal(budgetProgress({ period: 'none', limit_micros: null, used_micros: 5, alert_thresholds_ppm: [] }), null)
  assert.equal(budgetProgress({ period: 'day', limit_micros: 100, used_micros: 50, alert_thresholds_ppm: [800_000] })?.status, 'normal')
  assert.equal(budgetProgress({ period: 'day', limit_micros: 100, used_micros: 85, alert_thresholds_ppm: [800_000] })?.status, 'warning')
  const full = budgetProgress({ period: 'day', limit_micros: 100, used_micros: 150, alert_thresholds_ppm: [800_000] })
  assert.equal(full?.status, 'danger')
  assert.equal(full?.percent, 100)
  assert.equal(policyText({ official_only: false, self_only: false, model_scope: null }), '不限')
  assert.equal(policyText({ official_only: true, self_only: true, model_scope: ['a', 'b'] }), '只用官方直连 · 只用自营 · 限 2 个模型')
})

test('归档前检查与用量页参数', () => {
  assert.equal(archiveBlocker({ name: 'P', enabled_key_count: 0 }), '')
  assert.match(archiveBlocker({ name: 'P', enabled_key_count: 2 }), /2 把启用中/)
  assert.deepEqual(projectQuery(''), {})
  assert.deepEqual(projectQuery(UNASSIGNED), { project_id: 'none' })
  assert.deepEqual(projectQuery('prj_1'), { project_id: 'prj_1' })
  assert.deepEqual(usageLink('prj_1'), { path: '/buy/usage', query: { project_id: 'prj_1', range: '7d' } })
  assert.equal(usageLink(null).query.project_id, 'none')
  const names = new Map([['prj_1', '研发']])
  assert.equal(projectName(null, names), '未分组')
  assert.equal(projectName('prj_1', names), '研发')
  assert.equal(projectName('prj_2', names), '（已归档的项目）')
})

test('修改只提交改动的字段：模型范围没改不发', () => {
  const orig = formFromProject({ name: 'P', note: null, budget: { period: 'day', limit_micros: 12_500_000, alert_thresholds_ppm: [800_000, 1_000_000] },
    official_only: false, self_only: false, model_scope: ['a', 'b'] })
  assert.deepEqual(projectPatch({ ...orig, models: [...orig.models], thresholds: [...orig.thresholds] }, orig), {})
  assert.deepEqual(projectPatch({ ...orig, name: 'Q' }, orig), { name: 'Q' })
  // 只调预算：周期与金额一起发，不带 model_scope
  assert.deepEqual(projectPatch({ ...orig, limitYuan: '20' }, orig), { budget_period: 'day', budget_limit_micros: 20_000_000 })
  assert.deepEqual(projectPatch({ ...orig, models: ['a'] }, orig), { model_scope: ['a'] })
  assert.deepEqual(projectPatch({ ...orig, models: [] }, orig), { model_scope: null })
})
