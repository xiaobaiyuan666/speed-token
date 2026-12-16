'use strict'

const assert = require('node:assert/strict')

// 仅供本地演练。调用方提供四个已登录页面、签署后的模拟采购单和 PNG 样例回单。
// 只操作该采购单的页面，不在跨订单的全局待办列表中按金额猜测批次。
async function finishPayments({ ops, finance, reviewer, admin, po, voucher, openWithTodo, snap = async () => {} }) {
  assert.match(po, /^po_[a-zA-Z0-9]{13}$/, '请传入采购单的公开 ID')
  assert.equal(new Set([ops, finance, reviewer, admin]).size, 4, '需分别登录四个管理端角色')
  const route = '/admin/procurement/orders/' + po
  const first = { kind: /预付\s*第\s*1\s*批/, amount: 500, prior: 0 }
  const extra = { kind: /预付\s*第\s*\d+\s*批\s*追加/, amount: 200, prior: 500 }
  const refund = { kind: /退还未用预付\s*第\s*1\s*批/, amount: 700, prior: 700 }
  const rejection = '模拟回单与首笔流水不符，请更正后重新登记'
  const money = yuan => '¥' + yuan.toFixed(2)
  const exact = (root, text) => root.getByText(text, { exact: true })
  const visible = locator => locator.waitFor({ state: 'visible', timeout: 15000 })
  const dialog = (page, title) => page.locator('.arco-modal:visible').filter({
    has: page.locator('.arco-modal-title').filter({ hasText: title }),
  })

  async function submit(page, modal, name) {
    await modal.locator('.arco-modal-footer').getByRole('button', { name, exact: true }).click()
    const error = page.locator('.arco-message-error:visible, .arco-form-item-message-error:visible').first()
    await Promise.race([
      modal.waitFor({ state: 'hidden', timeout: 15000 }),
      visible(error).then(async () => { throw new Error('页面提示：' + await error.innerText()) }),
    ])
  }

  async function balance(page, paid, returned = 0) {
    const card = page.locator('.pd-stats .st-stat-card').filter({ hasText: '预付余额' })
    await visible(exact(card.locator('.st-stat-card__value'), money(paid - returned)))
    await visible(card.locator('.st-stat-card__foot').filter({ hasText: '已付 ' + money(paid) }))
    await visible(page.locator('.pd-s').filter({ hasText: '已退还 ' + money(returned) }))
  }

  async function open(page, paid) {
    const target = route + '?tab=payments'
    if (page === reviewer) await openWithTodo(page, target, 'po_payments_review')
    else if (page === admin && paid === 500) await openWithTodo(page, target, 'po_top_ups')
    else await page.goto(target, { waitUntil: 'domcontentloaded' })
    const url = new URL(page.url())
    assert.ok(['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname), '仅允许本地演练站点')
    assert.equal(url.pathname, route, '页面未进入指定采购单')
    await balance(page, paid)
  }

  async function batch(page, item, status, reference) {
    let row = page.locator('tbody tr:visible')
      .filter({ hasText: item.kind })
      .filter({ has: exact(page, money(item.amount)) })
      .filter({ has: exact(page, status) })
    if (reference) row = row.filter({ hasText: reference })
    await visible(row)
    return row
  }

  async function registerAndReview(item, stage, reject = false) {
    const incoming = item === refund
    const label = incoming ? '登记到账' : '登记付款'
    const reference = 'DEMO-' + po + '-' + stage
    await open(finance, item.prior)
    const due = await batch(finance, item, incoming ? '待到账' : '待付款')
    await exact(due, label).click()
    const modal = dialog(finance, label)
    await visible(exact(modal, money(item.amount)))
    await visible(modal.getByText('单笔超过复核线须经其他财务人员复核后生效。'))
    await modal.locator('.arco-form-item').filter({ hasText: '银行流水号' }).locator('input').fill(reference)
    await modal.locator('input[type=file]').setInputFiles(voucher)
    await visible(modal.locator('.au__file'))
    await submit(finance, modal, incoming ? '确认已到账' : '确认已付款')

    const pending = await batch(finance, item, '待复核', reference)
    assert.equal(await exact(pending, '复核登记').count(), 0, '登记人不应看到本人流水的复核入口')
    await open(reviewer, item.prior)
    const row = await batch(reviewer, item, '待复核', reference)
    await exact(row, '复核登记').click()
    const review = dialog(reviewer, incoming ? '到账登记复核' : '付款登记复核')
    await visible(exact(review, money(item.amount)))
    await visible(review.getByText(reference))
    await visible(review.locator('.fl-list'))
    if (reject) await exact(review.locator('.arco-radio-group-button'), '驳回').click()
    await review.locator('textarea').fill(reject ? rejection : '已核对模拟银行流水、日期和回单金额')
    await snap(reviewer, 'payment-' + stage)
    await submit(reviewer, review, reject ? '驳回' : '通过')

    if (reject) {
      const rejected = await batch(reviewer, item, '待付款')
      await visible(exact(rejected, rejection))
      await balance(reviewer, 0)
      return
    }
    await batch(reviewer, item, '已完成', reference)
    await balance(reviewer, incoming ? item.prior : item.prior + item.amount, incoming ? item.amount : 0)
  }

  await registerAndReview(first, 'first-rejected', true)
  await registerAndReview(first, 'first-corrected')

  await open(ops, 500)
  assert.equal(await exact(ops, '核对成本').count(), 0, '运营没有调用金额核对权限')
  await ops.getByRole('button', { name: '追加预付', exact: true }).click()
  const request = dialog(ops, '追加预付')
  await request.getByPlaceholder('精确到分').fill('200')
  await request.locator('textarea').fill('模拟采购扩容，追加预付两百元')
  await submit(ops, request, '确定')
  const planned = await batch(ops, extra, '计划中')
  await visible(exact(planned, '追加预付待超管审批'))
  assert.equal(await exact(planned, '审批追加').count(), 0, '申请人不应看到审批追加入口')

  await open(admin, 500)
  const proposed = await batch(admin, extra, '计划中')
  await exact(proposed, '审批追加').click()
  const approve = dialog(admin, '追加预付审批')
  await visible(exact(approve, money(200)))
  await approve.locator('textarea').fill('已核对采购扩容需求和预付上限，同意追加')
  await snap(admin, 'payment-topup-approval')
  await submit(admin, approve, '通过')
  await batch(admin, extra, '待付款')
  await balance(admin, 500)
  await registerAndReview(extra, 'topup')

  await open(admin, 700)
  await admin.getByRole('button', { name: '终止', exact: true }).click()
  const terminate = dialog(admin, '终止采购单')
  await terminate.locator('textarea').fill('本地模拟采购结束，双方协商终止并退还全部未用预付')
  await submit(admin, terminate, '确认')
  await batch(admin, refund, '待到账')
  await balance(admin, 700)
  await registerAndReview(refund, 'refund')

  await openWithTodo(reviewer, route + '?tab=payments', 'po_payments_review', 0)
  await balance(reviewer, 700, 700)
  await visible(exact(reviewer.locator('.st-page-header'), '已关闭'))
  await reviewer.locator('.st-page-header').scrollIntoViewIfNeeded()
  await visible(exact(reviewer, '近 30 天没有预付抵扣或新增应付'))
  await snap(reviewer, 'payment-closed')
  await exact(reviewer, '核对成本').click()
  const costs = reviewer.locator('.arco-drawer:visible').filter({ hasText: '核对采购成本' })
  await visible(exact(costs, '暂无采购调用'))
  assert.equal(await costs.locator('.costs__row').count(), 3)
  assert.equal(await costs.locator('.costs__warning').count(), 0)
  await snap(reviewer, 'payment-costs')
  await exact(costs, '查看预付与应付台账 ›').click()
  await visible(exact(reviewer.locator('.arco-tabs-tab-active'), '预付台账'))
  for (const [change, after] of [[500, 500], [200, 700], [-700, 0]]) {
    const amount = (change < 0 ? '−' : '+') + '¥' + Math.abs(change).toFixed(6)
    const row = reviewer.locator('tbody tr:visible').filter({ has: exact(reviewer, amount) })
    await visible(row)
    await row.scrollIntoViewIfNeeded()
    // 余额变动之后一列是变动后余额，不能把同一行的零应付误认成退款已结清。
    assert.equal(await row.locator('.st-money').nth(1).innerText(), '¥' + after.toFixed(6))
  }
  await snap(reviewer, 'payment-ledger')
}

module.exports = { finishPayments }
