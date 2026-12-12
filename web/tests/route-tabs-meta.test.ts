// 路由 meta.tabs与页面实际页签一致。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { SYSTEM_STATUS_TABS } from '../src/utils/admin-nav.ts'

const routes = readFileSync(new URL('../src/router/routes.ts', import.meta.url), 'utf8')
const read = (p: string) => readFileSync(new URL(`../src/${p}`, import.meta.url), 'utf8')

/** 取 path 对应路由 meta 里的 tabs 数组 */
function metaTabs(path: string): string[] {
  const i = routes.indexOf(`path: '${path}',\n    name:`)
  assert.ok(i >= 0, path)
  const m = routes.slice(i, i + 800).match(/tabs: \[([^\]]*)\]/)
  assert.ok(m, `${path} 没有 tabs`)
  return [...m[1].matchAll(/'([^']+)'/g)].map((x) => x[1])
}

test('运行监控：meta.tabs 与 SystemStatus.vue 页签、SYSTEM_STATUS_TABS 一致', () => {
  const vue = read('views/admin/SystemStatus.vue')
  const titles = SYSTEM_STATUS_TABS.map((k) => {
    const m = vue.match(new RegExp(`<a-tab-pane key="${k}"(?: title="([^"]+)")?[^>]*>(?:\\s*<template #title>([^<{]+))?`))
    assert.ok(m, `SystemStatus.vue 缺页签 ${k}`)
    return (m[1] ?? m[2]).trim()
  })
  assert.deepEqual(metaTabs('/admin/system-status'), titles)
  assert.ok(!metaTabs('/admin/system-status').includes('抽查'))
})

test('实名审核：meta.tabs 与 Kyc.vue TABS 一致（删除抽查）', () => {
  const vue = read('views/admin/Kyc.vue')
  const block = vue.match(/const TABS[^=]*= \[([\s\S]*?)\n\]/)
  assert.ok(block)
  const titles = [...block[1].matchAll(/title: '([^']+)'/g)].map((x) => x[1])
  assert.deepEqual(metaTabs('/admin/kyc'), titles)
})

test('管理端注释的菜单分组数与 admin-menu.ts 一致', () => {
  const menu = read('layouts/admin-menu.ts')
  const groups = [...menu.matchAll(/^\s+group: '([^']+)'/gm)].length
  assert.ok(routes.includes(`侧栏 ${groups} 组 + 折叠的「更多」`), `routes.ts 注释应写 ${groups} 组`)
})
