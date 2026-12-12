// 手机端买家主流程、Key 限定模型、路由配置
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('模型列表：只有「买家承担」挂牌的模型不再显示「— / —」，悬停说明需在路由配置允许', () => {
  const s = read('src/views/public/Hall.vue')
  assert.match(s, /r\.min_price_in_micros_per_m === null && r\.listing_count > 0/)
  assert.equal((s.match(/仅「买家承担」报价/g) ?? []).length, 3)
  assert.match(s, /需先在「路由配置 › 高级设置」开启「允许附加提示词的挂牌」才能调用/)
})

test('模型列表手机：厂商、产地的标签与下拉框成组；卡片列表写明价格单位', () => {
  const s = read('src/views/public/Hall.vue')
  assert.equal((s.match(/<span class="hall__fg">/g) ?? []).length, 2)
  assert.match(s, /价格为在售最低 输入 \/ 输出，单位元 \/ 百万 token/)
})

test('手机：描述列表标签列按内容宽（覆盖页面写死的 150px）', () => {
  assert.match(read('src/styles/mobile.css'), /\.arco-descriptions-layout-horizontal \.arco-descriptions-item-label \{ width: auto !important; max-width: 40vw; \}/)
})

test('模型下拉：在售的排前面，没有在售挂牌的标「暂无在售」', () => {
  const s = read('src/views/user/Usage/util.ts')
  assert.match(s, /Number\(sale\(b\[0\]\)\) - Number\(sale\(a\[0\]\)\) \|\| a\[0\]\.localeCompare\(b\[0\]\)/)
  assert.match(s, /\(sale\(value\) \? '' : ' · 暂无在售'\)/)
  assert.match(read('src/views/user/ApiKeys/KeyFormModal.vue'), /placeholder="选择模型（在售的排在前面）"/)
})

test('用量明细：趋势图图例居中不压左轴单位；手机上次要筛选收进「更多筛选」、请求 ID 框撑满一行', () => {
  const c = read('src/views/user/Usage/UsageChart.vue')
  assert.match(c, /legend: \{ top: 0, left: 'center'/)
  assert.match(c, /grid: \{ left: 8, right: 8, top: 48/)
  const u = read('src/views/user/Usage.vue')
  assert.match(u, /<template v-if="!isMobile \|\| moreOpen">/)
  assert.match(u, /const moreCount = computed/)
  assert.match(u, /\.us__filters :deep\(\.arco-input-group\) \{ display: flex; width: 100%; \}/)
})
