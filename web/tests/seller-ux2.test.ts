import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { switchToLabel, topbarMoney } from '../src/stores/workbench.ts'
import { GLOSSARY, glossaryText, SELLER_TERMS } from '../src/utils/glossary.ts'
import { PAUSE_REASON } from '../src/utils/status.ts'
import { acceptState } from '../src/views/user/MyListings/accept-state.ts'
import { SELL_ENTRIES } from '../src/views/user/SellEntry/entries.ts'
import { changesLeftText, PRICING_MODE_TEXT, pricingMode } from '../src/views/user/PlatformDetail/platform-utils.ts'

const srcRoot = join(dirname(fileURLToPath(import.meta.url)), '..', 'src')
const src = (p: string) => readFileSync(join(srcRoot, p), 'utf8')

test('卖家中心顶栏显示可用收入，读不到收入时标「买入余额」；买家端照旧余额 + 充值', () => {
  assert.deepEqual(topbarMoney('seller', { payable_micros: 1_230_000 }), {
    kind: 'income',
    label: '可用收入',
    action: '收入与结算',
    to: '/sell/statements',
    micros: 1_230_000,
  })
  assert.deepEqual(topbarMoney('seller', null), { kind: 'balance', label: '买入余额', action: '充值' })
  assert.deepEqual(topbarMoney('seller', { payable_micros: null }), { kind: 'balance', label: '买入余额', action: '充值' })
  assert.deepEqual(topbarMoney('buyer', { payable_micros: 5 }), { kind: 'balance', label: '余额', action: '充值' })
})

test('切换按钮统一叫「买家端 / 卖家中心」，不再出现「买家中心」', () => {
  assert.equal(switchToLabel('buyer'), '切换至买家端')
  assert.equal(switchToLabel('seller'), '切换至卖家中心')
  const tb = src('layouts/ConsoleTopbar.vue')
  assert.ok(!tb.includes('买家中心'))
  assert.match(tb, /topbarMoney\(/)
})

test('词表补上上游平台、分组、资产，卖家中心表头用悬停术语包起来，资产链到所属上游平台', () => {
  for (const k of ['上游平台', '分组', '资产', '流量档位', '定价方式'] as const) {
    assert.ok(SELLER_TERMS[k].length > 10, k)
    assert.equal(glossaryText(k, 'seller'), SELLER_TERMS[k])
    assert.equal(glossaryText(k), SELLER_TERMS[k]) // 不分受众
  }
  assert.equal(glossaryText('挂牌', 'seller'), GLOSSARY.挂牌) // 已有词不受影响
  const pf = src('views/user/Platforms.vue')
  for (const k of ['上游平台', '分组', '资产', '挂牌']) assert.ok(pf.includes(`<Term k="${k}"`), k)
  const ml = src('views/user/MyListings.vue')
  assert.match(ml, /<Term k="资产">资产名称<\/Term>/)
  assert.match(ml, /\/sell\/platforms\/\$\{platformOf\(record\)!\.id\}/)
})

test('「近 1 小时」改名「流量档位」，悬停解释并链到质量报告', () => {
  const ml = src('views/user/MyListings.vue')
  assert.ok(!ml.includes('title="近 1 小时"'))
  assert.match(ml, /<Term k="流量档位" \/>/)
  assert.match(ml, /path: '\/sell\/quality', query: \{ tab: 'overview', listing_id: l.id \}/)
  assert.match(src('views/user/Quality/OverviewTab.vue'), /流量档位 <a-tooltip/)
})

test('一条挂牌只显示一个「能否接单」主状态，其余进悬停', () => {
  const o = { pauseText: (r: string | null | undefined) => (r ? (PAUSE_REASON as Record<string, string>)[r] ?? r : '') }
  const s = (l: Parameters<typeof acceptState>[0]) => acceptState(l, o)
  assert.deepEqual(
    [s({ status: 'listed' }).label, s({ status: 'listed', quality_tier: 'degraded' }).label, s({ status: 'listed', route_tier: 'fallback' }).reason],
    ['接单中', '流量降低', '备用'],
  )
  assert.equal(s({ status: 'listed', sub_status: 'activating' }).label, '上架生效中')
  const p = s({ status: 'paused', pause_reason: 'unavailable', verify_status: 'suspended' })
  assert.equal(p.label, '暂停')
  assert.equal(p.reason, '连通失败') // 去掉「系统暂停：」前缀
  assert.equal(p.color, 'red')
  // 验真层面的「已暂停」不再和挂牌暂停撞名
  assert.ok(p.details.every((d) => !d.includes('已暂停')))
  assert.equal(s({ status: 'paused', pause_reason: 'seller' }).color, 'gray')
  assert.equal(s({ status: 'paused', pause_reason: 'po_exclusive' }).color, 'gray')
  assert.equal(s({ status: 'verifying' }).label, '验真中')
  assert.equal(s({ status: 'pending_review' }).label, '待人工审核')
  for (const st of ['draft', 'rejected', 'delisted']) assert.equal(s({ status: st }).label, '未上架')
  assert.equal(s({ status: 'draft', sub_status: 'need_more' }).reason, '待补充材料')
  assert.equal(s({ status: 'rejected' }).reason, '已驳回')
  // 变更验真、复验进悬停
  const l = s({ status: 'listed', pending_change: {}, verify_status: 'rechecking' })
  assert.equal(l.label, '接单中')
  assert.ok(l.details.some((d) => d.includes('变更验真中')))
  assert.ok(l.details.some((d) => d.includes('复验中（照常接单）')))
  const ml = src('views/user/MyListings.vue')
  assert.match(ml, /title="接单状态"/)
  assert.ok(!ml.includes('title="最近验真"'))
  assert.ok(!ml.includes('>变更验真中</a-tag>'))
})

test('我的挂牌只拉本页资产下的挂牌，模型选项展开下拉时才读', () => {
  const ml = src('views/user/MyListings.vue')
  assert.match(ml, /asset_ids: assetIds\.join\(','\)/)
  assert.match(ml, /loadListings\(items\.map\(\(a\) => a\.id\)\)/)
  assert.match(ml, /@popup-visible-change="\(v: boolean\) => v && loadModelOptions\(\)"/)
  // 切页签、翻页仍走 load()，但 load 只读本页资产的挂牌
  assert.ok(!/Promise\.all\(\[\s*listAssets/.test(ml))
})

test('两条上架路：二选一卡片写清区别，页头合成「上架 ▾」', () => {
  assert.deepEqual(
    SELL_ENTRIES.map((e) => [e.key, e.path]),
    [
      ['single', '/sell/new'],
      ['platform', '/sell/platforms/import'],
    ],
  )
  assert.ok(SELL_ENTRIES[1].points.some((p) => p.includes('同步成本')))
  assert.ok(SELL_ENTRIES[1].points.some((p) => p.includes('跟随上游成本')))
  for (const f of ['views/user/MyListings.vue', 'views/user/SellerOverview.vue']) {
    const s = src(f)
    assert.match(s, /<EntryDropdown /, f)
    assert.match(s, /<EntryChooser /, f)
  }
  assert.match(src('views/user/SellerOverview/OpenGuide.vue'), /<EntryChooser :actions="false"/)
  const ml = src('views/user/MyListings.vue')
  assert.ok(!ml.includes(`router.push('/sell/platforms/import')`)) // 页头不再单放一个导入按钮
  assert.match(src('views/user/NewAsset.vue'), /建议改用「导入上游平台」/)
})

test('上架定价主按钮改为按平台指导价，指导价与在售最低价直接显示在输入框下方', () => {
  const na = src('views/user/NewAsset.vue')
  assert.match(na, /type="primary" @click="fill\('guide'\)">按平台指导价填入/)
  assert.ok(!/type="primary" @click="fill\('market'\)"/.test(na))
  assert.match(na, /<a-button size="small" @click="fill\('market'\)">按本站当前最低价填入/) // 保留为次按钮
  assert.match(na, /指导价 \{\{ pairText\(hintOf\(r\.model_code\)!\.guide\) \}\} · 在售最低 \{\{ pairText\(hintOf\(r\.model_code\)!\.market_min\) \}\}/)
})

test('每条挂牌只显示一个定价方式，判定与后端一致；剩余改价次数区分系统用掉的', () => {
  const k = (x: Parameters<typeof pricingMode>[0]) => pricingMode(x).key
  assert.equal(k({}), 'manual')
  assert.equal(k({ rule: { mode: 'market', enabled: true } }), 'market')
  assert.equal(k({ rule: { mode: 'guide', enabled: true }, follow: true, syncMode: 'auto' }), 'guide') // 规则优先，跟随只提醒
  assert.match(pricingMode({ rule: { mode: 'guide', enabled: true }, follow: true }).note, /只提醒/)
  assert.equal(k({ follow: true, syncMode: 'auto' }), 'upstream')
  assert.equal(k({ follow: true, syncMode: null }), 'upstream') // 读不到同步方式按自动
  const n = pricingMode({ follow: true, syncMode: 'notify' })
  assert.equal(n.key, 'manual')
  assert.match(n.note, /仅提醒/)
  assert.equal(pricingMode({ rule: { mode: 'market', enabled: false } }).note, '自动调价规则已暂停')
  assert.equal(pricingMode({ follow: true, syncMode: 'auto' }).by, '由系统按上游倍率自动维护')
  assert.equal(pricingMode({}).by, '')
  assert.deepEqual(Object.values(PRICING_MODE_TEXT), ['手动', '跟随上游成本', '跟随本站最低价', '跟随指导价'])
  assert.equal(changesLeftText(2), '今日剩余 2 次')
  assert.equal(changesLeftText(1, 2), '今日剩余 1 次（系统自动改价已用 2 次）')
  assert.equal(changesLeftText(3, 0), '今日剩余 3 次')
  const ad = src('views/user/AssetDetail.vue')
  assert.match(ad, /<PricingModeModal/)
  assert.match(ad, />定价方式<\/a-button>/)
  assert.ok(!ad.includes('>自动调价</a-button>'))
  assert.match(src('views/user/AssetDetail/PricingModeModal.vue'), /setFollowUpstream/)
})

test('收款账户只在卖家资料管理，收入与结算改成跳转', () => {
  const s = src('views/user/Statements.vue')
  assert.ok(!s.includes('PayoutAccountsDrawer'))
  assert.match(s, /'\/sell\/profile\?tab=payout'/)
})

test('菜单改「争议与申诉」，人工复核申请在卖家中心有自己的地址', () => {
  assert.match(src('layouts/menus.ts'), /title: '争议与申诉'/)
  const r = src('router/routes.ts')
  assert.match(r, /path: '\/sell\/auto-reviews'/)
  assert.match(r, /path: '\/sell\/disputes'/) // 旧地址照常
  assert.match(src('views/user/SellAutoReviews.vue'), /AutoReviewTab/)
})
