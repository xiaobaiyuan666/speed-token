/**
 * 文档「入门」分组：快速开始、OpenAPI 文件。{{BASE}} 渲染时换成接入地址（不带 /v1）。
 * 只 import type（node 单测直接加载本文件）。
 */
import type { DocPage } from '../docs-core'

export const START_PAGES: DocPage[] = [
  {
    slug: 'quickstart',
    title: '快速开始',
    description: '三步接入 SpeedToken：创建 API Key、复制接入地址、用 OpenAI 或 Anthropic 格式发第一个请求。',
    blocks: [
      { t: 'p', text: 'SpeedToken 是 AI 模型调用的撮合平台：一个 API Key 就能调用模型列表里的所有模型，平台按模型在多个入驻卖家的挂牌之间自动选路、验真、计量与结算。接口兼容 OpenAI 与 Anthropic 两种格式，现有代码通常只改接入地址和 Key 就能用。' },
      { t: 'h2', text: '第 1 步：创建 API Key', id: 'key' },
      { t: 'list', ordered: true, items: [
        '[注册](/register)并登录，在 [快速开始](/start) 页一键创建默认 Key，或到 [API Key](/buy/keys) 页新建。',
        'Key 形如 `sk-st-…`，**只在创建时完整显示一次**，请马上保存；丢了可以在 API Key 页「重置」重新生成。',
        '调用要有余额：到 [钱包](/wallet?action=recharge) 充值。新账号的体验额度（赠送余额）只能用于平台自营挂牌。',
      ] },
      { t: 'h2', text: '第 2 步：接入地址', id: 'base-url' },
      { t: 'table', head: ['格式', '接入地址（Base URL）', '说明'], rows: [
        ['OpenAI 格式', '`{{BASE}}/v1`', 'OpenAI SDK、LangChain、Cursor、Dify、Codex 等填这个'],
        ['Anthropic 格式', '`{{BASE}}`', 'Anthropic SDK、Claude Code 填这个（不带 /v1，SDK 自己会补）'],
      ] },
      { t: 'note', text: '上表的地址按你当前访问的域名生成；登录后控制台 [快速开始](/start) 与 [API Key](/buy/keys) 页显示的接入地址以平台配置为准，两者不一致时用控制台里的。' },
      { t: 'p', text: 'Key 放在请求头 `Authorization: Bearer <Key>`；Anthropic 格式的接口也接受 `x-api-key: <Key>`（两个都带且不一致时以 Authorization 为准）。下文示例都假定你已把 Key 放进环境变量：' },
      { t: 'code', lang: 'bash', code: 'export SPEEDTOKEN_API_KEY=sk-st-你的Key' },
      { t: 'h2', text: '第 3 步：发第一个请求', id: 'first-call' },
      { t: 'h3', text: 'OpenAI 格式', id: 'first-openai' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/chat/completions \\\n  -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"模型名\", \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'" },
      { t: 'h3', text: 'Anthropic 格式', id: 'first-anthropic' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/messages \\\n  -H \"x-api-key: $SPEEDTOKEN_API_KEY\" \\\n  -H 'anthropic-version: 2023-06-01' \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"模型名\", \"max_tokens\": 1024, \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'" },
      { t: 'p', text: '`model` 填 [模型列表](/hall) 里的模型名（或用 [GET /v1/models](/docs/models) 列出该 API Key 能用的模型）。想指定某个卖家的挂牌，写成 `模型名@挂牌短码`，见 [路由写法](/docs/routing)。' },
      { t: 'h2', text: '开放的接口', id: 'endpoints' },
      { t: 'table', head: ['接口', '用途'], rows: [
        ['[POST /v1/chat/completions](/docs/chat-completions)', 'OpenAI 格式对话（支持流式、工具调用、图片输入）'],
        ['[POST /v1/messages](/docs/messages)', 'Anthropic 格式对话'],
        ['[POST /v1/responses](/docs/responses)', 'OpenAI Responses API（Codex CLI 用）'],
        ['[POST /v1/embeddings](/docs/embeddings)', '向量'],
        ['[POST /v1/rerank](/docs/rerank)', '重排'],
        ['[GET /v1/models](/docs/models)', '该 API Key 能用的模型'],
        ['[POST /v1/messages/count_tokens](/docs/count-tokens)', '本地计数输入 token，不计费'],
        ['[GET /v1/credits、/v1/usage、/v1/generation](/docs/query-api)', '用 Key 查余额与额度、用量、单次请求明细'],
      ] },
      { t: 'p', text: '`/v1/` 下其他路径一律返回 404 `not_found`，不会转发。' },
      { t: 'h2', text: '错误排查', id: 'debug' },
      { t: 'list', items: [
        '每个响应都带 `X-ST-Request-Id`（平台请求 ID），错误体里也有 `request_id`。拿它到 [用量明细](/buy/usage) 搜，或用 [GET /v1/generation](/docs/query-api) 查。',
        '你也可以在请求头带自己的追踪号 `X-Request-Id`，之后按它查询，见 [请求与响应头](/docs/headers)。',
        '错误体里的 `code` 是平台统一错误码，`help` 是控制台里去哪改的页面，全部含义见 [错误码](/docs/errors)。',
      ] },
    ],
  },
  {
    slug: 'openapi',
    title: 'OpenAPI 文件',
    description: '下载 SpeedToken 推理接口（/v1）的 OpenAPI 3.1 描述文件，导入 Postman、Apifox 或代码生成工具。',
    blocks: [
      { t: 'p', text: '平台为全部开放的 `/v1` 接口提供一份 OpenAPI 3.1 文件（JSON），内容与本文档的接口参考一致：路径、请求方式、鉴权方式、主要请求字段、响应外形与错误体。' },
      { t: 'openapi' },
      { t: 'h2', text: '使用说明', id: 'usage' },
      { t: 'list', items: [
        'Postman / Apifox：选择「导入 › OpenAPI」，上传下载的文件；把服务器变量 `baseUrl` 改成你的接入地址（不带 /v1），鉴权填 Bearer Key。',
        '代码生成：文件里请求体大多标了 `additionalProperties: true`，因为网关会把未列出的 OpenAI / Anthropic 字段原样转给上游（平台保留字段除外）。',
        '文件随平台接口更新；字段含义以本文档对应页面为准。',
      ] },
      { t: 'note', text: '文件只描述推理接口（/v1/*）。控制台网页用的 /api/console/* 接口要登录会话，不对外开放。' },
    ],
  },
]
