// Codex 等 Responses 客户端只在原生支持 /v1/responses 的挂牌上能用全部工具——CC Switch 导入时优先选这类模型
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { ccAppOf, needsNative, pickModel } from '../src/utils/ccswitch.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('只有走 /v1/responses 的应用（Codex、Grok Build）需要原生挂牌', () => {
  assert.equal(needsNative(ccAppOf('codex')!), true)
  assert.equal(needsNative(ccAppOf('grokbuild')!), true)
  assert.equal(needsNative(ccAppOf('opencode')!), false)
  assert.equal(needsNative(ccAppOf('claude')!), false)
})

test('Codex 默认模型：先在原生支持的模型里按推荐词挑，没有原生的才退回全部', () => {
  const sale = ['gpt-6.1-sol', 'gpt-6.2-sol', 'claude-sonnet-5-5']
  const codex = ccAppOf('codex')!
  assert.equal(pickModel(codex, sale, null, ['gpt-6.2-sol']), 'gpt-6.2-sol')
  assert.equal(pickModel(codex, sale, null, ['claude-sonnet-5-5']), 'claude-sonnet-5-5') // 原生里没有 gpt：原生优先于推荐词
  assert.equal(pickModel(codex, sale, null, []), 'gpt-6.1-sol')
  assert.equal(pickModel(codex, sale, ['gpt-6.1-sol'], ['gpt-6.2-sol']), 'gpt-6.1-sol') // Key 范围里没有原生的：退回范围内
  // 非 Responses 应用不看原生标记
  assert.equal(pickModel(ccAppOf('opencode')!, sale, null, ['gpt-6.2-sol']), 'claude-sonnet-5-5')
})

test('导入面板：原生模型排前并标「原生」，选了不原生的给提示；行情带 responses_native', () => {
  const v = read('src/components/CcSwitchImport.vue')
  assert.match(v, /r\.responses_native/)
  assert.match(v, /class="ccs__tag">原生</)
  assert.match(v, /暂无原生支持 Responses API 的挂牌/)
  assert.match(read('src/api/market.ts'), /responses_native\?: boolean/)
})
