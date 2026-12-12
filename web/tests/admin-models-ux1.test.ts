// 管理端模型与价格。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { costBasisPatch, diffChanges, nextCostBasis } from '../src/views/admin/Models/cost-basis.ts'
import { egressReasonText, syncErrorText } from '../src/views/admin/Overview/error-text.ts'

const read = (p: string) => readFileSync(new URL(`../${p}`, import.meta.url), 'utf8')

test('服务费返还：单管理员下按返回状态提示已生效，不再弹核对窗口、不二次复核；列表默认显示全部', () => {
  const src = read('src/views/admin/Models/FeeTab.vue')
  assert.ok(!src.includes('offerReview'))
  assert.ok(src.includes("rb.status === 'approved' ? '已生效，返还随当期应结一起结算'"))
  assert.match(src, /const rebateStatus = ref<[^>]+>\(''\)/)
  assert.ok(src.includes('模型限价在「模型目录 › 编辑」中设置'))
})

test('按价格表更新：价格表有值取价格表，没写的项保留目录原值；核对行列出旧值 → 新值', () => {
  const d = { model_code: 'claude-x', source_key: 'k', catalog_usd_micros: [3_000_000, 15_000_000, null, 1], engine_usd_micros: [2_500_000, 15_000_000, 300_000, null] }
  assert.deepEqual(nextCostBasis(d), [2_500_000, 15_000_000, 300_000, 1])
  assert.deepEqual(diffChanges(d), [
    { label: '输入', from: '$3', to: '$2.5' },
    { label: '缓存读', from: '—', to: '$0.3' },
  ])
  const body = costBasisPatch(d, '1.2.3', '2026-11-27')
  assert.equal(body.cost_basis_usd_in_micros, 2_500_000)
  assert.equal(body.cost_basis_usd_cache_write_micros, 1)
  assert.equal(body.cost_basis_source, '系统内置的模型价格表 v1.2.3')
  assert.equal(body.cost_basis_date, '2026-11-27')
  assert.ok(body.reason?.includes('输入 $3 → $2.5'))
  const tab = read('src/views/admin/Models/EnginePricesTab.vue')
  assert.ok(tab.includes('按价格表更新所选') && tab.includes('>按价格表更新</a-button>'))
})

test('自营售价：顶部写明仅适用于采购单挂牌，上游平台挂牌另处改价', () => {
  const src = read('src/views/admin/Procurement/SalePricesTab.vue')
  assert.ok(src.includes('仅适用于采购单挂牌；上游平台挂牌在「上游平台」页改价'))
  assert.ok(src.includes("router.push('/admin/managed-accounts')"))
})

test('模型与价格：页签改名，地址不变，页头按模式写', () => {
  const src = read('src/views/admin/Models.vue')
  assert.ok(src.includes('key="engine" title="模型价格表"') && src.includes('key="fees" title="服务费率"'))
  assert.ok(!src.includes('title="引擎价格表"') && !src.includes('title="费率与限价"'))
  assert.ok(src.includes("q === 'fees'") && src.includes("q === 'engine'"))
  assert.ok(src.includes("fourEyesText('服务费率由财务提交、超管复核后生效。', '服务费率提交即生效。')"))
})

test('报错转中文：常见同步错误与出站拒绝原因；界面不出现 LiteLLM 与导入单号', () => {
  assert.equal(syncErrorText(null), '—')
  assert.equal(syncErrorText('superseded by rebuild rb_1'), '已被「重新同步全部配置」取代，无需处理')
  assert.equal(syncErrorText('Post "http://litellm:4000/model/new": context deadline exceeded'), '调用网关超时，系统会自动重试')
  assert.equal(syncErrorText('dial tcp 10.0.0.1:4000: connect: connection refused'), '网关服务连接失败，系统会自动重试')
  assert.equal(syncErrorText('litellm 500: internal error'), '网关返回服务器错误，系统会自动重试')
  assert.equal(syncErrorText('engine: 当前进程没有 LiteLLM master key'), '网关鉴权失败，需检查网关主密钥配置')
  assert.equal(syncErrorText('engine: 接口地址格式不对'), '接口地址格式不对')
  assert.equal(syncErrorText('weird thing'), '同步失败，原因见悬停')
  assert.equal(egressReasonText('forbidden_ip'), '目标地址属于禁止访问的网段')
  assert.equal(egressReasonText('something_new'), '其他原因，见悬停')
  const eng = read('src/views/admin/Overview/EngineTab.vue')
  assert.ok(eng.includes('syncErrorText(record.last_error)') && eng.includes(':title="record.last_error'))
  const tab = read('src/views/admin/Models/EnginePricesTab.vue')
  const template = tab.slice(tab.indexOf('<template>'))
  assert.ok(!template.includes('LiteLLM'))
  assert.ok(!tab.includes('导入单 ${r.import_id}') && !tab.includes('已生成导入单'))
})
