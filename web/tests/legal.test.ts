// 划线参考价出处、备案号、敏感个人信息同意、协议摘要。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import {
  AGREEMENT_SUMMARY, AGREEMENT_SUMMARY_VERSION, AI_LABEL, CONSENT_REQUIRED_CODE, filingText, fxText, GIFT_TERMS, needsSensitiveConsent, refPriceBasis,
  refLabelProblem, refPriceBasisShort, refPriceLabel, SENSITIVE_CONSENT,
} from '../src/utils/legal.ts'
import { needsRefReview } from '../src/utils/discount.ts'
import { TAX_OPTIONS, TAX_RATE_ALLOWED, TAX_RATE_REVIEW, TAX_RATE_STANDARD } from '../src/utils/supplier.ts'

test('对外来源只收短标签，网址与待办字样进内部备注（与后端 CheckRefLabel 同口径）', () => {
  for (const ok of ['', 'DeepSeek 官网', '阿里云百炼官网', null, undefined]) assert.equal(refLabelProblem(ok), null)
  for (const bad of ['https://openai.com/api/pricing', '官网 www.x.cn', 'help.aliyun.com/zh', '官网（与官方价页核对后再改）', '官网价（待确认）', 'x'.repeat(41)]) {
    assert.ok(refLabelProblem(bad), bad)
  }
})

test('划线参考价：来源、采集日期、汇率口径齐全才显示，取不到官方价不显示', () => {
  const base = { ref_price_in_micros_per_m: 2_000_000, ref_price_out_micros_per_m: 8_000_000, ref_source: '厂商官网公开价', ref_date: '2026-11-01' }
  assert.equal(refPriceBasis({ ...base, ref_currency: 'CNY' }), '来源 厂商官网公开价 · 采集于 2026-11-01 · 人民币标价，未折算')
  assert.equal(refPriceBasis({ ...base, ref_currency: 'USD', ref_fx_rate: '7.200000' }), '来源 厂商官网公开价 · 采集于 2026-11-01 · 按 1 USD = 7.2 CNY 折算')
  assert.equal(refPriceBasisShort({ ...base, ref_currency: 'USD', ref_fx_rate: '7.200000' }), '厂商官网公开价 · 2026-11-01 采集 · 按 7.2 折算')
  assert.equal(refPriceBasis({ ...base, ref_currency: 'USD' }), null, '外币没有汇率')
  assert.equal(refPriceBasis({ ...base, ref_source: '' }), null, '没有来源')
  assert.equal(refPriceBasis({ ...base, ref_date: null }), null, '没有采集日期')
  assert.equal(refPriceBasis({ ...base, ref_price_in_micros_per_m: 0, ref_price_out_micros_per_m: 0 }), null, '取不到官方价')
  assert.equal(refPriceBasis(null), null)
  assert.equal(fxText('7'), '7')
  assert.equal(fxText('abc'), '')
})

test('价格下方只显示「官方参考价 · 采集日期」短标签，来源全文不上表', () => {
  const base = { ref_price_in_micros_per_m: 2_000_000, ref_price_out_micros_per_m: 8_000_000, ref_date: '2026-11-23', ref_currency: 'USD', ref_fx_rate: '7.1' }
  const long = '上游平台模型广场公示的官方价 https://example.com/plaza（与官方价页核对后再改）'
  assert.equal(refPriceLabel({ ...base, ref_source: long }), '官方参考价 · 2026-11-23')
  assert.ok(!refPriceLabel({ ...base, ref_source: long })!.includes('http'))
  assert.ok(refPriceBasis({ ...base, ref_source: long })!.includes(long), '完整出处仍给悬停提示')
  assert.equal(refPriceLabel({ ...base, ref_source: '' }), null, '缺来源不显示')
  assert.equal(refPriceLabel({ ...base, ref_source: long, ref_fx_rate: null }), null, '外币缺汇率不显示')
  assert.equal(refPriceLabel(null), null)
})

test('低于 1 折的参考价待人工复核，不显示折扣和划线价', () => {
  assert.equal(needsRefReview(2), true, 'gpt-6.2-astra 线上 0.2 折')
  assert.equal(needsRefReview(9), true)
  assert.equal(needsRefReview(10), false, '恰好 1 折照常显示')
  assert.equal(needsRefReview(19), false)
  assert.equal(needsRefReview(null), false)
  assert.equal(needsRefReview(undefined), false)
})

test('备案号：有就展示，没有返回 null（页面标「未公示备案号」）', () => {
  assert.equal(filingText(' Beijing-XX-202401 '), 'Beijing-XX-202401')
  assert.equal(filingText(''), null)
  assert.equal(filingText(null), null)
})

test('敏感个人信息单独同意：逐项列出处理者、字段、目的、服务商类别、保存期，并写明不同意的后果', () => {
  for (const c of Object.values(SENSITIVE_CONSENT)) {
    const labels = c.rows.map((r) => r.label)
    for (const l of ['处理者', '收集的敏感个人信息', '目的', '委托处理的服务商类别', '保存期限']) assert.ok(labels.includes(l), `${c.version} 缺 ${l}`)
    assert.match(c.version, /^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$/)
    assert.ok(c.refuse.includes('不同意'))
    assert.ok(c.rows[0].value.includes('{operator}'), '处理者从运营主体读')
  }
})

test('单独同意版本与服务端 signing.ConsentVersions 一致（服务端只放行当前版本）；缺同意的错误码识别', () => {
  const here = dirname(fileURLToPath(import.meta.url))
  const goSrc = readFileSync(join(here, '..', '..', 'server', 'internal', 'platform', 'signing', 'consent.go'), 'utf8')
  assert.match(goSrc, new RegExp(`ConsentSceneKYC:\\s+"${SENSITIVE_CONSENT.kyc.version}"`))
  assert.match(goSrc, new RegExp(`ConsentScenePayout:\\s+"${SENSITIVE_CONSENT.payout.version}"`))
  const errSrc = readFileSync(join(here, '..', '..', 'server', 'internal', 'platform', 'httpx', 'errors.go'), 'utf8')
  assert.match(errSrc, new RegExp(`CodeSensitiveConsentRequired\\s+Code = "${CONSENT_REQUIRED_CODE}"`), '错误码与服务端一致')
  assert.equal(needsSensitiveConsent({ status: 403, code: 'sensitive_consent_required' }), true)
  assert.equal(needsSensitiveConsent({ status: 403, code: 'kyc_required' }), false)
  assert.equal(needsSensitiveConsent(new Error('x')), false)
  assert.equal(needsSensitiveConsent(null), false)
})

test('协议摘要版本合法、各场景都有提示；赠送余额与 AI 标识文案', () => {
  assert.match(AGREEMENT_SUMMARY_VERSION, /^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$/)
  for (const k of ['register', 'seller', 'procurement'] as const) assert.ok(AGREEMENT_SUMMARY[k].length > 0)
  assert.ok(AGREEMENT_SUMMARY.seller.some((t) => t.includes('税务机关')))
  for (const w of ['自营', '不可退', '不可提现', '不可转让']) assert.ok(GIFT_TERMS.includes(w))
  assert.equal(AI_LABEL, '内容由 AI 生成')
})

test('采购发票税率：常规 6%、3%、1%、免税，9%、13% 转人工复核', () => {
  assert.deepEqual([...TAX_RATE_STANDARD].sort((a, b) => a - b), [0, 10_000, 30_000, 60_000])
  assert.deepEqual([...TAX_RATE_REVIEW].sort((a, b) => a - b), [90_000, 130_000])
  assert.equal(TAX_OPTIONS[0].value, 60_000)
  for (const o of TAX_OPTIONS) assert.ok(TAX_RATE_ALLOWED.has(o.value))
  // 选项标签只写税率，9%、13% 的人工复核提示在表单 extra 里显示
  for (const o of TAX_OPTIONS.filter((x) => TAX_RATE_REVIEW.has(x.value))) assert.ok(!o.label.includes('一般'))
})
