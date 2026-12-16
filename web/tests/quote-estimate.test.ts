import { test } from 'node:test'
import assert from 'node:assert/strict'
import { estimate, rankedQuotes, workloadError, type EstimateQuote } from '../src/views/public/ModelDetail/quoteEstimate.ts'

const workload = { input: 7, output: 20, read: 0, write: 0, calls: 1000 }
const base: EstimateQuote = {
  price_in_micros_per_m: 10_000_000, price_out_micros_per_m: 40_000_000,
  cache_supported: true, price_cache_read_micros_per_m: 2_000_000, price_cache_write_micros_per_m: 15_000_000,
  mine: false, can_buy: true,
}

test('双卖家演示和试算使用同一组报价，输入与输出比例变化能改变排名', () => {
  const other = { ...base, price_in_micros_per_m: 12_000_000, price_out_micros_per_m: 38_000_000 }
  const rows = [base, other]
  assert.deepEqual(rankedQuotes(rows, workload).map(r=>r.cost.unit), [844n,870n])
  assert.equal(rankedQuotes(rows,{...workload, input: 1000})[0].quote,base)
  assert.equal(rows[0],base)
})

test('四项价格合并后每次只取整一次，再乘调用次数，缓存不重复算入普通输入', () => {
  assert.equal(estimate(base, {...workload, read:4, write:3}).unit, 853n)
  assert.equal(estimate({...base,price_in_micros_per_m:250000,price_out_micros_per_m:250000},
    {...workload,input:1,output:1}).total,1000n)
  assert.equal(estimate({...base,price_in_micros_per_m:499999},{...workload,input:1,output:0}).total,0n)
  assert.equal(estimate(base,{...workload,calls:100_000_000_000_000}).total,87_000_000_000_000_000n)
})

test('无单独缓存价时按输入价，明确的零价仍可用', () => {
  const cache = {...workload,read:7}
  assert.equal(estimate({...base,cache_supported:false},cache).unit,870n)
  assert.equal(estimate({...base,price_cache_read_micros_per_m:null},cache).unit,870n)
  assert.equal(estimate({...base,price_cache_read_micros_per_m:0},cache).unit,800n)
})

test('买家附加成本按次加入，卖家承担不加入，未测附加量不参与排名', () => {
  const q = {...base,overhead_bearer:'buyer' as const,per_request_overhead_micros:11,overhead_in_tokens:2}
  assert.equal(estimate(q,workload).total,881000n)
  assert.equal(estimate({...q,overhead_bearer:'seller'},workload).total,870000n)
  assert.equal(estimate({...q,overhead_in_tokens:null},workload).total,null)
})

test('不对自己的挂牌、不可选挂牌、超出可用上下文、无效价格做低价推荐', () => {
  const bad = [{...base,mine:true},{...base,can_buy:false},{...base,available_context_tokens:26},{...base,price_in_micros_per_m:-1}]
  const rows = rankedQuotes([...bad,{...base,available_context_tokens:27}],workload)
  assert.equal(rows[0].cost.unit,870n)
  assert.ok(rows.slice(1).every(row=>row.cost.total===null && row.cost.reason))
})

test('单次超过后端微元范围时不报价，多次合计仍保留精度', () => {
  const q = { ...base, price_in_micros_per_m: 10_000_000_000 }
  const w = { ...workload, input: 922_337_203_685_477, output: 0 }
  assert.equal(estimate(q, w).total, 9_223_372_036_854_770_000_000n)
  assert.equal(estimate(q, { ...w, input: w.input + 1 }).total, null)
})

test('拒绝错误的读写量、调用次数、负值和空值', () => {
  for(const changes of [{read:4,write:4},{input:0},{calls:1.1},{calls:0},{output:-1},{input:NaN},{read:Infinity}]) {
    assert.ok(workloadError({...workload,...changes}))
    assert.equal(estimate(base,{...workload,...changes}).total,null)
  }
})

test('卖家承诺分别检查输入和预计输出，另外检查模型最大输出', () => {
  const q = { ...base, promise: { context_length: 7, max_output: 20 } }
  assert.equal(estimate(q, { ...workload, maxOutput: 20 }).unit, 870n)
  assert.match(estimate(q, { ...workload, input: 8 }).reason, /输入/)
  assert.match(estimate(q, { ...workload, output: 21 }).reason, /卖家声明上限/)
  assert.match(estimate(q, { ...workload, maxOutput: 19 }).reason, /模型上限/)
  assert.equal(estimate({ ...q, available_context_tokens: 0 }, workload).total, null)
})

test('向量与重排按整批计费，单条上限不能用于剔除整批', () => {
  const q = { ...base, promise: { context_length: 8000, max_output: null }, available_context_tokens: 8000 }
  const batch = { ...workload, input: 12000, output: 0, batch: true }
  assert.equal(estimate(q, batch).unit, 120000n)
  assert.equal(estimate(q, { ...batch, batch: false }).total, null)
})
