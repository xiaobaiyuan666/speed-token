// /v1/responses 与 Codex CLI 调用示例。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { endpointOf, exampleKeyOf, langFits } from '../src/utils/apiExamples.ts'

test('示例键：按语言 + 协议挑；Claude Code、Codex、Responses 各自固定', () => {
  assert.equal(exampleKeyOf('curl', 'openai'), 'curl_openai')
  assert.equal(exampleKeyOf('python', 'anthropic'), 'python_anthropic')
  assert.equal(exampleKeyOf('claude_code', 'openai'), 'claude_code')
  assert.equal(exampleKeyOf('codex', 'anthropic'), 'codex')
  assert.equal(exampleKeyOf('responses', 'openai'), 'curl_responses')
})

test('切协议时只属于另一种协议的语言要换掉', () => {
  assert.equal(langFits('curl', 'anthropic'), true)
  assert.equal(langFits('claude_code', 'openai'), false)
  assert.equal(langFits('claude_code', 'anthropic'), true)
  assert.equal(langFits('codex', 'anthropic'), false)
  assert.equal(langFits('responses', 'openai'), true)
})

test('用量明细的接口路径按 call_type', () => {
  assert.equal(endpointOf('chat'), '/v1/chat/completions')
  assert.equal(endpointOf('messages'), '/v1/messages')
  assert.equal(endpointOf('responses'), '/v1/responses')
  assert.equal(endpointOf('embeddings'), '/v1/embeddings')
  assert.equal(endpointOf(undefined), '/v1/chat/completions')
})
