// 队列页：上架审核空页签隐藏、自动处理统计全 0 不显示、待审核表 6 列；
// 用户 › 调账记录默认全部、操作列按需显示；申诉「未结」「处理中」合并。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { closedCount, hasAutoStats, reviewsInitialTab, showCountTab } from '../src/views/admin/Reviews/tab-visibility.ts'
import { appealTabOf, APPEAL_TABS } from '../src/views/admin/TrustAppeals/tabs.ts'
import { initialAdjStatus, showAdjOps } from '../src/views/admin/Users/adjust-view.ts'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(web, p), 'utf8')

/* ---------------- 上架审核 ---------------- */
test('可隐藏页签：数量为 0 且不在该页签时隐藏，未加载或从链接进入时照常显示', () => {
  const cases: [number | null | undefined, boolean, boolean][] = [
    [0, false, false],
    [0, true, true],
    [3, false, true],
    [null, false, true],
    [undefined, false, true],
  ]
  for (const [n, active, want] of cases) assert.equal(showCountTab(n, active), want, `${n} ${active}`)
})

test('已驳回与下架：两个数都加载出来才合计', () => {
  assert.equal(closedCount(2, 3), 5)
  assert.equal(closedCount(0, 0), 0)
  assert.equal(closedCount(null, 3), null)
  assert.equal(closedCount(1, null), null)
})

test('今日自动处理统计：全为 0 时不显示', () => {
  assert.equal(hasAutoStats(null), false)
  assert.equal(hasAutoStats({ auto_approved: 0, auto_returned: 0, to_manual: 0, reasons: {} }), false)
  assert.equal(hasAutoStats({ auto_approved: 0, auto_returned: 0, to_manual: 0, reasons: { risk_tag: 0 } }), false)
  assert.equal(hasAutoStats({ auto_approved: 1, auto_returned: 0, to_manual: 0, reasons: {} }), true)
  assert.equal(hasAutoStats({ auto_approved: 0, auto_returned: 0, to_manual: 2, reasons: { verdict_not_pass: 2 } }), true)
})

test('待审核表：去掉审核单号、来源、风险标签三列，余 6 列加操作列', () => {
  const src = read('src/views/admin/Reviews.vue')
  const pending = src.slice(src.indexOf('v-if="tab === \'pending\'"\n        v-model:selected-keys'), src.indexOf('<!-- 在售 / 已暂停 / 已驳回与下架 -->'))
  const titles = [...pending.matchAll(/<a-table-column title="([^"]+)"/g)].map((m) => m[1])
  assert.deepEqual(titles, ['卖家', '资产 / 模型', '接口域名', '挂牌价（输入 / 输出）', '验真', '提交时间 / 已等待', '操作'])
  // 来源标签、风险标签仍在，分别并入接口域名、验真
  assert.ok(pending.includes('<SourceTag :source="record.listing.source_tag" />'))
  assert.ok(pending.includes('shownTags(record)'))
  // 审核单号在详情标题里
  assert.match(read('src/views/admin/Reviews/ReviewDrawer.vue'), /上架审核　\$\{rv\.value\?\.no/)
  // 三个常空页签按数量显示，旧地址 ?tab= 仍认
  assert.ok(src.includes('v-if="showClosed" key="closed"') && src.includes('v-if="showAudits" key="audits"') && src.includes('v-if="showPausedReview" key="paused-review"'))
  // 页签解析移到 tab-visibility.ts 的 reviewsInitialTab，旧地址 ?tab= 照旧都认
  for (const t of ['pending', 'listed', 'paused', 'closed', 'audits', 'paused-review'] as const) assert.equal(reviewsInitialTab({ tab: t }), t)
  assert.ok(src.includes('reviewsInitialTab(route.query)'))
})

/* ---------------- 用户 › 调账记录 ---------------- */
test('调账记录：默认全部；带 status 时照常按它筛（工作台待复核链接）', () => {
  const known = ['pending', 'approved', 'rejected']
  assert.equal(initialAdjStatus(undefined, known), '')
  assert.equal(initialAdjStatus('', known), '')
  assert.equal(initialAdjStatus('pending', known), 'pending')
  assert.equal(initialAdjStatus('approved', known), 'approved')
  assert.equal(initialAdjStatus('bogus', known), '')
})

test('调账记录：操作列只在有可复核的单时显示', () => {
  assert.equal(showAdjOps([{ status: 'approved' }, { status: 'rejected' }], true), false)
  assert.equal(showAdjOps([], true), false)
  assert.equal(showAdjOps([{ status: 'approved' }, { status: 'pending' }], true), true)
  assert.equal(showAdjOps([{ status: 'pending' }], false), false)
})

test('调账记录：独立成页，工作台链接改到新地址，旧地址仍转过去', () => {
  const page = read('src/views/admin/Adjustments.vue')
  assert.ok(page.includes('<UsersTab only="adjustments"'))
  assert.ok(!read('src/views/admin/Users.vue').includes('title="调账单"'))
  assert.match(read('../server/internal/report/workbench.go'), /\/admin\/adjustments\?status=pending/)
  assert.ok(read('src/views/admin/Users/UsersTab.vue').includes('v-if="adjOps" title="操作"'))
})

/* ---------------- 申诉 ---------------- */
test('申诉：只剩未结 / 已结 / 全部，旧链接 processing 等落到未结', () => {
  assert.deepEqual([...APPEAL_TABS], ['pending', 'closed', 'all'])
  for (const v of ['processing', 'open', 'reviewing', '', undefined, 'x', ['processing']]) assert.equal(appealTabOf(v), 'pending', String(v))
  assert.equal(appealTabOf('closed'), 'closed')
  assert.equal(appealTabOf(['all']), 'all')
  const src = read('src/views/admin/TrustAppeals.vue')
  assert.ok(!src.includes('key="processing"'))
  assert.match(src, /key="pending"><template #title>未结<TabCount :count="counts.pending" \/>/)
  assert.ok(src.includes("status: 'pending', page_size: 1"))
})
