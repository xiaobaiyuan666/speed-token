// 用量页比价写法、Codex 文档、注册重点条款、模型详情原生 Responses
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { savingPpmText } from '../src/utils/discount.ts'
const savingOf = (ref: number, paid: number) => (ref > 0 ? Math.round(((ref - paid) / ref) * 1_000_000) : null)
const savingPctText = savingPpmText
import { AGREEMENT_SUMMARY, AGREEMENT_SUMMARY_VERSION } from '../src/utils/legal.ts'
import { readFileSync } from 'node:fs'

test('用量比价写「X 折」，低于 1 折（参考价待复核）不显示，多付与持平照旧', () => {
  assert.equal(savingPctText(savingOf(1000, 330)), '3.3 折')
  assert.equal(savingPctText(savingOf(1000, 500)), '5 折')
  assert.equal(savingPctText(savingOf(1000, 20)), '')
  assert.equal(savingPctText(savingOf(1000, 1050)), '多付 5%')
  assert.equal(savingPctText(savingOf(1000, 998)), '持平')
  assert.equal(savingPctText(savingOf(0, 10)), '')
})

test('注册重点条款每条不超过 45 字，摘要版本已更新', () => {
  for (const t of AGREEMENT_SUMMARY.register) assert.ok(t.length <= 45, t)
  assert.notEqual(AGREEMENT_SUMMARY_VERSION, 'sum-20261121')
})

test('Codex 文档不再说 apply_patch 处处可用，提示选原生支持的模型', () => {
  const s = readFileSync(new URL('../src/views/public/Docs/pages/clients.ts', import.meta.url), 'utf8')
  assert.ok(!s.includes("'Codex 用到的 shell、apply_patch 等客户端工具照常可用"))
  assert.ok(s.includes('no_native_listing') && s.includes('原生支持的挂牌上'))
})

test('模型详情按原生挂牌数说明 /v1/responses', () => {
  const s = readFileSync(new URL('../src/views/public/ModelDetail/ModelInfoTab.vue', import.meta.url), 'utf8')
  assert.ok(s.includes('responses_native_listings'))
  assert.ok(s.includes('Codex 可直接使用') && s.includes('Codex 改文件等自定义工具用不了'))
})
