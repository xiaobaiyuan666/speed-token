import { test } from 'node:test'
import assert from 'node:assert/strict'
import { checkAllowEntry, groupWarning, parseAllowlistText, routeShares, shareText } from '../src/utils/keyRoutes.ts'

test('白名单：IPv4 / IPv6 / CIDR 合法', () => {
  for (const s of ['203.0.113.7', '10.0.0.0/8', '10.1.2.3/8', '2001:db8::/32', '::1', '::ffff:1.2.3.4', 'fe80::1', '1.2.3.4/32', '2001:db8::1/128']) {
    assert.equal(checkAllowEntry(s), '', s)
  }
})

test('白名单：不合法与 /0', () => {
  assert.match(checkAllowEntry('0.0.0.0/0'), /不限/)
  assert.match(checkAllowEntry('::/0'), /不限/)
  assert.match(checkAllowEntry('1.2.3.256'), /不是/)
  assert.match(checkAllowEntry('1.2.3'), /不是/)
  assert.match(checkAllowEntry('01.2.3.4'), /不是/)
  assert.match(checkAllowEntry('1.2.3.4/33'), /超出/)
  assert.match(checkAllowEntry('2001:db8::/129'), /超出/)
  assert.match(checkAllowEntry('1::2::3'), /不是/)
  assert.match(checkAllowEntry('example.com'), /不是/)
  assert.match(checkAllowEntry('1.2.3.4/8/1'), /格式/)
})

test('白名单文本：多种分隔、去重、超 50 条', () => {
  const r = parseAllowlistText('1.1.1.1\n1.1.1.1, 2.2.2.0/24；bad\n\n')
  assert.deepEqual(r.items, ['1.1.1.1', '2.2.2.0/24'])
  assert.equal(r.errors.length, 1)
  const many = Array.from({ length: 51 }, (_, i) => `10.0.${i}.1`).join('\n')
  assert.match(parseAllowlistText(many).errors.at(-1) ?? '', /最多 50 条/)
})

test('预计分流：第一级按权重，后面的是备用，不可用的不参与', () => {
  const s = routeShares([
    { priority: 1, weight: 70, usable: true },
    { priority: 1, weight: 30, usable: true },
    { priority: 2, weight: 100, usable: true },
    { priority: 1, weight: 100, usable: false },
  ])
  assert.deepEqual(s.map((x) => x.role), ['primary', 'primary', 'backup', 'unusable'])
  assert.equal(shareText(s[0].share), '70%')
  assert.equal(shareText(s[1].share), '30%')
  assert.equal(s[2].level, 2)
  assert.equal(s[3].share, 0)
})

test('预计分流：第一级全部不可用时第二级顶上', () => {
  const s = routeShares([
    { priority: 1, weight: 50, usable: false },
    { priority: 3, weight: 10, usable: true },
    { priority: 5, weight: 10, usable: true },
  ])
  assert.deepEqual(s.map((x) => [x.role, x.level]), [['unusable', 0], ['primary', 1], ['backup', 2]])
  assert.equal(shareText(s[1].share), '100%')
})

test('百分比不显示成 0% 或 100%（实际不是）', () => {
  assert.equal(shareText(1 / 1000), '1%')
  assert.equal(shareText(999 / 1000), '99%')
})

test('整组不可用提示', () => {
  assert.equal(groupWarning(1, 'none'), '')
  assert.match(groupWarning(0, 'smart'), /智能路由/)
  assert.match(groupWarning(0, 'none'), /503/)
})
