/**
 * 文档「客户端接入」分组。接入地址与写法同快速开始页、模型详情示例（server/internal/market/quickbuy.go Examples、
 * CodexExample）：OpenAI 格式 {{BASE}}/v1，Anthropic 格式 {{BASE}}（不带 /v1）。Key 一律用占位或环境变量，不写真实 Key。只 import type。
 */
import type { DocPage } from '../docs-core'

const KEY_NOTE = '把 `sk-st-你的Key` 换成你在 [API Key](/buy/keys) 页创建的 Key；`模型名` 换成 [模型列表](/hall) 里的模型名（Key 限定了可用模型时，要在范围内）。'

export const CLIENT_PAGES: DocPage[] = [
  {
    slug: 'claude-code',
    title: 'Claude Code',
    description: '在 Claude Code 里使用 SpeedToken：设置 ANTHROPIC_BASE_URL 与 ANTHROPIC_AUTH_TOKEN 即可。',
    blocks: [
      { t: 'p', text: 'Claude Code 走 Anthropic 格式（`/v1/messages`、`/v1/messages/count_tokens`），接入地址**不带 /v1**。' },
      { t: 'note', tone: 'info', text: '装了 [CC Switch](https://github.com/farion1231/cc-switch/releases) 的，创建或重置 Key 后在弹窗里点「一键导入到 CC Switch › Claude Code」即可，地址、Key 和余额查询都自动配好，不用手动写下面的配置。' },
      { t: 'h2', text: '用环境变量', id: 'env' },
      { t: 'code', lang: 'bash', code: 'export ANTHROPIC_BASE_URL={{BASE}}\nexport ANTHROPIC_AUTH_TOKEN=sk-st-你的Key\nclaude --model 模型名' },
      { t: 'h2', text: '写进配置文件', id: 'settings' },
      { t: 'p', text: '不想每次 export，可写进 `~/.claude/settings.json`（只对你本机生效，注意不要把这个文件提交进代码仓库）：' },
      { t: 'code', lang: 'json', code: '{\n  "env": {\n    "ANTHROPIC_BASE_URL": "{{BASE}}",\n    "ANTHROPIC_AUTH_TOKEN": "sk-st-你的Key",\n    "ANTHROPIC_MODEL": "模型名"\n  }\n}' },
      { t: 'h2', text: '注意', id: 'notes' },
      { t: 'list', items: [
        KEY_NOTE,
        'Claude Code 后台任务会用一个轻量模型；如果它默认的模型不在平台上，可用 `ANTHROPIC_DEFAULT_HAIKU_MODEL` 指定一个平台上有的模型。',
        '该模型没有 Anthropic 原生挂牌时，平台会转换协议（响应头 `X-ST-Protocol-Converted: 1`），见 [Messages](/docs/messages)。',
        '编程场景提示词长，平台会自动做缓存亲和（同一会话尽量回到同一挂牌），见 [路由写法 › 缓存亲和](/docs/routing#affinity)。',
      ] },
    ],
  },
  {
    slug: 'codex',
    title: 'Codex CLI',
    description: '在 Codex CLI 里使用 SpeedToken：在 ~/.codex/config.toml 加一个 wire_api = "responses" 的自定义 provider。',
    blocks: [
      { t: 'note', tone: 'info', text: '装了 [CC Switch](https://github.com/farion1231/cc-switch/releases) 的，创建或重置 Key 后在弹窗里点「一键导入到 CC Switch › Codex」即可，不用手动写下面的配置。' },
      { t: 'p', text: 'Codex CLI 只走 Responses API（`/v1/responses`）。在 `~/.codex/config.toml` 加一个自定义 provider，Key 放环境变量，不写进配置文件：' },
      { t: 'code', lang: 'toml', code: '# ~/.codex/config.toml\nmodel = "模型名"\nmodel_provider = "speedtoken"\n\n[model_providers.speedtoken]\nname = "SpeedToken"\nbase_url = "{{BASE}}/v1"\nenv_key = "SPEEDTOKEN_API_KEY"\nwire_api = "responses"' },
      { t: 'code', lang: 'bash', code: 'export SPEEDTOKEN_API_KEY=sk-st-你的Key\ncodex' },
      { t: 'note', tone: 'warn', text: '**模型要选原生支持 Responses 的。** Codex 改文件用的 `apply_patch` 是自定义工具（`type: custom`），网关转换不了，只能直通原生支持的挂牌；所选模型没有这类挂牌时请求返回 503 `no_native_listing`。哪些模型可以：[模型列表](/hall) 进模型详情，「支持的接口」里写「有 N 个挂牌原生支持」的就行；用 CC Switch 导入时会自动优先选这类模型并标「原生」。' },
      { t: 'list', items: [
        KEY_NOTE,
        '原生支持的挂牌上 shell、apply_patch 等客户端工具照常可用；上游按次收费的内置工具（如 web_search）会被拒绝。',
        '没有原生挂牌的模型由网关转成 chat/completions，只能处理普通对话和 function 工具，转换规则与限制见 [Responses](/docs/responses)。',
      ] },
    ],
  },
  {
    slug: 'cursor',
    title: 'Cursor',
    description: '在 Cursor 里使用 SpeedToken：填 OpenAI API Key 并覆盖 OpenAI Base URL。',
    blocks: [
      { t: 'list', ordered: true, items: [
        '打开 Cursor 设置 › Models（模型）。',
        '在 API Keys 里填 OpenAI API Key：`sk-st-你的Key`，打开「Override OpenAI Base URL」，填 `{{BASE}}/v1`。',
        '在模型列表里「添加模型」，名字填平台的模型名，并只勾选它。',
        '点验证（Verify）通过后，在对话里选这个模型。',
      ] },
      { t: 'note', tone: 'warn', text: 'Cursor 的请求从 Cursor 自己的服务器发出：接入地址必须是公网可访问的，Key 上的 IP 白名单要放行 Cursor 的出口 IP（或不设白名单）。Cursor 的部分功能只能用它自带的模型，自定义 Key 对这些功能不生效。' },
      { t: 'p', text: KEY_NOTE },
    ],
  },
  {
    slug: 'cherry-studio',
    title: 'Cherry Studio',
    description: '在 Cherry Studio 里添加 SpeedToken 作为模型服务（OpenAI 或 Anthropic 类型）。',
    blocks: [
      { t: 'list', ordered: true, items: [
        '设置 › 模型服务 › 添加，名称填 SpeedToken，提供商类型选 **OpenAI**（也可以选 Anthropic）。',
        'API 密钥填 `sk-st-你的Key`。',
        'API 地址填 `{{BASE}}`。OpenAI 类型 Cherry Studio 会自己补 `/v1/chat/completions`，输入框下方的预览应显示 `{{BASE}}/v1/chat/completions`；Anthropic 类型同样填 `{{BASE}}`。',
        '点「管理」从平台拉取模型列表（调用 `/v1/models`，只列该 API Key 能用的模型），或手动添加模型名；然后点「检查」测试连通。',
      ] },
      { t: 'p', text: KEY_NOTE + ' 向量模型可在添加模型时选「嵌入」类型，用于知识库。' },
    ],
  },
  {
    slug: 'dify',
    title: 'Dify',
    description: '在 Dify 里用「OpenAI-API-compatible」模型供应商接入 SpeedToken 的对话、向量与重排模型。',
    blocks: [
      { t: 'list', ordered: true, items: [
        '设置 › 模型供应商，安装（或找到）**OpenAI-API-compatible**。',
        '添加模型：模型类型选 LLM（对话）、Text Embedding（向量）或 Rerank（重排），模型名称填平台模型名。',
        'API Key 填 `sk-st-你的Key`，API endpoint URL 填 `{{BASE}}/v1`。',
        '按模型实际情况填上下文长度、最大 token 上限，以及是否支持函数调用、视觉（可在模型详情页查看）。保存。',
      ] },
      { t: 'note', tone: 'warn', text: '接入地址要从 Dify 服务所在的机器能访问到（Docker 部署的 Dify 里 localhost 指容器自己）。Key 上设了 IP 白名单的，要放行 Dify 服务器的出口 IP。' },
      { t: 'p', text: KEY_NOTE + ' 如需按应用区分用量，可为每个应用单独创建 API Key。' },
    ],
  },
  {
    slug: 'langchain',
    title: 'LangChain（Python）',
    description: '在 LangChain（Python）里用 ChatOpenAI、ChatAnthropic、OpenAIEmbeddings 接入 SpeedToken。',
    blocks: [
      { t: 'code', lang: 'bash', code: 'pip install langchain-openai langchain-anthropic\nexport SPEEDTOKEN_API_KEY=sk-st-你的Key' },
      { t: 'h2', text: '对话（OpenAI 格式）', id: 'chat' },
      { t: 'code', lang: 'python', code: 'import os\nfrom langchain_openai import ChatOpenAI\n\nllm = ChatOpenAI(\n    model="模型名",\n    base_url="{{BASE}}/v1",\n    api_key=os.environ["SPEEDTOKEN_API_KEY"],\n    default_headers={"X-ST-Tag": "my-app"},  # 可选：用量标签\n)\nprint(llm.invoke("你好").content)' },
      { t: 'h2', text: '对话（Anthropic 格式）', id: 'anthropic' },
      { t: 'code', lang: 'python', code: 'import os\nfrom langchain_anthropic import ChatAnthropic\n\nllm = ChatAnthropic(\n    model="模型名",\n    base_url="{{BASE}}",  # 不带 /v1\n    api_key=os.environ["SPEEDTOKEN_API_KEY"],\n    max_tokens=1024,\n)\nprint(llm.invoke("你好").content)' },
      { t: 'h2', text: '向量', id: 'embeddings' },
      { t: 'code', lang: 'python', code: 'import os\nfrom langchain_openai import OpenAIEmbeddings\n\nemb = OpenAIEmbeddings(\n    model="向量模型名",\n    base_url="{{BASE}}/v1",\n    api_key=os.environ["SPEEDTOKEN_API_KEY"],\n    check_embedding_ctx_length=False,  # 直接发文字；非 OpenAI 模型不要用 tiktoken 切成 token 数组\n)\nvec = emb.embed_query("退款多久到账")' },
      { t: 'p', text: KEY_NOTE },
    ],
  },
  {
    slug: 'openai-sdk',
    title: 'OpenAI SDK',
    description: '用官方 OpenAI SDK（Python / Node.js）调用 SpeedToken：base_url 填 {{BASE}}/v1。',
    blocks: [
      { t: 'h2', text: 'Python', id: 'python' },
      { t: 'code', lang: 'python', code: 'import os\nfrom openai import OpenAI\n\nclient = OpenAI(base_url="{{BASE}}/v1", api_key=os.environ["SPEEDTOKEN_API_KEY"])\n\nresp = client.chat.completions.create(\n    model="模型名",\n    messages=[{"role": "user", "content": "你好"}],\n    extra_headers={"X-ST-Tag": "my-app", "X-Request-Id": "order-20261118-001"},  # 可选\n)\nprint(resp.choices[0].message.content)\n\n# 流式\nfor chunk in client.chat.completions.create(model="模型名", messages=[{"role": "user", "content": "讲个笑话"}], stream=True):\n    if chunk.choices and chunk.choices[0].delta.content:\n        print(chunk.choices[0].delta.content, end="")' },
      { t: 'h3', text: '平台响应头', id: 'raw' },
      { t: 'code', lang: 'python', code: 'raw = client.chat.completions.with_raw_response.create(model="模型名", messages=[{"role": "user", "content": "你好"}])\nprint(raw.headers.get("X-ST-Request-Id"), raw.headers.get("X-ST-Listing"))\nresp = raw.parse()' },
      { t: 'h2', text: 'Node.js / TypeScript', id: 'node' },
      { t: 'code', lang: 'typescript', code: "import OpenAI from 'openai';\n\nconst client = new OpenAI({ baseURL: '{{BASE}}/v1', apiKey: process.env.SPEEDTOKEN_API_KEY });\nconst resp = await client.chat.completions.create(\n  { model: '模型名', messages: [{ role: 'user', content: '你好' }] },\n  { headers: { 'X-ST-Tag': 'my-app' } },\n);\nconsole.log(resp.choices[0].message.content);" },
      { t: 'h2', text: 'Responses 与向量', id: 'more' },
      { t: 'code', lang: 'python', code: 'r = client.responses.create(model="模型名", input="你好")\nprint(r.output_text)\n\ne = client.embeddings.create(model="向量模型名", input=["第一段", "第二段"])\nprint(len(e.data[0].embedding))' },
      { t: 'p', text: KEY_NOTE },
    ],
  },
  {
    slug: 'anthropic-sdk',
    title: 'Anthropic SDK',
    description: '用官方 Anthropic SDK（Python / Node.js）调用 SpeedToken：base_url 填 {{BASE}}，不带 /v1。',
    blocks: [
      { t: 'h2', text: 'Python', id: 'python' },
      { t: 'code', lang: 'python', code: 'import os\nimport anthropic\n\nclient = anthropic.Anthropic(base_url="{{BASE}}", api_key=os.environ["SPEEDTOKEN_API_KEY"])\n\nmsg = client.messages.create(\n    model="模型名",\n    max_tokens=1024,\n    messages=[{"role": "user", "content": "你好"}],\n    extra_headers={"X-ST-Tag": "my-app"},  # 可选\n)\nprint(msg.content[0].text)\n\n# 流式\nwith client.messages.stream(model="模型名", max_tokens=1024, messages=[{"role": "user", "content": "讲个笑话"}]) as s:\n    for text in s.text_stream:\n        print(text, end="")\n\n# 数 token（不计费）\nprint(client.messages.count_tokens(model="模型名", messages=[{"role": "user", "content": "你好"}]).input_tokens)' },
      { t: 'h2', text: 'Node.js / TypeScript', id: 'node' },
      { t: 'code', lang: 'typescript', code: "import Anthropic from '@anthropic-ai/sdk';\n\nconst client = new Anthropic({ baseURL: '{{BASE}}', apiKey: process.env.SPEEDTOKEN_API_KEY });\nconst msg = await client.messages.create({\n  model: '模型名',\n  max_tokens: 1024,\n  messages: [{ role: 'user', content: '你好' }],\n});\nconsole.log(msg.content[0].type === 'text' ? msg.content[0].text : msg.content[0]);" },
      { t: 'p', text: KEY_NOTE + ' SDK 用 `x-api-key` 头传 Key，平台同样接受。' },
    ],
  },
]
