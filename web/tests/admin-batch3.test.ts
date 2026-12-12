// 全局搜索落点、精确金额、批量通过判定、单管理员文案、列表约定、手机侧栏、用词。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join, relative } from 'node:path'
import { isSearchShortcut, searchable, searchTarget, SEARCH_TYPE_LABEL } from '../src/utils/admin-search.ts'
import { trimYuanDigits } from '../src/utils/money-trim.ts'
import { kycBatchBlocker, reviewBatchBlocker, runEach, runEachEligible } from '../src/utils/batch-approve.ts'
import { deepId } from '../src/utils/drawer-id.ts'

const src = join(dirname(fileURLToPath(import.meta.url)), '..', 'src')
const admin = join(src, 'views', 'admin')
const read = (p: string) => readFileSync(p, 'utf8')

function walk(dir: string): string[] {
  const out: string[] = []
  for (const f of readdirSync(dir)) {
    const p = join(dir, f)
    if (statSync(p).isDirectory()) out.push(...walk(p))
    else if (f.endsWith('.vue') || f.endsWith('.ts')) out.push(p)
  }
  return out
}
const ADMIN_FILES = walk(admin)

/** 去掉注释行（块注释 / 行注释 / HTML 注释），只看可见文案 */
function visibleLines(s: string): Array<[number, string]> {
  const out: Array<[number, string]> = []
  let inBlock = false
  let inHtml = false
  s.split('\n').forEach((line, i) => {
    const t = line.trim()
    if (inBlock) {
      if (t.includes('*/')) inBlock = false
      return
    }
    if (inHtml) {
      if (t.includes('-->')) inHtml = false
      return
    }
    if (t.startsWith('/*')) {
      if (!t.includes('*/')) inBlock = true
      return
    }
    if (t.startsWith('<!--')) {
      if (!t.includes('-->')) inHtml = true
      return
    }
    if (t.startsWith('//') || t.startsWith('*')) return
    out.push([i + 1, line])
  })
  return out
}

/* ---------------- 全局搜索 ---------------- */

test('全局搜索：每类结果都有中文名，落点带 ?id= 打开对应抽屉', () => {
  const cases: Array<[Parameters<typeof searchTarget>[0], string]> = [
    [{ type: 'user', id: 'usr_a' }, '/admin/users?id=usr_a'],
    [{ type: 'kyc', id: 'kyc_a' }, '/admin/kyc?id=kyc_a'],
    [{ type: 'listing', id: 'lst_a' }, '/admin/reviews?id=lst_a'],
    [{ type: 'review', id: 'rev_a' }, '/admin/reviews?id=rev_a'],
    [{ type: 'recharge_order', id: 'RC20261121AB' }, '/admin/recharge-orders?id=RC20261121AB'],
    [{ type: 'refund', id: 'rcr_a' }, '/admin/recharge-orders?tab=refunds&id=rcr_a'],
    [{ type: 'settlement_request', id: 'srq_a' }, '/admin/settlements?tab=requests&id=srq_a'],
    [{ type: 'statement', id: 'stm_a' }, '/admin/settlements?tab=statements&id=stm_a'],
    [{ type: 'dispute', id: 'dsp_a' }, '/admin/disputes?id=dsp_a'],
    [{ type: 'risk_event', id: 'rsk_a' }, '/admin/risk?id=rsk_a'],
    [{ type: 'content_hit', id: 'csh_a' }, '/admin/content-safety?id=csh_a'],
    [{ type: 'case', id: 'cas_a' }, '/admin/cases?id=cas_a'],
    [{ type: 'trust_appeal', id: 'tap_a' }, '/admin/seller-grades?tab=appeals&id=tap_a'],
    [{ type: 'supplier_app', id: 'sap_a' }, '/admin/suppliers?id=sap_a'],
    [{ type: 'request', id: 'req_a', at: '2026-11-20T17:30:00Z' }, '/admin/users?tab=logs&id=req_a&date=2026-11-21'],
    [{ type: 'request', id: 'req_a' }, '/admin/users?tab=logs&id=req_a'],
    // 设置项（前端本地匹配）直达业务规则并定位
    [{ type: 'setting', id: 'refund_window_days' }, '/admin/settings?tab=rules&key=refund_window_days'],
  ]
  for (const [h, want] of cases) {
    assert.equal(searchTarget(h), want, h.type)
    assert.ok(SEARCH_TYPE_LABEL[h.type], h.type)
  }
  assert.equal(Object.keys(SEARCH_TYPE_LABEL).length, 16)
})

test('全局搜索落点的编号前缀与各页抽屉认的前缀一致', () => {
  const pages: Array<[string, string, string]> = [
    ['Kyc.vue', 'kyc_x', 'kyc_'],
    ['Disputes.vue', 'dsp_x', 'dsp_'],
    ['Risk.vue', 'rsk_x', 'rsk_'],
    ['ContentSafety.vue', 'csh_x', 'csh_'],
    ['Cases.vue', 'cas_x', 'cas_'],
    ['TrustAppeals.vue', 'tap_x', 'tap_'],
    ['Suppliers.vue', 'sap_x', 'sap_'],
    ['Settlements/RequestsTab.vue', 'srq_x', 'srq_'],
    ['Settlements/StatementsTab.vue', 'stm_x', 'stm_'],
    ['Users/UsersTab.vue', 'usr_x', 'usr_'],
    ['RechargeOrders.vue', 'rcr_x', 'rcr_'],
  ]
  for (const [f, id, prefix] of pages) {
    assert.ok(read(join(admin, f)).includes(`'${prefix}'`), `${f} 的抽屉应认 ${prefix}`)
    assert.equal(deepId({ id }, [prefix]), id)
  }
  // 充值订单按订单号（RC 开头）直达
  assert.ok(read(join(admin, 'RechargeOrders.vue')).includes("prefixes: ['RC']"))
  // 调用查询认 ?id=req_ 与 date
  const logs = read(join(admin, 'Users/LogsTab.vue'))
  assert.ok(logs.includes("startsWith('req_')") && logs.includes('route.query.date'))
})

test('全局搜索：值得发请求的输入与快捷键', () => {
  for (const q of ['13800001111', '1111', '123456', 'usr_x', '测试', 'ab']) assert.ok(searchable(q), q)
  for (const q of ['', ' ', '1', '12345', '1234567', '测']) assert.ok(!searchable(q), q)
  assert.ok(isSearchShortcut({ key: '/', target: { tagName: 'DIV' } }))
  assert.ok(!isSearchShortcut({ key: '/', target: { tagName: 'INPUT' } }))
  assert.ok(!isSearchShortcut({ key: '/', target: { tagName: 'TEXTAREA' } }))
  assert.ok(!isSearchShortcut({ key: '/', target: { tagName: 'DIV', isContentEditable: true } }))
  assert.ok(isSearchShortcut({ key: 'k', ctrlKey: true, target: { tagName: 'INPUT' } }))
  assert.ok(isSearchShortcut({ key: 'K', metaKey: true }))
  assert.ok(!isSearchShortcut({ key: 'k' }))
})

test('顶栏接入全局搜索与手机抽屉菜单', () => {
  const layout = read(join(src, 'layouts', 'AdminLayout.vue'))
  assert.ok(layout.includes('<GlobalSearch'))
  assert.ok(layout.includes('useIsMobile'))
  assert.ok(layout.includes('<a-drawer') && layout.includes('aria-label="打开菜单"'))
  assert.ok(/v-if="!isMobile" class="st-env"/.test(layout), '手机宽度隐藏环境标签')
  assert.ok(/v-if="!isMobile" class="st-user__name"/.test(layout), '手机宽度隐藏账号名')
  assert.ok(/<aside v-if="!isMobile" class="st-sider">/.test(layout), '手机宽度不显示常驻侧栏')
  const gs = read(join(src, 'layouts', 'admin', 'GlobalSearch.vue'))
  assert.ok(gs.includes('searchAdmin(') && gs.includes('isSearchShortcut(') && gs.includes('searchTarget('))
})

/* ---------------- 精确金额 ---------------- */

test('精确金额：至少 2 位小数、去掉末尾多余的 0', () => {
  assert.equal(trimYuanDigits('1.000000'), '1.00')
  assert.equal(trimYuanDigits('1.234500'), '1.2345')
  assert.equal(trimYuanDigits('0.000123'), '0.000123')
  assert.equal(trimYuanDigits('1,234,567.890000'), '1,234,567.89')
  assert.equal(trimYuanDigits('-3.200000'), '-3.20')
  assert.equal(trimYuanDigits('0.000000'), '0.00')
  const fmt = read(join(src, 'utils', 'format.ts'))
  assert.ok(fmt.includes('export function formatMoneyTrim') && fmt.includes('trimYuanDigits(s)'))
  const adjust = read(join(admin, 'Users/AdjustModal.vue'))
  assert.ok(adjust.includes('formatMoneyTrim') && !adjust.includes('formatMoney(m, 6)'), '调账弹窗改用共用的 formatMoneyTrim')
  assert.ok(read(join(src, 'components', 'Money.vue')).includes('microToYuanTrim'), 'Money 组件支持 trim')
})

test('弹窗、抽屉里的说明列表不再用 6 位小数显示金额', () => {
  const bad: string[] = []
  for (const f of ADMIN_FILES) {
    for (const [n, line] of visibleLines(read(f))) {
      if (/<a-descriptions-item[^>]*>.*<Money[^>]* detail/.test(line)) bad.push(`${relative(admin, f)}:${n}`)
      if (/microToYuan\([^)]*, 6\)|formatMoney\([^)]*, 6\)/.test(line)) bad.push(`${relative(admin, f)}:${n}`)
    }
  }
  assert.deepEqual(bad, [])
})

/* ---------------- 批量通过 ---------------- */

test('上架审核批量通过：只放行待审核、验真已通过、无存疑结论的', () => {
  const ok = { status: 'pending', can_approve: true, risk_tags: [], report: { gray_flag: false } }
  assert.equal(reviewBatchBlocker(ok), '')
  assert.match(reviewBatchBlocker({ ...ok, status: 'approved' }), /不在待审核/)
  assert.match(reviewBatchBlocker({ ...ok, can_approve: false, approve_block_reason: '必过项失败' }), /必过项失败/)
  assert.match(reviewBatchBlocker({ ...ok, can_approve: false }), /逐单审核/)
  assert.match(reviewBatchBlocker({ ...ok, risk_tags: ['gray'] }), /存疑/)
  assert.match(reviewBatchBlocker({ ...ok, report: { gray_flag: true } }), /存疑/)
})

test('实名审核批量通过：只放行自动核验逐项一致、无关联命中的待审核单', () => {
  const ok = { status: 'pending', provider_result: 'passed', related_hits: [], verify_detail: { checks: [{ match: true }], operator: { match: true } } }
  assert.equal(kycBatchBlocker(ok), '')
  assert.match(kycBatchBlocker({ ...ok, provider_result: 'failed' }), /自动核验/)
  assert.match(kycBatchBlocker({ ...ok, related_hits: [{}] }), /关联/)
  assert.match(kycBatchBlocker({ ...ok, verify_detail: { checks: [{ match: false }] } }), /不一致/)
  assert.match(kycBatchBlocker({ ...ok, verify_detail: null }), /不一致/)
  assert.match(kycBatchBlocker({ ...ok, verify_detail: { checks: [], operator: { match: false } } }), /法定代表人/)
  assert.match(kycBatchBlocker({ ...ok, status: 'approved' }), /不在待审核/)
})

test('逐条执行：失败的记原因、不中断，不符合条件的不调用接口', async () => {
  const called: string[] = []
  const r = await runEach(['a', 'b', 'c'], async (id) => {
    called.push(id)
    if (id === 'b') throw new Error('已被处理')
  }, (e) => (e as Error).message)
  assert.deepEqual(called, ['a', 'b', 'c'])
  assert.equal(r.ok, 2)
  assert.equal(r.failed, 1)
  assert.deepEqual(r.items[1], { id: 'b', ok: false, message: '已被处理' })

  const called2: string[] = []
  const rows = [{ id: 'x', bad: '' }, { id: 'y', bad: '验真有灰区' }, { id: 'z', bad: '' }]
  const r2 = await runEachEligible(rows, (x) => x.id, (x) => x.bad, async (id) => void called2.push(id), String)
  assert.deepEqual(called2, ['x', 'z'])
  assert.equal(r2.ok, 2)
  assert.equal(r2.failed, 1)
  assert.deepEqual(r2.items.find((x) => x.id === 'y'), { id: 'y', ok: false, message: '验真有灰区' })
})

test('三个高频队列接入批量通过（带确认与逐条结果）', () => {
  const reviews = read(join(admin, 'Reviews.vue'))
  assert.ok(reviews.includes('<BatchModal') && reviews.includes('reviewBatchBlocker') && reviews.includes('批量通过'))
  const kyc = read(join(admin, 'Kyc.vue'))
  assert.ok(kyc.includes('<BatchModal') && kyc.includes('kycBatchBlocker') && kyc.includes('批量通过'))
  const inv = read(join(admin, 'BuyerInvoices.vue'))
  assert.ok(inv.includes('Modal.confirm') && inv.includes('批量通过'))
  assert.ok(!inv.includes('auto_buyer_bills'), '可见文案不写设置键名')
})

/* ---------------- 单管理员文案 ---------------- */

test('管理端：提交按钮与提示里的「提交复核 / 超管复核 / 财务发起 / 另一人 / 第二人」都按单管理员开关切换', () => {
  const re = /提交复核['"]|复核后生效|超管复核|财务发起|另一名|另一位|另一人|另一个人|第二人|第二名/
  const bad: string[] = []
  for (const f of ADMIN_FILES) {
    const lines = visibleLines(read(f))
    lines.forEach(([n, line], i) => {
      if (!re.test(line)) return
      if (line.includes('fourEyesText(') || line.includes('singleAdmin') || line.includes('blockedBySelf')) return
      // 紧跟在「if (!session.singleAdmin) {」之后、只在多人模式执行的提示
      const prev = lines[i - 1]?.[1] ?? ''
      if (prev.includes('singleAdmin')) return
      bad.push(`${relative(admin, f)}:${n} ${line.trim()}`)
    })
  }
  assert.deepEqual(bad, [], `以下文案没有按单管理员开关切换：\n${bad.join('\n')}`)
})

test('两步流程的提交按钮：单管理员模式写「提交」，多人模式写「提交复核」', () => {
  for (const f of [
    'Settlements/EntriesTab.vue',
    'Models/EndpointsTab.vue',
    'Models/FeeTab.vue',
    'Users/ProfileModal.vue',
  ]) {
    const s = read(join(admin, f))
    assert.ok(s.includes("fourEyesText('提交复核', '提交')"), `${f} 的提交按钮没有随开关切换`)
    assert.ok(!/\sok-text="提交复核"/.test(s), `${f} 仍写死「提交复核」`)
  }
  // 采购自营售价：不符合自动通过条件的，发起时列出原因、勾选「已知悉」再提交一次即生效（单管理员模式按钮「确认调价」）；
  // 多人模式照旧「提交复核」→ 财务（豁免下限的由超管）复核
  const salePrice = read(join(admin, 'Procurement/SalePriceModal.vue'))
  assert.ok(salePrice.includes("fourEyesText('提交复核', '确认调价')"), 'Procurement/SalePriceModal.vue 的提交按钮没有随开关切换')
  assert.ok(!/\sok-text="提交复核"/.test(salePrice), 'Procurement/SalePriceModal.vue 仍写死「提交复核」')
  // 单管理员模式下提交后当场核对
  // 关联交易、服务费率、官方端点、命中正文查看、结算明细暂挂 / 解除 / 不结算在单管理员模式下发起即生效，不再「提交后核对」
  assert.ok(!read(join(admin, 'Settlements/EntriesTab.vue')).includes('offerReview('), 'Settlements/EntriesTab.vue 不应再弹提交后核对')
  assert.ok(salePrice.includes('offerReview('), 'Procurement/SalePriceModal.vue 应接入提交并核对')
})

/* ---------------- 列表约定 ---------------- */

test('主状态用页签带数字：争议处理、违约认定、申诉、供应商入驻不再用按钮组', () => {
  for (const f of ['Disputes.vue', 'Cases.vue', 'TrustAppeals.vue', 'Suppliers.vue']) {
    const s = read(join(admin, f))
    assert.ok(s.includes('class="st-status-tabs"'), `${f} 应改为页签`)
    assert.ok(s.includes('<TabCount :count='), `${f} 的页签应带数字（统一用 TabCount）`)
    assert.ok(!/<a-radio-group v-model="(tab|quick)" type="button"/.test(s), `${f} 仍用按钮组切状态`)
  }
})

test('抽屉只用三档宽度（560 / 760 / 960，窄屏不超过视口）', () => {
  const bad: string[] = []
  for (const f of ADMIN_FILES.filter((x) => x.endsWith('.vue'))) {
    const s = read(f)
    for (const m of s.matchAll(/<a-drawer\b([^>]*)>/gs)) {
      const w = /\swidth="([^"]*)"/.exec(m[1])
      if (/:width=/.test(m[1]) || (w && !/^min\((560|760|960)px, 100vw\)$/.test(w[1]))) bad.push(`${relative(admin, f)} ${w?.[1] ?? m[1].trim()}`)
    }
  }
  assert.deepEqual(bad, [])
})

test('管理端表格统一小号（size="small"）', () => {
  const bad: string[] = []
  for (const f of ADMIN_FILES.filter((x) => x.endsWith('.vue'))) {
    const s = read(f)
    for (const m of s.matchAll(/<a-table(\s[^>]*)?>/gs)) if (!/\bsize=/.test(m[1] ?? '')) bad.push(`${relative(admin, f)}:${s.slice(0, m.index).split('\n').length}`)
  }
  assert.deepEqual(bad, [])
})

test('列表与抽屉表格有加载失败与重试', () => {
  for (const f of ['Promotions.vue', 'Models/GapsTab.vue', 'Users/ContactsTab.vue', 'Reviews/AuditsTab.vue', 'TrustAppeals/AppealDrawer.vue', 'SellerGrades/GradeDrawer.vue', 'ContentSafety/HitDrawer.vue']) {
    const s = read(join(admin, f))
    assert.ok(s.includes('title="加载失败"') && s.includes('重试'), `${f} 缺加载失败态`)
  }
})

test('页头说明一行（不超过 60 个字），较长的流程说明放「?」', () => {
  const bad: string[] = []
  for (const f of ADMIN_FILES.filter((x) => x.endsWith('.vue'))) {
    const s = read(f)
    for (const m of s.matchAll(/<PageHeader\b[^>]*?\sdescription="([^"]*)"/gs)) if ([...m[1]].length > 60) bad.push(`${relative(admin, f)} ${m[1]}`)
  }
  assert.deepEqual(bad, [])
  const ph = read(join(src, 'components', 'PageHeader.vue'))
  assert.ok(ph.includes('help?: string') && ph.includes('IconQuestionCircle'))
})

/* ---------------- 用词 ---------------- */

test('用词：未匹配记录、关单后到账款项、卖家 / 买家、充值余额 / 赠送余额 / 卖出收入、违约认定', () => {
  const routes = read(join(src, 'router', 'routes.ts'))
  assert.ok(routes.includes("'未匹配记录', '关单后到账款项'"))
  const bad: string[] = []
  for (const f of ADMIN_FILES) {
    for (const [n, line] of visibleLines(read(f))) {
      if (/配不上的行|钱包三科目|卖方|(?<!购)买方|争议裁决|（P\d+）/.test(line)) bad.push(`${relative(admin, f)}:${n} ${line.trim()}`)
      if (/认定程序/.test(line) && !/方案-认定程序/.test(line)) bad.push(`${relative(admin, f)}:${n} ${line.trim()}`)
    }
  }
  assert.deepEqual(bad, [])
  assert.ok(read(join(admin, 'Users.vue')).includes('充值余额、赠送余额、卖出收入'))
})
