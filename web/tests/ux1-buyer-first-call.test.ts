import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { officialBlock, tryBlockedReason } from '../src/views/user/Start/helpers.ts'
import { NO_OFFICIAL_TEXT, officialListingCount, officialSwitchDisabled } from '../src/utils/official.ts'

const src = (f: string) => readFileSync(new URL(f, import.meta.url), 'utf8')

test('只用官方直连而所选模型没有官方直连挂牌：列为不能试调的原因，并区分 Key 级 / 账户级', () => {
  const base = { engineReady: true, hasSecret: true, cash: 1, gift: 0, selfOperated: false }
  assert.equal(tryBlockedReason({ ...base, officialOnly: 'key', modelOfficialCount: 0 }), '当前 Key 仅使用官方直连挂牌，所选模型暂无官方直连挂牌')
  assert.match(tryBlockedReason({ ...base, officialOnly: 'account', modelOfficialCount: 0 })!, /账户已开启/)
  assert.equal(tryBlockedReason({ ...base, officialOnly: 'key', modelOfficialCount: 2 }), null)
  // 不知道所选模型有几个官方直连挂牌时不据此挡
  assert.equal(tryBlockedReason({ ...base, officialOnly: 'key' }), null)
  assert.equal(officialBlock({ officialOnly: null, modelOfficialCount: 0 }), null)
  assert.equal(officialBlock({ officialOnly: 'key', modelOfficialCount: 0 }), 'key')
  const page = src('../src/views/user/Start.vue')
  assert.ok(page.includes('改为不限来源') && page.includes('/buy/routing?adv=1'))
})

test('全站有没有官方直连挂牌按行情表 official_count 判断；没有时开关置灰（已开着的仍可关）', () => {
  assert.equal(officialListingCount(null), null)
  assert.equal(officialListingCount({ summary: { official_count: 0 }, items: [] } as any), 0)
  assert.equal(officialListingCount({ items: [{ official_count: 1 }, { official_count: 2 }] } as any), 3)
  assert.equal(officialSwitchDisabled(false, true), true)
  assert.equal(officialSwitchDisabled(true, true), false)
  assert.equal(officialSwitchDisabled(false, false), false)
  assert.equal(NO_OFFICIAL_TEXT, '当前暂无官方直连挂牌')
  for (const f of ['../src/views/public/Hall/PrivacyBar.vue', '../src/views/user/Start.vue', '../src/views/user/ApiKeys/KeyFormModal.vue', '../src/views/user/Routing.vue']) {
    assert.ok(src(f).includes('NO_OFFICIAL_TEXT'), `${f} 没有在无官方直连挂牌时注明`)
  }
})

test('注册页：协议勾选上下排列，「只用官方直连」移出注册，「我已知悉」可展开全文', () => {
  const reg = src('../src/views/public/Register.vue')
  assert.ok(reg.includes(':content-flex="false"'))
  const extras = src('../src/views/public/Login/RegisterExtras.vue')
  assert.ok(!extras.includes('v-model="officialOnly"') && extras.includes('展开全文'))
})

test('API Key 页支持 ?edit=<Key ID> 直接打开编辑框（推理接口 Key 级报错的 help 指到这里）', () => {
  assert.ok(src('../src/views/user/ApiKeys.vue').includes('route.query.edit'))
})

test('买家侧栏「常用」有快速开始；面包屑第一级与侧栏分组名一致', () => {
  const menus = src('../src/layouts/menus.ts')
  const common = menus.slice(menus.indexOf("group: '常用'"), menus.indexOf("group: '工具'"))
  assert.ok(common.includes("path: '/start', title: '快速开始'"))
  const routes = src('../src/router/routes.ts')
  assert.ok(!routes.includes('我的买入'))
  assert.ok(routes.includes("breadcrumb: ['常用', 'API Key']") && routes.includes("breadcrumb: ['工具', '路由配置']"))
})

test('快速开始页叫「市场」；隐私提示条改为浅灰信息条', () => {
  assert.ok(!src('../src/views/user/Start.vue').includes('模型市场'))
  const bar = src('../src/views/public/Hall/PrivacyBar.vue')
  assert.ok(bar.includes('type="normal"') && !bar.includes('type="warning"'))
})

test('隐私条折叠时无官方直连说明不挤进操作区同一行（手机 375px 正文不被压到 0 宽）', () => {
  const bar = src('../src/views/public/Hall/PrivacyBar.vue')
  assert.ok(!bar.includes("{{ fold ? '只用官方直连' : '设置' }}（{{ NO_OFFICIAL_TEXT }}）"))
  assert.match(bar, /v-if="noOfficial"[^>]*:title="NO_OFFICIAL_TEXT">只用官方直连<\/span>/)
  assert.match(bar, /v-if="expanded && noOfficial"/)
  // 折叠时操作另起一行（不放进 #action），正文按两行截断而不是 nowrap
  assert.ok(bar.includes('v-if="!fold" #action') && bar.includes('class="pb__acts"'))
  assert.ok(!/pb__text--clamp \{[^}]*nowrap/.test(bar))
})
