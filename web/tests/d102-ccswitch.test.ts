// 一键导入到 CC Switch（ccswitch://v1/import，格式按 CC Switch 官方深链文档与 Sub2API 的做法）
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { CC_APPS, CC_USAGE_SCRIPT, ccAppOf, ccSwitchLink, codexConfig, endpointFor, pickModel, siteRoot } from '../src/utils/ccswitch.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')
const params = (link: string) => new URLSearchParams(link.slice(link.indexOf('?') + 1))
const unb64 = (s: string) => new TextDecoder().decode(Uint8Array.from(atob(s), (c) => c.charCodeAt(0)))

test('Claude Code：endpoint 是站点根地址（不带 /v1），带 Key、余额脚本，不带模型', () => {
  const link = ccSwitchLink({ app: 'claude', base: 'https://api.speedtoken.example/v1', key: 'sk-st-abc+/=' })
  assert.ok(link.startsWith('ccswitch://v1/import?'))
  const p = params(link)
  assert.equal(p.get('resource'), 'provider')
  assert.equal(p.get('app'), 'claude')
  assert.equal(p.get('name'), 'SpeedToken')
  assert.equal(p.get('endpoint'), 'https://api.speedtoken.example')
  assert.equal(p.get('apiKey'), 'sk-st-abc+/=') // URLSearchParams 已转义，解出来原样
  assert.equal(p.get('model'), null)
  assert.equal(p.get('apiFormat'), 'anthropic')
  assert.equal(p.get('usageEnabled'), 'true')
  assert.equal(unb64(p.get('usageScript')!), CC_USAGE_SCRIPT)
  assert.equal(p.get('config'), null)
})

test('Codex：endpoint 带 /v1、带模型，config 是 {"config": config.toml}，Key 写在 experimental_bearer_token', () => {
  const p = params(ccSwitchLink({ app: 'codex', base: 'https://api.speedtoken.example/', key: 'sk-st-xyz', model: 'gpt-6.1-sol' }))
  assert.equal(p.get('app'), 'codex')
  assert.equal(p.get('endpoint'), 'https://api.speedtoken.example/v1')
  assert.equal(p.get('model'), 'gpt-6.1-sol')
  const cfg = JSON.parse(unb64(p.get('config')!))
  assert.equal(cfg.config, codexConfig('https://api.speedtoken.example', 'gpt-6.1-sol', 'sk-st-xyz'))
  assert.match(cfg.config, /wire_api = "responses"/)
  assert.match(cfg.config, /experimental_bearer_token = "sk-st-xyz"/)
  assert.doesNotMatch(cfg.config, /env_key|\bauth\b/) // CC Switch 会拒绝 auth、忽略 env_key
})

test('余额脚本：调本站 /v1/credits，取 balance.available_micros，单位人民币', () => {
  assert.match(CC_USAGE_SCRIPT, /"\/v1\/credits"/)
  assert.match(CC_USAGE_SCRIPT, /available_micros \/ 1000000/)
  assert.match(CC_USAGE_SCRIPT, /unit: "CNY"/)
  assert.equal(siteRoot('https://a.b/v1/'), 'https://a.b')
})

test('应用列表：覆盖本站接口能服务的 CC Switch 应用，不列 Gemini 原生、Claude Desktop、MiniMax Code', () => {
  const ids = CC_APPS.map((a) => a.id)
  for (const id of ['claude', 'codex', 'opencode', 'grokbuild', 'kimi', 'dsh', 'copilot', 'zcode', 'workbuddy', 'openclaw', 'hermes', 'pi', 'omp']) {
    assert.ok(ids.includes(id), id)
  }
  for (const id of ['gemini', 'agy', 'claude-desktop', 'mcode']) assert.ok(!ids.includes(id), id)
  // CC Switch 要求必须带模型的应用（parser.rs）都标了 needsModel
  for (const id of ['pi', 'kimi', 'dsh', 'omp', 'workbuddy', 'zcode']) assert.ok(ccAppOf(id)!.needsModel, id)
  // WorkBuddy 只支持 openai_chat（provider.rs native_value）
  assert.equal(ccAppOf('workbuddy')!.format, 'openai_chat')
})

test('通用应用：endpoint 带 /v1、apiFormat=openai_chat、带模型与图标；不在列表的应用不出链接', () => {
  const p = params(ccSwitchLink({ app: 'opencode', base: 'https://api.speedtoken.example', key: 'k', model: 'claude-sonnet-5-5', iconUrl: 'https://www.speedtoken.example/favicon.svg' }))
  assert.equal(p.get('endpoint'), 'https://api.speedtoken.example/v1')
  assert.equal(p.get('apiFormat'), 'openai_chat')
  assert.equal(p.get('model'), 'claude-sonnet-5-5')
  assert.equal(p.get('iconUrl'), 'https://www.speedtoken.example/favicon.svg')
  assert.equal(params(ccSwitchLink({ app: 'opencode', base: 'http://127.0.0.1:18080/v1', key: 'k', model: 'm', iconUrl: 'http://x/y.svg' })).get('iconUrl'), null) // 非 https 不带
  assert.equal(ccSwitchLink({ app: 'gemini', base: 'https://a', key: 'k' }), '')
  assert.equal(endpointFor(ccAppOf('claude')!, 'https://a/v1'), 'https://a')
})

test('默认模型：按应用推荐词，Key 限定了模型时只在范围里挑', () => {
  const sale = ['claude-sonnet-5-5', 'glm-4-plus', 'gpt-6.1-sol']
  assert.equal(pickModel(ccAppOf('codex')!, sale), 'gpt-6.1-sol')
  assert.equal(pickModel(ccAppOf('zcode')!, sale), 'glm-4-plus')
  assert.equal(pickModel(ccAppOf('opencode')!, sale), 'claude-sonnet-5-5')
  assert.equal(pickModel(ccAppOf('codex')!, sale, ['claude-sonnet-5-5']), 'claude-sonnet-5-5')
  assert.equal(pickModel(ccAppOf('codex')!, []), null)
})

test('入口：创建 / 重置成功弹窗、快速开始有明文时给导入按钮；API Key 页写明在哪导入', () => {
  assert.match(read('src/views/user/ApiKeys/KeySecretModal.vue'), /<CcSwitchImport v-if="created\?\.secret && baseUrl"/)
  assert.match(read('src/views/user/Start.vue'), /<CcSwitchImport v-if="examples\?\.base_url"/)
  assert.match(read('src/views/user/ApiKeys.vue'), /一键加到 CC Switch/)
  assert.match(read('src/components/CcSwitchImport.vue'), /window\.location\.href = link/)
})

test('转化漏斗：单独统计先调用后首次充值；留存按注册满 7 天的人算', async () => {
  const { funnelRows, minutesText } = await import('../src/views/admin/Overview/funnel.ts')
  const rows = funnelRows([
    { key: 'registered', label: '注册', count: 10, base: 10 },
    { key: 'first_call', label: '首次成功调用', count: 4, base: 10 },
    { key: 'first_recharge', label: '首次充值', count: 6, base: 10, after_first_call_count: 2 },
    { key: 'retained_7d', label: '7 日留存', count: 1, base: 5 },
  ])
  assert.equal(rows[0].barPct, 100)
  assert.equal(rows[1].sub, '占注册 40%')
  assert.equal(rows[2].sub, '占注册 60%。成功调用的 4 人中，2 人随后首次充值（50%）')
  assert.equal(funnelRows([rows[0], rows[1], { ...rows[2], after_first_call_count: undefined }])[2].sub, '占注册 60%')
  assert.equal(funnelRows([rows[0], rows[1], { ...rows[2], after_first_call_count: 0 }])[2].sub, '占注册 60%。成功调用的 4 人中，0 人随后首次充值（0%）')
  assert.equal(funnelRows([rows[0], { ...rows[1], count: 0 }, rows[2]])[2].sub, '占注册 60%')
  assert.equal(rows[3].sub, '注册满 7 天的 5 人中 20% 仍在调用')
  assert.equal(minutesText(45), '45 分钟')
  assert.equal(minutesText(210), '3.5 小时')
  assert.equal(minutesText(null), '暂无')
  assert.match(read('src/views/admin/Overview.vue'), /<FunnelCard \/>/)
  assert.match(read('../server/internal/report/module.go'), /GET \/api\/admin\/funnel/)
})
