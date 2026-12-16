// 卖家上架、管理员审核、模型详情。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'

const src = (p: string) => readFileSync(join(import.meta.dirname, '..', 'src', p), 'utf8')

test('上架第 2 步：选了平台模型自动勾选；平台模型下拉不再截断', () => {
  const na = src('views/user/NewAsset.vue')
  assert.match(na, /if \(!r\.checked && !r\.locked && !blockReason\(r\)\) Object\.assign\(r, \{ checked: true, autoChecked: true \}\)/)
  assert.ok(na.includes("contentStyle: { minWidth: '300px' }"))
  assert.ok(src('views/user/PlatformImport/StepPreview.vue').includes("contentStyle: { minWidth: '300px' }"))
})

test('验真报告：先给一句话结论，完整指标收进「详情」', () => {
  const rg = src('views/user/AssetDetail/ReportGroups.vue')
  assert.ok(rg.includes('function brief(') && rg.includes("open[g.code] ? '收起' : '详情'"))
  assert.ok(rg.includes("non_stream_p50_ms: '非流式耗时中位数'"))
})

test('卖家概览：一个挂牌都没有时页首引导上架', () => {
  const so = src('views/user/SellerOverview.vue')
  assert.ok(so.includes('上架你的第一个接口') && so.includes('const noListings'))
})

test('上架审核：通过不再二次确认，驳回仍确认', () => {
  const d = src('views/admin/Reviews/ReviewDrawer.vue')
  const approve = d.slice(d.indexOf('async function onApprove'), d.indexOf('async function onReject'))
  assert.ok(!approve.includes('Modal.confirm'))
  const reject = d.slice(d.indexOf('async function onReject'))
  assert.ok(reject.includes('Modal.confirm'))
})

test('模型详情：没有明文 Key 时按 Key ID 试调；涨价预告页首只一行；计费说明默认折叠', () => {
  const qb = src('views/public/ModelDetail/QuickBuyPanel.vue')
  assert.ok(qb.includes(':key-id="keyId"') && !qb.includes('试调要用完整 Key'))
  const md = src('views/public/ModelDetail.vue')
  assert.match(md, /<PriceChangesNotice [^>]* compact @open="showQuotes"/)
  assert.equal(md.match(/<PriceChangesNotice [^>]*v-bind="notice"/g)?.length, 2)
  assert.equal(md.match(/getUpcomingRaises\(/g)?.length, 1)
  assert.ok(src('views/public/ModelDetail/ModelInfoTab.vue').includes('展开全部计费说明'))
})

test('争议文案、初筛标签、导入授权默认不勾、亏损提醒、倍率接口不可用提示', () => {
  assert.ok(src('views/user/Disputes/DisputeDrawer.vue').includes('你看不到买家身份，平台也不保存请求正文'))
  assert.ok(src('views/admin/Disputes/DisputeDrawer.vue').includes('初筛：'))
  const sp = src('views/user/PlatformImport/StepPlatform.vue')
  assert.match(sp, /sync_consent: false,\s*\n\s*sync_mode: 'off'/)
  const pv = src('views/user/PlatformImport/StepPreview.vue')
  assert.ok(pv.includes('const lossCount') && pv.includes('个挂牌按当前售价会亏损') && !pv.includes('已提交收录申请'))
  assert.ok(src('views/user/PlatformDetail/SyncSettings.vue').includes('上游倍率接口不可用'))
})
