/**
 * 文档「接口参考」分组。内容按 server/internal/gateway 的实际行为写（module.go 路由、proxy.go 链路、
 * responses_convert.go 转换规则、embed.go、models.go、keyinfo.go），不写网关没有做的事。只 import type。
 */
import type { DocPage } from '../docs-core'

const AUTH_BEARER = '鉴权：`Authorization: Bearer <Key>`。'

export const API_PAGES: DocPage[] = [
  {
    slug: 'chat-completions',
    title: 'Chat Completions',
    description: 'POST /v1/chat/completions：OpenAI 格式的对话接口，支持流式、工具调用、图片输入与 JSON 模式。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/chat/completions`，请求与响应格式同 OpenAI Chat Completions。' + AUTH_BEARER },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/chat/completions \\\n  -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\n    \"model\": \"模型名\",\n    \"messages\": [{\"role\": \"user\", \"content\": \"用一句话介绍你自己\"}],\n    \"stream\": true\n  }'" },
      { t: 'h2', text: '请求字段', id: 'request' },
      { t: 'table', head: ['字段', '说明'], rows: [
        ['`model`（必填）', '模型名，或 `模型名@挂牌短码` 指定挂牌（见 [路由写法](/docs/routing)）。模型的别名也认。'],
        ['`messages`（必填）', '同 OpenAI。内容里可以有图片块（`image_url`），请求按 [按能力路由](/docs/routing#caps) 选挂牌：优先核实支持图片的，没有时才用未核实的，核实不支持的不选。'],
        ['`max_tokens` / `max_completion_tokens`', '可选，必须是正整数，不能超过模型的输出上限（超过返回 400）。网关会按模型改成上游认的那个字段名。超过某挂牌卖家声明的最大输出时不选该挂牌（见 [声明上限](/docs/routing#declared-limits)）。'],
        ['`stream`', '为 true 时按 SSE 返回。网关总会向上游要用量；你没在 `stream_options` 里要 `include_usage` 时，末尾只带用量的那一片会被去掉。'],
        ['`tools` / `tool_choice`', '同 OpenAI；用到工具时优先核实支持工具调用的挂牌，没有时才用未核实的，核实不支持的不选。'],
        ['`response_format`', '`json_object` / `json_schema` 时按同一口径选支持 JSON 模式的挂牌（优先核实支持，核实不支持的不选）。'],
        ['`user`', '不转发上游；没带 `X-ST-Tag` 时作为用量标签，见 [请求与响应头](/docs/headers#x-st-tag)。'],
        ['其他字段', '`temperature`、`top_p` 等原样转发。平台保留字段（如 `api_key`、`base_url`、`metadata`、`extra_headers`、`timeout`、`num_retries`、`fallbacks`）不转发上游。'],
      ] },
      { t: 'h2', text: '响应', id: 'response' },
      { t: 'list', items: [
        '响应体同 OpenAI；`model` 字段改写成平台模型名，`usage` 中的非标准字段会被移除。',
        '上游返回的响应头不透传，只返回平台头：`X-ST-Request-Id`、`X-ST-Listing`、`X-ST-Source` 等，见 [请求与响应头](/docs/headers)。',
        '余额偏低且你没写 `max_tokens` 时，网关会把输出上限压到余额够付的量，并在 `X-ST-Max-Tokens-Capped` 里写明压到多少。',
      ] },
      { t: 'h2', text: '失败与重试', id: 'retry' },
      { t: 'list', items: [
        '挂牌失败时，只要还没向你写出任何字节、请求体不超过平台的重放上限、首字节前累计不超过 20 秒，网关会自动换挂牌重试（首次 + 最多 2 次）。',
        '流式已经开始输出后出错，不再换挂牌：会补一片 `data: {"error": {…}}`，里面是平台错误码与固定文案。',
        '错误体：`{"error": {"message", "type", "code", "param", "request_id", "help", "help_url"}}`，`code` 见 [错误码](/docs/errors)。',
      ] },
    ],
  },
  {
    slug: 'messages',
    title: 'Messages（Anthropic）',
    description: 'POST /v1/messages：Anthropic Messages 格式的对话接口，Claude Code 与 Anthropic SDK 直接可用。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/messages`，格式同 Anthropic Messages API。鉴权用 `x-api-key: <Key>` 或 `Authorization: Bearer <Key>`；两个都带且不一致时以 Authorization 为准。' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/messages \\\n  -H \"x-api-key: $SPEEDTOKEN_API_KEY\" \\\n  -H 'anthropic-version: 2023-06-01' \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"模型名\", \"max_tokens\": 1024, \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'" },
      { t: 'h2', text: '要点', id: 'notes' },
      { t: 'list', items: [
        '`max_tokens` 必填（Anthropic 格式要求），必须是正整数且不超过模型输出上限。',
        '请求头里只有 `Accept` 与 `anthropic-*`（如 `anthropic-version`、`anthropic-beta`）会转给上游，其他请求头不转发。',
        '优先选 Anthropic 原生协议的挂牌；该模型没有原生挂牌时，网关把请求转成 OpenAI 格式发给 OpenAI 协议的挂牌，再转回 Anthropic 格式，响应头带 `X-ST-Protocol-Converted: 1`。平台关闭这项转换时返回 503 `no_native_listing`。',
        '`metadata.user_id` 不转发；它是短的、像人起的名字时（不超过 32 个字符，不像会话或账号 ID）可作为备用的用量标签。',
        '流式中途出错时写一个 `event: error` 事件。错误体：`{"type": "error", "error": {"type", "code", "message", "help", "help_url"}, "request_id"}`。',
      ] },
      { t: 'p', text: '只想数 token、不想真的调用，用 [Count Tokens](/docs/count-tokens)。' },
    ],
  },
  {
    slug: 'responses',
    title: 'Responses',
    description: 'POST /v1/responses：OpenAI Responses API。上游原生支持的直通，不支持的由网关转换成 chat/completions，并写明转换规则与限制。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/responses`，格式同 OpenAI Responses API，Codex CLI 只走这个接口（接入见 [Codex CLI](/docs/codex)）。' + AUTH_BEARER },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/responses \\\n  -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"模型名\", \"input\": \"你好\"}'" },
      { t: 'h2', text: '直通还是转换', id: 'mode' },
      { t: 'list', items: [
        '候选挂牌里有「原生支持 Responses」的，只在它们里选，请求原样直通。',
        '没有时网关把请求转成 chat/completions 发出去，再把结果（含流式事件）转回 Responses 格式，响应头 `X-ST-Protocol-Converted: 1`，用量明细也会标出。',
        '转换模式下 `id` 由平台请求 ID 派生（`resp_` 开头），可拿它在用量明细里查。',
      ] },
      { t: 'h2', text: '转换规则', id: 'convert' },
      { t: 'table', head: ['Responses 请求', '转成 chat/completions'], rows: [
        ['`instructions`', '第一条 system 消息'],
        ['`input` 为字符串', '一条 user 消息'],
        ['`input[]` 的 `message`', '对应角色的消息（user / assistant / system / developer）；内容块 `input_text`、`output_text`、`input_image`、`input_file`（file_data / file_url）'],
        ['`function_call`', '并进前一条 assistant 消息的 `tool_calls`'],
        ['`function_call_output`', '`role: tool` 消息'],
        ['`reasoning` 条目', '丢弃（上游不认，不影响对话语义）'],
        ['`tools`（只限 `type: function`）、`tool_choice`', '换成 chat 的 function 工具写法'],
        ['`max_output_tokens`', '`max_tokens`（按模型改成上游认的字段名）；必须是正整数且不超过模型输出上限；超过某挂牌声明的最大输出时不选该挂牌'],
        ['`text.format`', '`response_format`'],
        ['`reasoning.effort`', '`reasoning_effort`'],
        ['`temperature`、`top_p`、`parallel_tool_calls`、`stream`、`service_tier`', '原样'],
      ] },
      { t: 'p', text: '响应侧按 Responses 事件顺序输出：`response.created` → `response.in_progress` → 各条目（推理摘要、消息、函数调用）的 `output_item.added`、增量与 `done` → `response.completed`（带 usage）；输出被截断或被过滤时是 `response.incomplete`。流式已开始后出错写 `response.failed`。' },
      { t: 'h2', text: '限制', id: 'limits' },
      { t: 'list', items: [
        '网关不保存会话状态：`previous_response_id`、`conversation`、`prompt` 模板、`background`、`item_reference`、`file_id` 引用、非 function 的工具类型转换不了。带了这些的请求只能走原生支持 Responses 的挂牌，没有时返回 503 `no_native_listing`，提示里写明是哪个字段。',
        '上游按次另收费的内置工具（`web_search`、`file_search`、`code_interpreter`、`image_generation`、`computer_use` 开头的类型）一律 400 拒绝：这类费用记在卖家上游账户，平台账单里没有。客户端自己执行的工具（function、custom、local_shell、shell、apply_patch、mcp）照常。',
        '转换不了的请求（上游会把历史对话也算进输入）在余额预检时至少按 32k token（或模型上下文，取小）预估输入成本。',
      ] },
    ],
  },
  {
    slug: 'embeddings',
    title: 'Embeddings 向量',
    description: 'POST /v1/embeddings：OpenAI 格式的向量接口，只接向量类模型，只按输入 token 计费。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/embeddings`，格式同 OpenAI Embeddings。' + AUTH_BEARER },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/embeddings \\\n  -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"向量模型名\", \"input\": [\"第一段文字\", \"第二段文字\"]}'" },
      { t: 'list', items: [
        '`input`：字符串、字符串数组或 token 数组；可带 `dimensions`、`encoding_format`。',
        '只接模型列表里标为「向量」的模型；对话模型、重排模型调这个接口返回 400，并提示该用哪个接口。',
        '不支持流式（`stream: true` 返回 400）。',
        '只按输入 token 计费（模型四项单价里只用输入价），输出与缓存记 0。',
        '鉴权、限速、余额、Key 范围与额度、选路、自动换挂牌与对话接口相同；不做缓存亲和。',
      ] },
    ],
  },
  {
    slug: 'rerank',
    title: 'Rerank 重排',
    description: 'POST /v1/rerank：Jina / vLLM / Cohere 通用格式的重排接口，只接重排类模型，只按输入 token 计费。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/rerank`。' + AUTH_BEARER },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/rerank \\\n  -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"重排模型名\", \"query\": \"退款多久到账\", \"documents\": [\"退款一般 1~3 个工作日到账\", \"充值支持支付宝\"], \"top_n\": 1}'" },
      { t: 'list', items: [
        '`query`（字符串）、`documents`（非空数组）必填；可带 `top_n`、`return_documents`。',
        '只接标为「重排」的模型；不支持流式。',
        '计费只算输入：`query` 加每个 document 的 token；输出记 0。',
      ] },
    ],
  },
  {
    slug: 'models',
    title: 'Models 模型列表',
    description: 'GET /v1/models：列出该 API Key 可用范围内、当前有在售挂牌的模型，支持 OpenAI 与 Anthropic 两种外形。',
    blocks: [
      { t: 'p', text: '`GET {{BASE}}/v1/models`。鉴权用 `Authorization: Bearer <Key>` 或 `x-api-key`。由平台直接返回，不转发上游、不计费。' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/models -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\"" },
      { t: 'list', items: [
        '只列该 API Key 可用范围内、当前有在售挂牌的模型；只有你自己挂牌的模型不列。',
        '默认 OpenAI 外形：`{"object": "list", "data": [{"id", "object": "model", "created", "owned_by"}]}`，`owned_by` 是模型厂商。',
        '请求带 `anthropic-version` 头时按 Anthropic 外形返回：`{"data": [{"type": "model", "id", "display_name", "created_at"}], "has_more": false, "first_id", "last_id"}`。',
      ] },
    ],
  },
  {
    slug: 'count-tokens',
    title: 'Count Tokens',
    description: 'POST /v1/messages/count_tokens：按 Anthropic 格式本地计数输入 token，不转发上游、不计费。',
    blocks: [
      { t: 'p', text: '`POST {{BASE}}/v1/messages/count_tokens`，请求体同 `/v1/messages`（`max_tokens` 可以不带），返回 `{"input_tokens": n}`。鉴权同 Messages。' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/messages/count_tokens \\\n  -H \"x-api-key: $SPEEDTOKEN_API_KEY\" \\\n  -H 'anthropic-version: 2023-06-01' \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"model\": \"模型名\", \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'" },
      { t: 'list', items: [
        '由平台计数器本地应答：不转发、不计费、不计入行情统计。',
        '有公开分词器的模型用真实分词器；没有公开分词器的模型（如 Claude 系列）按字符估算，与上游实际计费可能有出入。',
        '仍会校验 Key、模型是否存在、是否在 Key 可用范围内，以及是否指定了自己的挂牌。',
      ] },
    ],
  },
  {
    slug: 'query-api',
    title: '查询接口（余额 / 用量 / 明细）',
    description: 'GET /v1/credits、/v1/usage、/v1/generation：用 API Key 查余额与额度、本 Key 用量汇总、单次请求明细。',
    blocks: [
      { t: 'p', text: '三个只读接口都用 API Key 鉴权（只认 `Authorization: Bearer <Key>`），不计费、不受 Key 的模型范围限制；仍受 IP 白名单、停用、过期约束。每个 API Key 每分钟最多 60 次，超出 429 并带 `Retry-After`。只返回**本 Key** 的数据（同账号其他 Key 的请求查不到）。金额单位都是微元（1 元 = 1,000,000 微元）。' },
      { t: 'h2', text: 'GET /v1/credits', id: 'credits' },
      { t: 'code', lang: 'bash', code: "curl {{BASE}}/v1/credits -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\"" },
      { t: 'code', lang: 'json', code: '{\n  "object": "credits",\n  "key": {"id": "key_…", "name": "默认 Key"},\n  "balance": {"currency": "CNY", "cash_micros": 12000000, "gift_micros": 0, "available_micros": 12000000,\n              "note": "赠送余额只能用于平台自营挂牌"},\n  "quota": {\n    "lifetime": {"limit_micros": null, "used_micros": 350000, "remaining_micros": null},\n    "period": {"period": "month", "limit_micros": 50000000, "used_micros": 350000, "remaining_micros": 49650000,\n               "start_at": "…", "reset_at": "…"}\n  },\n  "rate_limits": {"rpm": null, "tpm": null, "max_concurrency": null},\n  "project": null\n}' },
      { t: 'list', items: [
        '`limit_micros` 为 null 表示不限，此时 `remaining_micros` 也为 null；没设周期额度时 `period` 为 null。',
        '周期起止按北京时间（周从周一 00:00 起）；`reset_at` 是下次重置时间。',
        '有欠款时 `available_micros` 为 0（全部 Key 暂停调用）。',
        'Key 属于某个[项目](/docs/limits#projects)时，`project` 给出项目 `id`、`name`、项目周期预算 `budget`（外形同周期额度，没设为 null）以及项目策略 `official_only`、`self_only`、`model_scope`；未分组为 null。',
      ] },
      { t: 'h2', text: 'GET /v1/usage', id: 'usage' },
      { t: 'code', lang: 'bash', code: "curl \"{{BASE}}/v1/usage?start=2026-11-01&end=2026-11-07\" -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\"" },
      { t: 'list', items: [
        '`start`、`end` 为北京时间自然日 `YYYY-MM-DD`，含两端，最多 31 天；都不传时默认近 7 天（截止今天）。',
        '`scope`：默认 `key` 只看该 API Key；Key 属于项目时可传 `scope=project` 看整个项目（项目里所有 Key）的用量，不属于项目时传它返回 400。响应带 `scope` 与 `project`（`id`、`name`，未分组为 null）。',
        '返回 `totals` 与按模型分项 `models[]`：`requests`、`succeeded`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`cost_micros`。同一平台请求重试多次只计一次，归入最终模型。',
        '`succeeded` 沿用入账状态统计，含平台承担费用的请求。`delivered` 是完整交付次数，`charged_incomplete` 是已扣费但未完整交付的次数。退款另查原账单。',
        '`retried` 统计首轮异常后发生重试的请求，排除拦截。`recovered` 是其中完整交付的次数。只统计有重试记录的调用。',
      ] },
      { t: 'h2', text: 'GET /v1/generation', id: 'generation' },
      { t: 'code', lang: 'bash', code: "curl \"{{BASE}}/v1/generation?id=<请求 ID>\" -H \"Authorization: Bearer $SPEEDTOKEN_API_KEY\"" },
      { t: 'list', items: [
        '`id` 可以是平台请求 ID（响应头 `X-ST-Request-Id`），也可以是你自带的 `X-Request-Id`。',
        '返回模型、实际挂牌短码 `listing`、调用类型、是否流式、`status`（success / failed / blocked / pending）、HTTP 状态与错误码、token、`cost_micros`、耗时与首字延迟、用量标签 `tag`、尝试次数。',
        '`status` 表示入账结果。已计费时，即使 HTTP 200 后断流，也可能是 `success`。请用 `delivery_outcome` 判断实际交付。',
        '`delivered` 完整交付，`limited` 限流，`service_errors` 服务异常，`stream_errors` 流式中断，`disconnected` 客户端断开，`blocked` 拦截，`other` 其他失败。',
        '入账前 `status` 为 `pending`，`cost_micros` 和 `delivery_outcome` 为 null。此时费用未确定。查不到时返回 404 `not_found`。',
      ] },
      { t: 'p', text: '登录后在 [API Key](/buy/keys) 页「用 Key 查余额与用量」也有这三条的复制示例。' },
    ],
  },
]
