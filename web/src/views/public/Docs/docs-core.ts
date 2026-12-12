/**
 * 站内开发者文档（/docs）的核心纯逻辑：
 *   - 内容块类型（页面内容写在 Docs/pages/*.ts，纯数据，只 import type，便于 node 单测直接加载）；
 *   - 左侧导航（分组 → 页面 slug + 标题），搜索框按标题 / 关键词过滤；
 *   - 行内小标记（`代码`、**加粗**、[文字](链接)）解析成片段，模板里逐段渲染，不用 v-html；
 *   - 右侧目录（h2 / h3），代码里的 {{BASE}} 换成接入地址（不带 /v1）。
 * 不引第三方 markdown 渲染器（内容量不大，结构化数据更好测、也不会注入 HTML）。
 */

export type Block =
  | { t: 'p'; text: string }
  | { t: 'h2'; text: string; id?: string }
  | { t: 'h3'; text: string; id?: string }
  | { t: 'list'; items: string[]; ordered?: boolean }
  | { t: 'code'; code: string; lang?: string; title?: string }
  | { t: 'table'; head: string[]; rows: string[][] }
  | { t: 'note'; text: string; tone?: 'info' | 'warn' }
  /** 错误码表（数据在 Docs/errorTable.ts，与 web/src/api/errors.ts、server httpx 对齐，单测核对） */
  | { t: 'errors'; scope: 'v1' | 'console' }
  /** 本页可下载的 OpenAPI 文件按钮 */
  | { t: 'openapi' }

export interface DocPage {
  slug: string
  title: string
  /** 页面描述：写进 <meta name="description">，也是页首导语 */
  description: string
  blocks: Block[]
}

export interface NavItem {
  slug: string
  title: string
  /** 搜索用的额外关键词（英文接口名、头名等） */
  keywords?: string[]
}

export interface NavSection {
  title: string
  items: NavItem[]
}

/** 左侧导航（顺序即阅读顺序）。新增页面：在这里登记，并在 pages/ 里写同 slug 的页面（单测核对两边一致）。 */
export const DOC_NAV: NavSection[] = [
  {
    title: '入门',
    items: [
      { slug: 'quickstart', title: '快速开始', keywords: ['base url', '接入地址', 'api key', 'curl'] },
      { slug: 'openapi', title: 'OpenAPI 文件', keywords: ['openapi', 'swagger', 'json', '下载'] },
    ],
  },
  {
    title: '接口参考',
    items: [
      { slug: 'chat-completions', title: 'Chat Completions', keywords: ['/v1/chat/completions', 'openai', 'stream', '对话'] },
      { slug: 'messages', title: 'Messages（Anthropic）', keywords: ['/v1/messages', 'anthropic', 'claude'] },
      { slug: 'responses', title: 'Responses', keywords: ['/v1/responses', 'codex', '协议转换'] },
      { slug: 'embeddings', title: 'Embeddings 向量', keywords: ['/v1/embeddings', '向量', 'rag'] },
      { slug: 'rerank', title: 'Rerank 重排', keywords: ['/v1/rerank', '重排', 'rag'] },
      { slug: 'models', title: 'Models 模型列表', keywords: ['/v1/models'] },
      { slug: 'count-tokens', title: 'Count Tokens', keywords: ['/v1/messages/count_tokens', 'token 计数'] },
      { slug: 'query-api', title: '查询接口（余额 / 用量 / 明细）', keywords: ['/v1/credits', '/v1/usage', '/v1/generation', '余额'] },
    ],
  },
  {
    title: '约定与规则',
    items: [
      { slug: 'headers', title: '请求与响应头', keywords: ['x-st', 'x-request-id', 'x-st-tag', 'x-st-session', 'header'] },
      { slug: 'errors', title: '错误码', keywords: ['error', 'code', '401', '402', '429', '503'] },
      { slug: 'routing', title: '路由写法', keywords: ['@短码', '自定义路由', '路由配置', '回退', '缓存亲和', '能力'] },
      { slug: 'billing', title: '计费说明', keywords: ['价格', '扣费', '缓存', '赠送余额'] },
      { slug: 'limits', title: '额度与限速', keywords: ['rpm', 'tpm', '额度', '并发', '预算', '项目'] },
      { slug: 'webhook', title: 'Webhook', keywords: ['签名', 'x-st-signature', 'hmac', '回调'] },
    ],
  },
  {
    title: '客户端接入',
    items: [
      { slug: 'claude-code', title: 'Claude Code', keywords: ['anthropic_base_url'] },
      { slug: 'codex', title: 'Codex CLI', keywords: ['config.toml', 'responses'] },
      { slug: 'cursor', title: 'Cursor' },
      { slug: 'cherry-studio', title: 'Cherry Studio' },
      { slug: 'dify', title: 'Dify' },
      { slug: 'langchain', title: 'LangChain（Python）', keywords: ['python', 'chatopenai'] },
      { slug: 'openai-sdk', title: 'OpenAI SDK', keywords: ['python', 'node', 'typescript'] },
      { slug: 'anthropic-sdk', title: 'Anthropic SDK', keywords: ['python', 'node', 'typescript'] },
    ],
  },
]

export const DEFAULT_DOC = 'quickstart'

/** 全部导航项（扁平，按顺序） */
export function flatNav(nav: NavSection[] = DOC_NAV): NavItem[] {
  return nav.flatMap((s) => s.items)
}

/** 上一页 / 下一页 */
export function neighbors(slug: string, nav: NavSection[] = DOC_NAV): { prev?: NavItem; next?: NavItem } {
  const all = flatNav(nav)
  const i = all.findIndex((x) => x.slug === slug)
  if (i < 0) return {}
  return { prev: all[i - 1], next: all[i + 1] }
}

/** 搜索框：按标题、关键词、分组名过滤导航（不区分大小写；空查询原样返回；没有匹配项的分组去掉） */
export function filterNav(nav: NavSection[], query: string): NavSection[] {
  const q = query.trim().toLowerCase()
  if (!q) return nav
  const out: NavSection[] = []
  for (const s of nav) {
    const groupHit = s.title.toLowerCase().includes(q)
    const items = s.items.filter(
      (it) => groupHit || it.title.toLowerCase().includes(q) || it.slug.includes(q) || (it.keywords ?? []).some((k) => k.toLowerCase().includes(q)),
    )
    if (items.length) out.push({ title: s.title, items })
  }
  return out
}

export interface TocEntry {
  id: string
  text: string
  level: 2 | 3
}

/** 标题锚点：显式 id 优先，否则按块序号 */
export function headingId(b: Block, index: number): string {
  if (b.t === 'h2' || b.t === 'h3') return b.id ?? `s-${index}`
  return ''
}

/** 右侧目录：页面里的 h2 / h3 */
export function tocOf(page: DocPage): TocEntry[] {
  const out: TocEntry[] = []
  page.blocks.forEach((b, i) => {
    if (b.t === 'h2' || b.t === 'h3') out.push({ id: headingId(b, i), text: stripInline(b.text), level: b.t === 'h2' ? 2 : 3 })
  })
  return out
}

export type Seg = { k: 'text'; v: string } | { k: 'code'; v: string } | { k: 'b'; v: string } | { k: 'link'; v: string; href: string }

/** 行内小标记 → 片段。只认 `代码`、**加粗**、[文字](链接)，其余原样；不完整的标记当普通文字。 */
export function parseInline(s: string): Seg[] {
  const out: Seg[] = []
  const re = /`([^`]+)`|\*\*([^*]+)\*\*|\[([^\]]+)\]\(([^)\s]+)\)/g
  let last = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(s))) {
    if (m.index > last) out.push({ k: 'text', v: s.slice(last, m.index) })
    if (m[1] !== undefined) out.push({ k: 'code', v: m[1] })
    else if (m[2] !== undefined) out.push({ k: 'b', v: m[2] })
    else out.push({ k: 'link', v: m[3], href: m[4] })
    last = re.lastIndex
  }
  if (last < s.length) out.push({ k: 'text', v: s.slice(last) })
  return out
}

/** 去掉行内标记，只留文字（目录、meta 描述用） */
export function stripInline(s: string): string {
  return parseInline(s)
    .map((x) => x.v)
    .join('')
}

/** 链接是否站内（router-link）：以 / 开头且不是 //，也不是静态文件（.json） */
export function isInternalLink(href: string): boolean {
  return href.startsWith('/') && !href.startsWith('//') && !/\.[a-z]+$/i.test(href.split(/[?#]/)[0])
}

/** 接入地址规范化：去掉末尾斜杠与 /v1（Claude 格式用不带 /v1 的地址，OpenAI 格式在代码里自己补 /v1） */
export function normalizeBase(raw: string | undefined | null, fallback: string): string {
  let b = (raw || '').trim().replace(/\/+$/, '')
  b = b.replace(/\/v1$/, '')
  return b || fallback.replace(/\/+$/, '')
}

/** 代码与正文里的 {{BASE}} 换成接入地址 */
export function fillBase(s: string, base: string): string {
  return s.split('{{BASE}}').join(base)
}

/** 浏览器标题：页面名 - 开发者文档 - SpeedToken */
export function docTitle(page: Pick<DocPage, 'title'> | undefined): string {
  return page ? `${page.title} - 开发者文档 - SpeedToken` : '开发者文档 - SpeedToken'
}
