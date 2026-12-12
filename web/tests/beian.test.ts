// 页脚备案号。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { beianLinks, icpLink, MIIT_BEIAN_URL, MPS_BEIAN_BASE, psbCode, psbLink } from '../src/utils/beian.ts'

test('ICP 备案号链到工信部备案系统，未填不显示', () => {
  assert.deepEqual(icpLink(' 浙ICP备12345678号-1 '), { text: '浙ICP备12345678号-1', href: MIIT_BEIAN_URL })
  assert.equal(icpLink(''), null)
  assert.equal(icpLink(undefined), null)
  assert.equal(icpLink('   '), null)
})

test('公安备案号取数字拼查询链接', () => {
  assert.equal(psbCode('浙公网安备33010602011771号'), '33010602011771')
  assert.equal(psbCode('京公网安备 1101 0802 0000 01号'), '11010802000001')
  assert.equal(psbCode('公网安备'), '')
  assert.deepEqual(psbLink('浙公网安备33010602011771号'), {
    text: '浙公网安备33010602011771号',
    href: 'https://beian.mps.gov.cn/#/query/webSearch?code=33010602011771',
  })
  assert.deepEqual(psbLink('待定'), { text: '待定', href: MPS_BEIAN_BASE })
  assert.equal(psbLink(''), null)
})

test('页脚链接按 ICP、公安顺序，未填的不出现', () => {
  assert.deepEqual(beianLinks('', ''), [])
  assert.deepEqual(beianLinks('浙ICP备1号', '').map((x) => x.text), ['浙ICP备1号'])
  assert.deepEqual(beianLinks('', '浙公网安备2号').map((x) => x.text), ['浙公网安备2号'])
  assert.deepEqual(beianLinks('浙ICP备1号', '浙公网安备2号').map((x) => x.text), ['浙ICP备1号', '浙公网安备2号'])
})

// 页脚经营者信息
import { complaintContact, complaintItem, operatorFooter, safeHref } from '../src/utils/beian.ts'

test('经营者信息：全称缺省示例公司，许可证未取得不显示，未填的不出现', () => {
  assert.deepEqual(operatorFooter({}).map((x) => x.text), ['经营者：示例网络科技有限公司'])
  const all = operatorFooter({
    operatorName: '示例网络科技有限公司', licenseUrl: 'https://example.gov.cn/lic', vatsNo: ' 苏B2-20260001 ',
    complaint: 'kefu@example.com', rulesUrl: '/rules',
  })
  assert.deepEqual(all.map((x) => x.key), ['operator', 'license', 'vats', 'complaint', 'rules'])
  assert.equal(all[2].text, '增值电信业务经营许可证：苏B2-20260001')
  assert.equal(all[3].href, 'mailto:kefu@example.com')
})

test('页脚链接只认 http(s) 与站内路径；投诉电话链到 tel:', () => {
  assert.equal(safeHref('javascript:alert(1)'), '')
  assert.equal(safeHref('//evil.example'), '')
  assert.equal(safeHref('/rules'), '/rules')
  assert.deepEqual(complaintItem('025-8888 8888'), { key: 'complaint', text: '投诉电话：025-8888 8888', href: 'tel:02588888888' })
  assert.deepEqual(complaintItem('工作日 9:00-18:00 在线客服'), { key: 'complaint', text: '投诉：工作日 9:00-18:00 在线客服' })
  assert.equal(operatorFooter({ vatsNo: '' }).some((x) => x.key === 'vats'), false)
})

test('页脚投诉联系方式：运营主体电话优先，其次邮箱，最后构建参数', () => {
  assert.equal(complaintContact(' 025-00000000 ', 'a@b.cn', 'x@y.cn'), '025-00000000')
  assert.equal(complaintContact('', 'a@b.cn', 'x@y.cn'), 'a@b.cn')
  assert.equal(complaintContact(null, undefined, ' x@y.cn '), 'x@y.cn')
  assert.equal(complaintContact('', '', ''), '')
})
