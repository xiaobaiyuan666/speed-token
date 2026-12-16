import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { listingQuota } from '../src/views/user/PlatformImport/import-utils.ts'
import { PAUSE_REASON } from '../src/utils/status.ts'
import { recoveryGuide } from '../src/utils/todo-view.ts'

const root = join(dirname(fileURLToPath(import.meta.url)), '..', 'src', 'views', 'user')
const src = (p: string) => readFileSync(join(root, p), 'utf8')

test('导入第 3 步可上架名额：剩余 = 上限 − 已占用，只计没有在售挂牌的分组', () => {
  const q = listingQuota(5, 2, [{ checked: 4 }, { has_active_listings: true, checked: 3 }])!
  assert.deepEqual(q, { limit: 5, used: 2, remaining: 3, need: 4, over: true })
  assert.equal(listingQuota(5, 2, [{ checked: 3 }])!.over, false)
  assert.equal(listingQuota(5, 7, [{ checked: 0 }])!.remaining, 0)
  assert.equal(listingQuota(undefined, 2, [{ checked: 9 }]), null) // 资格没读到不拦
  const sp = src('PlatformImport/StepPreview.vue')
  assert.match(sp, /可上架名额：剩余/)
  assert.match(sp, /联系平台提高上限/)
  assert.match(src('PlatformImport.vue'), /stepPreview\?\.quotaOver/)
})

test('亏损暂停：卖家侧标签与操作', () => {
  assert.equal(PAUSE_REASON.upstream_cost, '系统暂停：售价低于上游成本')
  assert.equal(recoveryGuide({ status: 'paused', pause_reason: 'price_cap' }).action, 'lower_price')
  const guide = recoveryGuide({ status: 'paused', pause_reason: 'upstream_cost' })
  assert.equal(guide.action, 'reprice')
  assert.equal(guide.label, '按建议价改价')
  assert.match(src('AssetDetail/sell-utils.ts'), /return action === 'retest' \|\| action === 'replace_key'/)
  assert.match(src('MyListings.vue'), /g.action === 'reprice'.*listing_id: l.id, tab: 'cost', action: 'reprice'/)
  assert.match(src('AssetDetail.vue'), /guideOf\(target\).action === 'reprice'\) repriceBySuggest\(target\)/)
  assert.match(src('AssetDetail.vue'), /按建议价改价/)
})

test('开通引导第 3 步：自动验真，通过即上架', () => {
  const s = src('SellerOverview/OpenGuide.vue')
  assert.match(s, /自动验真，通过即上架/)
  assert.doesNotMatch(s, /审核后上架/)
})

test('验真系统驳回的人工复核提示给直达链接', () => {
  const s = src('NewAsset.vue')
  assert.match(s, /'\/sell\/auto-reviews'/) // 第二步起直达卖家中心「争议与申诉 › 人工复核申请」
  assert.doesNotMatch(s, /在「账号 › 人工复核申请」申请人工复核/)
})
