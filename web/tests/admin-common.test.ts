// 管理端公共组件与交互约定
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, existsSync, readdirSync, statSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { appendQuick, composeReason, reasonError } from '../src/components/reason-modal.ts'
import { AUTO_QUERY_DELAY, useAutoQuery } from '../src/composables/auto-query.ts'
import { reactive, nextTick } from 'vue'
import { snapshotOf } from '../src/composables/unsaved.ts'
import { hitsInteractive, ROW_CLICK_CLASS, useRowClick } from '../src/composables/row-click.ts'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(web, p), 'utf8')
function walk(dir: string): string[] {
  const out: string[] = []
  for (const n of readdirSync(join(web, dir))) {
    const p = `${dir}/${n}`
    if (statSync(join(web, p)).isDirectory()) out.push(...walk(p))
    else if (p.endsWith('.vue')) out.push(p)
  }
  return out
}
const adminVues = walk('src/views/admin')

/* ---------------- 公共原因弹窗 ---------------- */
test('原因校验：必填为空、最少字数、最多字数，按字符计数', () => {
  const o = { label: '驳回原因', required: true, minLength: 2, maxLength: 5 }
  assert.equal(reasonError('  ', o), '请填写驳回原因')
  assert.equal(reasonError('好', o), '驳回原因至少 2 个字')
  assert.equal(reasonError('不符合', o), '')
  assert.equal(reasonError('😀😀', o), '')
  assert.equal(reasonError('一二三四五六', o), '驳回原因不超过 5 字')
  assert.equal(reasonError('', { ...o, required: false }), '')
  assert.equal(reasonError('好', { ...o, required: false }), '驳回原因至少 2 个字')
})

test('快捷原因填进输入框可再改：空时直接填，已有时用「；」追加，不重复', () => {
  assert.equal(appendQuick('', '复核无异常'), '复核无异常')
  assert.equal(appendQuick('已复测', '复核无异常'), '已复测；复核无异常')
  assert.equal(appendQuick('已复测；复核无异常', '复核无异常'), '已复测；复核无异常')
})

test('原因类别拼成「类别：说明」，说明为空只交类别', () => {
  assert.equal(composeReason('资料不全', ' 缺营业执照 ', true), '资料不全：缺营业执照')
  assert.equal(composeReason('资料不全', '', true), '资料不全')
  assert.equal(composeReason('', ' 说明 ', false), '说明')
})

test('只剩一个公共原因弹窗：点遮罩不关、错误在输入框下方；旧的两个已删除', () => {
  assert.equal(existsSync(join(web, 'src/views/admin/admin2/ReasonModal.vue')), false)
  assert.equal(existsSync(join(web, 'src/views/admin/Reviews/ReasonModal.vue')), false)
  const m = read('src/components/ReasonModal.vue')
  assert.match(m, /:mask-closable="false"/)
  assert.match(m, /:help="touched && error \? error : undefined"/)
  for (const f of adminVues) {
    const s = read(f)
    if (s.includes('<ReasonModal')) assert.match(s, /import ReasonModal from '@\/components\/ReasonModal\.vue'/, f)
  }
})

test('原来来自审核页的弹窗保留最少 2 字；维持系统结论预填说明，改判仍至少 5 字', () => {
  // 挂牌管理列表的强制暂停 / 解除暂停已收进详情抽屉（ReviewDrawer），列表页不再有原因弹窗
  for (const f of ['src/views/admin/Reviews/ReviewDrawer.vue', 'src/views/admin/Overview.vue', 'src/views/admin/Reviews/AuditsTab.vue', 'src/views/admin/Reviews/PausedReviewTab.vue']) {
    assert.match(read(f), /:min-length="2"/, f)
  }
  const s = read('src/views/admin/SystemStatus.vue')
  assert.match(s, /<ReasonModal[^>]*:min-length="5"[^>]*:max-length="2000"/)
  assert.match(s, /:initial="decide\.decision === 'uphold' \? UPHOLD_NOTE : ''"/)
  assert.ok([...'经人工复核，系统处理依据充分、结果无误，维持系统结论。'].length >= 5)
})

test('只填原因的弹窗都换成公共原因弹窗，各自保留最少/最多字数与必填设置', () => {
  const want: [string, RegExp[]][] = [
    ['AccountLinks.vue', [/<ReasonModal v-model:visible="decide\.visible"[^>]*:min-length="5"[^>]*:max-length="500"/, /<ReasonModal v-model:visible="restore\.visible"[^>]*:min-length="5"[^>]*:max-length="500"/]],
    ['AccountLinks/GroupDrawer.vue', [/<ReasonModal v-model:visible="exOpen"[^>]*:min-length="5"[^>]*:max-length="500"/]],
    ['Settlements/EntriesTab.vue', [/<ReasonModal v-model:visible="reviewVisible"[^>]*:required="reviewDecision === 'reject'"/]],
    ['Models/GapsTab.vue', [/<ReasonModal v-model:visible="ign\.visible"[^>]*:max-length="200"/]],
    ['Promotions.vue', [/<ReasonModal v-model:visible="disableOpen"[^>]*:min-length="2"[^>]*:max-length="200"/]],
    ['Procurement/SupplierInvoicesPanel.vue', [/<ReasonModal v-model:visible="rejOpen"[^>]*:min-length="5"[^>]*:max-length="500"/]],
  ]
  for (const [f, res] of want) {
    const s = read(`src/views/admin/${f}`)
    assert.match(s, /import ReasonModal from '@\/components\/ReasonModal\.vue'/, f)
    for (const re of res) assert.match(s, re, f)
    // 原因校验不再用弹出提示
    assert.doesNotMatch(s, /Message\.warning\('(请写明依据|理由至少|驳回请填写|请填写不收录)/, f)
  }
})

/* ---------------- 整行点开详情 ---------------- */
const fakeEl = (hit: boolean) => ({ closest: (_sel: string) => (hit ? {} : null) })

test('useRowClick：点行打开，点行内按钮、链接、勾选不打开；行加手型类名并合并原有类名', () => {
  const opened: string[] = []
  const rc = useRowClick((r: { id: string }) => opened.push(r.id), { rowClass: (r) => (r.id === 'b' ? 'late' : '') })
  rc.onRowClick({ id: 'a' }, { target: fakeEl(false) } as unknown as Event)
  rc.onRowClick({ id: 'b' }, { target: fakeEl(true) } as unknown as Event)
  assert.deepEqual(opened, ['a'])
  assert.equal(rc.rowClass({ id: 'a' }, 0), ROW_CLICK_CLASS)
  assert.equal(rc.rowClass({ id: 'b' }, 1), `late ${ROW_CLICK_CLASS}`)
  const only = useRowClick((r: { ok: boolean }) => opened.push(String(r.ok)), { enabled: (r) => r.ok })
  assert.equal(only.rowClass({ ok: false }, 0), '')
  only.onRowClick({ ok: false }, { target: fakeEl(false) } as unknown as Event)
  assert.equal(opened.length, 1)
  assert.equal(hitsInteractive(null), false)
})

test('有详情入口的管理端列表都整行可点；手型与悬停底色在全局样式；审核页去掉 cursor: default', () => {
  const files = ['Users/UsersTab.vue', 'RechargeOrders.vue', 'AccountLinks.vue', 'SellerGrades.vue', 'Settlements/StatementsTab.vue', 'Procurement/OrdersTab.vue',
    'Procurement/DeductionsPanel.vue', 'Procurement/StatementsPanel.vue', 'Users/LogsTab.vue', 'Kyc.vue', 'TrustAppeals.vue', 'Disputes.vue', 'Cases.vue',
    'ContentSafety.vue', 'Suppliers.vue', 'Promotions.vue', 'Reviews.vue']
  for (const f of files) {
    const s = read(`src/views/admin/${f}`)
    assert.match(s, /@row-click="\w+\.onRowClick"/, f)
    assert.match(s, /:row-class="\w+\.rowClass"/, f)
  }
  assert.doesNotMatch(read('src/views/admin/Reviews.vue'), /cursor: default/)
  const css = read('src/styles/theme.css')
  assert.match(css, /\.arco-table-tr\.st-row-click \{ cursor: pointer; \}/)
  assert.match(css, /\.st-row-click:hover > \.arco-table-td \{ background: var\(--st-row-hover\)/)
})

/* ---------------- 遮罩不关 + 未保存提示 ---------------- */
test('表单快照：空串、undefined、null 视为相同；改了值才算改过', () => {
  assert.equal(snapshotOf({ a: '', b: undefined, c: null }), snapshotOf({ a: null, b: null, c: '' }))
  assert.notEqual(snapshotOf({ a: '1' }), snapshotOf({ a: '' }))
  assert.equal(snapshotOf([{ x: 1 }, ['a']]), snapshotOf([{ x: 1 }, ['a']]))
})

test('管理端带表单的抽屉和弹窗一律点遮罩不关', () => {
  const ctrl = /<(a-form\b|a-input|a-textarea|a-select|a-input-number|a-date-picker|a-range-picker|a-month-picker|a-radio-group|a-checkbox|a-switch|a-upload|AdminUpload|UserPicker)/
  const bad: string[] = []
  for (const f of adminVues) {
    const s = read(f)
    const re = /<(a-drawer|a-modal)(\s[^]*?)?>([^]*?)<\/\1>/g
    for (const m of s.matchAll(re)) {
      if (ctrl.test(m[3]) && !/mask-closable/.test(m[2] ?? '')) bad.push(`${f}: ${m[1]}`)
    }
  }
  assert.deepEqual(bad, [])
})

test('未保存提示用在新增/编辑模型、调账、编辑采购单、系统设置基本信息；切换设置分区先确认', () => {
  for (const f of ['Models/ModelForm.vue', 'Users/AdjustModal.vue', 'ProcurementOrderEdit.vue', 'Settings/BasicInfoPanel.vue']) {
    assert.match(read(`src/views/admin/${f}`), /useUnsavedGuard\(/, f)
  }
  for (const f of ['Models/ModelForm.vue', 'Users/AdjustModal.vue']) {
    assert.match(read(`src/views/admin/${f}`), /:on-before-cancel="guard\.beforeCancel\(/, f)
  }
  const s = read('src/views/admin/Settings.vue')
  assert.match(s, /@click="switchTab\(t\.key\)"/)
  assert.match(s, /if \(await confirmIfUnsaved\(\)\) tab\.value = k/)
  const g = read('src/composables/unsaved.ts')
  assert.match(g, /onBeforeRouteLeave/)
  assert.match(g, /beforeunload/)
})

/* ---------------- 用户选择器 ---------------- */
test('费率、返还、对账单、收款账户、调账记录、账号关联、邀请奖励改用用户选择器；不再要求手敲 usr_ 编号', () => {
  const want: [string, RegExp][] = [
    ['Models/FeeTab.vue', /<UserPicker v-model="rebate\.seller_id"/],
    ['Models/FeeTab.vue', /<UserPicker v-model="ruleForm\.seller_id"/],
    ['Settlements/StatementsTab.vue', /<UserPicker v-model="gen\.seller_id"/],
    ['Settlements/StatementsTab.vue', /<UserPicker v-model="conc\.buyer_id"/],
    ['Settlements/PayoutTab.vue', /<UserPicker v-model="userId"/],
    ['Users/UsersTab.vue', /<UserPicker v-model="adjUser"/],
    ['AccountLinks.vue', /<UserPicker v-model="bind\.linked"/],
    ['Promotions.vue', /<UserPicker v-model="rewardQ\.user_id"/],
  ]
  for (const [f, re] of want) assert.match(read(`src/views/admin/${f}`), re, f)
  for (const f of adminVues) assert.doesNotMatch(read(f), /placeholder="(卖家|买家)?用户 ID"/, f)
})

test('「对象 ID」筛选占位改为「订单号 / 挂牌编号 / 编号」', () => {
  for (const f of ['Users/AuditTab.vue', 'SystemStatus.vue']) {
    const s = read(`src/views/admin/${f}`)
    assert.match(s, /placeholder="订单号 \/ 挂牌编号 \/ 编号"/, f)
    assert.doesNotMatch(s, /placeholder="对象 ID"/, f)
  }
})

/* ---------------- 筛选自动查询 ---------------- */
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

test('useAutoQuery：下拉改动即查，文本停止输入 400ms 后查，回车立即查，相同条件不重复查，重置后 sync 不重复', async () => {
  assert.equal(AUTO_QUERY_DELAY, 400)
  const f = reactive({ status: '', q: '' })
  let n = 0
  const aq = useAutoQuery({ instant: () => [f.status], text: () => [f.q], run: () => n++, delay: 30 })
  f.status = 'paid'
  await nextTick()
  assert.equal(n, 1)
  f.q = 'a'
  await nextTick()
  f.q = 'ab'
  await nextTick()
  assert.equal(n, 1)
  await sleep(60)
  assert.equal(n, 2)
  f.q = 'abc'
  await nextTick()
  aq.flush()
  assert.equal(n, 3)
  await sleep(60)
  assert.equal(n, 3)
  aq.flush()
  assert.equal(n, 3)
  f.status = 'x'
  f.status = 'paid'
  await nextTick()
  assert.equal(n, 3)
  Object.assign(f, { status: '', q: '' })
  aq.sync()
  await nextTick()
  await sleep(60)
  assert.equal(n, 3)
})

test('管理端列表不再有「查询」按钮；带筛选的列表都接了 useAutoQuery', () => {
  const withQuery: string[] = []
  for (const f of adminVues) {
    const s = read(f)
    assert.doesNotMatch(s, /<a-button type="primary"[^>]*>(查询|搜索)<\/a-button>/, f)
    if (s.includes('useAutoQuery(')) withQuery.push(f)
  }
  assert.ok(withQuery.length >= 28, `${withQuery.length}`)
  for (const f of withQuery) {
    const s = read(f)
    for (const m of s.matchAll(/const (\w+) = useAutoQuery\(/g)) {
      assert.ok(s.includes(`${m[1]}.flush()`), `${f} ${m[1]} 回车立即查`)
    }
  }
})

test('公共交互工具提供查询、选择、原因填写和未保存编辑保护', () => {
  const modules = [
    ['src/composables/auto-query.ts', 'useAutoQuery'],
    ['src/composables/row-click.ts', 'useRowClick'],
    ['src/composables/unsaved.ts', 'useUnsavedGuard'],
    ['src/components/UserPicker.vue', 'UserPicker'],
    ['src/components/ReasonModal.vue', 'ReasonModal'],
  ]
  const admin = adminVues.map(read)
  for (const [file, name] of modules) {
    assert.ok(existsSync(join(web, file)), file)
    assert.ok(admin.some((page) => page.includes(name)), name)
  }
})

test('页签数字统一用 TabCount：件数红色徽标、总数灰色胶囊', () => {
  const bad: string[] = []
  for (const f of adminVues) {
    const s = read(f)
    // 页签标题里不再直接写 a-badge、st-tab-count 或各页自定义的数字样式
    for (const m of s.matchAll(/<template #title>[\s\S]*?<\/template>/g)) {
      if (/<a-badge|class="st-tab-count"|class="[a-z]+-count"/.test(m[0])) bad.push(f)
    }
  }
  assert.deepEqual([...new Set(bad)], [])
  // 页签式切换（a-radio）上的数字也走 TabCount：不再写「{{ counts.x }}」裸数字或「（待核对 N）」括号数字
  const radioBad: string[] = []
  for (const f of adminVues) {
    for (const m of read(f).matchAll(/<a-radio(?=[\s>])[^>]*>([\s\S]*?)<\/a-radio>/g)) {
      if (/\{\{\s*(counts\.|\w*[cC]ount\b|\w*\??\.?\w*\??\.\w+\.length)|（[^）]*(\{\{|\d)/.test(m[1])) radioBad.push(`${f}: ${m[1].trim()}`)
    }
  }
  assert.deepEqual(radioBad, [])
  for (const [f, n] of [['src/views/admin/RechargeOrders.vue', 4], ['src/views/admin/Settlements/RequestsTab.vue', 5], ['src/views/admin/Procurement.vue', 1], ['src/views/admin/Procurement/ApprovalTab.vue', 5], ['src/views/admin/Models/EnginePricesTab.vue', 3]] as const) {
    const radios = [...read(f).matchAll(/<a-radio\b[^>]*>[^<]*<TabCount :count="[^"]+" \/><\/a-radio>/g)]
    assert.equal(radios.length, n, f)
  }
  const tc = read('src/components/TabCount.vue')
  assert.match(tc, /kind\?: 'todo' \| 'total'/)
  assert.match(tc, /'st-tab-count--todo': kind === 'todo'/)
  const css = read('src/styles/theme.css')
  assert.match(css, /\.st-tab-count--todo, \.arco-tabs-tab-active \.st-tab-count--todo \{ background: var\(--st-danger\); color: #fff; \}/)
})

test('高频列表收到 1200px 内：挂牌管理、充值与退款、结算申请、对账单、用户、风控', () => {
  for (const f of ['Reviews.vue', 'RechargeOrders.vue', 'Settlements/RequestsTab.vue', 'Settlements/StatementsTab.vue', 'Users/UsersTab.vue', 'Risk.vue']) {
    const s = read(`src/views/admin/${f}`)
    const xs = [...s.matchAll(/:scroll="\{ x: (\d+) \}"/g)].map((m) => Number(m[1]))
    assert.ok(xs.length, f)
    for (const x of xs) assert.ok(x <= 1200, `${f} 表格宽 ${x}`)
  }
  const rv = read('src/views/admin/Reviews.vue')
  // 在售表：三档成功率一列、最近检测一列、无短码列、操作只留详情、整行可点
  assert.ok(rv.includes('title="成功率（1 小时 / 24 小时 / 7 天）"'))
  assert.ok(rv.includes('title="最近检测"'))
  assert.ok(!rv.includes('title="短码"') && !rv.includes('title="最近抽检"') && !rv.includes('title="最近验真"'))
  assert.ok(!rv.includes('强制暂停</a-button>') && !rv.includes('重新验真</a-button>') && !rv.includes('onForcePause'))
  assert.match(rv, /@row-click="listingRowClick\.onRowClick"/)
  // 强制暂停、解除暂停、重新验真仍在详情抽屉
  const dr = read('src/views/admin/Reviews/ReviewDrawer.vue')
  assert.ok(dr.includes("openReason('pause')") && dr.includes("openReason('unpause')") && dr.includes('@rerun="onRerun"'))
  // 用户表：首列企业名或手机号，编号收成复制图标
  const ut = read('src/views/admin/Users/UsersTab.vue')
  assert.ok(ut.includes('{{ record.enterprise_name || record.phone_masked }}'))
  assert.ok(ut.includes('<CopyText :text="record.id" display=""'))
  assert.ok(!ut.includes('title="用户 ID"'))
})
