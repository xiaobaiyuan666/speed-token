// 模型目录列与行按钮、业务规则收起模块参数与单管理员标签、
// 系统设置去掉「自动化」页签、「访问凭证」并入渠道页底部、「官方端点」页签改为目录页文字链接。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { AUTOMATION_TARGET, legacySettingsTarget, retiredSettingsTarget, SETTINGS_TABS } from '../src/utils/settings-nav.ts'
import { settingModule, splitByModule, supersedeNote } from '../src/utils/settings-format.ts'
import { detailLines, needsOnboarding } from '../src/views/admin/Models/catalog-row.ts'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(web, p), 'utf8')

/* ---------------- 系统设置：去掉的页签与旧地址 ---------------- */
test('系统设置：?tab=automation 转到运行监控 › 自动处理，?tab=credentials 转到渠道页底部', () => {
  assert.deepEqual(retiredSettingsTarget({ tab: 'automation' }), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(retiredSettingsTarget({ tab: 'credentials' }), { path: '/admin/settings', query: { tab: 'channels', section: 'credentials' } })
  assert.deepEqual(retiredSettingsTarget({ tab: ['credentials'], x: '1', section: 'old' }), { path: '/admin/settings', query: { x: '1', tab: 'channels', section: 'credentials' } })
  for (const t of ['basic', 'channels', 'rules', 'approval', '', undefined]) assert.equal(retiredSettingsTarget({ tab: t }), null, String(t))
  // 用户管理里更早的旧地址也一步到位
  assert.deepEqual(legacySettingsTarget({ tab: 'settings', sub: 'automation', x: '1' }), { path: '/admin/system-status', query: { tab: 'overview' } })
  assert.deepEqual(legacySettingsTarget({ tab: 'settings', sub: 'channels' }), { path: '/admin/settings', query: { tab: 'channels' } })
  assert.ok(!SETTINGS_TABS.some((t) => (t.key as string) === 'automation' || (t.key as string) === 'credentials'))
})

test('运行监控「自动处理」页签键与 SystemStatus 一致', () => {
  assert.equal(AUTOMATION_TARGET.path, '/admin/system-status')
  assert.match(read('src/utils/admin-nav.ts'), /SYSTEM_STATUS_TABS = \[[^\]]*'overview'/)
  assert.match(read('src/views/admin/SystemStatus.vue'), /key="overview" title="自动处理"/)
})

test('系统设置页：不再挂载自动化与访问凭证页签，渠道页底部有访问凭证区块', () => {
  const s = read('src/views/admin/Settings.vue')
  assert.ok(!s.includes('AutomationPanel'))
  assert.ok(!s.includes('CredentialsPanel'))
  assert.match(s, /retiredSettingsTarget\(route\.query\)/)
  const ch = read('src/views/admin/Settings/ChannelsPanel.vue')
  assert.match(ch, /<CredentialsCard /)
  assert.match(ch, /section === 'credentials'/)
  assert.ok(!ch.includes("tab: 'credentials'"))
})

/* ---------------- 业务规则：模块参数收起、单管理员标签 ---------------- */
test('业务规则：收在「更多」中的模块参数按模块开关拆出', () => {
  assert.equal(settingModule({ key: 'po_review_threshold', group: 'procurement' }), 'procurement')
  assert.equal(settingModule({ key: 'auto_supplier_contact_change', group: 'procurement' }), 'procurement')
  assert.equal(settingModule({ key: 'acct_output_vat_rate_ppm', group: 'accounting' }), 'accounting')
  assert.equal(settingModule({ key: 'auto_acct_month_package', group: 'accounting' }), 'accounting')
  assert.equal(settingModule({ key: 'invoice_buyer_name', group: 'accounting' }), null)
  assert.equal(settingModule({ key: 'bank_format_payout', group: 'recharge' }), 'bank_files')
  assert.equal(settingModule({ key: 'auto_bank_statement_match', group: 'recharge' }), 'bank_files')
  assert.equal(settingModule({ key: 'recharge_min', group: 'recharge' }), null)

  const items = [
    { key: 'po_cost_x', group: 'procurement' },
    { key: 'acct_output_vat_rate_ppm', group: 'accounting' },
    { key: 'bank_format_payout', group: 'recharge' },
    { key: 'recharge_min', group: 'recharge' },
  ]
  const off = splitByModule(items, {})
  assert.deepEqual(off.shown.map((s) => s.key), ['recharge_min'])
  assert.deepEqual(off.folded.map((s) => s.key), ['po_cost_x', 'acct_output_vat_rate_ppm', 'bank_format_payout'])
  const on = splitByModule(items, { procurement: true, bank_files: true })
  assert.deepEqual(on.shown.map((s) => s.key), ['po_cost_x', 'bank_format_payout', 'recharge_min'])
  assert.deepEqual(on.folded.map((s) => s.key), ['acct_output_vat_rate_ppm'])
})

test('业务规则页：页底折叠区与说明文字；单管理员不显示需复核 / 自动化标签，修改不变灰', () => {
  const r = read('src/views/admin/Settings/RulesPanel.vue')
  assert.ok(r.includes('收在「更多」中的模块参数'))
  assert.ok(r.includes('仍然生效，仅收起显示'))
  const rows = read('src/views/admin/Settings/SettingRows.vue')
  assert.match(rows, /<template v-if="!session\.singleAdmin">\s*<a-tag v-if="record\.automation"[^>]*>自动化<\/a-tag>\s*<a-tag v-if="record\.requires_review"[^>]*>需复核<\/a-tag>/)
  assert.ok(rows.includes(':disabled="record.read_only || (!!record.pending_change && !session.singleAdmin)"'))
  assert.ok(rows.includes('本次修改将取代未处理的修改'))
  const basic = read('src/views/admin/Settings/BasicInfoPanel.vue')
  assert.ok(basic.includes("supersedeOf(INV_KEYS)"))
  assert.ok(!basic.includes(':disabled="!!opPending"'))
})

test('基本信息：单管理员提示点明哪一项有未处理的修改', () => {
  assert.equal(supersedeNote([]), '')
  const one = supersedeNote(['invoice_buyer_name'])
  assert.ok(one.startsWith('「采购发票购买方名称（随「名称」）」有未处理的修改'))
  assert.ok(one.includes('本次修改将取代未处理的修改'))
  assert.ok(one.includes('未改动的项保留原修改'))
  assert.ok(supersedeNote(['operator_entity', 'offline_payee']).startsWith('「运营主体」、「对公收款账户」'))
})

test('业务规则：分组下拉的计数与分组标题一致，收起的另行注明', () => {
  const rules = read('src/views/admin/Settings/RulesPanel.vue')
  assert.ok(rules.includes('allSplit.value.shown.filter((s) => s.group === g.code)'))
  assert.ok(rules.includes('另 ${folded} 项收起'))
})

test('模型与价格：打开官方端点时目录页签区保留（v-show），返回后筛选不丢', () => {
  const page = read('src/views/admin/Models.vue')
  assert.ok(page.includes(`v-show="!(canCatalog && tab === 'endpoints')"`))
  assert.ok(!/<div v-else class="st-card md-card">/.test(page))
})

/* ---------------- 模型目录 ---------------- */
test('模型目录：不可上架的模型显示醒目的「接入进度」', () => {
  const base = { status: 'enabled' as const, listable: true, baseline_version: 'v1', kind: 'chat' as const }
  assert.equal(needsOnboarding(base), false)
  assert.equal(needsOnboarding({ ...base, listable: false }), true)
  // 对话模型未登记基线也可上架（首个挂牌上架时采集）
  assert.equal(needsOnboarding({ ...base, listable: false, baseline_version: null }), false)
  assert.equal(needsOnboarding({ ...base, listable: false, baseline_version: null, kind: 'embedding' }), true)
  // 停用是有意的，不算接入未完成
  assert.equal(needsOnboarding({ ...base, status: 'disabled', listable: false }), false)
})

test('模型目录：四列收进模型名悬停', () => {
  const lines = detailLines({
    aliases: ['a', 'b'], context_length: 128000, max_output_tokens: 8192, capabilities: { stream: true, tools: true, vision: false },
    count_method: 'tokenizer', tokenizer: 'cl100k', meter_rebill: false, filing_no: null,
  })
  assert.deepEqual(lines.map((l) => l.label), ['别名', '上下文 / 输出上限', '能力', '计量方式', '备案号'])
  assert.equal(lines[1].value, '128,000 / 8,192')
  assert.equal(lines[2].value, '流式输出、工具调用')
  assert.equal(lines[3].value, '分词器 cl100k；按平台计数计费：关')
  assert.equal(lines[4].value, '—')
  const src = read('src/views/admin/Models/CatalogTab.vue')
  for (const t of ['上下文 / 输出上限', '能力', '计量方式', '备案号']) assert.ok(!src.includes(`<a-table-column title="${t}"`), t)
  assert.match(src, /<a-doption value="baseline">验真基线<\/a-doption>/)
  assert.match(src, /<a-doption value="onboarding">接入进度<\/a-doption>/)
  assert.ok(!src.includes('@click="openBaselines(record)">验真基线</a-button>'))
})

test('模型与价格：官方端点不占页签，目录页文字链接打开，?tab=endpoints 照常可用', () => {
  const m = read('src/views/admin/Models.vue')
  assert.ok(!m.includes('key="endpoints"'))
  assert.match(m, /v-if="canCatalog && tab === 'endpoints'"/)
  assert.ok(m.includes("q === 'endpoints'"))
  assert.match(m, /@endpoint="tab = 'endpoints'"/)
  assert.match(read('src/views/admin/Models/CatalogTab.vue'), /官方端点\{\{ endpointTotal === null \? '' : `（\$\{endpointTotal\}）` \}\}/)
})
