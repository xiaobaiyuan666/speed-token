// 模型列表的 7 天最低价走势只在市场视图显示，简洁视图精简列。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const src = readFileSync(new URL('../src/views/public/Hall.vue', import.meta.url), 'utf8')

/** 按 a-table 的 key 取出该视图的表格模板 */
function tableBlock(key: string): string {
  const at = src.indexOf(`key="${key}"`)
  assert.ok(at >= 0, `缺少 key="${key}" 的表格`)
  const end = src.indexOf('</a-table>', at)
  assert.ok(end > at)
  return src.slice(at, end)
}

/** 列宽合计；同一位置二选一的列（v-if="qualityPending" 与 v-if="!qualityPending"）按较宽的一组算 */
function widthSum(b: string): number {
  const cols = [...b.matchAll(/<a-table-column([^>]*):width="(\d+)"/g)].map((m) => ({ attrs: m[1], w: Number(m[2]) }))
  const sum = (pred: (a: string) => boolean) => cols.filter((c) => pred(c.attrs)).reduce((s, c) => s + c.w, 0)
  const base = sum((a) => !a.includes('qualityPending'))
  const merged = sum((a) => a.includes('v-if="qualityPending"'))
  const split = sum((a) => a.includes('v-if="!qualityPending"'))
  return base + Math.max(merged, split)
}

test('市场视图有「7 天走势」列，用 PriceSpark 组件读 min_price_7d', () => {
  const b = tableBlock('market')
  assert.match(b, /<span>7 天走势<\/span>/)
  assert.match(b, /<PriceSpark :values="record\.min_price_7d" \/>/)
})

test('简洁视图：不显示走势、不单占「对比」列，对比勾选放在模型名旁悬停出现', () => {
  const b = tableBlock('simple')
  assert.ok(!b.includes('7 天走势') && !b.includes('PriceSpark'))
  assert.ok(!b.includes('title="对比"'))
  assert.match(b, /class="hall__cmp hall__cmp--hover"/)
  assert.match(src, /\.arco-table-tr:hover\) \.hall__cmp--hover/)
})

test('简洁视图：全部样本不足时成功率、首字延迟合成一列「服务质量」', () => {
  const b = tableBlock('simple')
  assert.match(b, /v-if="qualityPending"[\s\S]*?<span>服务质量<\/span>[\s\S]*?已验真/)
  assert.ok(!b.includes('数据积累中'))
  assert.match(b, /v-if="!qualityPending" title="24h 成功率"/)
  assert.match(b, /v-if="!qualityPending" title="首字延迟"/)
  // 买家口径与验真探测补位都没有数时才合成一列
  assert.match(src, /items\.every\(\(r\) => successShown\(r\) == null && ttftShown\(r\) == null\)/)
})

for (const key of ['simple', 'market']) {
  test(`${key} 视图横向滚动宽度不小于各列宽度之和（加列后不挤压）`, () => {
    const b = tableBlock(key)
    const x = Number(/:scroll="\{ x: (\d+) \}"/.exec(b)?.[1])
    const sum = widthSum(b)
    assert.ok(x > 0 && sum > 0)
    assert.ok(x >= sum, `scroll x ${x} < 列宽合计 ${sum}`)
  })
}
