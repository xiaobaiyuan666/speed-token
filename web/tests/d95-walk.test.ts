// 买家账号、管理端资金处理、卖家暂停说明
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('管理端侧栏：有角标的菜单直达待办落点（超期优先、条数多优先），没有待办照常打开菜单', () => {
  const store = read('src/stores/admin-todos.ts')
  assert.match(store, /const targetFor = \(path: string\): string \| null =>/)
  assert.match(store, /Number\(!!b\.overdue\) - Number\(!!a\.overdue\) \|\| b\.count - a\.count/)
  assert.match(store, /targetFor \}/)
  const layout = read('src/layouts/AdminLayout.vue')
  assert.match(layout, /const to = store\.targetFor\(path\) \?\? path/)
  assert.match(layout, /router\.push\(to\)/)
})

test('充值与退款：直接打开「退款需人工处理」页签时加载退款单', () => {
  const s = read('src/views/admin/RechargeOrders.vue')
  const mounted = s.slice(s.indexOf('onMounted(() => {'), s.indexOf('onMounted(() => {') + 200)
  assert.match(mounted, /refresh\(\)/)
  assert.doesNotMatch(mounted, /orders\.reload\(\)/)
  assert.match(read('src/views/admin/RechargeOrders/RefundDrawer.vue'), /width="min\(760px, 100vw\)"/)
})

test('对账单：有暂挂明细时不给「锁定」；状态列在金额前、成交期间并入单号列', () => {
  const s = read('src/views/admin/Settlements/StatementsTab.vue')
  assert.match(s, /record\.status === 'confirmed' && !concBlocked\(record\) && !record\.held_entries"[^>]*>锁定</)
  const cols = [...s.matchAll(/<a-table-column title="([^"]+)"/g)].map((m) => m[1]).slice(0, 6)
  assert.deepEqual(cols, ['对账单号 / 成交期间', '卖家', '状态', '成交额 / 服务费 / 调整', '本期应结', '操作'])
})

test('测试调用余额不足：直接说「余额不足」并给「去充值」，不显示通用处理建议', () => {
  const s = read('src/components/KeyTryButton.vue')
  assert.match(s, /r\.status === 402 \|\| r\.error_code === 'insufficient_balance'/)
  assert.match(s, /余额不足，充值后即可调用。/)
  assert.match(s, /v-if="result\.fix && !isBalance\(result\)"/)
  assert.doesNotMatch(s, />处理<\/a-link>/)
})

test('余额预警保存提示按是否绑定邮箱说；找回密码成功后不重复「返回登录」', () => {
  assert.match(read('src/views/user/Wallet.vue'), /lacksEmail\(session\.account\) \? '站内信提醒（绑定邮箱后可另发邮件）' : '站内信和邮件提醒'/)
  assert.match(read('src/views/public/ForgotPassword.vue'), /<div v-if="!done" class="st-authf__foot"><button type="button" @click="goLogin">返回登录<\/button><\/div>/)
})

test('卖家暂停说明：提交后显示「已提交说明，等平台复核」、可改；支持附件', () => {
  const s = read('src/views/user/MyListings.vue')
  assert.match(s, /提交说明，等平台复核/)
  assert.match(s, /note_at \? '修改说明' : '补充说明'/)
  assert.match(s, /file_keys: noteModal\.files\.map\(\(f\) => f\.key\)/)
  assert.match(s, /<EvidenceUpload v-model="noteModal\.files" :max="5" \/>/)
  assert.match(read('src/api/console/sell-listings.ts'), /note_at\?: ISOTime \| null/)
})

// 对公入账、个人实名人工审核、模型目录
test('提交成功后弹窗要关：确认入账、登记打款、登记采购付款、调账、卖家档案、员工绑定', () => {
  for (const f of ['src/views/admin/RechargeOrders/OfflineConfirmModal.vue', 'src/views/admin/Settlements/MarkPaidModal.vue', 'src/views/admin/Procurement/RegisterPaymentModal.vue', 'src/views/admin/Users/AdjustModal.vue', 'src/views/admin/Users/ProfileModal.vue']) {
    assert.match(read(f), /@update:visible="\(v: boolean\) => emit\('update:visible', v\)"/, f)
  }
  assert.match(read('src/views/admin/AccountLinks.vue'), /@update:visible="\(v: boolean\) => \(bind\.visible = v\)"/)
})

test('实名待办拆分写中文；个人实名没传照片时不给照片类驳回理由', () => {
  const o = read('src/api/admin/overview.ts')
  assert.match(o, /individual: '个人',/)
  assert.match(o, /enterprise: '企业',/)
  const k = read('src/views/admin/Kyc/KycDrawer.vue')
  assert.match(k, /QUICK_PERSONAL_TEXT = \['姓名与证件号不一致'/)
  assert.match(k, /d\.value\?\.materials\?\.length \? QUICK_PERSONAL : QUICK_PERSONAL_TEXT/)
})

test('模型目录：状态、在售挂牌在前；待收录模型写「可能是」并可一键设为别名', () => {
  const c = read('src/views/admin/Models/CatalogTab.vue')
  const cols = [...c.matchAll(/<a-table-column title="([^"]+)"/g)].map((m) => m[1]).slice(0, 4)
  assert.deepEqual(cols, ['统一模型名', '厂商 / 产地', '在售挂牌', '状态'])
  const g = read('src/views/admin/Models/GapsTab.vue')
  assert.match(g, /可能是：/)
  assert.match(g, /aliasCatalogGap\(g\.name, code\)/)
  assert.match(read('src/api/admin/catalog-gaps.ts'), /\/admin\/catalog-gaps\/\$\{name\}\/alias/)
})
