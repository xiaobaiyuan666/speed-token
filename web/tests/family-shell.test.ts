import { strict as assert } from 'node:assert'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { sourceUrl } from '../src/utils/source-url.ts'

const src = (file: string) => readFileSync(new URL('../src/' + file, import.meta.url), 'utf8')

test('对应源码可从本站或无需凭据的 HTTPS 链接获取', () => {
  assert.equal(sourceUrl('  /source.tar.gz '), '/source.tar.gz')
  assert.equal(sourceUrl('https://example.org/repo/v1'), 'https://example.org/repo/v1')
  for (const invalid of [undefined, '', '//example.org', '/\\example.org', '/\n/example.org', 'javascript:alert(1)', 'http://example.org', 'https://u:p@example.org', 'https://']) {
    assert.equal(sourceUrl(invalid), '')
  }
})

test('用户侧和管理端共用侧栏样式和移动抽屉，源码入口覆盖三套布局', () => {
  const main = src('main.ts')
  assert.ok(main.includes("import './styles/shell.css'"))
  assert.ok(main.indexOf('theme.css') < main.indexOf('shell.css') && main.indexOf('shell.css') < main.indexOf('mobile.css'))
  for (const layout of ['UserLayout', 'AdminLayout', 'AuthLayout']) {
    const text = src('layouts/' + layout + '.vue')
    assert.match(text, /<SourceLink\s*\/>/)
    if (layout === 'AuthLayout') continue
    assert.doesNotMatch(text, /\.st-sider\s*\{/)
    assert.match(text, /<a-drawer[\s\S]*?:width="240"/)
    const header = layout === 'UserLayout' ? src('layouts/ConsoleTopbar.vue') : text
    assert.ok(header.includes('aria-label="打开菜单"'))
  }
  assert.match(src('styles/shell.css'), /\.st-menu .*\.arco-menu-selected\s*\{[^}]*var\(--st-primary-fill\)/)
})

test('用户和管理端共用本地模型路由插图，认证表单独立渲染', () => {
  const layout = src('layouts/AuthLayout.vue')
  assert.doesNotMatch(layout, /poster-backdrop|hasPoster|st-auth__orbit/)
  assert.match(layout, /<TokenRoutes\s*\/>/)
  assert.ok(layout.includes('<router-view />'))
  const art = src('components/TokenRoutes.vue')
  assert.match(art, /<svg[^>]+aria-hidden="true"/)
  assert.doesNotMatch(art, /<image|https?:|\.webp/)
})
