import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { reactive, nextTick } from 'vue'
import { reasonPlaceholder } from '../src/components/reason-modal.ts'
import { showsFormatError, useAutoQuery, type AutoQuerySource } from '../src/composables/auto-query.ts'
import { patchQuery } from '../src/utils/route-query.ts'
import { costListingRule } from '../src/views/user/PlatformDetail/platform-utils.ts'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(web, p), 'utf8')
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

test('原因弹窗：审核类（audit）默认占位提示「将写入审计日志」，审核页调用都带 audit', () => {
  assert.equal(reasonPlaceholder('驳回原因', undefined, true), '请填写驳回原因，将写入审计日志')
  assert.equal(reasonPlaceholder('驳回原因'), '请填写驳回原因')
  assert.equal(reasonPlaceholder('停用理由', '停用理由（必填）', true), '停用理由（必填）')
  assert.match(read('src/components/ReasonModal.vue'), /:placeholder="reasonPlaceholder\(label, placeholder, audit\)"/)
  const sites: Record<string, number> = {
    'src/views/admin/Overview.vue': 1,
    'src/views/admin/Models/EndpointsTab.vue': 2,
    'src/views/admin/Models/FeeTab.vue': 1,
    'src/views/admin/Overview/EngineTab.vue': 2,
    'src/views/admin/Reviews/AuditsTab.vue': 1,
    'src/views/admin/Reviews/ReviewDrawer.vue': 2,
    'src/views/admin/Reviews/PausedReviewTab.vue': 1,
  }
  for (const [f, n] of Object.entries(sites)) {
    const hits = [...read(f).matchAll(/<ReasonModal\s+:min-length="2"\s+audit\b/g)].length
    assert.equal(hits, n, f)
  }
})

test('系统设置：经地址栏切分区时也走未保存提示', () => {
  const s = read('src/views/admin/Settings.vue')
  assert.match(s, /onBeforeRouteUpdate\(\(to\) => \{/)
  assert.match(s, /if \(next === tab\.value \|\| !anyUnsaved\(\)\) return true\n\s*return confirmDiscard\(\)/)
})

test('自动查询：防抖、下拉触发时格式不合法不报错不请求；回车、失焦才报错；没查的不记为已查', async () => {
  assert.ok(showsFormatError('flush') && showsFormatError('blur') && showsFormatError('manual'))
  assert.ok(!showsFormatError('debounce') && !showsFormatError('instant'))
  const f = reactive({ q: '' })
  const srcs: AutoQuerySource[] = []
  let sent = 0
  const aq = useAutoQuery({
    text: () => [f.q],
    run: (src) => {
      srcs.push(src)
      if (f.q.length < 2) return false
      sent++
    },
    delay: 20,
  })
  f.q = 'a'
  await nextTick()
  await sleep(40)
  assert.deepEqual(srcs, ['debounce'])
  assert.equal(sent, 0)
  // 防抖时没查（返回 false），回车仍会再跑一次以显示错误
  aq.flush()
  assert.deepEqual(srcs, ['debounce', 'flush'])
  aq.blur()
  assert.deepEqual(srcs, ['debounce', 'flush', 'blur'])
  f.q = 'ab'
  await nextTick()
  await sleep(40)
  assert.equal(sent, 1)
  aq.blur()
  assert.equal(srcs.length, 4, '已查过的条件失焦不重复查')
  for (const p of ['src/views/admin/Users/UsersTab.vue', 'src/views/admin/Users/AuditTab.vue']) {
    const s = read(p)
    assert.match(s, /run: \(src\) => search\(src\)/, p)
    assert.match(s, /showsFormatError\(src\)/, p)
    assert.match(s, /@blur="filterQuery\.blur\(\)"/, p)
    assert.match(s, /return false/, p)
  }
})

test('买家发票：筛选栏有「重置」', () => {
  const s = read('src/views/admin/BuyerInvoices.vue')
  assert.match(s, /<a-button @click="reset">重置<\/a-button>/)
  assert.match(s, /Object\.assign\(filter, \{ month: '', keyword: '' \}\)\n\s*page\.current = 1\n\s*load\(\)\n\s*filterQuery\.sync\(\)/)
})

test('采购工作台：30 天成功率用 successPct（向下取整）', () => {
  const s = read('src/views/admin/Procurement/WorkbenchTab.vue')
  assert.match(s, /successPct\(record\.success_rate_30d_ppm\)/)
  assert.ok(!/ppmPercent\(record\.success_rate_30d_ppm/.test(s))
})

test('卖家等级与申诉：切回页签时把子页签筛选写回地址栏', () => {
  assert.deepEqual(patchQuery({ tab: 'grades' }, { pending: 'true', keyword: undefined }), { tab: 'grades', pending: 'true' })
  assert.deepEqual(patchQuery({ tab: 'grades', keyword: 'x' }, { keyword: '' }), { tab: 'grades' })
  assert.equal(patchQuery({ tab: 'appeals', status: 'open' }, { status: 'open', seller_id: undefined }), null)
  const g = read('src/views/admin/SellerGrades.vue')
  assert.match(g, /onActivated\(/)
  assert.match(g, /whenQuery\(route, 'tab', 'grades'/)
  assert.match(g, /pending: filters\.pending \? 'true' : undefined, keyword: filters\.keyword\.trim\(\) \|\| undefined/)
  const a = read('src/views/admin/TrustAppeals.vue')
  assert.match(a, /whenQuery\(route, 'tab', 'appeals'/)
  assert.match(a, /\[statusKey\]: tab\.value, seller_id: filters\.seller_id\.trim\(\) \|\| undefined/)
})

test('调用查询：按地址栏设买家或卖家筛选时清空另一个', () => {
  const s = read('src/views/admin/Users/LogsTab.vue')
  assert.match(s, /filters\.user_id = uid\.startsWith\('usr_'\) \? uid : ''/)
  assert.match(s, /filters\.seller_id = sid\.startsWith\('usr_'\) \? sid : ''/)
})

test('成本与同步：rules 读取失败（空对象）时按 price_rule_enabled 兜底', () => {
  assert.deepEqual(costListingRule({}, 'l1', true), { mode: 'market', enabled: true })
  assert.equal(costListingRule({}, 'l1', false), null)
  assert.deepEqual(costListingRule(undefined, 'l1', true), { mode: 'market', enabled: true })
  assert.deepEqual(costListingRule({ l1: { mode: 'guide', enabled: false } }, 'l1', true), { mode: 'guide', enabled: false })
  assert.match(read('src/views/user/AssetDetail/UpstreamCostPanel.vue'), /rule: costListingRule\(props\.rules, l\.listing_id, l\.price_rule_enabled\)/)
})

test('工作台：经营数据缓存超过 60 秒再切页签时重新拉取', () => {
  const s = read('src/views/admin/Workbench.vue')
  assert.match(s, /const BOARD_FRESH_MS = 60_000/)
  assert.match(s, /if \(!week\.value \|\| stale\(weekAt\)\) void loadWeek\(\)/)
  assert.match(s, /weekAt = Date\.now\(\)/)
})

test('列表计数上限与工作台的今日指标保持前后端一致', () => {
  const listApi = read('src/api/admin/list-counts.ts')
  const listServer = read('../server/internal/admin/listcounts.go')
  const limit = Number(listServer.match(/const listCountsMax = (\d+)/)?.[1])
  assert.ok(limit > 0)
  assert.equal(Number(listApi.match(/const LIST_COUNTS_MAX = (\d+)/)?.[1]), limit)
  assert.match(listApi, /counts: \(number \| null\)\[\]/)
  const report = read('../server/internal/report/admin.go')
  assert.match(report, /Get\("with_today"\) == "1"/)
  assert.match(report, /out\["today_cards"\]/)
  assert.match(read('src/api/admin/overview.ts'), /today_cards\?: AdminOverviewCards/)
  assert.match(read('src/views/admin/Workbench.vue'), /with_today: '1'/)
})
