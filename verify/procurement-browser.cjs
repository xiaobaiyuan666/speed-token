'use strict'

// Started only by procurement_browser.py with freshly generated local test data on stdin.
const assert = require('node:assert/strict')
const fs = require('node:fs')
const path = require('node:path')
const { randomBytes } = require('node:crypto')
const { pathToFileURL } = require('node:url')
const { chromium } = require('playwright')
const { finishPayments } = require('./procurement-payments.cjs')

const modal = page => page.locator('.arco-modal:visible').last()
const button = (box, name) => box.getByRole('button', { name, exact: true })
const text = (box, name) => box.getByText(name, { exact: true })
const focusOrder = (page, po) => page.goto('/admin/procurement/orders/' + po)
async function openWithTodo(page, url, type, expected = 1) {
  await page.goto(url, { waitUntil: 'commit' })
  const request = await page.waitForRequest(req => new URL(req.url()).pathname === '/api/admin/todos' && req.method() === 'GET')
  const response = await request.response()
  assert.ok(response?.ok(), '待办请求失败')
  const data = await response.json()
  assert.ok(Array.isArray(data.items), '缺少待办列表')
  const count = data.items.filter(item => item.type === type).reduce((n, item) => n + item.count, 0)
  assert.equal(count, expected, type + ' 待办数量')
}
async function sent(page, endpoint, action) {
  const [res] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname.endsWith(endpoint)),
    action(),
  ])
  assert.ok(res.ok(), endpoint + ' HTTP ' + res.status())
  return res
}
async function staffLogin(page, username, password) {
  await page.goto('/admin/login')
  await page.getByPlaceholder('账号', { exact: true }).fill(username)
  await page.getByPlaceholder('密码', { exact: true }).fill(password)
  await sent(page, '/admin/auth/login', () => page.locator('.st-authf__submit').click())
  await page.waitForURL('**/admin/workbench**')
  if (username !== 'admin') {
    const form = modal(page)
    const next = 'Fresh-9' + randomBytes(12).toString('hex')
    await form.getByPlaceholder('当前登录用的密码').fill(password)
    await form.getByPlaceholder('新密码', { exact: true }).fill(next)
    await form.getByPlaceholder('再输一遍').fill(next)
    await button(form, '确认修改').click()
    await form.waitFor({state: 'hidden'})
  }
}
async function supplierLogin(page, sms) {
  await page.goto('/login?mode=code')
  await page.getByPlaceholder('手机号', { exact: true }).fill('13900000001')
  await sent(page, '/auth/code', () => button(page, '获取验证码').click())
  await page.getByPlaceholder('短信验证码').fill(sms)
  await sent(page, '/api/auth/login', () => page.locator('.st-authf__submit').click())
  await page.waitForURL(url => url.pathname !== '/login')
}
async function exercise({ port, dist, out, staff, sms, voucher }) {
  assert.ok(Number.isInteger(port) && port > 0 && port <= 65535)
  const web = path.join(__dirname, '../web')
  const { preview } = await import(pathToFileURL(require.resolve('vite', { paths: [web] })))
  const local = 'http://127.0.0.1:' + port
  const previewServer = await preview({
    root: web, configFile: false, envFile: false, build: { outDir: dist },
    preview: { host: '127.0.0.1', port: 0, proxy: { '/api': local } },
  })
  let browser
  const pages = []
  const faults = []
  try {
    const baseURL = 'http://127.0.0.1:' + previewServer.httpServer.address().port
    browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined })
    const pageFor = async role => {
      const page = await browser.newPage({ baseURL, viewport: { width: 1440, height: 1000 }, locale: 'zh-CN', timezoneId: 'Asia/Shanghai' })
      pages.push(page)
      page.setDefaultTimeout(9500)
      page.on('pageerror', e => faults.push(role + ' ' + e.message))
      page.on('response', res => {
        const route = new URL(res.url()).pathname
        if (res.status() >= 400 && res.status() !== 401) faults.push(role + ' ' + route + ' ' + res.status())
        if (res.status() >= 400 && ![401, 304].includes(res.status())) console.warn(role, res.status(), route)
      })
      await page.route('**/*', r => new URL(r.request().url()).origin === baseURL ? r.continue() : r.abort())
      return page
    }
    const snap = async (page, name) => {
      await page.getByRole('progressbar').first().waitFor({state:'hidden'})
      await page.evaluate(async () => {
        await document.fonts.ready
        await new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))
        const transitions = document.getAnimations().filter(a => a.effect?.getComputedTiming().endTime < 1000)
        await Promise.allSettled(transitions.map(a => a.finished))
      })
      await page.screenshot({ path: path.join(out, name + '.png') })
      console.log('✓', name)
    }
    const sample = await pageFor('sample')
    await sample.setContent('<h1>SpeedToken 本地测试回单</h1><p>虚构演示数据，无实际资金往来。</p>')
    await sample.screenshot({ path: voucher })
    await sample.close()
    const [ops, finance, reviewer, admin, seller] = await Promise.all(['ops', 'fin_a', 'fin_b', 'admin', 'seller'].map(pageFor))
    await Promise.all([staffLogin(ops,'ops',staff.ops), staffLogin(finance,'fin_a',staff.fin_a),
      staffLogin(reviewer,'fin_b',staff.fin_b), staffLogin(admin,'admin',staff.admin), supplierLogin(seller,sms)])
    console.log('✓ five roles signed in')
    await ops.goto('/admin/procurement?tab=workbench')
    await text(ops, '按此资产发起').click()
    await ops.waitForURL('**/orders/new**')
    for (const [name, index, amount] of [
      ['输入',0,'1'], ['输出',0,'4'], ['同输入',0,'0.25'], ['同输入',1,'1'],
      ['输入',1,'2'], ['输出',1,'8'], ['精确到分',0,'1000'], ['精确到分',1,'500'],
    ]) await ops.getByPlaceholder(name, {exact:true}).nth(index).fill(amount)
    await snap(ops, 'order-draft')
    // 只中断首次草稿保存，验证失败提示和输入保留。重试及后续操作全部连接本地 API。
    await ops.route('**/api/admin/purchase-orders', route => route.abort('failed'), { times: 1 })
    await button(ops, '保存并提交').click()
    await ops.locator('.arco-message-error:visible').first().waitFor()
    assert.equal(await ops.getByPlaceholder('精确到分').first().inputValue(), '1000')
    console.log('✓ draft retry')
    let po
    async function submit() {
      await button(ops,'保存并提交').click()
      const box = modal(ops)
      await button(box,'确认提交').waitFor()
      const acknowledge = box.locator('.arco-checkbox:visible').first()
      if (await acknowledge.count()) await acknowledge.click()
      await box.locator('textarea').fill('演示采购，已核实合同、报价及相关提示')
      const response = await sent(ops, '/submit', () => button(box,'确认提交').click())
      const data = await response.json()
      assert.equal(data.status,'approving')
      if (po) assert.equal(data.id, po)
      po = data.id
      await box.waitFor({state:'hidden'})
    }
    async function decide(page, approve) {
      const final = page === admin
      await openWithTodo(page, '/admin/procurement/orders/' + po, final ? 'po_approve' : 'po_review')
      await button(page, final ? '超管审批' : '财务复核').click()
      const box = modal(page)
      if (!approve) await text(box.locator('.arco-radio-group-button'),'退回修改').click()
      await box.locator('textarea').fill(approve ? '已复核采购合同与全部条款' : '请核实合同单价并补充说明')
      if (approve) await snap(page, final ? 'order-approval' : 'order-review')
      const res = await sent(page, final ? '/approve':'/review', () => box.locator('.arco-modal-footer .arco-btn-primary').click())
      assert.equal((await res.json()).status, !approve ? 'draft' : final ? 'supplier_confirming' : 'approving')
      await box.waitFor({state:'hidden'})
    }
    await submit()
    for (const role of [finance, admin]) {
      if (role === admin) await decide(finance, true)
      await decide(role, false)
      await focusOrder(ops, po)
      await button(ops, '编辑').waitFor()
      if (role === finance) {
        await ops.route('**/api/admin/purchase-orders/' + po, route => route.abort('failed'), { times: 1 })
      }
      await button(ops,'编辑').click()
      if (role === finance) {
        await ops.getByText('采购单加载失败，请重试').waitFor()
        assert.ok(await button(ops, '保存并提交').isDisabled())
        await button(ops, '重试').click()
      }
      await ops.getByPlaceholder('输入', { exact: true }).first().waitFor()
      const amounts = ops.getByPlaceholder('精确到分')
      assert.equal(Number(await amounts.nth(0).inputValue()), 1000)
      assert.equal(Number(await amounts.nth(1).inputValue()), 500)
      await submit()
    }
    await decide(finance, true)
    await decide(admin, true)
    await seller.goto('/sell/purchase-orders/' + po)
    await button(seller,'签署并确认').click()
    const sign = modal(seller)
    await sign.locator('.arco-checkbox').first().click({ position: { x: 9, y: 10 } })
    await snap(seller, 'supplier-agreement')
    const confirmation = await sent(seller, '/confirm', () => button(sign,'签署并确认').click())
    assert.equal((await confirmation.json()).status, 'paying')
    await finishPayments({ops, finance, reviewer, admin, po, voucher, snap, openWithTodo})
    assert.deepEqual(faults, [])
  } catch (e) {
    console.error('页面错误', faults)
    for (const page of pages.filter(p=>!p.isClosed())) {
      if (['/admin/login','/login'].includes(new URL(page.url()).pathname)) continue
      const msg = await page.locator('.arco-form-item-message-error:visible,.arco-message-error:visible,.arco-modal-title:visible').allInnerTexts()
      console.error(new URL(page.url()).pathname, msg.join(' '))
    }
    throw e
  } finally {
    await browser?.close()
    await previewServer.close()
  }
}
exercise(JSON.parse(fs.readFileSync(0,'utf8'))).catch(err=>{ console.error(err);process.exitCode=1 })
