// 上游平台与分组接入卖家端纯函数：十进制解析、建议售价（与后端 upcost 同口径）、净利润率、粘贴多行、
// 按建议价改价的三种情况、改价结果文案、页签与分栏、审计动作名。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  checkFx,
  checkKeyRow,
  checkMarkup,
  checkMult,
  checkUsd,
  emptyKeyRow,
  hoursLeftText,
  mapOptions,
  marginPpm,
  marginText,
  markupPctToPpm,
  netIncome,
  parseDecimal,
  parsePastedRows,
  ppmDecimal,
  rowMargin,
  suggestPrices,
  targetPrice,
  usdNanoText,
  usdNanoToInput,
} from '../src/views/user/PlatformImport/import-utils.ts'
import {
  allLE,
  applyResultText,
  applySummary,
  listingCase,
  pendingCase,
  pendingCaseText,
  samePrice,
} from '../src/views/user/PlatformDetail/platform-utils.ts'
import { parseTabQuery, tabQuery } from '../src/views/user/AssetDetail/tabs.ts'
import { sectionOf, sellerMenuOf } from '../src/layouts/sections.ts'
import { actionLabel } from '../src/utils/audit-action.ts'
import type { ApplyResult, Price4 } from '../src/api/console/sell-platforms.ts'

const P = (i: number, o: number, cr: number, cw: number): Price4 => ({
  price_in_micros_per_m: i,
  price_out_micros_per_m: o,
  price_cache_read_micros_per_m: cr,
  price_cache_write_micros_per_m: cw,
})

test('parseDecimal 精确换算，非法输入返回 null', () => {
  assert.equal(parseDecimal('1.25', 1_000_000), 1_250_000n)
  assert.equal(parseDecimal('0.15', 1_000_000), 150_000n)
  assert.equal(parseDecimal('100', 1_000_000), 100_000_000n)
  assert.equal(parseDecimal('1.0000001', 1_000_000), null) // 超出 scale 能表示的小数位
  for (const bad of ['', '-1', '1e3', 'abc', '1.', '.5', ' ']) assert.equal(parseDecimal(bad, 1_000_000), null, bad)
})

test('充值汇率、加价比例、倍率、余额提醒线校验', () => {
  assert.equal(checkFx('1'), '')
  assert.equal(checkFx('7.123456'), '')
  assert.match(checkFx(''), /请填写/)
  assert.match(checkFx('0'), /大于 0/)
  assert.match(checkFx('100.000001'), /6 位小数|不能超过/)
  assert.match(checkFx('101'), /不能超过 100/)
  assert.match(checkFx('1.1234567'), /6 位小数/)
  assert.equal(checkMarkup('0'), '')
  assert.equal(checkMarkup('10.1234'), '')
  assert.match(checkMarkup(''), /请填写/) // 必填，无默认值
  assert.match(checkMarkup('10.12345'), /4 位小数/)
  assert.match(checkMarkup('1000.0001'), /1000%/)
  assert.equal(checkMult('', true), '')
  assert.match(checkMult(''), /请填写/)
  assert.match(checkMult('0'), /大于 0/)
  assert.match(checkMult('100.5'), /不超过 100/)
  assert.equal(checkUsd(''), '')
  assert.equal(checkUsd('50.5'), '')
  assert.match(checkUsd('5.123'), /2 位小数/)
  assert.equal(markupPctToPpm('10'), 100_000n)
  assert.equal(markupPctToPpm('10.1234'), 101_234n)
})

test('建议售价：三个算例（加价 10%、费率 0.6%、汇率 1.0）', () => {
  const m = 100_000
  const f = 6_000
  // Kiro 0.7：基准 15/75 → 成本 10.5/52.5
  assert.equal(targetPrice(10_500_000, m, f), 11_619_800n)
  assert.equal(targetPrice(52_500_000, m, f), 58_098_600n)
  // Max 1.3：成本 19.5/97.5
  assert.equal(targetPrice(19_500_000, m, f), 21_579_500n)
  assert.equal(targetPrice(97_500_000, m, f), 107_897_400n)
  // ChatGPT-Pro 0.15、基准 2/8：成本 0.3/1.2
  assert.equal(targetPrice(300_000, m, f), 332_000n)
  assert.equal(targetPrice(1_200_000, m, f), 1_328_000n)
  // 结果落在 100 微元步长上、费率 ≥ 100% 无意义
  assert.equal(targetPrice(1, 0, 0), 100n)
  assert.equal(targetPrice(1_000_000, 0, 1_000_000), null)
  assert.equal(targetPrice(-1, 0, 0), null)
})

test('建议售价：超过 int64 的乘积用 BigInt 不丢精度', () => {
  const big = 9_000_000_000_000_000_000n // > 2^63
  const t = targetPrice(big, 1_000_000, 0)! // 加价 100%
  assert.equal(t, big * 2n)
})

test('suggestPrices：四项各自算、限价截断、缓存未知', () => {
  const s = suggestPrices({ in: 19_500_000, out: 97_500_000, cache_read: 1_950_000, cache_write: 24_375_000 }, 100_000, 6_000, 0, 100_000_000)!
  assert.equal(s.prices.price_in_micros_per_m, 21_579_500)
  assert.equal(s.prices.price_out_micros_per_m, 100_000_000)
  assert.deepEqual(s.capped, ['out'])
  assert.equal(s.cacheKnown, true)
  assert.equal(s.prices.price_cache_read_micros_per_m, Number(targetPrice(1_950_000, 100_000, 6_000)))
  const u = suggestPrices({ in: 300_000, out: 1_200_000, cache_read: null, cache_write: 50 }, 100_000, 6_000)!
  assert.equal(u.cacheKnown, false)
  assert.equal(u.prices.price_cache_read_micros_per_m, 0)
  assert.equal(suggestPrices({ in: null, out: 1, cache_read: null, cache_write: null }, 0, 0), null)
})

test('净收入与净利润率（扣服务费，向下取整）', () => {
  assert.equal(netIncome(1_000_000, 6_000), 994_000n)
  assert.equal(netIncome(999, 6_000), 993n) // floor
  // 价格 11.6198、成本 10.5、费率 0.6% → 净收入 11.5500788 → 约 10%
  assert.equal(marginPpm(11_619_800, 10_500_000, 6_000), 100_007)
  assert.equal(marginPpm(1_000_000, 0, 0), null)
  assert.equal(marginPpm(1_000_000, null, 0), null)
  // 亏损时向负无穷取整
  assert.equal(marginPpm(900_000, 1_000_000, 0), -100_000)
  assert.equal(marginPpm(999_999, 3_000_000, 0), -666_667)
  assert.equal(rowMargin(11_619_800, 50_000_000, { in: 10_500_000, out: 52_500_000, cache_read: null, cache_write: null }, 6_000), marginPpm(50_000_000, 52_500_000, 6_000))
  assert.equal(rowMargin(null, 1, { in: 1, out: 1, cache_read: null, cache_write: null }, 0), null)
})

test('展示：倍率、净利润率、美元余额、可用时长', () => {
  assert.equal(ppmDecimal(1_200_000), '1.2')
  assert.equal(ppmDecimal(150_000), '0.15')
  assert.equal(ppmDecimal(1_000_000), '1')
  assert.equal(ppmDecimal(null), '—')
  assert.equal(marginText(85_000), '8.5%')
  assert.equal(marginText(-12_345), '-1.2%')
  assert.equal(marginText(null), '—')
  assert.equal(usdNanoText(12_500_000_000), '$12.50')
  assert.equal(usdNanoText(1_234_567_890_000), '$1,234.56')
  assert.equal(usdNanoText(null), '—')
  assert.equal(usdNanoToInput(50_000_000_000), '50')
  assert.equal(usdNanoToInput(50_500_000_000), '50.5')
  assert.equal(usdNanoToInput(null), '')
  assert.equal(hoursLeftText(36.7), '36 小时')
  assert.equal(hoursLeftText(0.3), '不足 1 小时')
  assert.equal(hoursLeftText(100), '约 4 天')
  assert.equal(hoursLeftText(null), '—')
})

test('粘贴多行：Tab、逗号、空白分隔，倍率可省，协议列，最多 30 行', () => {
  const rows = parsePastedRows(
    [
      'claude-Max【满血】\tsk-abcdefghijklmnop\t1.3\t满血号池',
      'ChatGPT-Pro，sk-qrstuvwxyz123456，0.15',
      '',
      'Kiro sk-zzzzzzzzzzzzzzzz openai',
      'sk-onlykey12345678',
      'sk-keyfirst1234567,分组甲',
    ].join('\n'),
  )
  assert.equal(rows.length, 5)
  assert.deepEqual(rows[0], { name: 'claude-Max【满血】', api_key: 'sk-abcdefghijklmnop', protocol: 'anthropic', mult: '1.3', note: '满血号池' })
  assert.deepEqual(rows[1], { name: 'ChatGPT-Pro', api_key: 'sk-qrstuvwxyz123456', protocol: 'openai', mult: '0.15', note: '' })
  assert.equal(rows[2].protocol, 'openai')
  assert.equal(rows[2].name, 'Kiro')
  assert.equal(rows[3].name, '')
  assert.equal(rows[3].api_key, 'sk-onlykey12345678')
  assert.equal(rows[4].name, '分组甲')
  assert.equal(rows[4].api_key, 'sk-keyfirst1234567')
  const many = parsePastedRows(Array.from({ length: 40 }, (_, i) => `g${i}\tsk-${'x'.repeat(10)}${i}`).join('\n'))
  assert.equal(many.length, 30)
})

test('方式 A 行校验：必填、重复、倍率', () => {
  const a = { ...emptyKeyRow(), name: 'g1', api_key: 'sk-1' }
  const b = { ...emptyKeyRow(), name: 'g2', api_key: 'sk-1' }
  assert.equal(checkKeyRow(a, [a]), '')
  assert.equal(checkKeyRow(a, [a, b]), 'Key 重复')
  assert.equal(checkKeyRow({ ...a, name: '' }, [a]), '请填写分组名')
  assert.equal(checkKeyRow({ ...a, api_key: '' }, [a]), '请填写 Key')
  assert.match(checkKeyRow({ ...a, mult: 'x' }, [a]), /数字/)
  assert.match(checkKeyRow({ ...a, name: '一'.repeat(25) }, [a]), /24/)
})

test('按建议价改价的三种情况（DecidePending auto=false）', () => {
  const cur = P(1_000_000, 4_000_000, 100_000, 1_250_000)
  const pend = P(1_200_000, 4_800_000, 120_000, 1_500_000)
  // 没有待生效版本：正常提交
  assert.equal(pendingCase(P(1_100_000, 4_000_000, 100_000, 1_250_000), cur, null), 'normal')
  // 四项都 ≤ 当前价：作为降价提交并撤销待生效涨价
  assert.equal(pendingCase(P(900_000, 4_000_000, 100_000, 1_250_000), cur, pend), 'decrease')
  assert.equal(pendingCase(cur, cur, pend), 'decrease')
  // 任一项高于当前价：保留原涨价（缓存项也算）
  assert.equal(pendingCase(P(900_000, 4_000_000, 100_001, 1_250_000), cur, pend), 'keep')
  assert.equal(pendingCase(P(1_100_000, 4_000_000, 100_000, 1_250_000), cur, pend), 'keep')
  assert.equal(pendingCase(P(1, 1, 1, 1), null, pend), 'keep')
  assert.equal(allLE(cur, cur), true)
  assert.match(pendingCaseText('keep', 72), /撤销原涨价，重新公示 72 小时/)
  assert.match(pendingCaseText('decrease'), /撤销待生效的涨价/)
  assert.match(pendingCaseText('normal', 24), /24 小时/)
  assert.equal(listingCase({ suggest: null, current: cur, pending_increase: null }), null)
  assert.equal(listingCase({ suggest: cur, current: cur, pending_increase: { prices: pend, effective_from: '2026-11-25T00:00:00Z' } }), 'decrease')
  assert.equal(samePrice(cur, { ...cur }), true)
  assert.equal(samePrice(cur, pend), false)
  assert.equal(samePrice(null, cur), false)
})

test('改价结果文案与汇总', () => {
  const base: ApplyResult = { listing_id: 'lst_1', action: 'submitted', kind: 'decrease', version: null, changes_left: 2, reason: null }
  assert.equal(applyResultText(base), '已提交降价')
  assert.match(applyResultText({ ...base, kind: 'increase' }), /^已提交涨价，公示后/)
  assert.equal(applyResultText({ ...base, action: 'kept_pending' }), '保留原待生效涨价，未重新提交')
  assert.equal(applyResultText({ ...base, action: 'skipped', reason: 'no_quota' }), '未提交：今日改价次数已用完')
  assert.equal(applyResultText({ ...base, action: 'skipped', reason: 'po_listing' }), '未提交：平台采购挂牌不参与改价')
  assert.equal(
    applySummary([base, { ...base, action: 'kept_pending' }, { ...base, action: 'skipped' }, base]),
    '已提交 2 个，保留原涨价 1 个，未提交 1 个',
  )
  assert.equal(applySummary([]), '没有需要改价的挂牌')
})

test('资产详情 cost 页签', () => {
  assert.deepEqual(parseTabQuery({ tab: 'cost' }), { tab: 'cost', log: 'reports' })
  assert.deepEqual(tabQuery({ tab: 'cost', log: 'reports' }, { x: '1' }), { x: '1', tab: 'cost' })
})

test('上游平台页面归「我的挂牌」菜单，分栏显示「上游平台」', () => {
  for (const p of ['/sell/platforms', '/sell/platforms/import', '/sell/platforms/spl_1']) {
    assert.equal(sellerMenuOf(p), '/sell/listings', p)
    assert.equal(sectionOf(p)?.tab.title, '上游平台', p)
  }
  assert.equal(sectionOf('/sell/listings')?.tab.title, '我的挂牌')
  assert.equal(sectionOf('/sell/assets/ast_1')?.tab.title, '我的挂牌')
  assert.equal(sellerMenuOf('/sell/platformsx'), '/sell/platformsx')
})

test('审计动作中文名（新动作）', () => {
  assert.equal(actionLabel('supplier_platform.create'), '上游平台 · 新增')
  assert.equal(actionLabel('supplier_platform.change_base'), '上游平台 · 修改地址或代理')
  assert.equal(actionLabel('upstream_cost.reset'), '上游成本 · 恢复同步值')
  assert.equal(actionLabel('upstream_cost.anomaly_ack'), '上游成本 · 确认降幅异常')
  assert.equal(actionLabel('listing.follow_upstream'), '挂牌 · 设置跟随上游成本')
  assert.equal(actionLabel('listing.system_pause'), '挂牌 · 系统暂停')
})

test('mapOptions：导入预览「对应平台模型」下拉', () => {
  const cat = [
    { model_code: 'gpt-4o', display_name: 'GPT-4o', vendor: 'OpenAI', aliases: [], kind: 'chat' },
    { model_code: 'claude-sonnet-4', display_name: 'Claude Sonnet 4', vendor: 'Anthropic', aliases: ['claude-sonnet-4-20250514'], kind: 'chat' },
    { model_code: 'claude-opus-4', display_name: 'Claude Opus 4', vendor: 'Anthropic', kind: 'chat' },
    { model_code: 'text-embedding-3', display_name: 'text-embedding-3', vendor: 'OpenAI', kind: 'embedding' },
  ]
  // Anthropic 分组只列 Claude；名称含目录代码的排前面；标签「名称（代码）」，名称与代码相同只显示代码
  const a = mapOptions(cat, 'anthropic', [], 'mock-claude-sonnet-4')
  assert.deepEqual(a.map((o) => o.value), ['claude-sonnet-4', 'claude-opus-4'])
  assert.equal(a[0].label, 'Claude Sonnet 4（claude-sonnet-4）')
  // OpenAI 分组列全部（含向量）；同一分组被其他上游名占用的代码不列，本行自己占用的照列
  const rows = [
    { upstream_model: 'gpt-4o-2024-08-06', model_code: 'gpt-4o' },
    { upstream_model: 'my-relay-x', model_code: null },
  ]
  const o = mapOptions(cat, 'openai', rows, 'my-relay-x')
  assert.deepEqual(o.map((x) => x.value).sort(), ['claude-opus-4', 'claude-sonnet-4', 'text-embedding-3'])
  assert.equal(o.find((x) => x.value === 'text-embedding-3')?.label, 'text-embedding-3')
  assert.ok(mapOptions(cat, 'openai', rows, 'gpt-4o-2024-08-06').some((x) => x.value === 'gpt-4o'))
  // 别名命中也排前面
  assert.equal(mapOptions(cat, 'anthropic', [], 'relay/claude-sonnet-4-20250514')[0].value, 'claude-sonnet-4')
})
