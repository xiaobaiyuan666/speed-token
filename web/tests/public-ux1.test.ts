// 公开站。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { GLOSSARY, glossaryText, SELLER_GLOSSARY } from '../src/utils/glossary.ts'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const src = (p: string) => readFileSync(join(root, 'src', p), 'utf8')

test('词表按受众分两版，买家版不写「上游费用由你承担」，卖家中心传卖家版', () => {
  for (const k of ['验真', '抽检'] as const) {
    assert.ok(!GLOSSARY[k].includes('由你承担'), `买家版 ${k} 不对买家说承担费用`)
    assert.ok(GLOSSARY[k].includes('不向买家收费'), `买家版 ${k} 与计费细则一致`)
    assert.ok(SELLER_GLOSSARY[k]?.includes('上游费用由你承担'), `卖家版 ${k} 保留费用说明`)
    assert.equal(glossaryText(k), GLOSSARY[k])
    assert.equal(glossaryText(k, 'seller'), SELLER_GLOSSARY[k])
  }
  // 卖家版没列的词沿用买家版
  assert.equal(glossaryText('挂牌', 'seller'), GLOSSARY.挂牌)
  // 卖家中心页面传卖家版；公开页（模型列表）不传
  for (const p of ['views/user/NewAsset.vue', 'views/user/AssetDetail.vue', 'views/user/SellerOverview/SellFeed.vue']) {
    assert.ok(!/<Term k="(验真|抽检)"(?! audience="seller")/.test(src(p)), `${p} 的验真/抽检用卖家版`)
  }
  assert.ok(!src('views/public/Hall.vue').includes('audience="seller"'))
  assert.ok(!src('views/public/HelpBilling.vue').includes('费用由平台承担'))
})

test('计费细则页首先讲「如何付费」（5 行以内），原四节收进默认收起的「计费核对细则」', () => {
  const s = src('views/public/HelpBilling.vue')
  const pay = s.indexOf('如何付费')
  const fold = s.indexOf('>计费核对细则<')
  const first = s.indexOf('一、计费情形')
  assert.ok(pay > 0 && fold > pay && first > fold, '顺序：如何付费 → 计费核对细则 → 原四节')
  const box = s.slice(pay, s.indexOf('</ul>', pay))
  assert.ok((box.match(/<li/g) ?? []).length <= 6, '如何付费不超过 5 行（另 1 行是登录/游客二选一的入口）')
  for (const w of ['微信支付', '支付宝', '对公转账', '申请退回']) assert.ok(box.includes(w), `如何付费写明 ${w}`)
  assert.ok(/<template v-if="rulesOpen">[\s\S]*四、金额与余额[\s\S]*<\/template>/.test(s), '原四节在折叠内')
  assert.ok(s.includes("route.query.rules === '1'") && s.includes('route.hash'), '带锚点或 ?rules=1 进来时展开')
})

test('登录/注册页手机宽度下顶栏导航不换行、横向滚动', () => {
  const s = src('layouts/AuthLayout.vue')
  const m = s.slice(s.indexOf('@media (max-width: 767px)'))
  assert.ok(m.length > 30, '有手机断点')
  assert.ok(/\.st-auth__nav\s*\{[^}]*overflow-x:\s*auto[^}]*white-space:\s*nowrap/.test(m))
  assert.ok(/\.st-auth__nav a\s*\{[^}]*flex:\s*none/.test(m), '导航项不被压缩')
  // 模型与市场共用目录，进入后切换快速接入与比较报价
  for (const w of ['模型市场', '实时价格', '文档', '计费细则']) assert.ok(s.includes(`>${w}</`), w)
})
