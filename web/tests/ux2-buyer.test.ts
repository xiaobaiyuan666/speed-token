import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { lacksEmail, markBindEmailPrompted, shouldPromptBindEmail } from '../src/utils/bind-email.ts'

const src = (f: string) => readFileSync(new URL(f, import.meta.url), 'utf8')
// contact.ts 引了 http 客户端，node 直接跑不了：按源码文本取主题表
const CONTACT_TOPICS: Record<string, string> = Object.fromEntries(
  [...src('../src/api/console/contact.ts').split('export const CONTACT_TOPICS')[1].split('}')[0].matchAll(/(\w+): '([^']+)'/g)].map((m) => [m[1], m[2]]),
)

test('快速开始页没有明文也能测试调用（按 Key ID 代为试调）', () => {
  const btn = src('../src/components/KeyTryButton.vue')
  assert.ok(btn.includes('tryKeyById') && btn.includes('keyId?: string'))
  const api = src('../src/api/console/keys.ts')
  assert.ok(api.includes('/console/buy/keys/${encodeURIComponent(id)}/try'))
  const start = src('../src/views/user/Start.vue')
  assert.ok(start.includes(':key-id="key?.id"') && start.includes('hasKey: !!key.value'))
})

test('联系主题补全买家四类，前后端一致；顶栏有「帮助」下拉', () => {
  for (const k of ['recharge', 'call_error', 'account_security', 'complaint']) assert.ok(CONTACT_TOPICS[k], k)
  const go = src('../../server/internal/report/contact.go')
  for (const [k, v] of Object.entries(CONTACT_TOPICS)) assert.ok(go.includes(`"${k}"`) && go.includes(`"${v}"`), `contact.go 缺 ${k} ${v}`)
  const bar = src('../src/layouts/ConsoleTopbar.vue')
  for (const w of ['帮助<IconDown', 'value="docs">文档', 'value="billing">计费细则', 'value="status">服务状态', "'联系平台（需登录）' : '联系平台'"]) {
    assert.ok(bar.includes(w), w)
  }
  // 提示文字后面直接给按钮
  const rc = src('../src/views/user/Wallet/RechargeModal.vue')
  assert.ok(!rc.includes('请联系平台客服') && (rc.match(/openContact\(\{ topic: 'recharge'/g) ?? []).length >= 2)
  assert.ok(src('../src/views/user/ApiKeys.vue').includes("openContact({ topic: 'complaint'"))
  assert.ok(src('../src/views/public/ForgotPassword.vue').includes('请联系平台客服：'))
})

test('首次充值到账后提示绑定邮箱，每个账号只弹一次；钱包页常驻提示', () => {
  const mem = new Map<string, string>()
  const st = { getItem: (k: string) => mem.get(k) ?? null, setItem: (k: string, v: string) => void mem.set(k, v) }
  assert.equal(lacksEmail({ email: null }), true)
  assert.equal(lacksEmail({ email: 'a@b.cn' }), false)
  assert.equal(shouldPromptBindEmail({ id: 'u1', email: 'a@b.cn' }, st), false)
  assert.equal(shouldPromptBindEmail({ id: 'u1', email: '' }, st), true)
  markBindEmailPrompted('u1', st)
  assert.equal(shouldPromptBindEmail({ id: 'u1', email: '' }, st), false)
  assert.equal(shouldPromptBindEmail({ id: 'u2', email: null }, st), true)
  assert.ok(src('../src/views/user/Wallet/RechargeModal.vue').includes('promptBindEmail()'))
  assert.ok(src('../src/views/user/Wallet.vue').includes('lacksEmail(session.account)'))
})

test('统一叫法与单独路由计数；路由配置入口在接入设置里，交易售后常驻', async () => {
  const { hasOwnRoute } = await import('../src/utils/routePrefs.ts')
  assert.equal(hasOwnRoute({ route_summary: { source_from: 'none', custom_models: 0 } }), false)
  assert.equal(hasOwnRoute({ route_summary: { source_from: 'account', custom_models: 0 } }), false)
  assert.equal(hasOwnRoute({ route_summary: { source_from: 'key', custom_models: 0 } }), true)
  assert.equal(hasOwnRoute({ route_summary: { source_from: 'none', custom_models: 2 } }), true)
  assert.equal(hasOwnRoute({ route_summary: { source_from: 'none', custom_models: 0, key_prefs: true } }), true)
  assert.equal(hasOwnRoute({ route_source: 'official_only' }), true)
  assert.ok(src('../src/views/user/ApiKeys.vue').includes('>此 Key 的路由</a-button>'))
  assert.ok(src('../src/views/user/ApiKeys/KeyRoutesDrawer.vue').includes('`此 Key 的路由 · '))
  assert.ok(src('../src/views/user/Routing.vue').includes('个 Key 设了单独路由'))
  const menu = src('../src/layouts/menus.ts')
  const tools = menu.slice(menu.indexOf("group: '接入设置'"), menu.indexOf("export const SELLER_MENU"))
  assert.ok(menu.indexOf('/buy/disputes') > menu.indexOf('/buy/usage') && menu.indexOf('/buy/disputes') < menu.indexOf("group: '接入设置'"))
  assert.ok(tools.includes("'/buy/routing', title: '路由配置'") && tools.indexOf('/buy/routing') > tools.indexOf('/buy/projects'))
  for (const f of ['errors.go', 'prefs.go']) assert.ok(!/"[^"\n]*路由偏好[^"\n]*"/.test(src('../../server/internal/gateway/' + f)), f)
})

test('名称统一——「账号」「接入」「指定此挂牌」，快速开始页底只留「挂牌」一个名词解释', () => {
  for (const f of ['../src/views/public/Register.vue', '../src/views/public/Login.vue', '../src/views/public/Login/QuickRegisterModal.vue']) {
    assert.ok(!src(f).includes('账号与实名'), f)
  }
  assert.ok(src('../src/views/public/Pricing.vue').includes('>接入</a-button>'))
  assert.ok(src('../src/views/public/TrustReport.vue').includes('>接入</a-button>'))
  const q = src('../src/views/public/ModelDetail/QuotesTable.vue')
  // 操作列按钮改叫「选用」
  assert.ok(q.includes('>选用<') && !q.includes('>购买<') && !q.includes('              购买\n'))
  const start = src('../src/views/user/Start.vue')
  const foot = start.slice(start.indexOf('class="qs__foot"'))
  assert.deepEqual([...foot.matchAll(/<Term k="([^"]+)"/g)].map((m) => m[1]), ['挂牌'])
})

test('新建 Key 默认只显示名称，高级设置收起时一行摘要', async () => {
  const { keyFormSummary } = await import('../src/utils/keyFormSummary.ts')
  const base = { quotaMode: 'unlimited', quotaYuan: '', period: 'none', periodYuan: '', modelMode: 'all', models: [], expiryMode: 'never', expiryDate: '', officialOnly: false, ipMode: 'any', ipCount: 0, concMode: 'none', thresholds: [80, 100], remark: '' } as const
  assert.equal(keyFormSummary({ ...base, models: [], thresholds: [80, 100] }), '不限额度 · 全部模型 · 永不过期')
  assert.equal(
    keyFormSummary({ ...base, models: ['a', 'b'], modelMode: 'some', quotaMode: 'custom', quotaYuan: '1000', expiryMode: '30', period: 'day', periodYuan: '50', officialOnly: true, ipMode: 'some', ipCount: 2, thresholds: [] }),
    '总额度 ¥1000 · 2 个模型 · 30 天后过期 · 每天 ¥50 · 只用官方直连 · IP 白名单 2 条 · 不预警',
  )
  const m = src('../src/views/user/ApiKeys/KeyFormModal.vue')
  assert.ok(m.includes('高级设置') && m.includes('v-show="advOpen"') && m.includes('advOpen.value = !!k'))
})

test('平台对公收款账户公开在计费细则与对公转账说明里', () => {
  assert.ok(src('../src/api/auth.ts').includes('offline_payee?:'))
  assert.ok(src('../src/views/public/HelpBilling.vue').includes('平台对公收款账户：户名'))
  assert.ok(src('../src/views/user/Wallet/RechargeModal.vue').includes('!isEnterprise && limits?.offline_payee'))
  assert.ok(src('../../server/internal/account/legal.go').includes('json:"offline_payee"'))
})

test('钱包页签改「账单与发票」并嵌入开票信息表单；旧地址 /account?tab=invoice 落到这里', () => {
  assert.ok(src('../src/views/user/Wallet.vue').includes('title="账单与发票"'))
  const bt = src('../src/views/user/Wallet/BillsTab.vue')
  assert.ok(bt.includes('<InvoiceTab v-if="invoiceOpen" @saved="load" />') && !bt.includes("router.push('/account?tab=invoice')"))
  const routes = src('../src/router/routes.ts')
  assert.ok(routes.includes("if (to.query.tab === 'invoice') return moveTo('/wallet', to.query, ['tab'], { tab: 'bills', section: 'invoice' })"))
  const acc = src('../src/views/user/Account.vue')
  assert.ok(acc.includes("if (t === 'invoice') void router.replace({ path: '/wallet', query: { tab: 'bills', section: 'invoice' } })"))
})
