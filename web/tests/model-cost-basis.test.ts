// 模型目录「成本基准价」：美元 / 百万 tokens ↔ 微美元整数、来源与日期必填规则。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { costBasisForm, parseCostBasis, usdInputToMicros, usdMicrosToInput } from '../src/views/admin/Models/cost-basis.ts'

test('美元字符串与微美元整数互转，不经过浮点', () => {
  assert.equal(usdInputToMicros('18.75'), 18_750_000)
  assert.equal(usdInputToMicros('0.3'), 300_000)
  assert.equal(usdInputToMicros('0.000001'), 1)
  assert.equal(usdInputToMicros(' 15 '), 15_000_000)
  assert.equal(usdInputToMicros(''), null)
  for (const bad of ['-1', '1.2345678', '1e3', 'abc', '100001']) assert.equal(usdInputToMicros(bad), undefined, bad)
  assert.equal(usdMicrosToInput(18_750_000), '18.75')
  assert.equal(usdMicrosToInput(15_000_000), '15')
  assert.equal(usdMicrosToInput(1), '0.000001')
  assert.equal(usdMicrosToInput(null), '')
  assert.equal(usdMicrosToInput(undefined), '')
})

test('四项都留空：全部为 null，来源与日期可不填', () => {
  const r = parseCostBasis(costBasisForm(null))
  assert.deepEqual(r.errors, {})
  assert.deepEqual(r.values, {
    cost_basis_usd_in_micros: null, cost_basis_usd_out_micros: null, cost_basis_usd_cache_read_micros: null,
    cost_basis_usd_cache_write_micros: null, cost_basis_source: null, cost_basis_date: null,
  })
})

test('填了任一项时来源、日期必填', () => {
  const f = { ...costBasisForm(null), in: '3' }
  const r = parseCostBasis(f)
  assert.equal(r.values, null)
  assert.ok(r.errors.cb_source && r.errors.cb_date)
  const ok = parseCostBasis({ ...f, out: '15', source: 'Anthropic 官网价格页', date: '2026-11-23' })
  assert.deepEqual(ok.errors, {})
  assert.equal(ok.values?.cost_basis_usd_in_micros, 3_000_000)
  assert.equal(ok.values?.cost_basis_usd_out_micros, 15_000_000)
  assert.equal(ok.values?.cost_basis_usd_cache_read_micros, null)
  assert.equal(ok.values?.cost_basis_source, 'Anthropic 官网价格页')
})

test('非法单价逐项报错；从目录行回填', () => {
  const r = parseCostBasis({ ...costBasisForm(null), cache_write: '1.2.3', source: 'x', date: '2026-11-23' })
  assert.ok(r.errors.cb_cache_write)
  const f = costBasisForm({ cost_basis_usd_in_micros: 15_000_000, cost_basis_usd_cache_write_micros: 18_750_000, cost_basis_source: 's', cost_basis_date: '2026-11-23' })
  assert.deepEqual(f, { in: '15', out: '', cache_read: '', cache_write: '18.75', source: 's', date: '2026-11-23' })
})

test('模型编辑抽屉：760px、价格两列、参考价前缀 ¥（外币时提示原币价）、成本基准价前缀 $ 并加分隔、错误逐项显示', async () => {
  const { refOrigHint } = await import('../src/views/admin/Models/ref-price.ts')
  assert.equal(refOrigHint('21.6', 'USD', '7.2'), '≈ USD 3.0000')
  assert.equal(refOrigHint('21.6', 'usd', '7.2'), '≈ USD 3.0000')
  assert.equal(refOrigHint('21.6', 'CNY', ''), '')
  assert.equal(refOrigHint('', 'USD', '7.2'), '')
  assert.equal(refOrigHint('abc', 'USD', '7.2'), '')
  assert.equal(refOrigHint('21.6', 'USD', '0'), '')
  const { readFileSync } = await import('node:fs')
  const s = readFileSync(new URL('../src/views/admin/Models/ModelForm.vue', import.meta.url), 'utf8')
  assert.ok(s.includes('width="min(760px, 100vw)"'))
  assert.ok(!s.includes('min(560px'))
  assert.match(s, /<a-col v-for="f in REF_FIELDS" :key="f.key" :span="12">/)
  assert.match(s, /<a-col v-for="k in COST_BASIS_KEYS" :key="k" :span="12">/)
  assert.ok(s.includes('<template #prefix>¥</template>') && s.includes('<template #prefix>$</template>'))
  assert.equal((s.match(/<a-divider class="mf-divider" \/>/g) ?? []).length, 2)
  // 逐项显示错误，不再只显示第一条
  assert.ok(s.includes(`:help="errors[f.key] || origHint(form[f.key])"`))
  assert.ok(s.includes(`:help="errors['cb_' + k]"`))
  assert.ok(!s.includes('mf-err'))
  // 买家组加的两个字段保留
  assert.ok(s.includes('label="对外来源"') && s.includes('label="内部备注"'))
})
