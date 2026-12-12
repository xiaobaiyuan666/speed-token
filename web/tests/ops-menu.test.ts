// 运行监控默认页签与大白话状态表、自动处理页签的规则标签与搜索、风控处理抽屉按操作定结论、
// 内容安全护栏未配置时一行、系统设置「自动化」旧地址重定向。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { defaultSystemStatusTab, hasTone, statusAllFine, statusRows, type StatusInput } from '../src/views/admin/Overview/egress.ts'
import { filterAutoRules } from '../src/utils/auto-basis.ts'
import { pickQuickOp, QUICK_OP } from '../src/utils/risk-quick-op.ts'
import { settingsAutomationTarget } from '../src/utils/admin-nav.ts'
import { buildAdminMenu, MORE_GROUP } from '../src/layouts/admin-menu.ts'

const root = join(import.meta.dirname, '..', '..')
const read = (f: string) => readFileSync(join(root, f), 'utf8')

const NOW = Date.parse('2026-11-25T10:00:00Z')
const ago = (min: number) => new Date(NOW - min * 60000).toISOString()
function status(over: Partial<StatusInput> = {}): StatusInput {
  return {
    instances: [{ name: 'a', healthy: true, latency_ms: 3, error: null }, { name: 'b', healthy: true, latency_ms: 4, error: null }],
    sync: { failed: 0, abandoned: 0, backlog: 0, last_succeeded_at: ago(1) },
    deployments: { expected: 14, synced: 14 },
    buyers: { total: 3, engine_ready: 3 },
    usage_callback: { last_5m: 12 },
    reconcile: { watermark: ago(2), daily_watermark: ago(600) },
    egress: { proxy_configured: true, instances: 1, instances_healthy: 1, denied_1h: 0, last_denied_at: null },
    egress_proxy_healthy: true,
    ...over,
  }
}
const rec = { watermark: ago(2), callbacks_last_5m: 12, pending_backfill: 0, open_diffs: 0 }

test('运行监控：不带页签时有待复核申请开复核申请，有红色异常开运行与对账，其余开自动处理', () => {
  assert.equal(defaultSystemStatusTab(2, true), 'reviews')
  assert.equal(defaultSystemStatusTab(0, true), 'engine')
  assert.equal(defaultSystemStatusTab(0, false), 'overview')
})

test('运行与对账状态表：大白话名称，技术细节在悬停提示，不出现开发用语', () => {
  const rows = statusRows(status(), rec, NOW)
  assert.deepEqual(rows.map((r) => r.item), ['调用服务', '挂牌配置', '用量记录', '对账进度', '对账差异', '对外访问'])
  for (const r of rows) {
    for (const w of ['引擎', '同步', '水位', '基线', '探测', '回调', '实例']) {
      assert.ok(!r.item.includes(w) && !r.state.includes(w) && !r.note.includes(w), `${r.item}：${w}`)
    }
  }
  assert.match(rows[0].tip ?? '', /a 3ms；b 4ms/)
  assert.ok(statusAllFine(rows, true), '全部正常收成一行')
  assert.ok(!statusAllFine(rows, false), '没读到状态时不收')
  // 灰色（未配置代理、近 5 分钟无用量）不算异常
  assert.ok(statusAllFine(statusRows(status({ egress: { proxy_configured: false, denied_1h: 0, last_denied_at: null }, usage_callback: { last_5m: 0 } }), rec, NOW), true))
})

test('运行与对账状态表：颜色判定与原来一致（红色才默认打开运行与对账）', () => {
  const down = statusRows(status({ instances: [{ name: 'a', healthy: false, latency_ms: null, error: 'timeout' }] }), rec, NOW)
  assert.equal(down[0].tone, 'red')
  assert.equal(down[0].state, '不可用')
  assert.ok(hasTone(down, 'red'))
  const half = statusRows(status({ instances: [{ name: 'a', healthy: true, latency_ms: 1, error: null }, { name: 'b', healthy: false, latency_ms: null, error: 'x' }] }), rec, NOW)
  assert.equal(half[0].tone, 'orange')
  assert.equal(half[0].state, '1 / 2 正常')
  assert.ok(!hasTone(half, 'red') && !statusAllFine(half, true))
  const failed = statusRows(status({ sync: { failed: 1, abandoned: 1, backlog: 0, last_succeeded_at: null } }), rec, NOW)
  assert.equal(failed[1].tone, 'red')
  assert.match(failed[1].note, /2 项变更未能生效/)
  const lag = statusRows(status({ reconcile: { watermark: ago(45), daily_watermark: null } }), null, NOW)
  assert.equal(lag.find((r) => r.key === 'reconcile')!.tone, 'red')
  assert.match(lag.find((r) => r.key === 'reconcile')!.note, /延迟 45 分钟/)
  const diffs = statusRows(status(), { ...rec, open_diffs: 3 }, NOW)
  assert.equal(diffs.find((r) => r.key === 'diffs')!.tone, 'orange')
  // 只读到对账概况（财务等看不到服务状态）时仍有对账行
  assert.deepEqual(statusRows(null, rec, NOW).map((r) => r.key), ['usage', 'reconcile', 'diffs'])
})

test('运行监控页：默认页签按需要处理的事项选；状态表全部正常时一行「运行与对账正常」', () => {
  const page = read('web/src/views/admin/SystemStatus.vue')
  assert.match(page, /defaultSystemStatusTab\(summary\.value\?\.pending_reviews \?\? 0, red\)/)
  assert.ok(!page.includes(": route.query.tab === 'samples' ? 'overview' : 'engine'"), '不再默认打开运行与对账')
  const eng = read('web/src/views/admin/Overview/EngineTab.vue')
  assert.ok(eng.includes('运行与对账正常') && eng.includes('statusAllFine(') && eng.includes('查看明细'))
})

test('自动处理页签：「资金类」「用户可申请人工复核」标签与规则搜索（原系统设置 › 自动化）', () => {
  const page = read('web/src/views/admin/SystemStatus.vue')
  assert.ok(page.includes('>资金类</a-tag>') && page.includes('>用户可申请人工复核</a-tag>'))
  assert.ok(page.includes('placeholder="搜索规则"') && page.includes('filterAutoRules('))
  const rules = [
    { label: '退款自动放行', desc: '小额退款' },
    { label: '挂牌暂停', desc: '连续失败 3 次' },
    { label: 'Key 停用', desc: null },
  ]
  assert.equal(filterAutoRules(rules, '').length, 3)
  assert.deepEqual(filterAutoRules(rules, ' 退款 ').map((r) => r.label), ['退款自动放行'])
  assert.deepEqual(filterAutoRules(rules, '失败').map((r) => r.label), ['挂牌暂停'])
  assert.deepEqual(filterAutoRules(rules, 'key').map((r) => r.label), ['Key 停用'])
})

test('系统设置「自动化」旧地址转到运行监控 › 自动处理，其余页签不动', () => {
  assert.deepEqual(settingsAutomationTarget({ tab: 'automation' }), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(settingsAutomationTarget({ tab: 'automation', rule: 'Z1' }), { path: '/admin/system-status', query: { rule: 'Z1', tab: 'overview' } })
  assert.equal(settingsAutomationTarget({ tab: 'rules' }), null)
  assert.equal(settingsAutomationTarget({}), null)
  const r = read('web/src/router/routes.ts')
  // 访问凭证旧地址（retiredSettingsTarget）也在进页前转走
  assert.match(r, /path: '\/admin\/settings',[\s\S]*?beforeEnter: \(to\) => settingsAutomationTarget\(to\.query\) \?\? retiredSettingsTarget\(to\.query\) \?\? true/)
})

test('风控处理抽屉：选了处置操作后结论由操作决定、说明按操作预填（可改）', () => {
  const base = { op: '' as const, status: 'confirmed' as const, note: '' }
  const a = pickQuickOp(base, 'unpause')
  assert.deepEqual(a, { op: 'unpause', status: 'dismissed', note: QUICK_OP.unpause.note })
  // 换操作：未改写的预填文字跟着换
  const b = pickQuickOp(a, 'delist')
  assert.deepEqual(b, { op: 'delist', status: 'confirmed', note: QUICK_OP.delist.note })
  // 改写过的说明保留
  const c = pickQuickOp({ ...b, note: '卖家多次伪造用量，已核实' }, 'pause')
  assert.equal(c.note, '卖家多次伪造用量，已核实')
  assert.equal(c.status, 'confirmed')
  // 改回只登记结论：预填文字清空、改写的保留
  assert.equal(pickQuickOp(b, '').note, '')
  assert.equal(pickQuickOp(c, '').note, '卖家多次伪造用量，已核实')
  for (const op of Object.values(QUICK_OP)) assert.ok(op.note.length >= 5, op.label)
  const v = read('web/src/views/admin/Risk.vue')
  assert.ok(v.includes('<a-form-item v-if="!rv.op" label="结论" required>'), '选了操作后不显示结论单选')
  assert.ok(v.includes('pickQuickOp(rv, op)'))
})

test('内容安全：护栏未配置时只显示一行说明和「去配置」', () => {
  const g = read('web/src/views/admin/ContentSafety/GuardPanel.vue')
  assert.ok(g.includes('v-else-if="g && !configured" class="gp__line"'))
  assert.ok(g.includes("query: { tab: 'channels', channel: 'guard' }") && g.includes('>去配置</router-link>'))
})

test('挂牌配置：状态文字跟颜色一致（红色不显示「已全部生效」）', () => {
  const cfg = (over: Partial<StatusInput>) => statusRows(status(over), rec, NOW).find((r) => r.key === 'config')!
  const ok = cfg({})
  assert.equal(ok.tone, 'green')
  assert.equal(ok.state, '已全部生效')
  const failed = cfg({ sync: { failed: 2, abandoned: 1, backlog: 0, last_succeeded_at: ago(1) } })
  assert.equal(failed.tone, 'red')
  assert.equal(failed.state, '3 项未生效')
  const zero = cfg({ deployments: { expected: 0, synced: 0 }, sync: { failed: 1, abandoned: 0, backlog: 0, last_succeeded_at: ago(1) } })
  assert.equal(zero.tone, 'red')
  assert.equal(zero.state, '1 项未生效')
  const backlog = cfg({ sync: { failed: 0, abandoned: 0, backlog: 4, last_succeeded_at: ago(1) } })
  assert.equal(backlog.tone, 'orange')
  assert.equal(backlog.state, '4 项等待生效')
  const behind = cfg({ deployments: { expected: 14, synced: 12 } })
  assert.equal(behind.tone, 'orange')
  assert.equal(behind.state, '12 / 14 已生效')
})

test('菜单：卖家等级与申诉多人模式下常驻「用户与卖家」，单管理员模式无待办时收进「更多」；回到分组时排在「用户」之后', () => {
  const SUPER = { hasRole: () => true, countFor: () => 0, setupPending: false }
  const g = (m: ReturnType<typeof buildAdminMenu>, name: string) => m.find((x) => x.group === name)?.items.map((i) => i.title) ?? []
  const multi = buildAdminMenu({ ...SUPER, singleAdmin: false })
  assert.deepEqual(g(multi, '用户与卖家'), ['用户', '卖家等级与申诉', '托管账号'])
  assert.ok(!g(multi, MORE_GROUP).includes('卖家等级与申诉'))
  // 其余三项多人模式下仍按待办
  for (const t of ['实名审核', '争议处理', '发票管理']) assert.ok(g(multi, MORE_GROUP).includes(t), t)
  const single = buildAdminMenu({ ...SUPER, singleAdmin: true })
  assert.deepEqual(g(single, '用户与卖家'), ['用户', '托管账号'])
  assert.ok(g(single, MORE_GROUP).includes('卖家等级与申诉'))
  const busy = buildAdminMenu({ ...SUPER, singleAdmin: true, countFor: (p) => (p === '/admin/seller-grades' ? 1 : 0) })
  assert.deepEqual(g(busy, '用户与卖家'), ['用户', '卖家等级与申诉', '托管账号'])
  // 没有「托管账号」权限的运营：仍排在「用户」之后
  const ops = buildAdminMenu({ ...SUPER, hasRole: (r) => !r || (r as string[]).includes('ops'), singleAdmin: false })
  assert.deepEqual(g(ops, '用户与卖家'), ['用户', '卖家等级与申诉'])
  // 侧栏按登录信息传入单管理员模式
  assert.ok(read('web/src/layouts/AdminLayout.vue').includes('singleAdmin: admin.singleAdmin'))
})

test('运行监控：默认页签在离开本页后不再改地址，概况不重复读取', () => {
  const v = read('web/src/views/admin/SystemStatus.vue')
  assert.match(v, /onBeforeUnmount\(\(\) => \{\s*left = true/)
  assert.match(v, /if \(tab\.value \|\| left \|\| route\.path !== SELF\) return/)
  assert.match(v, /router\.replace\(\{ path: SELF, query:/)
  assert.match(v, /if \(tab\.value !== 'overview'\) load\(\)/)
})
