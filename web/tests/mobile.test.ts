// 手机宽度：表格改卡片的列标题、断点前后端一致。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { cellLabels } from '../src/composables/table-cards.ts'
import { MOBILE_QUERY } from '../src/composables/viewport.ts'

test('每格按列序拿到列标题', () => {
  assert.deepEqual(cellLabels(['时间', '金额', '操作'], [1, 1, 1]), ['时间', '金额', '操作'])
})

test('跨多列的格（展开行、空数据行）不带标题，后面的格按跨列数往后数', () => {
  assert.deepEqual(cellLabels(['', '模型', '状态', '操作'], [4]), [''])
  assert.deepEqual(cellLabels(['A', 'B', 'C', 'D'], [2, 1, 1]), ['', 'C', 'D'])
})

test('列数比表头多时多出的格不带标题；colSpan 为 0 按 1 算', () => {
  assert.deepEqual(cellLabels(['A'], [1, 1]), ['A', ''])
  assert.deepEqual(cellLabels(['A', 'B'], [0, 0]), ['A', 'B'])
})

test('样式层断点与 useIsMobile 一致（767px）', () => {
  const css = readFileSync(new URL('../src/styles/mobile.css', import.meta.url), 'utf8')
  assert.equal(MOBILE_QUERY, '(max-width: 767px)')
  assert.ok(css.includes(`@media ${MOBILE_QUERY}`), 'mobile.css 的断点要和 composables/viewport.ts 一致')
})

test('上架、编辑资产、收入与结算在手机上提示用电脑操作', () => {
  const routes = readFileSync(new URL('../src/router/routes.ts', import.meta.url), 'utf8')
  for (const path of ["'/sell/new'", "'/sell/assets/:id/edit'", "'/sell/statements'"]) {
    const at = routes.indexOf(`\n    path: ${path},`)
    assert.ok(at >= 0, path)
    const block = routes.slice(at, routes.indexOf('\n  },', at))
    assert.match(block, /desktopHint: '/, `${path} 缺 desktopHint`)
  }
})
