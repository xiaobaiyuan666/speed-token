// 买家侧「卖家 · 分组」与报价表按卖家折叠。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  EXCLUDE_SELLER_HELP,
  GROUP_NOTE_LABEL,
  buyerPauseText,
  foldBySeller,
  foldToggleText,
  quoteSupplyText,
  sellerGroupLabel,
  sellerName,
  toggleFold,
} from '../src/utils/seller-group.ts'
import { buildListingCol } from '../src/utils/compare.ts'

test('报价按分组键统计卖家，缺少分组键不猜测家数', () => {
  const rows = [{ short_code: 'demo01', seller_fold_key: 'a' }, { short_code: 'demo02', seller_fold_key: 'a' }]
  assert.equal(quoteSupplyText(rows), '1 家 · 2 份报价')
  assert.equal(quoteSupplyText([...rows, { short_code: 'demo03', seller_fold_key: 'b' }]), '2 家 · 3 份报价')
  assert.equal(quoteSupplyText([...rows, { short_code: 'demo04' }]), '3 份报价')
  assert.equal(quoteSupplyText([]), '0 份报价')
})

test('卖家名回落顺序与「卖家 · 分组」', () => {
  assert.equal(sellerName({ asset_name: 'a', seller_display_name: 'd', seller_name: 's' }), 's')
  assert.equal(sellerName({ asset_name: 'a', seller_display_name: 'd' }), 'd') // 旧缓存没有 seller_name
  assert.equal(sellerName({ asset_name: 'a' }), 'a')
  assert.equal(sellerGroupLabel({ asset_name: 'a', seller_name: 'DemoCloud', group_name: 'claude-Max【满血】' }), 'DemoCloud · claude-Max【满血】')
  assert.equal(sellerGroupLabel({ asset_name: 'a', seller_name: 'x', group_name: null }), 'x')
  assert.equal(sellerGroupLabel({ asset_name: 'a', seller_name: 'x', group_name: '  ' }), 'x')
})

test('买家侧标签与暂停文案', () => {
  assert.equal(GROUP_NOTE_LABEL, '分组说明（卖家自述）')
  assert.equal(EXCLUDE_SELLER_HELP, '排除该卖家的全部挂牌（含其全部分组）')
  assert.equal(buyerPauseText('paused', 'upstream_cost'), '卖家调价中，暂停服务')
  assert.equal(buyerPauseText('paused', 'seller'), '已暂停')
  assert.equal(buyerPauseText('listed', null), '')
})

type R = { short_code: string; seller_fold_key?: string }
const rows: R[] = [
  { short_code: 'a1', seller_fold_key: 'A' },
  { short_code: 'b1', seller_fold_key: 'B' },
  { short_code: 'a2', seller_fold_key: 'A' },
  { short_code: 'c1' }, // 旧缓存没有折叠键：各自成组
  { short_code: 'a3', seller_fold_key: 'A' },
  { short_code: 'c2' },
]

test('同一卖家相邻、默认只显示第一行', () => {
  const out = foldBySeller(rows, new Set())
  assert.deepEqual(out.map((x) => x.row.short_code), ['a1', 'b1', 'c1', 'c2'])
  const a = out[0].meta
  assert.equal(a.head, true)
  assert.equal(a.size, 3)
  assert.equal(a.expanded, false)
  assert.equal(foldToggleText(a), '展开同一卖家的其他挂牌（2）')
  assert.equal(foldToggleText(out[1].meta), '') // 单行组没有按钮
  assert.equal(foldToggleText(out[2].meta), '')
})

test('展开后同一卖家的行排在一起，第一行之后标为子行', () => {
  const exp = toggleFold(new Set(), 'A')
  const out = foldBySeller(rows, exp)
  assert.deepEqual(out.map((x) => x.row.short_code), ['a1', 'a2', 'a3', 'b1', 'c1', 'c2'])
  assert.deepEqual(out.map((x) => x.meta.child), [false, true, true, false, false, false])
  assert.equal(foldToggleText(out[0].meta), '收起同一卖家的其他挂牌')
  assert.equal(foldToggleText(out[1].meta), '')
  assert.equal(toggleFold(exp, 'A').has('A'), false)
})

test('收起时仍显示选中的挂牌', () => {
  const out = foldBySeller(rows, new Set(), 'a3')
  assert.deepEqual(out.map((x) => x.row.short_code), ['a1', 'a3', 'b1', 'c1', 'c2'])
  assert.equal(out[1].meta.child, true)
})

test('模型对比的挂牌列显示「卖家 · 分组」', () => {
  const q = {
    short_code: 'ab12cd', model_param: 'm@ab12cd', asset_name: 'asset', seller_display_name: 'd', seller_name: 'DemoCloud', group_name: 'max',
    source_tag: 'relay' as const, price_in_micros_per_m: 1, price_out_micros_per_m: 2, price_cache_read_micros_per_m: null, cache_supported: false,
    composite_micros_per_m: 3, is_lowest: false, success_rate_24h_ppm: null, ttft_p50_24h_ms: null, sample_n_24h: 0,
  }
  assert.equal(buildListingCol(null, q, 'm@ab12cd').sub, 'DemoCloud · max · ab12cd')
  assert.equal(buildListingCol(null, { ...q, seller_name: undefined, group_name: null }, 'm@ab12cd').sub, 'd · ab12cd')
})

test('买家页面接入同一口径', () => {
  const src = (p: string) => readFileSync(new URL(`../src/${p}`, import.meta.url), 'utf8')
  const qt = src('views/public/ModelDetail/QuotesTable.vue')
  assert.match(qt, /foldBySeller\(rows\.value, expanded\.value, props\.selected\)/)
  assert.match(qt, /sellerGroupLabel\(record as QuoteRow\)/)
  assert.match(src('views/public/ModelDetail/QuickBuyPanel.vue'), /sellerGroupLabel\(q\)/)
  assert.match(src('views/user/Playground.vue'), /sellerGroupLabel\(q\)/)
  const tr = src('views/public/TrustReport.vue')
  assert.match(tr, /GROUP_NOTE_LABEL/)
  assert.match(tr, /buyerPauseText\(rep\.status, rep\.pause_reason\)/)
  assert.match(src('views/user/Routing/RoutePrefsForm.vue'), /EXCLUDE_SELLER_HELP/)
})
