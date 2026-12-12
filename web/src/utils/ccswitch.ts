/**
 * 一键导入到 CC Switch（github.com/farion1231/cc-switch，ccswitch://v1/import 深链）。
 * 格式按 CC Switch 官方《站长深链接接入指南》与源码（src-tauri/src/deeplink/parser.rs、provider.rs）：
 *   resource=provider、app、name、homepage、endpoint、apiKey、apiFormat、model、iconUrl、configFormat、用量脚本（usageScript，base64）与刷新间隔；
 *   Codex 另带 config（base64 的 {"config": "<config.toml>"}）。
 * 支持本站接口（Anthropic Messages、OpenAI Chat Completions、OpenAI Responses）能服务的全部应用；Gemini CLI、Antigravity 只说
 * Gemini 原生接口（本站不支持），Claude Desktop、MiniMax Code 的供应商 CC Switch 暂不支持深链导入，这四个不列。
 * 用量脚本调本站 GET /v1/credits（用 Key 本身鉴权），在 CC Switch 里显示可用余额（人民币）。
 */

export type CcFormat = 'anthropic' | 'openai_chat' | 'openai_responses'

export interface CcApp {
  /** CC Switch 的 app 取值 */
  id: string
  label: string
  /** 用哪种接口（链接里的 apiFormat；与该应用默认一致时也写上，读起来清楚） */
  format: CcFormat
  /** CC Switch 要求必须带模型（pi、kimi、dsh、omp、workbuddy、zcode）；Codex、Grok Build 不带会用它们自己的默认模型，这里也带上 */
  needsModel: boolean
  /** 推荐模型：名字里含这些词的排前面 */
  prefer: string[]
  /** 分组：编程助手 / 通用客户端 */
  group: 'coding' | 'agent'
}

export const CC_APPS: CcApp[] = [
  { id: 'claude', label: 'Claude Code', format: 'anthropic', needsModel: false, prefer: ['claude'], group: 'coding' },
  { id: 'codex', label: 'Codex', format: 'openai_responses', needsModel: true, prefer: ['gpt', 'codex'], group: 'coding' },
  { id: 'opencode', label: 'OpenCode', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'coding' },
  { id: 'grokbuild', label: 'Grok Build', format: 'openai_responses', needsModel: true, prefer: ['grok', 'gpt'], group: 'coding' },
  { id: 'kimi', label: 'Kimi Code', format: 'openai_chat', needsModel: true, prefer: ['kimi', 'claude', 'gpt'], group: 'coding' },
  { id: 'dsh', label: 'DeepSeek Harness', format: 'openai_chat', needsModel: true, prefer: ['deepseek', 'claude', 'gpt'], group: 'coding' },
  { id: 'copilot', label: 'GitHub Copilot', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'coding' },
  { id: 'zcode', label: 'ZCode', format: 'openai_chat', needsModel: true, prefer: ['glm', 'claude', 'gpt'], group: 'coding' },
  { id: 'workbuddy', label: 'WorkBuddy', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'coding' },
  { id: 'openclaw', label: 'OpenClaw', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'agent' },
  { id: 'hermes', label: 'Hermes', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'agent' },
  { id: 'pi', label: 'Pi', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'agent' },
  { id: 'omp', label: 'Oh My Pi', format: 'openai_chat', needsModel: true, prefer: ['claude', 'gpt'], group: 'agent' },
]

export const ccAppOf = (id: string): CcApp | undefined => CC_APPS.find((a) => a.id === id)

/** OpenAI 格式接入地址（…/v1）或站点根地址 → 站点根地址（不带 /v1、不带结尾斜杠） */
export function siteRoot(base: string): string {
  return base.replace(/\/+$/, '').replace(/\/v1$/, '')
}

/** 接口地址：Anthropic 格式在 Claude Code 里不带 /v1；OpenAI 两种格式带 /v1（各应用的 SDK base URL） */
export function endpointFor(app: CcApp, base: string): string {
  const root = siteRoot(base)
  return app.format === 'anthropic' ? root : root + '/v1'
}

/** CC Switch 里显示余额的脚本：GET {root}/v1/credits → balance.available_micros（微元）÷ 1e6，单位 CNY（请求与供应商地址同源） */
export const CC_USAGE_SCRIPT = `({
  request: {
    url: "{{baseUrl}}".replace(/\\/+$/, "").replace(/\\/v1$/, "") + "/v1/credits",
    method: "GET",
    headers: { "Authorization": "Bearer {{apiKey}}" }
  },
  extractor: function(response) {
    const b = response && response.balance;
    return {
      isValid: !!b,
      remaining: b ? b.available_micros / 1000000 : 0,
      unit: "CNY"
    };
  }
})`

/** 浏览器与 Node 都可用的 UTF-8 → base64 */
function b64(s: string): string {
  const bytes = new TextEncoder().encode(s)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
}

/** Codex 的 config.toml（Key 写在 experimental_bearer_token——CC Switch 收的键；不写 env_key、auth，前者会被忽略、后者被拒） */
export function codexConfig(root: string, model: string, key: string): string {
  return [
    'model_provider = "speedtoken"',
    `model = ${JSON.stringify(model)}`,
    '',
    '[model_providers.speedtoken]',
    'name = "SpeedToken"',
    `base_url = ${JSON.stringify(root + '/v1')}`,
    'wire_api = "responses"',
    'requires_openai_auth = false',
    `experimental_bearer_token = ${JSON.stringify(key)}`,
    '',
  ].join('\n')
}

export interface CcImportInput {
  app: string
  /** 接入地址（…/v1 或站点根地址都行） */
  base: string
  key: string
  model?: string | null
  /** CC Switch 里显示的供应商名 */
  name?: string
  /** 供应商图标（https 公网地址；不合格时 CC Switch 退回名称首字母） */
  iconUrl?: string | null
}

/** 生成 ccswitch://v1/import 深链；应用不在支持列表里返回空串 */
export function ccSwitchLink(x: CcImportInput): string {
  const app = ccAppOf(x.app)
  if (!app) return ''
  const root = siteRoot(x.base)
  const p: [string, string][] = [
    ['resource', 'provider'],
    ['app', app.id],
    ['name', x.name || 'SpeedToken'],
    ['homepage', root],
    ['endpoint', endpointFor(app, x.base)],
    ['apiKey', x.key],
    ['apiFormat', app.format],
  ]
  if (x.model && (app.needsModel || app.id !== 'claude')) p.push(['model', x.model])
  if (x.iconUrl && /^https:\/\//.test(x.iconUrl)) p.push(['iconUrl', x.iconUrl])
  p.push(['configFormat', 'json'], ['usageEnabled', 'true'], ['usageScript', b64(CC_USAGE_SCRIPT)], ['usageAutoInterval', '30'])
  if (app.id === 'codex' && x.model) {
    p.push(['config', b64(JSON.stringify({ config: codexConfig(root, x.model, x.key) }))])
  }
  return `ccswitch://v1/import?${new URLSearchParams(p).toString()}`
}

/** 给应用挑默认模型：Key 限定了模型时只在范围里挑；按应用的推荐词优先，其次第一个在售对话模型 */
export function pickModel(app: CcApp, onSale: string[], scope?: string[] | null, native?: string[]): string | null {
  const all = scope?.length ? onSale.filter((m) => scope.includes(m)) : onSale
  // Responses 客户端（Codex、Grok Build）优先在原生支持 /v1/responses 的模型里挑，没有时才退回全部
  const nat = needsNative(app) && native?.length ? all.filter((m) => native.includes(m)) : []
  for (const pool of nat.length ? [nat, all] : [all]) {
    for (const w of app.prefer) {
      const hit = pool.find((m) => m.toLowerCase().includes(w))
      if (hit) return hit
    }
    if (pool.length) return pool[0]
  }
  return null
}

/** 走 /v1/responses 的应用（Codex 带自定义工具，网关转不成 chat/completions，只能用原生支持的挂牌） */
export function needsNative(app: CcApp): boolean {
  return app.format === 'openai_responses'
}
