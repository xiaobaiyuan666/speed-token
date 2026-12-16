// 站内开发者文档 /docs：导航结构、页面内容、错误码表与前后端对齐、OpenAPI 文件与网关白名单一致。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import {
  DOC_NAV, DEFAULT_DOC, docTitle, fillBase, filterNav, flatNav, headingId, isInternalLink, neighbors, normalizeBase, parseInline, stripInline, tocOf,
  type DocPage,
} from '../src/views/public/Docs/docs-core.ts'
import { START_PAGES } from '../src/views/public/Docs/pages/start.ts'
import { API_PAGES } from '../src/views/public/Docs/pages/api.ts'
import { RULE_PAGES } from '../src/views/public/Docs/pages/rules.ts'
import { CLIENT_PAGES } from '../src/views/public/Docs/pages/clients.ts'
import { ADMIN_ONLY_CODES, CLIENT_ONLY_CODES, CONSOLE_ERRORS, V1_ERRORS, errorRows } from '../src/views/public/Docs/errorTable.ts'
import { ERROR_MESSAGES } from '../src/api/errors.ts'

const here = dirname(fileURLToPath(import.meta.url))
const repo = join(here, '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')
const PAGES: DocPage[] = [...START_PAGES, ...API_PAGES, ...RULE_PAGES, ...CLIENT_PAGES]
const BY_SLUG = new Map(PAGES.map((p) => [p.slug, p]))

test('导航与页面一一对应：slug 唯一、每个导航项有页面、每个页面都在导航里、标题一致', () => {
  const nav = flatNav()
  const slugs = nav.map((x) => x.slug)
  assert.equal(new Set(slugs).size, slugs.length, '导航 slug 重复')
  assert.equal(new Set(PAGES.map((p) => p.slug)).size, PAGES.length, '页面 slug 重复')
  for (const it of nav) {
    const p = BY_SLUG.get(it.slug)
    assert.ok(p, `导航项 ${it.slug} 没有页面`)
    assert.equal(p.title, it.title, `${it.slug} 标题不一致`)
  }
  for (const p of PAGES) assert.ok(slugs.includes(p.slug), `页面 ${p.slug} 不在导航里`)
  assert.ok(BY_SLUG.has(DEFAULT_DOC))
  for (const s of DOC_NAV) assert.ok(s.items.length > 0, `分组 ${s.title} 为空`)
})

test('任务要求的页面都在：接口参考、头、错误码、路由、计费、额度、Webhook、8 个客户端、OpenAPI', () => {
  for (const slug of [
    'quickstart', 'openapi', 'chat-completions', 'messages', 'responses', 'embeddings', 'rerank', 'models', 'count-tokens', 'query-api',
    'headers', 'errors', 'routing', 'billing', 'limits', 'webhook',
    'claude-code', 'codex', 'cursor', 'cherry-studio', 'dify', 'langchain', 'openai-sdk', 'anthropic-sdk',
  ]) assert.ok(BY_SLUG.has(slug), slug)
})

test('上一页 / 下一页按导航顺序', () => {
  const all = flatNav()
  assert.equal(neighbors(all[0].slug).prev, undefined)
  assert.equal(neighbors(all[0].slug).next?.slug, all[1].slug)
  assert.equal(neighbors(all[all.length - 1].slug).next, undefined)
  assert.deepEqual(neighbors('no-such'), {})
})

test('搜索框按标题、关键词、分组名过滤，大小写不敏感；空查询原样；没匹配返回空', () => {
  assert.equal(filterNav(DOC_NAV, '  '), DOC_NAV)
  const h = filterNav(DOC_NAV, 'X-ST')
  assert.ok(h.flatMap((s) => s.items).some((i) => i.slug === 'headers'))
  const codex = filterNav(DOC_NAV, 'codex').flatMap((s) => s.items).map((i) => i.slug)
  assert.ok(codex.includes('codex') && codex.includes('responses'), codex.join(','))
  const group = filterNav(DOC_NAV, '客户端接入')
  assert.equal(group.length, 1)
  assert.equal(group[0].items.length, DOC_NAV.find((s) => s.title === '客户端接入')!.items.length)
  assert.deepEqual(filterNav(DOC_NAV, 'zzzz-不存在'), [])
  assert.ok(filterNav(DOC_NAV, '/v1/credits').flatMap((s) => s.items).some((i) => i.slug === 'query-api'))
})

test('行内标记：`代码`、**加粗**、[链接](地址)；不完整的当文字', () => {
  assert.deepEqual(parseInline('用 `X-ST-Tag` 打**标签**，见 [头](/docs/headers#x-st-tag)。'), [
    { k: 'text', v: '用 ' },
    { k: 'code', v: 'X-ST-Tag' },
    { k: 'text', v: ' 打' },
    { k: 'b', v: '标签' },
    { k: 'text', v: '，见 ' },
    { k: 'link', v: '头', href: '/docs/headers#x-st-tag' },
    { k: 'text', v: '。' },
  ])
  assert.deepEqual(parseInline('a `b'), [{ k: 'text', v: 'a `b' }])
  assert.equal(stripInline('**a** `b` [c](/x)'), 'a b c')
  assert.equal(isInternalLink('/buy/keys'), true)
  assert.equal(isInternalLink('/openapi.json'), false)
  assert.equal(isInternalLink('//evil.example'), false)
  assert.equal(isInternalLink('https://x.example'), false)
})

test('接入地址：去掉末尾斜杠与 /v1；空时用当前域名；{{BASE}} 全部替换；浏览器标题', () => {
  assert.equal(normalizeBase('https://api.example.cn/v1', 'http://w'), 'https://api.example.cn')
  assert.equal(normalizeBase('https://api.example.cn/v1/', 'http://w'), 'https://api.example.cn')
  assert.equal(normalizeBase('https://api.example.cn', 'http://w'), 'https://api.example.cn')
  assert.equal(normalizeBase('', 'http://127.0.0.1:15173/'), 'http://127.0.0.1:15173')
  assert.equal(normalizeBase(undefined, 'http://w'), 'http://w')
  assert.equal(fillBase('{{BASE}}/v1 {{BASE}}', 'https://a'), 'https://a/v1 https://a')
  assert.equal(docTitle({ title: 'Webhook' }), 'Webhook - 开发者文档 - SpeedToken')
  assert.equal(docTitle(undefined), '开发者文档 - SpeedToken')
})

/** 页面里全部文字（正文、列表、表格、代码） */
function texts(p: DocPage): string[] {
  const out: string[] = [p.description]
  for (const b of p.blocks) {
    if (b.t === 'p' || b.t === 'note' || b.t === 'h2' || b.t === 'h3') out.push(b.text)
    else if (b.t === 'list') out.push(...b.items)
    else if (b.t === 'table') out.push(...b.head, ...b.rows.flat())
    else if (b.t === 'code') out.push(b.code)
  }
  return out
}

/** routes.ts 里登记的静态路径 */
function routePaths(): string[] {
  const src = read('web/src/router/routes.ts')
  return [...src.matchAll(/path: '([^']+)'/g)].map((m) => m[1])
}

function routeMatches(path: string, routes: string[]): boolean {
  return routes.some((r) => {
    const re = new RegExp('^' + r.replace(/\/:[A-Za-z]+\?/g, '(?:/[^/]+)?').replace(/:[A-Za-z]+/g, '[^/]+') + '$')
    return re.test(path)
  })
}

test('每页有描述与目录；标题锚点不重复；站内链接都指向存在的路由、文档页与锚点', () => {
  const routes = routePaths()
  for (const p of PAGES) {
    assert.ok(p.description.length >= 10, `${p.slug} 缺描述`)
    const ids = p.blocks.map((b, i) => headingId(b, i)).filter(Boolean)
    assert.equal(new Set(ids).size, ids.length, `${p.slug} 锚点重复`)
    assert.equal(tocOf(p).length, ids.length)
    for (const t of texts(p)) {
      for (const sg of parseInline(t)) {
        if (sg.k !== 'link' || !sg.href.startsWith('/')) continue
        const [path, hash] = sg.href.split('#')
        const bare = path.split('?')[0]
        if (bare === '/openapi.json') continue
        if (bare.startsWith('/docs/')) {
          const target = BY_SLUG.get(bare.slice('/docs/'.length))
          assert.ok(target, `${p.slug}：链接 ${sg.href} 指向不存在的文档`)
          if (hash) {
            const anchors = target.blocks.map((b, i) => headingId(b, i))
            assert.ok(anchors.includes(hash), `${p.slug}：链接 ${sg.href} 的锚点不存在`)
          }
        } else {
          assert.ok(routeMatches(bare, routes), `${p.slug}：链接 ${sg.href} 不是站内路由`)
        }
      }
    }
  }
})

test('不出现真实 Key：只用占位或环境变量', () => {
  for (const p of PAGES) {
    for (const t of texts(p)) {
      for (const m of t.matchAll(/sk-st-[^\s'"`,，。）)]*/g)) {
        assert.ok(['sk-st-你的Key', 'sk-st-…', 'sk-st-'].includes(m[0]), `${p.slug} 出现疑似真实 Key：${m[0]}`)
      }
      assert.doesNotMatch(t, /whsec_[A-Za-z0-9]{8,}/, `${p.slug} 出现疑似 Webhook 密钥`)
    }
  }
})

test('客户端接入用与快速开始同一套接入地址：OpenAI 格式带 /v1，Anthropic 格式不带', () => {
  const code = (slug: string) => BY_SLUG.get(slug)!.blocks.flatMap((b) => (b.t === 'code' ? [b.code] : [])).join('\n')
  assert.match(code('claude-code'), /ANTHROPIC_BASE_URL=\{\{BASE\}\}\n/)
  assert.match(code('codex'), /base_url = "\{\{BASE\}\}\/v1"/)
  assert.match(code('codex'), /wire_api = "responses"/)
  assert.match(code('openai-sdk'), /base_url="\{\{BASE\}\}\/v1"/)
  assert.match(code('anthropic-sdk'), /base_url="\{\{BASE\}\}"/)
  assert.match(code('langchain'), /base_url="\{\{BASE\}\}\/v1"/)
  // 与后端示例生成（market/quickbuy.go）一致
  const qb = read('server/internal/market/quickbuy.go')
  assert.match(qb, /export ANTHROPIC_BASE_URL=%s\\nexport ANTHROPIC_AUTH_TOKEN=%s/)
  assert.match(qb, /base_url = \\"%s\/v1\\"\\nenv_key = \\"SPEEDTOKEN_API_KEY\\"\\nwire_api = \\"responses\\"/)
})

// ---- 错误码：errors.ts（含义）、httpx/errors.go（状态）、httpx/help.go（处理办法）三方对齐 ----

/** Go 常量名 → 错误码字符串 */
function goCodes(): Map<string, string> {
  const src = read('server/internal/platform/httpx/errors.go')
  return new Map([...src.matchAll(/(Code[A-Za-z]+)\s+Code = "([a-z_]+)"/g)].map((m) => [m[1], m[2]]))
}

function goStatus(): Map<string, number> {
  const names = goCodes()
  const src = read('server/internal/platform/httpx/errors.go')
  const block = src.slice(src.indexOf('var defaultStatus'), src.indexOf('}', src.indexOf('var defaultStatus')))
  const out = new Map<string, number>()
  for (const m of block.matchAll(/(Code[A-Za-z]+): (\d{3})/g)) out.set(names.get(m[1])!, Number(m[2]))
  return out
}

function goHelp(): Map<string, { path: string; fix: string }> {
  const names = goCodes()
  const src = read('server/internal/platform/httpx/help.go')
  const out = new Map<string, { path: string; fix: string }>()
  for (const m of src.matchAll(/(Code[A-Za-z]+):\s+\{"([^"]*)", "([^"]*)"\}/g)) out.set(names.get(m[1])!, { path: m[2], fix: m[3] })
  return out
}

test('错误码表覆盖 errors.ts 的全部后端码（前端自造的除外），也不写 errors.ts 没有的码', () => {
  const doc = new Set([...V1_ERRORS, ...CONSOLE_ERRORS].map((e) => e.code))
  assert.equal(doc.size, V1_ERRORS.length + CONSOLE_ERRORS.length, '错误码重复')
  for (const code of Object.keys(ERROR_MESSAGES)) {
    if (CLIENT_ONLY_CODES.includes(code) || ADMIN_ONLY_CODES.includes(code)) continue
    assert.ok(doc.has(code), `文档错误码表缺 ${code}`)
  }
  for (const code of doc) assert.ok(code in ERROR_MESSAGES, `${code} 不在 errors.ts`)
  // 含义取自 errors.ts（单一来源）
  for (const r of errorRows(V1_ERRORS, ERROR_MESSAGES)) assert.equal(r.meaning, ERROR_MESSAGES[r.code])
})

test('错误码表覆盖后端 httpx 的全部码，HTTP 状态与 defaultStatus 一致', () => {
  const status = goStatus()
  const doc = new Map([...V1_ERRORS, ...CONSOLE_ERRORS].map((e) => [e.code, e.status]))
  for (const code of goCodes().values()) assert.ok(doc.has(code) || ADMIN_ONLY_CODES.includes(code), `文档错误码表缺后端码 ${code}`)
  for (const [code, st] of doc) assert.equal(st, status.get(code), `${code} 的 HTTP 状态与后端不一致`)
})

test('推理接口错误码：网关用到的码都在 V1 表里；处理办法与 help 页面和 help.go 逐字一致', () => {
  const names = goCodes()
  const v1 = new Set(V1_ERRORS.map((e) => e.code))
  const dir = join(repo, 'server/internal/gateway')
  for (const f of readdirSync(dir)) {
    if (!f.endsWith('.go') || f.endsWith('_test.go')) continue
    const src = readFileSync(join(dir, f), 'utf8')
    // 推理接口的错误（apiErr：newErr(httpx.X…) 与 &apiErr{…Code: httpx.X…}）必须在 V1 表；网关包里的控制台接口（路由偏好、试调）用 httpx.E，归控制台表
    for (const m of src.matchAll(/(?:newErr\(|Code: )httpx\.(Code[A-Za-z]+)/g)) {
      const code = names.get(m[1])
      if (code) assert.ok(v1.has(code), `网关 ${f} 用到 ${code}，文档推理接口错误码表里没有`)
    }
    for (const m of src.matchAll(/httpx\.(Code[A-Za-z]+)/g)) {
      const code = names.get(m[1])
      if (code) assert.ok(v1.has(code) || CONSOLE_ERRORS.some((e) => e.code === code), `网关 ${f} 用到 ${code}，文档错误码表里没有`)
    }
  }
  const help = goHelp()
  assert.ok(help.size >= 15, 'help.go 解析失败')
  for (const [code, h] of help) {
    const e = V1_ERRORS.find((x) => x.code === code)
    assert.ok(e, `help.go 的 ${code} 不在 V1 表`)
    assert.equal(e.fix, h.fix, `${code} 的处理办法与 help.go 不一致`)
    assert.equal(e.help ?? '', h.path, `${code} 的 help 页面与 help.go 不一致`)
  }
  // 按 HTTP 状态排序
  const st = V1_ERRORS.map((e) => e.status)
  assert.deepEqual(st, [...st].sort((a, b) => a - b))
})

// ---- OpenAPI 文件 ----

/** 网关路径白名单：server/internal/gateway/module.go 里 r.Gateway("METHOD /v1/…") 的登记 */
function gatewayWhitelist(): string[] {
  const src = read('server/internal/gateway/module.go')
  return [...src.matchAll(/r\.Gateway\("(GET|POST|PUT|PATCH|DELETE) (\/v1\/[^"]+)"/g)].map((m) => `${m[1]} ${m[2]}`).sort()
}

test('openapi.json 合法：3.1、路径与方法与网关白名单完全一致、$ref 都能解析', () => {
  const raw = read('web/public/openapi.json')
  const spec = JSON.parse(raw)
  assert.equal(spec.openapi, '3.1.0')
  assert.ok(spec.info?.title && spec.info?.version)
  const ops: string[] = []
  for (const [path, item] of Object.entries<Record<string, unknown>>(spec.paths)) {
    for (const method of Object.keys(item)) {
      if (['get', 'post', 'put', 'patch', 'delete'].includes(method)) ops.push(`${method.toUpperCase()} ${path}`)
    }
  }
  ops.sort()
  const wl = gatewayWhitelist()
  assert.ok(wl.length >= 10, '网关白名单解析失败')
  assert.deepEqual(ops, wl)
  // 每个操作有 operationId（唯一）、200 响应
  const opIds = new Set<string>()
  for (const item of Object.values<Record<string, { operationId: string; responses: Record<string, unknown> }>>(spec.paths)) {
    for (const op of Object.values(item)) {
      assert.ok(op.operationId && !opIds.has(op.operationId), `operationId 缺失或重复：${op.operationId}`)
      opIds.add(op.operationId)
      assert.ok(op.responses['200'], `${op.operationId} 缺 200 响应`)
    }
  }
  // $ref 都指向存在的组件
  for (const m of raw.matchAll(/"\$ref": "#\/components\/([A-Za-z]+)\/([^"]+)"/g)) {
    assert.ok(spec.components?.[m[1]]?.[m[2]], `$ref 不存在：${m[1]}/${m[2]}`)
  }
  // 文档里写的响应头都在 openapi 的 headers 组件里（除 Retry-After）
  const hdrPage = BY_SLUG.get('headers')!
  const table = hdrPage.blocks.find((b) => b.t === 'table')
  assert.ok(table && table.t === 'table')
  for (const row of table.rows) {
    const name = stripInline(row[0])
    if (name === 'Retry-After') continue
    assert.ok(spec.components.headers[name], `openapi 缺响应头 ${name}`)
  }
})

test('文档写到的 X-ST- 响应头都是网关真的会写的', () => {
  const dir = join(repo, 'server/internal/gateway')
  const src = readdirSync(dir).filter((f) => f.endsWith('.go') && !f.endsWith('_test.go')).map((f) => readFileSync(join(dir, f), 'utf8')).join('\n') +
    read('server/internal/platform/httpx/httpx.go')
  const hdrPage = BY_SLUG.get('headers')!
  const all = texts(hdrPage).join('\n')
  const named = new Set([...all.matchAll(/X-ST-[A-Za-z-]+/g)].map((m) => m[0]))
  const webhookOnly = new Set(['X-ST-Signature', 'X-ST-Event', 'X-ST-Delivery'])
  for (const h of named) {
    if (webhookOnly.has(h)) {
      assert.match(read('server/internal/webhook/webhook.go'), new RegExp(`"${h}"`))
      continue
    }
    assert.ok(src.includes(`"${h}"`), `网关代码里没有 ${h}`)
  }
  for (const must of ['X-ST-Request-Id', 'X-ST-Tag', 'X-ST-Session', 'X-ST-Listing', 'X-ST-Affinity', 'X-ST-Model-Fallback', 'X-ST-Protocol-Converted', 'X-ST-Route', 'X-ST-Fallback', 'X-ST-Source', 'X-ST-Max-Tokens-Capped']) {
    assert.ok(named.has(must), `请求与响应头页缺 ${must}`)
  }
})

test('五个计费接口均声明价格版本核对，查询与本地计数不带核价头', () => {
  const spec = JSON.parse(read('web/public/openapi.json'))
  for (const [path, methods] of Object.entries(spec.paths)) {
    const billable = ['/v1/chat/completions', '/v1/messages', '/v1/responses', '/v1/embeddings', '/v1/rerank'].includes(path)
    const route = (methods as { post?: any }).post
    const guards = (route?.parameters ?? []).filter((x: { $ref: string }) => x.$ref === '#/components/parameters/X-ST-Expected-Price')
    assert.equal(guards.length, billable ? 1 : 0, path)
    assert.equal(!!route?.responses['409'], billable, path)
    assert.equal(!!route?.responses['200']?.headers?.['X-ST-Price-Id'], billable, path)
  }
})
