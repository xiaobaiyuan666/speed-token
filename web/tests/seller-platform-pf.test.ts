// 上游平台减负：导入第二步默认方式、确认页默认只勾选本次分组、分组表「更多」与未通过计数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { defaultGroupMode, isFocusGroup, otherGroupsTitle, splitPreviewGroups } from '../src/views/user/PlatformImport/import-utils.ts'
import { assetBulkText, groupBulkAvail } from '../src/views/user/AssetDetail/asset-bulk.ts'

const root = join(dirname(fileURLToPath(import.meta.url)), '..', 'src', 'views', 'user')
const src = (p: string) => readFileSync(join(root, p), 'utf8')

test('默认「粘贴 Key」，只有识别结果明确支持才默认「读取分组」', () => {
  assert.equal(defaultGroupMode(true, true), 'read')
  assert.equal(defaultGroupMode(true, undefined), 'key') // 从平台详情新增分组：识别结果未知
  assert.equal(defaultGroupMode(true, false), 'key')
  assert.equal(defaultGroupMode(false, true), 'key') // 有代理或非 Sub2API
  const sg = src('PlatformImport/StepGroups.vue')
  assert.ok(sg.indexOf('value="key">粘贴 Key') < sg.indexOf('value="read">读取分组'), '「粘贴 Key」在前')
  assert.ok(sg.includes('readUpstreamGroups'), '读取分组接口保留')
  const sp = src('PlatformImport/StepPlatform.vue')
  assert.ok(sp.includes('Sub2API 平台的部分站点支持用访问令牌读取分组；不支持时逐个粘贴分组 Key'))
  assert.ok(!sp.includes('一次读取全部分组'))
})

test('确认页：有本次新建的分组时只选这些分组', () => {
  const gs = [
    { asset_id: 'ast_a', has_active_listings: true },
    { asset_id: 'ast_b', has_active_listings: false },
    { asset_id: 'ast_new', has_active_listings: false },
  ]
  const { focus, others } = splitPreviewGroups(gs, ['ast_new'])
  assert.deepEqual(focus.map((g) => g.asset_id), ['ast_new'])
  assert.deepEqual(others.map((g) => g.asset_id), ['ast_a', 'ast_b'])
  assert.equal(otherGroupsTitle(others), '其他分组（2 个）')
  assert.equal(isFocusGroup(gs[1], ['ast_new']), false)
})

test('确认页：没有本次新建的分组时，按是否已提交过判断', () => {
  const gs = [
    { asset_id: 'ast_a', has_active_listings: true },
    { asset_id: 'ast_b', has_active_listings: false },
    { asset_id: 'ast_c' }, // 旧后端没有该字段：按未提交处理
  ]
  const { focus, others } = splitPreviewGroups(gs, [])
  assert.deepEqual(focus.map((g) => g.asset_id), ['ast_b', 'ast_c'])
  assert.deepEqual(others.map((g) => g.asset_id), ['ast_a'])
  assert.equal(otherGroupsTitle(others), '其他分组（1 个，已提交过）')
  const pv = src('PlatformImport/StepPreview.vue')
  assert.ok(pv.includes('checked: selectable(r) && isFocusGroup(g, props.createdIds ?? [])'), '其他分组默认不勾选')
  assert.ok(src('PlatformImport.vue').includes(':created-ids="createdIds"'))
})

test('确认页：撤回回草稿或已下架的分组也算已提交过，默认不勾选', () => {
  const gs = [
    { asset_id: 'ast_withdrawn', has_active_listings: false, submitted_before: true },
    { asset_id: 'ast_fresh', has_active_listings: false, submitted_before: false },
  ]
  const { focus, others } = splitPreviewGroups(gs, [])
  assert.deepEqual(focus.map((g) => g.asset_id), ['ast_fresh'])
  assert.deepEqual(others.map((g) => g.asset_id), ['ast_withdrawn'])
  assert.equal(otherGroupsTitle(others), '其他分组（1 个，已提交过）')
  // 本次新建的分组优先，即使提交过
  assert.equal(isFocusGroup(gs[0], ['ast_withdrawn']), true)
})

test('批量操作文案：资产详情与分组表共用，分组表带分组名', () => {
  assert.deepEqual(assetBulkText('pause'), {
    title: '暂停该资产下全部在售挂牌？',
    content: '暂停后这些挂牌立即停止接新请求，在途请求照常完成并计费。',
    verb: '暂停',
  })
  assert.equal(assetBulkText('withdraw').title, '撤回该资产下全部审核中的挂牌？')
  const g = assetBulkText('delist', { type: 'group', name: 'Kiro' })
  assert.equal(g.title, '下架分组「Kiro」下全部挂牌？')
  assert.equal(g.verb, '下架')
  assert.ok(assetBulkText('resume', { type: 'group', name: 'x' }).content.includes('恢复前将检测上游连通性'))
})

test('分组表「更多」可用条件', () => {
  assert.deepEqual(groupBulkAvail({ total: 3, listed: 2, verifying: 0, paused: 1 }), { pause: true, resume: true, withdraw: false, delist: true })
  assert.deepEqual(groupBulkAvail({ total: 0, listed: 0, verifying: 0, paused: 0 }), { pause: false, resume: false, withdraw: false, delist: false })
  // 下架只对在售、暂停的挂牌生效：仅未通过、仅草稿或仅验真中的分组不可下架
  assert.equal(groupBulkAvail({ total: 0, listed: 0, verifying: 0, paused: 0, rejected: 2 }).delist, false)
  assert.equal(groupBulkAvail({ total: 0, listed: 0, verifying: 0, paused: 0 }).delist, false)
  assert.equal(groupBulkAvail({ total: 1, listed: 0, verifying: 1, paused: 0 }).delist, false)
  assert.equal(groupBulkAvail({ total: 1, listed: 0, verifying: 0, paused: 1 }).delist, true)
  assert.equal(groupBulkAvail({ total: 1, listed: 0, verifying: 1, paused: 0 }).withdraw, true)
  // 两处都走共用流程（含恢复前连通检测），资产详情原入口保留
  assert.ok(src('AssetDetail.vue').includes('confirmAssetBulk('))
  assert.ok(src('AssetDetail.vue').includes("bulk('withdraw')"))
  const gt = src('PlatformDetail/GroupTable.vue')
  assert.ok(gt.includes('confirmAssetBulk('))
  assert.ok(gt.includes('成本变动记录'))
  assert.ok(src('AssetDetail/bulk-flow.ts').includes('runResume('))
})

test('未通过计数：分组表标签与平台卡片上方提示只在有未通过时显示', () => {
  const gt = src('PlatformDetail/GroupTable.vue')
  assert.ok(gt.includes('v-if="g.listings.rejected"'))
  assert.ok(gt.includes('未通过 {{ g.listings.rejected }}'))
  assert.ok(src('PlatformDetail.vue').includes('v-if="p.rejected_n" type="warning"'))
  assert.ok(src('PlatformDetail.vue').includes('未通过验真或审核'))
})
