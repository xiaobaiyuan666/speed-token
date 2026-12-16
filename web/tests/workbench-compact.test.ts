import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

const view = readFileSync(new URL('../src/views/admin/Workbench.vue', import.meta.url), 'utf8')

test('工作台只列有待办的类别，按去重后的原始行显示筛选，筛空仍可清除', () => {
  assert.match(view, /summarizeTodos\(items\.value\)\.filter\(\(c\) => c\.count > 0\)/)
  assert.match(view, /v-if="categories\.length" class="wb__cats"/)
  assert.match(view, /v-else-if="listItems\.length" class="wb__filter"/)
  assert.match(view, /listItems\.length && !groups\.length"[\s\S]*?@click="clearFilters">清除筛选/)
  assert.match(view, /Object\.assign\(filter, \{ cat: '', type: '', overdueOnly: false, minYuan: undefined \}\)/)
})

test('工作台区分加载、读取失败与空数据，保留系统配置和处理记录', () => {
  assert.match(view, /<a-skeleton v-if="mineLoading"/)
  assert.match(view, /待办加载失败.*@click="loadRole"/)
  assert.match(view, /审批加载失败.*@click="loadApprovals"/)
  assert.match(view, /v-if="week && trendDim"/)
  assert.match(view, /v-if="summary\?\.auto_today"/)
  assert.match(view, /v-else-if="summary\?\.auto_week\.length"/)
  for (const path of ['settings?tab=channels', 'system-status?tab=engine', 'system-status?tab=overview', 'system-status?tab=log', 'upstream-platforms']) {
    assert.ok(view.includes(`open('/admin/${path}')`), path)
  }
})
